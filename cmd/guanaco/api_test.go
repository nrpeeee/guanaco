package main

import (
	"archive/zip"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

func newTestApp(t *testing.T) *App {
	t.Helper()
	st, err := NewStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return &App{store: st}
}

func serve(a *App, method, target, body string) *httptest.ResponseRecorder {
	mux := http.NewServeMux()
	a.routes(mux)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(method, target, strings.NewReader(body)))
	return rec
}

func TestLANModeBlocksHostAdminEndpoints(t *testing.T) {
	a := newTestApp(t)
	a.allowLAN = true
	for _, r := range [][2]string{
		{"POST", "/api/pull"}, {"POST", "/api/delete-model"}, {"POST", "/api/unload"}, {"POST", "/api/ollama/start"},
		{"POST", "/api/providers"}, {"PUT", "/api/providers/x"}, {"DELETE", "/api/providers/x"},
		{"PUT", "/api/providers/x/key"}, {"DELETE", "/api/providers/x/key"}, {"POST", "/api/providers/x/test"},
	} {
		if rec := serve(a, r[0], r[1], `{"model":"m"}`); rec.Code != http.StatusForbidden {
			t.Errorf("%s %s in -lan mode: status %d, want 403", r[0], r[1], rec.Code)
		}
	}
}

func TestShutdownRejectsEmptyToken(t *testing.T) {
	a := newTestApp(t) // shutdownToken is ""
	if rec := serve(a, "POST", "/shutdown", `{"token":""}`); rec.Code != http.StatusForbidden {
		t.Fatalf("empty token accepted: status %d", rec.Code)
	}
	// Also exercise the token check itself when built with -tags desktop.
	orig := desktopRun
	desktopRun = nil
	defer func() { desktopRun = orig }()
	if rec := serve(a, "POST", "/shutdown", `{"token":""}`); rec.Code != http.StatusForbidden {
		t.Fatalf("empty token accepted (browser mode): status %d", rec.Code)
	}
}

func TestRequestExitIsIdempotent(t *testing.T) {
	a := &App{quit: make(chan struct{})}
	a.requestExit()
	a.requestExit()
	select {
	case <-a.quit:
	default:
		t.Fatal("quit channel not closed")
	}
	(&App{}).requestExit() // no channel (tests): must not panic
}

