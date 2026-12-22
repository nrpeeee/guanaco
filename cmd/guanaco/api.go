package main

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"time"
)

// routes registers the API, grouped by who may call a handler in -lan mode.
// Without -lan only this computer can connect, and nothing is refused.
func (a *App) routes(mux *http.ServeMux) {
	// Everyone with the access key.
	for p, h := range map[string]http.HandlerFunc{
        "GET /api/native/capabilities": a.nativeCapabilities,
		"GET /api/health":          a.health,
		"GET /api/shutdown-token":  a.shutdownInfo,
		"POST /api/tabs/alive":     a.tabAlive,
		"GET /api/models":          a.proxyGET("/api/tags"),
		"GET /api/ps":              a.proxyGET("/api/ps"),
		"POST /api/show":           a.proxyPOST("/api/show"),
		"GET /api/llamacpp/models": a.llamaModelsHandler,

		"GET /api/catalog":          a.catalog,
		"POST /api/chat":            a.chat,
		"POST /api/images/generate": a.generateImage,
		"POST /api/music/generate":  a.generateMusic,
		"POST /api/title":           a.title,
		"POST /api/compact":    a.compact,
		"POST /api/search":     a.searchOnly,
		"POST /api/transcribe": a.transcribe,
		"POST /api/tts":        a.ttsSpeak,
		"GET /api/tts/voices":  a.ttsVoices,

		"GET /api/chats":             a.listChats,
		"GET /api/chats/search":      a.searchChats,
		"GET /api/chats/{id}":        a.getChat,
		"PUT /api/chats/{id}":        a.putChat,
		"DELETE /api/chats/{id}":     a.deleteChat,
		"GET /api/chats/{id}/export": a.exportChat,
		"GET /api/export":            a.exportAll,
		"POST /api/import":           a.importChats,

		"GET /api/mcp":       a.mcpList,
		"GET /api/mcp/tools": a.mcpTools,
		"GET /api/rag":       a.ragList, // guests can use the host's documents, not change them
		"GET /api/providers": a.listProviders,
		"GET /api/settings":  a.getSettings,
		// Guests may save settings; the store pins the server-fetched URLs in
		// -lan mode (see SetSettingsSanitizer and lan.go).
		"PUT /api/settings": a.putSettings,

		// Outside /api/ so sendBeacon can hit it without the X-header.
		"POST /shutdown": a.shutdownHandler,
	} {
		mux.HandleFunc(p, h)
	}

	// The computer running Guanaco only: the host's documents, backups and
	// embedding models.
	for p, h := range map[string]http.HandlerFunc{
        "POST /api/native/pick-files": a.nativePickFiles,
        "POST /api/native/pick-dir":   a.nativePickDir,
        "GET /api/native/file/{tok}":  a.nativeReadPickedFile,
        "POST /api/native/save-file":  a.nativeSaveFile,
        "POST /api/native/open-url":   a.nativeOpenURL,
        "POST /api/native/notify":     a.nativeNotify,
		"POST /api/rag/docs":        a.ragAdd,
		"PUT /api/rag/docs/{id}":    a.ragPut,
		"DELETE /api/rag/docs/{id}": a.ragDelete,
		"POST /api/rag/test":        a.ragTest,
		"GET /api/backup":           a.backup,
		"POST /api/restore":         a.restore,
		"POST /api/ollama/detect":   a.detectOllamaHandler,
	} {
		mux.HandleFunc(p, a.hostOnly(h))
	}

	// Nobody in -lan mode: provider settings and keys, and anything that could
	// delete the host's models or fill its disk with multi-GB pulls.
	for p, h := range map[string]http.HandlerFunc{
		"POST /api/pull":            a.pull,
		"POST /api/delete-model":    a.deleteModel,
		"POST /api/unload":          a.unloadModel,
		"POST /api/ollama/start":    a.startOllamaHandler,
		"POST /api/llamacpp/detect": a.detectLlamaHandler,
		"POST /api/llamacpp/load":   a.llamaLoadHandler("load"),
		"POST /api/llamacpp/unload": a.llamaLoadHandler("unload"),

		"POST /api/providers":            a.addProvider,
		"PUT /api/providers/{id}":        a.updateProvider,
		"DELETE /api/providers/{id}":     a.removeProvider,
		"PUT /api/providers/{id}/key":    a.setKey,
		"DELETE /api/providers/{id}/key": a.deleteKey,
		"POST /api/providers/{id}/test":  a.testProvider,
	} {
		mux.HandleFunc(p, a.localOnly(h))
	}

	// Nobody in -lan mode: tool servers run programs on the host.
	for p, h := range map[string]http.HandlerFunc{
		"POST /api/mcp/servers":            a.mcpUpsert,
		"DELETE /api/mcp/servers/{id}":     a.mcpDelete,
		"POST /api/mcp/servers/{id}/start": a.mcpStart,
		"POST /api/mcp/servers/{id}/stop":  a.mcpStop,
		"POST /api/mcp/call":               a.mcpCall,
	} {
		mux.HandleFunc(p, a.mcpOnly(h))
	}
}

