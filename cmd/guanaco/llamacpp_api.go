package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// llamaCandidates are the addresses llama-server is usually started on
// (its own default is 8080).
var llamaCandidates = []string{
	"http://127.0.0.1:8080/v1",
	"http://127.0.0.1:8081/v1",
	"http://127.0.0.1:8000/v1",
}

// llamaUp reports whether a llama-server answers /health at the given /v1 base.
func llamaUp(ctx context.Context, base string) bool {
	root := llamaRoot(base)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, root+"/health", nil)
	if err != nil {
		return false
	}
	resp, err := localHTTPClient.Do(req)
	if err != nil {
		return false
	}
	resp.Body.Close()
	return resp.StatusCode == http.StatusOK
}

// detectLlamaHandler is llama.cpp's counterpart of Ollama detection: it looks
// for a running llama-server (the configured address first, then the usual
// ones), points the built-in provider at it and turns it on. llama-server is
// started by the user (scripts/llama-server.bat), so there is no "start" step.
func (a *App) detectLlamaHandler(w http.ResponseWriter, r *http.Request) {
	var id, cur string
	for _, c := range a.reg.Configs() {
		if c.Kind == "llamacpp" {
			id, cur = c.ID, c.base()
			break
		}
	}
	if id == "" {
		jsonErr(w, http.StatusNotFound, "the llama.cpp provider was removed")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 4*time.Second)
	defer cancel()
	found := ""
	for _, u := range append([]string{cur}, llamaCandidates...) {
		if llamaUp(ctx, u) {
			found = u
			break
		}
	}
	if found == "" {
		jsonOut(w, map[string]any{"ok": false, "url": cur})
		return
	}
	changed := found != cur
	if _, err := a.reg.Update(id, func(c *ProviderConfig) error {
		c.Enabled = true
		if changed {
			c.BaseURL = found
		}
		return nil
	}); err != nil {
		jsonErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	jsonOut(w, map[string]any{"ok": true, "url": found, "changed": changed})
}

// ───────────────────────── router mode: models, unload, context size ─────────────────────────
//
// llama-server started with --models-dir (router mode) loads models on demand.
// GET /models lists them with a status, POST /models/load and /models/unload
// start and stop one, and GET endpoints such as /props take ?model= to reach a
// particular model (with &autoload=false so asking never loads one).

// llamaRoot turns the provider's /v1 base into the server root.
func llamaRoot(base string) string {
	return strings.TrimSuffix(strings.TrimRight(base, "/"), "/v1")
}

// localLlama returns the enabled llama.cpp provider's server root if it is
// configured on this machine or the LAN; disabled or remote servers are never
// contacted from here.
func (a *App) localLlama() (string, bool) {
	for _, c := range a.reg.Configs() {
		if c.Kind == "llamacpp" {
			if !c.Enabled || !c.isLocal() {
				return "", false
			}
			return llamaRoot(c.base()), true
		}
	}
	return "", false
}

func (a *App) localLlamaUnavailableMsg() string {
	for _, c := range a.reg.Configs() {
		if c.Kind == "llamacpp" {
			if !c.Enabled {
				return "llama.cpp is disabled — enable it under Providers"
			}
			break
		}
	}
	return "the llama.cpp provider is not on this computer or your local network"
}

type llamaModel struct {
	ID         string   `json:"id"`
	Status     string   `json:"status,omitempty"` // unloaded | loading | loaded | sleeping | downloading | incomplete; "" outside router mode
	Failed     bool     `json:"failed,omitempty"`
	Modalities []string `json:"modalities,omitempty"`
}

// llamaModels lists the server's models. router is false for a llama-server
// started with a single -m model, which can't load or unload anything.
func (a *App) llamaModelsHandler(w http.ResponseWriter, r *http.Request) {
	root, ok := a.localLlama()
	if !ok {
		jsonErr(w, http.StatusBadRequest, a.localLlamaUnavailableMsg())
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	defer cancel()
	var out struct {
		Data []struct {
			ID     string `json:"id"`
			Status *struct {
				Value  string `json:"value"`
				Failed bool   `json:"failed"`
			} `json:"status"`
			Modalities *struct {
				Vision *bool `json:"vision"`
				Audio  *bool `json:"audio"`
			} `json:"modalities"`
		} `json:"data"`
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, root+"/models", nil)
	if err != nil {
		jsonErr(w, http.StatusBadGateway, err.Error())
		return
	}
	resp, err := localHTTPClient.Do(req)
	if err != nil {
		jsonErr(w, http.StatusBadGateway, "cannot reach llama-server at "+root)
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		jsonErr(w, http.StatusBadGateway, apiError(resp).Error())
		return
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 8<<20)).Decode(&out); err != nil {
		jsonErr(w, http.StatusBadGateway, "unexpected answer from llama-server: "+err.Error())
		return
	}
	models := []llamaModel{}
	router := false
	for _, d := range out.Data {
		l := strings.ToLower(d.ID)
		if strings.Contains(l, "ggml-vocab") || strings.HasPrefix(l, "mmproj-") || strings.Contains(l, "/mmproj-") {
			continue
		}
		var vis, aud *bool
		if d.Modalities != nil {
			vis, aud = d.Modalities.Vision, d.Modalities.Audio
		}
		m := llamaModel{
			ID:         d.ID,
			Modalities: classifyModelModalities(d.ID, vis, aud, nil, nil),
		}
		if d.Status != nil {
			router = true
			m.Status, m.Failed = d.Status.Value, d.Status.Failed
		}
		models = append(models, m)
	}
	jsonOut(w, map[string]any{"router": router, "models": models})
}

// llamaLoadHandler loads (action "load") or unloads (action "unload") one
// model on a router-mode llama-server.
func (a *App) llamaLoadHandler(action string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Model string `json:"model"`
		}
		if !decodeJSON(w, r, 1<<16, &in) {
			return
		}
		if strings.TrimSpace(in.Model) == "" {
			jsonErr(w, http.StatusBadRequest, "model is required")
			return
		}
		if action == "load" {
			if isMusicGenModelName(in.Model) {
				jsonErr(w, http.StatusBadRequest, in.Model+" is a music-gen model and cannot be loaded into llama-server — use /music instead")
				return
			}
			if isImageGenModelName(in.Model) {
				jsonErr(w, http.StatusBadRequest, in.Model+" is an image-gen model and cannot be loaded into llama-server — use /image instead")
				return
			}
		}
		root, ok := a.localLlama()
		if !ok {
			jsonErr(w, http.StatusBadRequest, a.localLlamaUnavailableMsg())
			return
		}
		u := root + "/models/" + action
		if action == "unload" {
			u += "?wait=1" // answer once the memory is really free
		}
		bb, _ := json.Marshal(map[string]string{"model": in.Model})
		ctx, cancel := context.WithTimeout(r.Context(), 60*time.Second)
		defer cancel()
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, u, bytes.NewReader(bb))
		if err != nil {
			jsonErr(w, http.StatusBadGateway, err.Error())
			return
		}
		req.Header.Set("Content-Type", "application/json")
		resp, err := localHTTPClient.Do(req)
		if err != nil {
			jsonErr(w, http.StatusBadGateway, "cannot reach llama-server at "+root)
			return
		}
		defer resp.Body.Close()
		if resp.StatusCode == http.StatusNotFound {
			jsonErr(w, http.StatusBadRequest, "this llama-server can't "+action+" models; start it with --models-dir (router mode)")
			return
		}
		if resp.StatusCode != http.StatusOK {
			jsonErr(w, http.StatusBadGateway, apiError(resp).Error())
			return
		}
		llamaCtxCache.Clear() // a reloaded model may run with other settings
		jsonOut(w, map[string]bool{"ok": true})
	}
}