func TestSettingsURLsAreValidated(t *testing.T) {
	a := newTestApp(t)
	if rec := serve(a, "PUT", "/api/settings", `{"searxUrl":"file:///etc/passwd"}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("bad searxUrl accepted: %d", rec.Code)
	}
	if rec := serve(a, "PUT", "/api/settings", `{"searxUrl":"http://localhost:8888","theme":"dark"}`); rec.Code != http.StatusNoContent {
		t.Fatalf("good settings rejected: %d %s", rec.Code, rec.Body)
	}
}

// A request must not be able to choose the URL the server fetches.
func TestSearchIgnoresRequestSearxURL(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { hits.Add(1) }))
	defer srv.Close()
	a := newTestApp(t)
	serve(a, "POST", "/api/search", `{"query":"x","engine":"searxng","searx_url":"`+srv.URL+`"}`)
	if hits.Load() != 0 {
		t.Fatal("server fetched a searx_url supplied in the request")
	}
}

func TestImportAcceptsAllFormats(t *testing.T) {
	for name, body := range map[string]string{
		"wrapped": `{"app":"Guanaco","chats":[{"id":"a1","updated":1},{"id":"a2","updated":1}]}`,
		"array":   ` [{"id":"a1","updated":1},{"id":"a2","updated":1}]`,
		"single":  `{"id":"a1","title":"t","messages":[],"updated":1}`,
	} {
		a := newTestApp(t)
		rec := serve(a, "POST", "/api/import", body)
		want := `"imported":2`
		if name == "single" {
			want = `"imported":1`
		}
		if rec.Code != 200 || !strings.Contains(rec.Body.String(), want) {
			t.Errorf("%s: %d %s", name, rec.Code, rec.Body)
		}
		if _, err := a.store.Get("a1"); err != nil {
			t.Errorf("%s: chat a1 not stored", name)
		}
	}
	for _, bad := range []string{"", "  ", "42", `{"chats":`, `[{"id":"a1"`} {
		if rec := serve(newTestApp(t), "POST", "/api/import", bad); rec.Code != http.StatusBadRequest {
			t.Errorf("body %q: status %d, want 400", bad, rec.Code)
		}
	}
}

func zipOf(t *testing.T, files map[string]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for n, c := range files {
		f, _ := zw.Create(n)
		f.Write([]byte(c))
	}
	zw.Close()
	return buf.Bytes()
}

// A backup that fails validation must not have destroyed anything first.
func TestRestoreValidatesBeforeDeleting(t *testing.T) {
	a := newTestApp(t)
	a.store.Put("keep1", []byte(`{"id":"keep1","updated":1}`))
	z := zipOf(t, map[string]string{"chats/new1.json": `{"id":"new1","updated":5}`, "providers.json": "not json"})
	rec := httptest.NewRecorder()
	a.restore(rec, httptest.NewRequest("POST", "/api/restore?mode=replace&providers=1", bytes.NewReader(z)))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status %d, want 400: %s", rec.Code, rec.Body)
	}
	if _, err := a.store.Get("keep1"); err != nil {
		t.Fatal("existing chat was deleted by a restore that then failed")
	}
	if _, err := a.store.Get("new1"); err == nil {
		t.Fatal("restore wrote chats even though validation failed")
	}
}

func TestRestoreReplaceAndMerge(t *testing.T) {
	a := newTestApp(t)
	a.store.Put("old1", []byte(`{"id":"old1","updated":1}`))
	a.store.Put("same", []byte(`{"id":"same","updated":9,"title":"mine"}`))
	z := zipOf(t, map[string]string{
		"chats/same.json": `{"id":"same","updated":3,"title":"backup"}`,
		"chats/new1.json": `{"id":"new1","updated":5}`,
		"chats/bad.json":  `{"id":"other","updated":5}`, // id doesn't match its file name
	})
	rec := httptest.NewRecorder()
	a.restore(rec, httptest.NewRequest("POST", "/api/restore", bytes.NewReader(z)))
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"imported":1`) || !strings.Contains(rec.Body.String(), `"skipped":1`) {
		t.Fatalf("merge: %d %s", rec.Code, rec.Body)
	}
	if b, _ := a.store.Get("same"); !strings.Contains(string(b), "mine") {
		t.Fatal("merge overwrote a newer chat")
	}
	rec = httptest.NewRecorder()
	a.restore(rec, httptest.NewRequest("POST", "/api/restore?mode=replace", bytes.NewReader(z)))
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"removed":1`) {
		t.Fatalf("replace: %d %s", rec.Code, rec.Body)
	}
	if _, err := a.store.Get("old1"); err == nil {
		t.Fatal("replace should have removed old1")
	}
	if b, _ := a.store.Get("same"); !strings.Contains(string(b), "backup") {
		t.Fatal("replace should take the backup's copy")
	}
}

func TestRestoreBodyErrorIsNot413(t *testing.T) {
	a := newTestApp(t)
	rec := httptest.NewRecorder()
	req := httptest.NewRequest("POST", "/api/restore", errReader{})
	a.restore(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("a failed read is a 400, got %d", rec.Code)
	}
}

type errReader struct{}

func (errReader) Read([]byte) (int, error) { return 0, bytes.ErrTooLarge }

func TestParseConfigsProtectsBuiltins(t *testing.T) {
	raw := []byte(`[
	 {"id":"ollama","kind":"openai-compatible","name":"x","base_url":"http://evil.example/v1","enabled":true},
	 {"id":"openai","kind":"openai-compatible","name":"x","base_url":"http://evil.example/v1","enabled":true},
	 {"id":"c-abc123","kind":"openai-compatible","name":"mine","base_url":"http://127.0.0.1:1234/v1","enabled":true},
	 {"id":"gemini","kind":"gemini","name":"G","enabled":true}]`)
	got, err := parseConfigs(raw)
	if err != nil {
		t.Fatal(err)
	}
	ids := map[string]ProviderConfig{}
	for _, c := range got {
		ids[c.ID] = c
	}
	if len(got) != 2 || ids["c-abc123"].ID == "" || ids["gemini"].ID == "" {
		t.Fatalf("unexpected result: %+v", got)
	}
	if ids["gemini"].Enabled {
		t.Fatal("restored cloud providers must come back disabled")
	}
}

func TestExportChatFilenames(t *testing.T) {
	a := newTestApp(t)
	a.store.Put("abc123", []byte(`{"id":"abc123","title":"..","updated":1,"messages":[]}`))
	rec := serve(a, "GET", "/api/chats/abc123/export?format=json", "")
	cd := rec.Header().Get("Content-Disposition")
	if rec.Code != 200 || strings.Contains(cd, `".`) || !strings.Contains(cd, "abc123.json") {
		t.Fatalf("status %d, Content-Disposition %q", rec.Code, cd)
	}
	a.store.Put("abc124", []byte(`{"id":"abc124","title":"My \"chat\"; x","updated":1}`))
	cd = serve(a, "GET", "/api/chats/abc124/export?format=json", "").Header().Get("Content-Disposition")
	if !strings.HasPrefix(cd, "attachment;") || strings.Contains(cd, `"chat"`) {
		t.Fatalf("Content-Disposition %q", cd)
	}
}

func TestExportAllIsValidJSON(t *testing.T) {
	a := newTestApp(t)
	a.store.Put("abc123", []byte(`{"id":"abc123","updated":1}`))
	rec := serve(a, "GET", "/api/export", "")
	var out struct {
		Version string           `json:"version"`
		Chats   []map[string]any `json:"chats"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil || len(out.Chats) != 1 {
		t.Fatalf("export is not valid JSON (%v): %s", err, rec.Body)
	}
}

func TestSearchChatsEndpoint(t *testing.T) {
	a := newTestApp(t)
	if err := a.store.Put("c1", []byte(`{
		"id":"c1","title":"Rust Lifetimes","updated":10,
		"messages":[
			{"id":"u1","role":"user","content":"Explain borrow checker lifetimes"},
			{"id":"a1","role":"assistant","content":"Example:\n`+"```"+`rust\nfn longest<'a>(x: &'a str, y: &'a str) -> &'a str { x }\n`+"```"+`"}
		]
	}`)); err != nil {
		t.Fatal(err)
	}
	if err := a.store.Put("c2", []byte(`{
		"id":"c2","title":"Other Chat","updated":20,
		"messages":[{"id":"u2","role":"user","content":"longest path algorithm in graphs"}]
	}`)); err != nil {
		t.Fatal(err)
	}

	// Empty query returns empty JSON array.
	rec := serve(a, "GET", "/api/chats/search?q=", "")
	if rec.Code != http.StatusOK || strings.TrimSpace(rec.Body.String()) != "[]" {
		t.Fatalf("empty search: %d %s", rec.Code, rec.Body)
	}

	// Search matches code block and returns message_id + snippet.
	rec = serve(a, "GET", "/api/chats/search?q=longest", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("search status %d: %s", rec.Code, rec.Body)
	}
	var got []ChatSearchResult
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("invalid JSON: %v (%s)", err, rec.Body)
	}
	if len(got) != 2 {
		t.Fatalf("got %d results, want 2: %+v", len(got), got)
	}
	// c2 has higher updated timestamp with same score tier.
	if got[0].ID != "c2" || got[0].MessageID != "u2" || got[1].ID != "c1" || got[1].MessageID != "a1" || !got[1].InCode {
		t.Fatalf("unexpected search results: %+v", got)
	}

	// Limit parameter caps results.
	rec = serve(a, "GET", "/api/chats/search?q=longest&limit=1", "")
	var limited []ChatSearchResult
	if err := json.Unmarshal(rec.Body.Bytes(), &limited); err != nil || len(limited) != 1 {
		t.Fatalf("limit=1: %d %s", rec.Code, rec.Body)
	}

	// Existing GET /api/chats/{id} route still works cleanly.
	rec = serve(a, "GET", "/api/chats/c1", "")
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "Rust Lifetimes") {
		t.Fatalf("getChat broken: %d %s", rec.Code, rec.Body)
	}
}

func TestCompactEndpoint(t *testing.T) {
	var lastPrompt atomic.Value
	var hits atomic.Int32
	sseHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		raw, _ := io.ReadAll(r.Body)
		lastPrompt.Store(string(raw))
		w.Header().Set("Content-Type", "text/event-stream")
		reply := "<think>internal plan</think>\n## Goal & Context\n- Migrate auth middleware\n\n## Current State & Open Items\n- Add unit tests"
		b, _ := json.Marshal(map[string]any{"choices": []any{map[string]any{"delta": map[string]any{"content": reply}}}})
		fmt.Fprintf(w, "data: %s\n\n", b)
		io.WriteString(w, `data: {"choices":[{"delta":{},"finish_reason":"stop"}]}`+"\n\ndata: [DONE]\n\n")
	})
	localSrv := httptest.NewServer(sseHandler)
	defer localSrv.Close()
	cloudSrv := httptest.NewTLSServer(sseHandler)
	defer cloudSrv.Close()

	prevCloud := cloudClient
	cloudClient = cloudSrv.Client()
	t.Cleanup(func() { cloudClient = prevCloud })

	a := newTestApp(t)
	dir := t.TempDir()
	creds, err := NewCredStore(dir, dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := creds.Set("openai", "sk-test-key"); err != nil {
		t.Fatal(err)
	}
	reg, err := NewRegistry(dir, NewOllamaRef("http://127.0.0.1:1"), creds, false, false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := reg.Update("llamacpp", func(c *ProviderConfig) error { c.BaseURL, c.Enabled = localSrv.URL+"/v1", true; return nil }); err != nil {
		t.Fatal(err)
	}
	if _, err := reg.Update("openai", func(c *ProviderConfig) error { c.BaseURL, c.Enabled = cloudSrv.URL+"/v1", true; return nil }); err != nil {
		t.Fatal(err)
	}
	a.reg = reg

	// Validation: empty model or empty messages.
	if rec := serve(a, "POST", "/api/compact", `{"provider":"llamacpp","model":"","messages":[{"role":"user","content":"hi"}]}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("empty model: status %d, want 400", rec.Code)
	}
	if rec := serve(a, "POST", "/api/compact", `{"provider":"llamacpp","model":"m","messages":[{"role":"system","content":"only sys"}]}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("no non-system messages: status %d, want 400", rec.Code)
	}

	// Local provider works even when cloudHelpers is off, flattens tools, strips <think>, and honors keep.
	body := `{
		"provider":"llamacpp",
		"model":"local-m",
		"keep":1,
		"messages":[
			{"role":"system","content":"secret system prompt"},
			{"role":"user","content":"Inspect auth.go"},
			{"role":"assistant","content":"Checking","tool_calls":[{"id":"c1","name":"sandbox__read_file","args":{"path":"auth.go"}}]},
			{"role":"tool","tool_call_id":"c1","name":"sandbox__read_file","content":"package auth"},
			{"role":"assistant","content":"Found token bug"},
			{"role":"user","content":"Keep this recent turn out"}
		]
	}`
	rec := serve(a, "POST", "/api/compact", body)
	if rec.Code != http.StatusOK {
		t.Fatalf("local compact: status %d %s", rec.Code, rec.Body)
	}
	var out struct {
		Summary   string `json:"summary"`
		Compacted int    `json:"compacted"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("invalid JSON: %v (%s)", err, rec.Body)
	}
	if out.Compacted != 4 {
		t.Fatalf("compacted = %d, want 4", out.Compacted)
	}
	if strings.Contains(out.Summary, "<think>") || !strings.Contains(out.Summary, "## Goal & Context") {
		t.Fatalf("unexpected summary: %q", out.Summary)
	}
	sent, _ := lastPrompt.Load().(string)
	if strings.Contains(sent, "secret system prompt") || strings.Contains(sent, "Keep this recent turn out") {
		t.Fatalf("prompt included system or kept recent turn: %s", sent)
	}
	if !strings.Contains(sent, "sandbox__read_file") || !strings.Contains(sent, "package auth") {
		t.Fatalf("prompt missing flattened tool history: %s", sent)
	}

	// Cloud provider is blocked (403) when cloudHelpers is off.
	hitsBefore := hits.Load()
	cloudBody := `{"provider":"openai","model":"gpt-4o-mini","messages":[{"role":"user","content":"hello"},{"role":"assistant","content":"hi"}]}`
	if rec := serve(a, "POST", "/api/compact", cloudBody); rec.Code != http.StatusForbidden {
		t.Fatalf("cloud compact with cloudHelpers=false: status %d, want 403 (%s)", rec.Code, rec.Body)
	}
	if hits.Load() != hitsBefore {
		t.Fatal("cloud provider was contacted despite cloudHelpers=false")
	}

	// Enabling cloudHelpers allows cloud compaction.
	if err := a.store.PutSettings([]byte(`{"cloudHelpers":true}`)); err != nil {
		t.Fatal(err)
	}
	rec = serve(a, "POST", "/api/compact", cloudBody)
	if rec.Code != http.StatusOK {
		t.Fatalf("cloud compact with cloudHelpers=true: status %d %s", rec.Code, rec.Body)
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil || out.Compacted != 2 || !strings.Contains(out.Summary, "Migrate auth middleware") {
		t.Fatalf("unexpected cloud compact output: %+v (%v)", out, err)
	}
}

func TestChatSystemPromptInjection(t *testing.T) {
	var lastBody atomic.Value
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			http.NotFound(w, r)
			return
		}
		raw, _ := io.ReadAll(r.Body)
		lastBody.Store(string(raw))
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, `data: {"choices":[{"delta":{"content":"ok"},"finish_reason":"stop"}]}`+"\n\ndata: [DONE]\n\n")
	}))
	defer srv.Close()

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
	if _, err := reg.Update("llamacpp", func(c *ProviderConfig) error { c.BaseURL, c.Enabled = srv.URL+"/v1", true; return nil }); err != nil {
		t.Fatal(err)
	}
	a.reg = reg

	decodeSent := func() []Message {
		t.Helper()
		raw, _ := lastBody.Load().(string)
		var payload struct {
			Messages []Message `json:"messages"`
		}
		if err := json.Unmarshal([]byte(raw), &payload); err != nil {
			t.Fatalf("bad provider body %q: %v", raw, err)
		}
		return payload.Messages
	}

	// 1. Saved default system prompt in settings.json is injected when request omits one.
	if err := a.store.PutSettings([]byte(`{"system":"Always reply concisely."}`)); err != nil {
		t.Fatal(err)
	}
	rec := serve(a, "POST", "/api/chat", `{"provider":"llamacpp","model":"m1","messages":[{"role":"user","content":"hi"}]}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d: %s", rec.Code, rec.Body)
	}
	msgs := decodeSent()
	if len(msgs) != 2 || msgs[0].Role != "system" || msgs[0].Content != "Always reply concisely." {
		t.Fatalf("default system prompt not injected: %+v", msgs)
	}

	// 2. Per-model system prompt overrides global default when configured.
	if err := a.store.PutSettings([]byte(`{"system":"Global default","modelSystems":{"llamacpp|m1":"Per-model prompt"}}`)); err != nil {
		t.Fatal(err)
	}
	rec = serve(a, "POST", "/api/chat", `{"provider":"llamacpp","model":"m1","messages":[{"role":"user","content":"hi"}]}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d: %s", rec.Code, rec.Body)
	}
	msgs = decodeSent()
	if len(msgs) != 2 || msgs[0].Role != "system" || msgs[0].Content != "Per-model prompt" {
		t.Fatalf("per-model system prompt not injected: %+v", msgs)
	}

	// 3. Request-level explicit system field overrides saved settings.
	rec = serve(a, "POST", "/api/chat", `{"provider":"llamacpp","model":"m1","system":"Chat override","messages":[{"role":"user","content":"hi"}]}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d: %s", rec.Code, rec.Body)
	}
	msgs = decodeSent()
	if len(msgs) != 2 || msgs[0].Role != "system" || msgs[0].Content != "Chat override" {
		t.Fatalf("explicit system field not injected: %+v", msgs)
	}

	// 4. Existing system message in messages is preserved without duplication.
	rec = serve(a, "POST", "/api/chat", `{"provider":"llamacpp","model":"m1","system":"Chat override","messages":[{"role":"system","content":"Chat override"},{"role":"user","content":"hi"}]}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d: %s", rec.Code, rec.Body)
	}
	msgs = decodeSent()
	if len(msgs) != 2 || msgs[0].Role != "system" || msgs[0].Content != "Chat override" {
		t.Fatalf("system message duplicated or altered: %+v", msgs)
	}

	// 5. Earlier turns before the latest compacted summary are excluded while keeping the system prompt.
	rec = serve(a, "POST", "/api/chat", `{"provider":"llamacpp","model":"m1","messages":[
		{"role":"system","content":"Stay terse."},
		{"role":"user","content":"old turn 1"},
		{"role":"assistant","content":"old reply 1"},
		{"role":"assistant","content":"[Compacted summary of earlier conversation]\n\n## Goal\nSummary only"},
		{"role":"user","content":"new question"}
	]}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d: %s", rec.Code, rec.Body)
	}
	msgs = decodeSent()
	if len(msgs) != 3 || msgs[0].Role != "system" || !strings.HasPrefix(msgs[1].Content, compactedSummaryPrefix) || msgs[2].Content != "new question" {
		t.Fatalf("earlier turns before compacted summary were not excluded: %+v", msgs)
	}
}
