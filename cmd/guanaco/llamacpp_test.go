package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

// fakeLlama is a router-mode llama-server: /models, /models/load|unload,
// /props?model= and a streaming /v1/chat/completions.
type fakeLlama struct {
	mu      sync.Mutex
	loaded  map[string]bool
	lastReq map[string]any
	calls   []string
}

func (f *fakeLlama) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, r.Method+" "+r.URL.RequestURI())
	switch r.URL.Path {
	case "/models":
		var data []map[string]any
		for _, id := range []string{"big-moe", "small"} {
			st := "unloaded"
			if f.loaded[id] {
				st = "loaded"
			}
			data = append(data, map[string]any{"id": id, "status": map[string]any{"value": st}})
		}
		json.NewEncoder(w).Encode(map[string]any{"data": data})
	case "/models/load", "/models/unload":
		var in struct{ Model string }
		json.NewDecoder(r.Body).Decode(&in)
		f.loaded[in.Model] = r.URL.Path == "/models/load"
		json.NewEncoder(w).Encode(map[string]bool{"success": true})
	case "/props":
		if r.URL.Query().Get("autoload") != "false" || r.URL.Query().Get("model") == "" {
			http.Error(w, "want model and autoload=false", 400)
			return
		}
		json.NewEncoder(w).Encode(map[string]any{"default_generation_settings": map[string]any{"n_ctx": 32768}})
	case "/v1/chat/completions":
		b, _ := io.ReadAll(r.Body)
		json.Unmarshal(b, &f.lastReq)
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, `data: {"choices":[{"delta":{"content":"Hel"}}]}`+"\n\n")
		io.WriteString(w, `data: {"choices":[{"delta":{"content":"lo"},"finish_reason":"stop"}]}`+"\n\n")
		io.WriteString(w, `data: {"choices":[],"usage":{"prompt_tokens":11,"completion_tokens":2},"timings":{"prompt_n":11,"predicted_n":2,"predicted_per_second":42.5}}`+"\n\n")
		io.WriteString(w, "data: [DONE]\n\n")
	default:
		http.NotFound(w, r)
	}
}