type llamaCtxEntry struct {
	n     int
	until time.Time
}

var (
	llamaCtxCache  sync.Map // root + "\x00" + model -> llamaCtxEntry
	llamaCtxStores atomic.Uint64
)

const (
	llamaCtxTTL       = 5 * time.Minute
	llamaCtxMaxSize   = 256
	llamaCtxSweepMask = 31 // sweep expired entries every 32 stores
)

func pruneLlamaCtxCache(now time.Time) {
	n := 0
	llamaCtxCache.Range(func(k, v any) bool {
		if !now.Before(v.(llamaCtxEntry).until) {
			llamaCtxCache.Delete(k)
		} else {
			n++
		}
		return true
	})
	if n > llamaCtxMaxSize {
		llamaCtxCache.Clear()
	}
}

// llamaCtxMax returns the context size llama-server actually runs a model with
// (its -c), or 0 if unknown. It never loads a model to find out.
func llamaCtxMax(ctx context.Context, root, model string) int {
	key := root + "\x00" + model
	now := time.Now()
	if v, ok := llamaCtxCache.Load(key); ok {
		if e := v.(llamaCtxEntry); now.Before(e.until) {
			return e.n
		}
		llamaCtxCache.Delete(key)
	}
	u := root + "/props?autoload=false&model=" + url.QueryEscape(model)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return 0
	}
	resp, err := localHTTPClient.Do(req)
	if err != nil {
		return 0
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return 0
	}
	var p struct {
		NCtx     int `json:"n_ctx"`
		Settings struct {
			NCtx int `json:"n_ctx"`
		} `json:"default_generation_settings"`
	}
	if json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(&p) != nil {
		return 0
	}
	n := p.Settings.NCtx
	if n <= 0 {
		n = p.NCtx
	}
	if n > 0 {
		now = time.Now()
		llamaCtxCache.Store(key, llamaCtxEntry{n, now.Add(llamaCtxTTL)})
		if llamaCtxStores.Add(1)&llamaCtxSweepMask == 0 {
			pruneLlamaCtxCache(now)
		}
	}
	return n
}
