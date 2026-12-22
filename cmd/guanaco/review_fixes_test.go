package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"
)

func TestLocalClientsRefusePublicAddresses(t *testing.T) {
	for name, c := range map[string]*http.Client{"api": localAPIClient, "local": localHTTPClient} {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		req, _ := http.NewRequestWithContext(ctx, "GET", "http://192.0.2.1/", nil) // TEST-NET: never routed
		_, err := c.Do(req)
		cancel()
		if err == nil || !strings.Contains(err.Error(), "local network") {
			t.Errorf("%s: %v", name, err)
		}
	}
	ctl := dialControl(privateIP, "no")
	if ctl("tcp6", "[fe80::1%eth0]:80", nil) != nil {
		t.Error("a link-local address with a zone is refused")
	}
	if ctl("tcp", "100.64.0.1:80", nil) == nil {
		t.Error("CGNAT accepted")
	}
}

func TestRedirectsStayOnHost(t *testing.T) {
	hit := false
	other := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { hit = true }))
	defer other.Close()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/away":
			http.Redirect(w, r, other.URL, http.StatusFound)
		case "/here":
			http.Redirect(w, r, "/ok", http.StatusFound)
		}
	}))
	defer srv.Close()
	for name, c := range map[string]*http.Client{"search": searchClient, "ollama": ollamaClient} {
		if _, err := c.Get(srv.URL + "/away"); err == nil || hit {
			t.Errorf("%s followed a redirect to another host", name)
		}
		if r, err := c.Get(srv.URL + "/here"); err != nil || r.StatusCode != 200 {
			t.Errorf("%s same-host redirect: %v", name, err)
		}
	}
	mk := func(u string) *http.Request { r, _ := http.NewRequest("GET", u, nil); return r }
	via := []*http.Request{mk("https://html.duckduckgo.com/html/")}
	if searchRedirect(mk("https://duckduckgo.com/x"), via) != nil || searchRedirect(mk("http://duckduckgo.com/x"), via) == nil ||
		searchRedirect(mk("https://127.0.0.1/"), via) == nil || searchRedirect(mk("https://evilduckduckgo.com/"), via) == nil {
		t.Error("DuckDuckGo redirect rule")
	}
}

func TestEmbedUsesLocalClient(t *testing.T) {
	p := &openAIProvider{base: "http://192.0.2.1/v1", local: true}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if _, err := p.Embed(ctx, "m", []string{"x"}); err == nil || !strings.Contains(err.Error(), "local network") {
		t.Fatal(err)
	}
}

func TestOllamaBadURL(t *testing.T) {
	p := &ollamaProvider{base: "http://bad host\x7f"}
	if _, err := p.Models(context.Background()); err == nil {
		t.Error("Models")
	}
	if _, err := p.Stream(context.Background(), &ChatRequest{}, func(Delta) {}); err == nil {
		t.Error("Stream")
	}
}

// pullEngine models containers by name; "run" takes a while, as a pull does.
type pullEngine struct {
	mu      sync.Mutex
	up      map[string]bool
	running chan struct{}
	finish  bool // create the container even though the call was cancelled
}

func (f *pullEngine) do(ctx context.Context, _ io.Reader, args ...string) execResult {
	switch args[0] {
	case "run":
		name := args[4]
		close(f.running)
		<-ctx.Done()
		f.mu.Lock()
		f.up[name] = f.finish
		f.mu.Unlock()
		return execResult{code: -1, err: ctx.Err()}
	case "rm":
		f.mu.Lock()
		delete(f.up, args[2])
		f.mu.Unlock()
	}
	return execResult{}
}

func TestSandboxStopDuringStartLeavesNothing(t *testing.T) {
	f := &pullEngine{up: map[string]bool{}, running: make(chan struct{}), finish: true}
	s := newSandbox(sandboxOpts{workspace: t.TempDir(), images: map[string]string{"python": "x"}})
	s.engine = f.do
	errc := make(chan error, 1)
	go func() { _, err := s.ensure(context.Background(), "python"); errc <- err }()
	<-f.running
	s.removeAll()
	if err := <-errc; err == nil {
		t.Error("ensure succeeded after a stop")
	}
	if len(f.up) != 0 {
		t.Errorf("left running: %v", f.up)
	}
	if _, err := s.ensure(context.Background(), "python"); err == nil {
		t.Error("started after removeAll")
	}
}

