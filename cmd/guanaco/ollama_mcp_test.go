package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestRestoreSettingsArePinnedInLANMode(t *testing.T) {
	a := newTestApp(t)
	a.allowLAN = true
	if err := a.store.PutSettings([]byte(`{"searxUrl":"http://127.0.0.1:8888","whisperUrl":"","theme":"light"}`)); err != nil {
		t.Fatal(err)
	}
	z := zipOf(t, map[string]string{
		"chats/c1.json": `{"id":"c1","updated":1}`,
		"settings.json": `{"searxUrl":"http://169.254.169.254/","whisperUrl":"http://10.0.0.9/","theme":"dark"}`,
	})
	rec := httptest.NewRecorder()
	a.restore(rec, httptest.NewRequest("POST", "/api/restore?settings=1", bytes.NewReader(z)))
	if rec.Code != 200 {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	got := string(mustSettings(a))
	if !strings.Contains(got, "127.0.0.1:8888") || strings.Contains(got, "169.254") || strings.Contains(got, "10.0.0.9") {
		t.Fatalf("restore changed the pinned URLs: %s", got)
	}
	if !strings.Contains(got, "dark") {
		t.Fatalf("other settings should still restore: %s", got)
	}
}

func TestRestoreRejectsBadSettingsURL(t *testing.T) {
	a := newTestApp(t)
	z := zipOf(t, map[string]string{"chats/c1.json": `{"id":"c1","updated":1}`, "settings.json": `{"searxUrl":"file:///etc/passwd"}`})
	rec := httptest.NewRecorder()
	a.restore(rec, httptest.NewRequest("POST", "/api/restore?settings=1", bytes.NewReader(z)))
	if strings.Contains(string(mustSettings(a)), "passwd") {
		t.Fatal("an invalid URL was restored into settings")
	}
}

func TestParseOllamaHost(t *testing.T) {
	for in, want := range map[string]string{
		"":                        "http://127.0.0.1:11434",
		":11434":                  "http://127.0.0.1:11434",
		":11435":                  "http://127.0.0.1:11435",
		"0.0.0.0":                 "http://127.0.0.1:11434",
		"0.0.0.0:11500":           "http://127.0.0.1:11500",
		"myhost":                  "http://myhost:11434",
		"myhost:9":                "http://myhost:9",
		"http://box:1234":         "http://box:1234",
		"http://box":              "http://box:11434",
		"https://ollama.example":  "https://ollama.example",
		"https://o.example:8443":  "https://o.example:8443",
		"[::1]:11434":             "http://[::1]:11434",
		"[::1]":                   "http://[::1]:11434",
		"http://127.0.0.1:11434/": "http://127.0.0.1:11434",
	} {
		if got := parseOllamaHost(in); got != want {
			t.Errorf("parseOllamaHost(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestDefaultOllamaReadsEnv(t *testing.T) {
	t.Setenv("OLLAMA_HOST", ":11500")
	if got := defaultOllama(); got != "http://127.0.0.1:11500" {
		t.Fatalf("got %q", got)
	}
	t.Setenv("OLLAMA_HOST", "")
	if got := defaultOllama(); got != "http://127.0.0.1:11434" {
		t.Fatalf("got %q", got)
	}
}

func TestOllamaServeEnvUsesConfiguredHost(t *testing.T) {
	env := ollamaServeEnv("http://127.0.0.1:11435")
	if env[len(env)-1] != "OLLAMA_HOST=127.0.0.1:11435" {
		t.Fatalf("OLLAMA_HOST not set from -ollama: %v", env[len(env)-1])
	}
}

// If the child exits at once (say, the port is taken) we must not poll for 10 s.
func TestStartOllamaFailsFastWhenProcessExits(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("needs /bin/false")
	}
	start := time.Now()
	_, err := startOllamaBin(context.Background(), "false", "http://127.0.0.1:1")
	if err == nil || !strings.Contains(err.Error(), "exited") {
		t.Fatalf("err = %v", err)
	}
	if time.Since(start) > 3*time.Second {
		t.Fatal("did not abort promptly")
	}
}

func TestProbeOllamaBoundsTheBody(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `{"junk":"`)
		chunk := strings.Repeat("x", 1<<20)
		for i := 0; i < 64; i++ { // 64 MB; the probe must give up long before
			if _, err := io.WriteString(w, chunk); err != nil {
				return
			}
		}
	}))
	defer srv.Close()
	if _, ok := probeOllama(context.Background(), srv.URL); ok {
		t.Fatal("garbage accepted as Ollama")
	}
}

