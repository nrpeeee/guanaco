package main

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"
)

type providerView struct {
	ID       string   `json:"id"`
	Kind     string   `json:"kind"`
	Name     string   `json:"name"`
	Local    bool     `json:"local"`
	Enabled  bool     `json:"enabled"`
	BaseURL  string   `json:"base_url"`
	Default  string   `json:"default_base"`
	NeedsKey bool     `json:"needs_key"`
	KeySet   bool     `json:"key_set"`
	KeyHint  string   `json:"key_hint,omitempty"`
	KeySrc   string   `json:"key_source,omitempty"`
	Params   []string `json:"params"`
	Custom   bool     `json:"custom"`
	Blocked  string   `json:"blocked,omitempty"`
}

func (a *App) view(c ProviderConfig) providerView {
	key, src := a.reg.KeyFor(c)
	v := providerView{ID: c.ID, Kind: c.Kind, Name: c.Name, Local: c.isLocal(), Enabled: c.Enabled, BaseURL: c.BaseURL,
		Default: c.spec().DefaultBase, NeedsKey: c.spec().NeedsKey, KeySet: key != "", KeySrc: src,
		Params: c.spec().Params, Custom: c.Kind == "openai-compatible"}
	if c.Kind == "ollama" {
		v.BaseURL = a.oll.Get()
	}
	if key != "" {
		v.KeyHint = keyHint(key)
	}
	if a.allowLAN && !a.reg.lanCloud && c.Kind != "ollama" && !c.isLocal() {
		v.Blocked = "blocked in -lan mode"
	}
	return v
}

func (a *App) listProviders(w http.ResponseWriter, r *http.Request) {
	var out []providerView
	for _, c := range a.reg.Configs() {
		out = append(out, a.view(c))
	}
	jsonOut(w, map[string]any{"providers": out, "protection": credProtection(a.keyDir), "lan": a.allowLAN,
		"guest": a.allowLAN && !fromThisMachine(r)}) // see hostOnly
}

func (a *App) addProvider(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Name    string `json:"name"`
		BaseURL string `json:"base_url"`
		Key     string `json:"key"`
	}
	if !decodeJSON(w, r, 1<<16, &in) {
		return
	}
	in.Name, in.BaseURL = strings.TrimSpace(in.Name), strings.TrimSpace(in.BaseURL)
	if in.BaseURL == "" {
		jsonErr(w, http.StatusBadRequest, "base URL is required")
		return
	}
	if err := validProviderBase("openai-compatible", in.BaseURL); err != nil {
		jsonErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if in.Name == "" {
		in.Name = domainOf(in.BaseURL)
	}
	c, err := a.reg.Add(ProviderConfig{Kind: "openai-compatible", Name: truncateRunes(in.Name, 40), BaseURL: in.BaseURL, Enabled: true})
	if err != nil {
		jsonErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	if strings.TrimSpace(in.Key) != "" {
		if err := a.creds.Set(c.ID, in.Key); err != nil {
			// Don't leave a provider behind that the user was told failed.
			if rerr := a.reg.Remove(c.ID); rerr != nil {
				err = fmt.Errorf("%w (the provider was added without a key)", err)
			}
			jsonErr(w, errStatus(err), err.Error())
			return
		}
	}
	jsonOut(w, a.view(c))
}

func (a *App) updateProvider(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Name    *string `json:"name"`
		BaseURL *string `json:"base_url"`
		Enabled *bool   `json:"enabled"`
	}
	if !decodeJSON(w, r, 1<<16, &in) {
		return
	}
	c, err := a.reg.Update(r.PathValue("id"), func(c *ProviderConfig) error {
		if in.Name != nil && strings.TrimSpace(*in.Name) != "" {
			c.Name = truncateRunes(strings.TrimSpace(*in.Name), 40)
		}
		if in.BaseURL != nil && c.Kind != "ollama" {
			u := strings.TrimSpace(*in.BaseURL)
			if err := validProviderBase(c.Kind, u); err != nil {
				return err
			}
			if u == "" && c.Kind == "openai-compatible" {
				return fmt.Errorf("base URL is required")
			}
			c.BaseURL = u
		}
		if in.Enabled != nil && c.Kind != "ollama" {
			c.Enabled = *in.Enabled
		}
		return nil
	})
	if err != nil {
		jsonErr(w, errStatus(err), err.Error())
		return
	}
	a.syncLlamaProcess(c)
	jsonOut(w, a.view(c))
}