func TestReadFileBeyondProgramOutputCap(t *testing.T) {
	s := newSandbox(sandboxOpts{workspace: t.TempDir(), images: map[string]string{"python": "x"}})
	body := strings.Repeat("é", 25<<10) // 50 KB
	s.engine = func(context.Context, io.Reader, ...string) execResult { return execResult{} }
	file := filepath.Join(s.opts.workspace, "a")
	os.WriteFile(file, []byte(body), 0o644)
	got, err := s.call(context.Background(), "read_file", []byte(`{"path":"a"}`))
	if err != nil || got != body {
		t.Fatal(len(got), err)
	}
	if r := report(execResult{stdout: "a" + body}, 1, 0); !utf8.ValidString(r) || len(r) > sandboxMaxStdout+200 {
		t.Error("program output", len(r))
	}
	body = "a" + strings.Repeat("é", 40<<10)
	os.WriteFile(file, []byte(body), 0o644)
	if got, _ = s.call(context.Background(), "read_file", []byte(`{"path":"a"}`)); !utf8.ValidString(got) || len(got) > sandboxMaxRead+60 {
		t.Error("long file", len(got))
	}
}

func TestSettingsShapeAndCache(t *testing.T) {
	s, _ := NewStore(t.TempDir())
	for _, b := range []string{"null", "[]", "1", `"x"`} {
		if err := s.PutSettings([]byte(b)); !errors.Is(err, errSettingsShape) {
			t.Errorf("%s: %v", b, err)
		}
	}
	if s.Setting("k") != nil {
		t.Error("no file yet")
	}
	for _, v := range []string{`"a"`, `"b"`} { // same size, same instant
		if err := s.PutSettings([]byte(`{"k":` + v + `}`)); err != nil || string(s.Setting("k")) != v {
			t.Errorf("%s: %s %v", v, s.Setting("k"), err)
		}
	}
	os.WriteFile(filepath.Join(s.dir, "settings.json"), []byte(`{"k":"by hand"}`), 0o600)
	if string(s.Setting("k")) != `"by hand"` {
		t.Error("a hand edit was missed")
	}
}

func newRoutesApp(t *testing.T) *App {
	dir := t.TempDir()
	creds, err := NewCredStore(dir, dir)
	if err != nil {
		t.Fatal(err)
	}
	reg, err := NewRegistry(dir, &OllamaRef{}, creds, false, false)
	if err != nil {
		t.Fatal(err)
	}
	return &App{reg: reg, creds: creds, oll: &OllamaRef{}}
}

func serveRoutes(a *App, method, path, body string) *httptest.ResponseRecorder {
	mux := http.NewServeMux()
	a.routes(mux)
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, httptest.NewRequest(method, path, strings.NewReader(body)))
	return w
}

func TestProviderHandlers(t *testing.T) {
	a := newRoutesApp(t)
	n := len(a.reg.Configs())
	w := serveRoutes(a, "POST", "/api/providers", `{"base_url":"https://example.invalid/v1","key":"a\nb"}`)
	if w.Code != 400 || len(a.reg.Configs()) != n {
		t.Errorf("bad key: %d, %d providers (want %d)", w.Code, len(a.reg.Configs()), n)
	}
	if w = serveRoutes(a, "DELETE", "/api/providers/nope/key", ""); w.Code != 404 {
		t.Error("deleteKey", w.Code)
	}
	if w = serveRoutes(a, "DELETE", "/api/providers/nope", ""); w.Code != 404 {
		t.Error("remove", w.Code)
	}
	replaceFileHook = func(string, string) error { return errors.New("disk full") }
	w = serveRoutes(a, "PUT", "/api/providers/openai", `{"name":"x"}`)
	replaceFileHook = replaceFile
	if w.Code != 500 {
		t.Error("failed save", w.Code)
	}
	for _, p := range []string{"/api/pull", "/api/delete-model"} {
		if w = serveRoutes(a, "POST", p, `{"model":" "}`); w.Code != 400 {
			t.Error(p, w.Code)
		}
	}
}

