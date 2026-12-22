package main

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func csp(t *testing.T, a *App, host, path string) string {
	t.Helper()
	r := httptest.NewRequest("GET", path, nil)
	r.Host = host
	rec := httptest.NewRecorder()
	a.handler().ServeHTTP(rec, r)
	if rec.Code != http.StatusOK {
		t.Fatalf("%s%s: status %d", host, path, rec.Code)
	}
	return rec.Header().Get("Content-Security-Policy")
}

// The preview page runs a model's code: it must not be able to reach anything,
// and the app's own page must stay as strict as it was.
func TestPreviewPolicy(t *testing.T) {
	a := newTestApp(t)
	frame := csp(t, a, "127.0.0.1:3000", previewPage)
	for _, want := range []string{"sandbox allow-scripts allow-forms;", "default-src 'none'", "connect-src 'none'", "form-action 'none'", "frame-ancestors 'self' http://localhost:3000 http://127.0.0.1:3000"} {
		if !strings.Contains(frame, want) {
			t.Errorf("preview policy lacks %q: %s", want, frame)
		}
	}
	if strings.Contains(frame, "allow-same-origin") {
		t.Error("the preview must have an origin of its own")
	}
	app := csp(t, a, "localhost:3000", "/")
	if !strings.Contains(app, "script-src 'self';") || !strings.HasSuffix(app, "frame-src http://localhost:3000/sandbox/frame.html http://127.0.0.1:3000/sandbox/frame.html") {
		t.Errorf("app policy: %s", app)
	}
	if w := csp(t, a, "localhost:3000", ttsWorker); !strings.Contains(w, "'wasm-unsafe-eval'") || !strings.Contains(w, "https://cdn.jsdelivr.net") {
		t.Errorf("voice worker policy: %s", w)
	}
	for _, lib := range []string{"react.development.js", "react-dom.development.js", "babel.min.js", "mermaid.min.js"} {
		csp(t, a, "localhost:3000", previewPrefix+"lib/"+lib) // is served
	}
}

func TestSaveIsRefusedWhenBasedOnAnOldCopy(t *testing.T) {
	a := newTestApp(t)
	put := func(body, base string) *httptest.ResponseRecorder {
		mux := http.NewServeMux()
		a.routes(mux)
		r := httptest.NewRequest("PUT", "/api/chats/chat1", strings.NewReader(body))
		if base != "" {
			r.Header.Set("If-Match", base)
		}
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, r)
		return rec
	}
	v1 := put(`{"id":"chat1","updated":1}`, "").Header().Get("ETag")
	if got := serve(a, "GET", "/api/chats/chat1", "").Header().Get("ETag"); v1 == "" || got != v1 {
		t.Fatalf("versions differ: saved %q, read %q", v1, got)
	}
	if rec := put(`{"id":"chat1","updated":22}`, v1); rec.Code >= 300 {
		t.Fatalf("save on top of the current version: %d", rec.Code)
	}
	if rec := put(`{"id":"chat1","updated":333}`, v1); rec.Code != http.StatusPreconditionFailed {
		t.Fatalf("save on top of an old version: %d, want 412", rec.Code)
	}
	if b := serve(a, "GET", "/api/chats/chat1", "").Body.String(); !strings.Contains(b, "22") {
		t.Errorf("the refused save changed the chat: %s", b)
	}
}