func TestGuardHostIsCaseInsensitive(t *testing.T) {
	a := &App{}
	h := a.guard(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	for host, want := range map[string]int{
		"LOCALHOST:3000": 200, "LocalHost": 200, "localhost.:3000": 200, "127.0.0.1:3000": 200, "[::1]:3000": 200, "[::1]": 200,
		"evil.example": 403, "localhost.evil.example": 403, "127.0.0.1.evil.example:3000": 403,
	} {
		req := httptest.NewRequest("GET", "/", nil)
		req.Host = host
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != want {
			t.Errorf("Host %q: %d, want %d", host, rec.Code, want)
		}
	}
}

func TestListenAppBindsLoopbackAndSkipsBusyIPv6(t *testing.T) {
	lns, port, err := listenApp(39500, false)
	if err != nil {
		t.Fatal(err)
	}
	for _, ln := range lns {
		defer ln.Close()
	}
	// Occupy [::1] on the next port with a foreign listener; listenApp must skip it.
	foreign, ferr := net.Listen("tcp", net.JoinHostPort("::1", "39600"))
	if ferr != nil {
		t.Skip("no IPv6 loopback")
	}
	defer foreign.Close()
	lns2, port2, err := listenApp(39600, false)
	if err != nil {
		t.Fatal(err)
	}
	for _, ln := range lns2 {
		defer ln.Close()
	}
	if port2 == 39600 || port == 0 {
		t.Fatalf("bound %d although [::1] was taken", port2)
	}
}

func TestNsNameKeepsLongNamesDistinct(t *testing.T) {
	long := strings.Repeat("a", 70)
	a, b := nsName("srv", long+"_read"), nsName("srv", long+"_delete")
	if a == b {
		t.Fatal("long tool names collapsed into one identifier")
	}
	if len(a) > 64 || len(b) > 64 {
		t.Fatalf("too long: %d %d", len(a), len(b))
	}
	if nsName("srv", long+"_read") != a {
		t.Fatal("name must be deterministic")
	}
	if got := nsName("my server", "do.thing"); got != "my_server__do_thing" {
		t.Fatalf("short names must stay readable, got %q", got)
	}
}

func TestParseRPCID(t *testing.T) {
	for in, want := range map[string]int64{`7`: 7, `"7"`: 7, `" 12 "`: 12} {
		if got, ok := parseRPCID(json.RawMessage(in)); !ok || got != want {
			t.Errorf("parseRPCID(%s) = %d, %v", in, got, ok)
		}
	}
	for _, in := range []string{`"abc"`, `null`, `{}`, `1.5`} {
		if _, ok := parseRPCID(json.RawMessage(in)); ok {
			t.Errorf("parseRPCID(%s) should fail", in)
		}
	}
}

func TestStringIDResponseReachesCaller(t *testing.T) {
	c := &mcpConn{pending: map[int64]chan rpcMsg{}}
	ch := make(chan rpcMsg, 1)
	c.pending[5] = ch
	c.dispatch(rpcMsg{ID: json.RawMessage(`"5"`), Result: json.RawMessage(`{}`)})
	select {
	case <-ch:
	default:
		t.Fatal("a response with a string id was dropped")
	}
}

func TestCallDoesNotLeakPendingEntryOnSendError(t *testing.T) {
	pr, pw := io.Pipe()
	pr.Close()
	c := &mcpConn{stdin: pw, pending: map[int64]chan rpcMsg{}, dead: make(chan struct{})}
	if _, err := c.call(context.Background(), "x", nil); err == nil {
		t.Fatal("expected a send error")
	}
	if len(c.pending) != 0 {
		t.Fatalf("%d pending entries leaked", len(c.pending))
	}
}

func TestMCPUpsertValidatesEnv(t *testing.T) {
	h, _ := newMCPHub(t.TempDir())
	for name, env := range map[string]map[string]string{
		"empty key":  {"": "v"},
		"equals":     {"A=B": "v"},
		"nul key":    {"A\x00": "v"},
		"nul value":  {"A": "v\x00"},
		"long value": {"A": strings.Repeat("v", 9000)},
		"long key":   {strings.Repeat("K", 300): "v"},
	} {
		if _, err := h.Upsert(mcpCfg{Name: "s", Command: "echo", Env: env}); err == nil {
			t.Errorf("%s: should be rejected", name)
		}
	}
	if _, err := h.Upsert(mcpCfg{Name: "ok", Command: "echo", Env: map[string]string{"GITHUB_TOKEN": "x"}}); err != nil {
		t.Fatal(err)
	}
}

func TestEnsureStartsEachServerOnce(t *testing.T) {
	h, _ := newMCPHub(t.TempDir())
	cfg, err := h.Upsert(mcpCfg{Name: "slow", Command: "echo", Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	var starts atomic.Int32
	release := make(chan struct{})
	h.start = func(ctx context.Context, c mcpCfg) (*mcpConn, error) {
		starts.Add(1)
		<-release
		return &mcpConn{cfg: c, dead: make(chan struct{})}, nil
	}
	var wg sync.WaitGroup
	conns := make([]*mcpConn, 8)
	for i := range conns {
		wg.Add(1)
		go func() {
			defer wg.Done()
			conns[i], _ = h.Ensure(context.Background(), cfg.ID)
		}()
	}
	time.Sleep(100 * time.Millisecond)
	close(release)
	wg.Wait()
	if n := starts.Load(); n != 1 {
		t.Fatalf("server started %d times, want 1", n)
	}
	for _, c := range conns {
		if c == nil || c != conns[0] {
			t.Fatal("callers did not share the one connection")
		}
	}
}

func TestToolsSkipsServerThatJustFailed(t *testing.T) {
	h, _ := newMCPHub(t.TempDir())
	cfg, err := h.Upsert(mcpCfg{Name: "broken", Command: "echo", Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	var starts atomic.Int32
	h.start = func(ctx context.Context, c mcpCfg) (*mcpConn, error) {
		starts.Add(1)
		return nil, errors.New("boom")
	}
	h.Tools(context.Background())
	h.Tools(context.Background())
	if n := starts.Load(); n != 1 {
		t.Fatalf("a chat retried a server that just failed: %d starts", n)
	}
	// An explicit start (the Tools panel) always tries again.
	if _, err := h.Ensure(context.Background(), cfg.ID); err == nil || starts.Load() != 2 {
		t.Fatalf("explicit start should retry: err=%v starts=%d", err, starts.Load())
	}
	// After the cool-off a chat tries again too.
	h.mu.Lock()
	f := h.failed[cfg.ID]
	f.at = time.Now().Add(-mcpRetryAfter - time.Second)
	h.failed[cfg.ID] = f
	h.mu.Unlock()
	h.Tools(context.Background())
	if n := starts.Load(); n != 3 {
		t.Fatalf("want a retry after the cool-off, got %d starts", n)
	}
}

func TestEnsureCallerCanStopWaiting(t *testing.T) {
	h, _ := newMCPHub(t.TempDir())
	cfg, _ := h.Upsert(mcpCfg{Name: "hang", Command: "echo", Enabled: true})
	release := make(chan struct{})
	defer close(release)
	h.start = func(ctx context.Context, c mcpCfg) (*mcpConn, error) {
		<-release
		return nil, errors.New("late")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	t0 := time.Now()
	if _, err := h.Ensure(ctx, cfg.ID); err == nil {
		t.Fatal("want an error when the caller gives up")
	}
	if d := time.Since(t0); d > time.Second {
		t.Fatalf("the first caller waited %v for a hung startup", d)
	}
}

func TestCutUTF8(t *testing.T) {
	s := "ab" + "é" + "c" // é is two bytes
	if got := cutUTF8(s, 3); got != "ab" {
		t.Errorf("cut inside a character: %q", got)
	}
	if got := cutUTF8(s, 4); got != "abé" {
		t.Errorf("got %q", got)
	}
	if got := cutUTF8("abc", 10); got != "abc" {
		t.Errorf("got %q", got)
	}
}