func (a *App) getSettings(w http.ResponseWriter, r *http.Request) {
	b, err := a.store.GetSettings()
	if err != nil {
		jsonErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Write(b)
}

func (a *App) putSettings(w http.ResponseWriter, r *http.Request) {
	b, ok := readBody(w, r, 4<<20)
	if !ok {
		return
	}
	if err := validateSettingURLs(b); err != nil {
		jsonErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := a.store.PutSettings(b); err != nil {
		writeStoreErr(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// shutdownInfo hands the page the per-run token. It is served from /api/, so
// the guard's X-header applies and a foreign page cannot read it.
//
// In -lan mode there is no token: other people's tabs must not be able to stop
// the server, so closing a tab never shuts it down there.
func (a *App) shutdownInfo(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	tok := a.shutdownToken
	if a.allowLAN || desktopRun != nil {
		tok = ""
	}
	jsonOut(w, map[string]string{"token": tok})
}

// shutdownHandler lets the browser signal a clean exit via
// navigator.sendBeacon('/shutdown') when the tab closes, so the process doesn't
// linger in the background. It must live outside /api/ because sendBeacon
// cannot set the X-header, so it authenticates with the run token
// instead — without that, any website could POST here and kill the server.
func (a *App) shutdownHandler(w http.ResponseWriter, r *http.Request) {
	if desktopRun != nil {
		http.Error(w, "disabled in desktop mode", http.StatusForbidden)
		return
	}
	if a.allowLAN {
		http.Error(w, "disabled in -lan mode", http.StatusForbidden)
		return
	}
	raw, err := io.ReadAll(io.LimitReader(r.Body, 4<<10))
	if err != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	var in struct {
		Token string `json:"token"`
		Tab   string `json:"tab"`
	}
	// Fail closed: an empty server token must never match an empty client one.
	if json.Unmarshal(raw, &in) != nil || a.shutdownToken == "" ||
		subtle.ConstantTimeCompare([]byte(in.Token), []byte(a.shutdownToken)) != 1 {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	w.WriteHeader(http.StatusNoContent)
	// A reload fires the same beacon, and other tabs may still be open: exit
	// only once neither is the case (see tabs.go).
	now := time.Now()
	a.tabs.closed(in.Tab)
	loads := a.pageLoads.Load()
	// Ask main to shut down gracefully (drain connections, stop tool servers,
	// run deferred cleanup) rather than killing the process from here.
	gen := a.exitGen.Add(1) // supersedes any watcher started by an earlier beacon
	go a.waitForExit(now, loads, gen, a.requestExit)
}

func jsonOut(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(v)
}

func jsonErr(w http.ResponseWriter, code int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(map[string]string{"error": msg})
}

// Errors that decide a status for provider, tool server and document handlers.
var errStorage = errors.New("could not save")

// errStatus maps an error from the provider registry, the key store, the tool
// hub or the document store to a status. Whatever is neither a failed save nor
// an unknown id is the caller's input.
func errStatus(err error) int {
	switch {
	case errors.Is(err, errStorage):
		return http.StatusInternalServerError
	case errors.Is(err, errNoProvider), errors.Is(err, errNoServer), errors.Is(err, errRagNotFound):
		return http.StatusNotFound
	}
	return http.StatusBadRequest
}

func (a *App) health(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
	defer cancel()
	ollURL := a.oll.Get() // read once: report the same URL that gets probed
	out := map[string]any{"app": version, "version": version, "ollama_url": ollURL, "ok": false, "lan": a.allowLAN, "installed": ollamaInstalled(),
		// false when credentials.enc could not be decrypted: saved API keys are unavailable.
		"credentials_ok": a.creds == nil || !a.creds.Broken()}
	if a.allowLAN && fromThisMachine(r) {
		out["lan_urls"] = a.lanURLs() // the key is for the host's screen only
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, ollURL+"/api/version", nil)
	if err != nil {
		out["error"] = "invalid Ollama URL: " + err.Error()
		jsonOut(w, out)
		return
	}
	resp, err := ollamaClient.Do(req)
	if err == nil {
		defer resp.Body.Close()
		var v struct {
			Version string `json:"version"`
		}
		json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&v)
		out["ok"] = resp.StatusCode == http.StatusOK
		out["ollama"] = v.Version
	}
	out["llamacpp"] = a.llamaStatus(ctx)
	jsonOut(w, out)
}

// llamaStatus probes the llama.cpp provider's server (llama-server answers
// GET /health at its root, outside the /v1 prefix). Only loopback/private
// addresses are probed, so a configured public URL is never contacted from here.
func (a *App) llamaStatus(ctx context.Context) map[string]any {
	st := map[string]any{"ok": false}
	for _, c := range a.reg.Configs() {
		if c.Kind != "llamacpp" {
			continue
		}
		st["id"], st["url"], st["enabled"] = c.ID, c.base(), c.Enabled
		if !c.Enabled || !c.isLocal() {
			return st
		}
		st["ok"] = llamaUp(ctx, c.base())
		return st
	}
	return st
}

// In -lan mode nobody on the network may change provider config or keys
// (redirecting a base URL would leak the stored key to their server) or
// manage the host's models. localOnly wraps such handlers at registration.
func (a *App) localOnly(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if a.configLocked(w) {
			return
		}
		h(w, r)
	}
}

func (a *App) configLocked(w http.ResponseWriter) bool {
	if a.allowLAN {
		jsonErr(w, http.StatusForbidden, "this action is disabled in -lan mode")
		return true
	}
	return false
}

// decodeJSON reads one size-limited JSON value into v. Malformed JSON or trailing
// data gets a 400, a body over max gets a 413; an empty body is allowed (handlers validate their own fields).
func decodeJSON(w http.ResponseWriter, r *http.Request, max int64, v any) bool {
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, max))
	if err := dec.Decode(v); err != nil && err != io.EOF {
		decodeError(w, err, "invalid JSON request: "+err.Error())
		return false
	}
	// A second Decode must hit EOF. (dec.More() is for arrays/objects and
	// doesn't reliably flag a stray second top-level value or a lone "}".)
	if err := dec.Decode(&struct{}{}); err != io.EOF {
		decodeError(w, err, "unexpected data after JSON body")
		return false
	}
	return true
}

// decodeError answers 413 for an over-limit body and 400 with msg otherwise.
func decodeError(w http.ResponseWriter, err error, msg string) {
	var mbe *http.MaxBytesError
	if errors.As(err, &mbe) {
		bodyReadError(w, err)
		return
	}
	jsonErr(w, http.StatusBadRequest, msg)
}

// readBody reads a request body up to max bytes. Unlike io.LimitReader it
// reports an over-limit or broken body instead of silently truncating it.
func readBody(w http.ResponseWriter, r *http.Request, max int64) ([]byte, bool) {
	b, err := io.ReadAll(http.MaxBytesReader(w, r.Body, max))
	if err != nil {
		bodyReadError(w, err)
		return nil, false
	}
	return b, true
}

// bodyReadError reports a failed request-body read: 413 only when the body
// really exceeded the limit, 400 for dropped connections and malformed chunks.
func bodyReadError(w http.ResponseWriter, err error) {
	var mbe *http.MaxBytesError
	if errors.As(err, &mbe) {
		jsonErr(w, http.StatusRequestEntityTooLarge, "request body is too large")
	} else {
		jsonErr(w, http.StatusBadRequest, "could not read request body: "+err.Error())
	}
}