// A connection that closes early must not look like a finished reply, and half
// of a tool call must never run.
func TestCutOffReplies(t *testing.T) {
	reply := ""
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, reply) }))
	defer srv.Close()
	ollama := &ollamaProvider{id: "ollama", base: srv.URL}
	openai := &openAIProvider{id: "x", base: srv.URL, compat: true, local: true}
	for _, c := range []struct {
		name, body, want string
		p                interface {
			Stream(context.Context, *ChatRequest, func(Delta)) (*Stats, error)
		}
	}{
		{"ollama cut", `{"message":{"content":"half"}}` + "\n", "", ollama},
		{"ollama whole", `{"message":{"content":"all"}}` + "\n" + `{"done":true}` + "\n", "stop", ollama},
		{"openai cut", "data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"1\",\"function\":{\"name\":\"rm\",\"arguments\":\"{}\"}}]}}]}\n\n", "", openai},
		{"openai whole", "data: {\"choices\":[{\"delta\":{\"content\":\"all\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n", "stop", openai},
	} {
		reply = c.body
		calls := 0
		st, err := c.p.Stream(context.Background(), &ChatRequest{Model: "m"}, func(d Delta) { calls += len(d.ToolCalls) })
		if err != nil {
			t.Errorf("%s: %v", c.name, err)
			continue
		}
		if st.DoneReason != c.want || calls != 0 {
			t.Errorf("%s: reason %q (want %q), tool calls %d", c.name, st.DoneReason, c.want, calls)
		}
	}
}

// Stop in the app ends the request, which must reach the tool server.
func TestCancelledToolCallIsPassedOn(t *testing.T) {
	r, w := io.Pipe()
	c := &mcpConn{stdin: w, pending: map[int64]chan rpcMsg{}, dead: make(chan struct{})}
	lines := bufio.NewScanner(r)
	ctx, cancel := context.WithCancel(context.Background())
	go c.call(ctx, "tools/call", map[string]any{"name": "x"})
	var req, note rpcMsg
	lines.Scan()
	json.Unmarshal(lines.Bytes(), &req)
	cancel()
	lines.Scan()
	json.Unmarshal(lines.Bytes(), &note)
	if note.Method != "notifications/cancelled" || !strings.Contains(string(note.Params), `"requestId":`+string(req.ID)) {
		t.Fatalf("after %s came %s %s", req.ID, note.Method, note.Params)
	}
}

func TestSandboxStopsACancelledRun(t *testing.T) {
	s, _ := testSandbox(nil)
	started, stopped := make(chan struct{}, 9), make(chan struct{})
	fake := s.engine
	s.engine = func(ctx context.Context, in io.Reader, args ...string) execResult {
		if args[0] == "exec" && strings.Contains(strings.Join(args, " "), "sleep 99") {
			started <- struct{}{}
			<-ctx.Done()
			close(stopped)
			return execResult{err: ctx.Err()}
		}
		return fake(ctx, in, args...)
	}
	inR, inW := io.Pipe()
	go s.serve(inR, io.Discard)
	defer inW.Close()
	io.WriteString(inW, `{"jsonrpc":"2.0","id":7,"method":"tools/call","params":{"name":"run_command","arguments":{"command":"sleep 99"}}}`+"\n")
	wait := func(c chan struct{}, what string) {
		select {
		case <-c:
		case <-time.After(5 * time.Second):
			t.Fatal(what)
		}
	}
	wait(started, "the command never ran")
	io.WriteString(inW, `{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":7}}`+"\n")
	wait(stopped, "the command kept running")
}

// The preview page has an opaque origin and sends no cookies, so with -lan its
// files are served without the access key. Nothing else is.
func TestPreviewFilesNeedNoLANKey(t *testing.T) {
	a := newTestApp(t)
	a.allowLAN, a.lanKey = true, "secret"
	get := func(method, path string) int {
		r := httptest.NewRequest(method, path, nil)
		r.Host, r.RemoteAddr = "192.168.1.5:3000", "192.168.1.9:5555"
		rec := httptest.NewRecorder()
		a.handler().ServeHTTP(rec, r)
		return rec.Code
	}
	if c := get("GET", previewPage); c != http.StatusOK {
		t.Errorf("preview page: %d", c)
	}
	for _, p := range []string{"/", "/api/chats", "/js/main.js", "/sandbox/../api/chats", "/sandboxed"} {
		if c := get("GET", p); c == http.StatusOK {
			t.Errorf("%s is served without the key", p)
		}
	}
}