func (a *App) removeProvider(w http.ResponseWriter, r *http.Request) {
	if err := a.reg.Remove(r.PathValue("id")); err != nil {
		jsonErr(w, errStatus(err), err.Error())
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (a *App) setKey(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	c, ok := a.reg.Config(id)
	if !ok || c.Kind == "ollama" || c.Kind == "comfyui" {
		jsonErr(w, http.StatusNotFound, "no such provider")
		return
	}
	var in struct {
		Key string `json:"key"`
	}
	if !decodeJSON(w, r, 1<<16, &in) {
		return
	}
	if err := a.creds.Set(id, in.Key); err != nil {
		jsonErr(w, errStatus(err), err.Error())
		return
	}
	// Saving a key is an explicit opt-in: enable the provider.
	c, err := a.reg.Update(id, func(c *ProviderConfig) error { c.Enabled = true; return nil })
	if err != nil {
		jsonErr(w, errStatus(err), "the key was saved, but the provider could not be turned on: "+err.Error())
		return
	}
	a.syncLlamaProcess(c)
	jsonOut(w, a.view(c))
}

func (a *App) deleteKey(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	c, ok := a.reg.Config(id)
	if !ok {
		jsonErr(w, http.StatusNotFound, "no such provider")
		return
	}
	if err := a.creds.Delete(id); err != nil {
		jsonErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	a.reg.invalidate(id)
	jsonOut(w, a.view(c))
}

func (a *App) testProvider(w http.ResponseWriter, r *http.Request) {
	c, ok := a.reg.Config(r.PathValue("id"))
	if !ok {
		jsonErr(w, http.StatusNotFound, "no such provider")
		return
	}
	p, _, err := a.reg.build(c, false)
	if err != nil {
		jsonOut(w, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	t := time.Now()
	if cp, ok := p.(*comfyProvider); ok {
		n, err := cp.Test(ctx)
		if err != nil {
			jsonOut(w, map[string]any{"ok": false, "error": err.Error()})
			return
		}
		a.reg.invalidate(c.ID)
		jsonOut(w, map[string]any{"ok": true, "models": n, "ms": time.Since(t).Milliseconds()})
		return
	}
	ms, err := p.Models(ctx)
	if err != nil {
		jsonOut(w, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	a.reg.invalidate(c.ID)
	jsonOut(w, map[string]any{"ok": true, "models": len(ms), "ms": time.Since(t).Milliseconds()})
}

const catalogTimeout = 10 * time.Second

// catalog merges the model lists of every enabled provider. Each provider
// fails independently; errors are reported alongside the models.
func (a *App) catalog(w http.ResponseWriter, r *http.Request) {
	fresh := r.URL.Query().Get("fresh") == "1"
	type result struct {
		id     string
		models []ModelEntry
		err    error
	}
	var wg sync.WaitGroup
	var mu sync.Mutex
	var results []result
	cfgs := a.reg.Configs() // one snapshot, so results and ordering agree
	for _, c := range cfgs {
		if !c.Enabled {
			continue
		}
		wg.Add(1)
		go func(c ProviderConfig) {
			defer wg.Done()
			// A dead endpoint must not hold up the providers that answer.
			ctx, cancel := context.WithTimeout(r.Context(), catalogTimeout)
			defer cancel()
			ms, err := a.reg.Models(ctx, c, fresh)
			mu.Lock()
			results = append(results, result{c.ID, ms, err})
			mu.Unlock()
		}(c)
	}
	wg.Wait()
	byID := make(map[string]result, len(results))
	for _, res := range results {
		byID[res.id] = res
	}
	models := []ModelEntry{}
	errs := map[string]string{}
	for _, c := range cfgs { // keep registry order
		res, ok := byID[c.ID]
		if !ok {
			continue
		}
		if res.err != nil {
			errs[c.ID] = res.err.Error()
		}
		for _, m := range res.models {
			if c.Kind == "ollama" && !m.Local && a.reg.lanNoCloud() {
				continue // would be refused: see GetModel
			}
			m.Local = c.isLocal() && (m.Local || c.Kind != "ollama") // Ollama says which of its models are in the cloud
			models = append(models, m)
		}
	}
	jsonOut(w, map[string]any{"models": models, "errors": errs})
}