func newLlamaApp(t *testing.T) (*App, *fakeLlama) {
	t.Helper()
	f := &fakeLlama{loaded: map[string]bool{}}
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	a := newTestApp(t)
	dir := t.TempDir()
	creds, err := NewCredStore(dir, dir)
	if err != nil {
		t.Fatal(err)
	}
	reg, err := NewRegistry(dir, NewOllamaRef("http://127.0.0.1:1"), creds, false, false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := reg.Update("llamacpp", func(c *ProviderConfig) error {
		c.BaseURL, c.Enabled = srv.URL+"/v1", true
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	a.reg = reg
	return a, f
}

func TestLlamaStreamReportsServerStats(t *testing.T) {
	a, f := newLlamaApp(t)
	p, _, err := a.reg.Get("llamacpp")
	if err != nil {
		t.Fatal(err)
	}
	var text strings.Builder
	st, err := p.Stream(context.Background(), &ChatRequest{Model: "big-moe", Messages: []Message{{Role: "user", Content: "hi"}}}, func(d Delta) { text.WriteString(d.Content) })
	if err != nil {
		t.Fatal(err)
	}
	if text.String() != "Hello" {
		t.Errorf("text %q", text.String())
	}
	if st.InputTokens != 11 || st.OutputTokens != 2 || st.TPS != 42.5 {
		t.Errorf("stats: %+v", st)
	}
	so, _ := f.lastReq["stream_options"].(map[string]any)
	if so["include_usage"] != true {
		t.Errorf("llama.cpp must be asked for usage: %v", f.lastReq)
	}
}

func TestCompatEndpointNotSentStreamOptions(t *testing.T) {
	p := &openAIProvider{compat: true}
	if _, ok := p.body(&ChatRequest{Model: "m"})["stream_options"]; ok {
		t.Error("generic OpenAI-compatible servers may reject stream_options")
	}
}

func TestLocalProvidersHaveNoHeaderTimeout(t *testing.T) {
	if (&openAIProvider{local: true}).client() != localAPIClient {
		t.Error("a local server must use the client without a response-header timeout")
	}
	if (&openAIProvider{}).client() != cloudClient {
		t.Error("cloud APIs keep the header timeout")
	}
	if tr := localAPIClient.Transport.(*http.Transport); tr.ResponseHeaderTimeout != 0 {
		t.Error("localAPIClient has a response-header timeout")
	}
}

func TestLlamaModelsLoadUnload(t *testing.T) {
	a, f := newLlamaApp(t)
	rec := serve(a, "GET", "/api/llamacpp/models", "")
	var out struct {
		Router bool         `json:"router"`
		Models []llamaModel `json:"models"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil || !out.Router || len(out.Models) != 2 {
		t.Fatalf("models: %d %s", rec.Code, rec.Body)
	}
	if rec := serve(a, "POST", "/api/llamacpp/load", `{"model":"small"}`); rec.Code != 200 || !f.loaded["small"] {
		t.Fatalf("load: %d %s", rec.Code, rec.Body)
	}
	if rec := serve(a, "POST", "/api/llamacpp/unload", `{"model":"small"}`); rec.Code != 200 || f.loaded["small"] {
		t.Fatalf("unload: %d %s", rec.Code, rec.Body)
	}
	if last := f.calls[len(f.calls)-1]; last != "POST /models/unload?wait=1" {
		t.Errorf("unload should wait for the memory to be freed: %s", last)
	}
	a.allowLAN = true
	if rec := serve(a, "POST", "/api/llamacpp/unload", `{"model":"small"}`); rec.Code != http.StatusForbidden {
		t.Errorf("LAN guests must not unload models: %d", rec.Code)
	}
}

func TestLlamaCtxMaxNeverLoadsAndCaches(t *testing.T) {
	llamaCtxCache.Clear()
	a, f := newLlamaApp(t)
	root, ok := a.localLlama()
	if !ok {
		t.Fatal("local llama not found")
	}
	for i := 0; i < 2; i++ {
		if n := llamaCtxMax(context.Background(), root, "big-moe"); n != 32768 {
			t.Fatalf("n_ctx %d", n)
		}
	}
	props := 0
	for _, c := range f.calls {
		if strings.HasPrefix(c, "GET /props") {
			props++
		}
	}
	if props != 1 {
		t.Errorf("want one /props call (cached), got %d", props)
	}
}

func TestChatDoneCarriesLlamaCtxMax(t *testing.T) {
	llamaCtxCache.Clear()
	a, _ := newLlamaApp(t)
	a.rag, _ = newRagStore(t.TempDir())
	rec := serve(a, "POST", "/api/chat", `{"provider":"llamacpp","model":"big-moe","messages":[{"role":"user","content":"hi"}]}`)
	var done map[string]any
	for _, line := range strings.Split(strings.TrimSpace(rec.Body.String()), "\n") {
		var ev map[string]any
		json.Unmarshal([]byte(line), &ev)
		if ev["t"] == "done" {
			done = ev
		}
		if ev["t"] == "error" {
			t.Fatalf("error event: %v", ev)
		}
	}
	st, _ := done["stats"].(map[string]any)
	if st == nil || st["ctx_max"] != float64(32768) || st["tps"] != 42.5 {
		t.Fatalf("done stats: %v", done)
	}
}

func TestOllamaDefaultsNumPredictUnlimited(t *testing.T) {
	var gotOpts map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		json.NewDecoder(r.Body).Decode(&body)
		gotOpts, _ = body["options"].(map[string]any)
		w.Header().Set("Content-Type", "application/x-ndjson")
		w.Write([]byte(`{"message":{"content":"ok"},"done":true,"done_reason":"stop"}` + "\n"))
	}))
	defer srv.Close()

	p := &ollamaProvider{id: "ollama", base: srv.URL}
	if _, err := p.Stream(context.Background(), &ChatRequest{Model: "m", Messages: []Message{{Role: "user", Content: "hi"}}}, func(Delta) {}); err != nil {
		t.Fatal(err)
	}
	if gotOpts["num_predict"] != float64(-1) {
		t.Fatalf("want num_predict=-1 when MaxTokens is nil, got %v", gotOpts["num_predict"])
	}

	capTok := 256
	if _, err := p.Stream(context.Background(), &ChatRequest{Model: "m", Messages: []Message{{Role: "user", Content: "hi"}}, Params: GenParams{MaxTokens: &capTok}}, func(Delta) {}); err != nil {
		t.Fatal(err)
	}
	if gotOpts["num_predict"] != float64(256) {
		t.Fatalf("want num_predict=256 when MaxTokens is set, got %v", gotOpts["num_predict"])
	}
}

func TestOpenAINormalizesLengthFinishReasons(t *testing.T) {
	for _, reason := range []string{"length", "max_tokens", "model_length"} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprintf(w, "data: {\"choices\":[{\"delta\":{\"content\":\"hi\"},\"finish_reason\":%q}]}\n\ndata: [DONE]\n\n", reason)
		}))
		p := &openAIProvider{id: "compat", base: srv.URL, compat: true, local: true}
		st, err := p.Stream(context.Background(), &ChatRequest{Model: "m", Messages: []Message{{Role: "user", Content: "hi"}}}, func(Delta) {})
		srv.Close()
		if err != nil {
			t.Fatalf("%s: %v", reason, err)
		}
		if st.DoneReason != "length" {
			t.Errorf("finish_reason %q -> DoneReason %q, want \"length\"", reason, st.DoneReason)
		}
	}
}

func TestLlamaToggleEnforcesLifecycleAndDisabledState(t *testing.T) {
	a, f := newLlamaApp(t)
	a.dataDir = t.TempDir()

	var (
		mu         sync.Mutex
		startCalls []string
		managers   []*llamaManager
	)
	a.startLlamaFn = func(dataDir, baseURL string) *llamaManager {
		mu.Lock()
		defer mu.Unlock()
		startCalls = append(startCalls, baseURL)
		ctx, cancel := context.WithCancel(context.Background())
		_ = ctx
		m := &llamaManager{cancel: cancel}
		managers = append(managers, m)
		return m
	}

	// Simulate an already-running managed llama-server from boot.
	_, cancelBoot := context.WithCancel(context.Background())
	bootMgr := &llamaManager{cancel: cancelBoot}
	a.llama = bootMgr
	a.llamaBase = "http://127.0.0.1:8080/v1"

	// 1. Toggle llama.cpp OFF: managed llama-server must stop immediately, and
	//    health / llamacpp endpoints must respect disabled state.
	rec := serve(a, "PUT", "/api/providers/llamacpp", `{"enabled":false}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("toggle off status %d: %s", rec.Code, rec.Body)
	}
	if bootMgr.isActive() {
		t.Fatal("expected managed llama-server to be stopped immediately when toggled off")
	}
	if a.llama != nil {
		t.Fatal("expected App.llama to be cleared after toggle off")
	}
	if _, ok := a.localLlama(); ok {
		t.Fatal("localLlama() must return false when llama.cpp is disabled")
	}
	if recM := serve(a, "GET", "/api/llamacpp/models", ""); recM.Code != http.StatusBadRequest || !strings.Contains(recM.Body.String(), "disabled") {
		t.Fatalf("GET /api/llamacpp/models while disabled = %d %s", recM.Code, recM.Body)
	}
	st := a.llamaStatus(context.Background())
	if st["enabled"] != false || st["ok"] != false {
		t.Fatalf("llamaStatus while disabled = %+v, want enabled=false ok=false", st)
	}
	if len(f.calls) != 0 {
		t.Fatalf("disabled llama.cpp must not be probed, got calls: %v", f.calls)
	}

	// 2. Toggle llama.cpp ON: must start a fresh managed llama-server cleanly.
	rec = serve(a, "PUT", "/api/providers/llamacpp", `{"enabled":true}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("toggle on status %d: %s", rec.Code, rec.Body)
	}
	mu.Lock()
	nStarts := len(startCalls)
	var startedMgr *llamaManager
	if len(managers) > 0 {
		startedMgr = managers[0]
	}
	mu.Unlock()
	if nStarts != 1 || startedMgr == nil || !startedMgr.isActive() {
		t.Fatalf("expected 1 active managed start on toggle on, got nStarts=%d", nStarts)
	}

	// 3. Toggle OFF again: stops the newly started managed llama-server.
	rec = serve(a, "PUT", "/api/providers/llamacpp", `{"enabled":false}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("second toggle off status %d: %s", rec.Code, rec.Body)
	}
	if startedMgr.isActive() {
		t.Fatal("expected restarted managed llama-server to be stopped on toggle off")
	}

	// 4. With -no-llama set, toggling ON persists enabled=true without spawning llama-server.
	a.noLlama = true
	rec = serve(a, "PUT", "/api/providers/llamacpp", `{"enabled":true}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("toggle on with -no-llama status %d: %s", rec.Code, rec.Body)
	}
	mu.Lock()
	nStartsAfter := len(startCalls)
	mu.Unlock()
	if nStartsAfter != 1 {
		t.Fatalf("expected no managed start when -no-llama is set, got %d starts", nStartsAfter)
	}
}