func TestLANRoutes(t *testing.T) {
	a := newRoutesApp(t)
	a.allowLAN = true
	for _, r := range [][2]string{{"POST", "/api/rag/docs"}, {"PUT", "/api/rag/docs/x"}, {"DELETE", "/api/rag/docs/x"}, {"POST", "/api/rag/test"}, {"GET", "/api/backup"}, {"POST", "/api/pull"}, {"POST", "/api/mcp/call"}, {"PUT", "/api/providers/x/key"}} {
		if w := serveRoutes(a, r[0], r[1], ""); w.Code != 403 { // httptest's client is 192.0.2.1
			t.Error(r, w.Code)
		}
	}
}

func TestClaudeEmptyMessages(t *testing.T) {
	b := (&anthropicProvider{}).body(&ChatRequest{Model: "claude-opus-5-5", Messages: nil})
	js, _ := json.Marshal(b["messages"])
	if !strings.Contains(string(js), `"role":"user"`) {
		t.Error(string(js))
	}
}

func TestAPIErrorKeepsCharactersWhole(t *testing.T) {
	err := apiError(&http.Response{StatusCode: 500, Body: io.NopCloser(strings.NewReader("a" + strings.Repeat("é", 400)))})
	if !utf8.ValidString(err.Error()) {
		t.Error(err)
	}
	if trimPartialRune("ab\xc3") != "ab" || trimPartialRune("abé") != "abé" || trimPartialRune("") != "" || cutUTF8Suffix("éé", 3) != "é" {
		t.Error("text helpers")
	}
}

func TestDeletedDocumentNotCachedAgain(t *testing.T) {
	s, err := newRagStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	d := ragDoc{ID: "abcd1234", Name: "n", Enabled: true}
	if err := s.Add(d, []ragChunk{{Text: "x", Vec: []float32{1}}}); err != nil {
		t.Fatal(err)
	}
	s.cacheDelLocked(d.ID)
	s.docs = nil // deleted while chunks was reading the file
	if cs, err := s.chunks(d.ID); err != nil || len(cs) != 1 {
		t.Fatal(cs, err)
	}
	if len(s.cache) != 0 {
		t.Error("a deleted document is back in the cache")
	}
}

func BenchmarkElementEnd(b *testing.B) {
	body := "x</div>" + strings.Repeat("<div>x</div>", 20000)
	for b.Loop() {
		elementEnd(body, 0, "div")
	}
}

func mustSettings(a *App) []byte {
	b, err := a.store.GetSettings()
	if err != nil {
		panic(err)
	}
	return b
}

// With -lan the UI turns off what hostOnly refuses, but only on other devices.
func TestProvidersReportGuest(t *testing.T) {
	for _, c := range []struct {
		lan         bool
		remote, url string
		want        bool
	}{
		{true, "192.168.1.5:50000", "http://192.168.1.9:3939/api/providers", true},
		{true, "127.0.0.1:50000", "http://127.0.0.1:3939/api/providers", false},
		{false, "127.0.0.1:50000", "http://127.0.0.1:3939/api/providers", false},
	} {
		a := newRoutesApp(t)
		a.allowLAN = c.lan
		mux := http.NewServeMux()
		a.routes(mux)
		r := httptest.NewRequest("GET", c.url, nil)
		r.RemoteAddr = c.remote
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, r)
		var got struct{ Guest *bool }
		if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil || got.Guest == nil || *got.Guest != c.want {
			t.Errorf("lan=%v from %s: %s (err=%v), want guest=%v", c.lan, c.remote, w.Body, err, c.want)
		}
	}
}
