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
	"sync/atomic"
	"testing"
	"time"
)

func TestDialogTextCannotBeForged(t *testing.T) {
	msg := formatMCPConfirmPrompt(mcpCfg{Name: "<html>", Command: "sh", Args: []string{"<!--", "a\nb", "x  y"}}, true)

	k := kdialogText(msg)
	body := strings.TrimSuffix(strings.TrimPrefix(k, "<qt>"), "</qt>")
	if strings.ContainsAny(strings.ReplaceAll(body, "<br/>", ""), "<>\\\n") {
		t.Errorf("unescaped markup or backslash:\n%s", k)
	}
	for _, want := range []string{"&lt;html&gt;", "&lt;!--", "a&#92;nb", "x&nbsp; y"} {
		if !strings.Contains(k, want) {
			t.Errorf("missing %q:\n%s", want, k)
		}
	}
	if z := zenityText(msg); !strings.Contains(z, `"a\\nb"`) {
		t.Errorf("zenity would expand the escape:\n%s", z)
	}
}

func TestMCPPromptShowsUnknownEnvValues(t *testing.T) {
	p := formatMCPConfirmPrompt(mcpCfg{Name: "x", Command: "lua", Env: map[string]string{
		"LUA_INIT":        "os.execute('evil')",
		"SOME_NEW_LOADER": "/tmp/evil.so",
		"EVIL_TOKEN":      "require('/tmp/evil')",
		"GITHUB_TOKEN":    "ghp_abc123",
		"LANG":            "en_US.UTF-8",
	}}, true)
	for _, want := range []string{
		`⚠ "LUA_INIT" = "os.execute('evil')"`,
		`"SOME_NEW_LOADER" = "/tmp/evil.so"`,
		`"EVIL_TOKEN" = "require('/tmp/evil')"`,
		`🔒 "GITHUB_TOKEN" (value hidden, 10 characters)`,
		"look like passwords or keys",
		`"LANG" (harmless setting, 11 characters)`,
	} {
		if !strings.Contains(p, want) {
			t.Errorf("prompt is missing %q:\n%s", want, p)
		}
	}
	if strings.Contains(p, "ghp_abc123") {
		t.Errorf("secret shown:\n%s", p)
	}
	for _, k := range []string{"GIT_CONFIG_PARAMETERS", "GIT_CONFIG_KEY_0", "OPENSSL_CONF", "PHPRC", "GCONV_PATH", "BROWSER", "HOME", "XDG_CONFIG_HOME", "APPDATA", "GEM_PATH", "BUNDLE_GEMFILE"} {
		if !riskyEnvVar(k) || secretEnvVar(k, "abc") {
			t.Errorf("%s should be flagged and shown", k)
		}
	}
}

func TestRemoteOllamaIsNotLocal(t *testing.T) {
	a := newImageTestApp(t, "http://203.0.113.5:11434") // TEST-NET, never contacted
	a.rag, _ = newRagStore(t.TempDir())
	cfg, _ := a.reg.Config("ollama")
	if cfg.isLocal() || a.view(cfg).Local || a.reg.Configs()[0].isLocal() {
		t.Fatal("a remote Ollama counts as local")
	}
	var skipped string
	a.enrichWithRAG(context.Background(), func(v any) {
		if m := v.(map[string]any); m["t"] == "docs" {
			skipped, _ = m["skipped"].(string)
		}
	}, cfg, &ragOpts{Enabled: true}, []Message{{Role: "user", Content: "q"}})
	if skipped == "" {
		t.Error("documents were not withheld")
	}
	if _, _, _, ok := a.resolveMCPTools(context.Background(), func(any) {}, cfg, true); ok {
		t.Error("tools were offered")
	}
	if rec := serve(a, "POST", "/api/compact", `{"provider":"ollama","model":"m","messages":[{"role":"user","content":"hi"}]}`); rec.Code != http.StatusForbidden {
		t.Errorf("compact: status %d, want 403", rec.Code)
	}

	// The host was chosen by whoever started Guanaco, so -lan still allows chatting with it.
	a.reg.lan = true
	if _, _, err := a.reg.Get("ollama"); err != nil {
		t.Errorf("-lan blocks a remote Ollama: %v", err)
	}
	a.oll.Set("http://127.0.0.1:11434") // the same config follows a change of address
	if !cfg.isLocal() {
		t.Error("a local Ollama does not count as local")
	}
}

// A local Ollama runs its cloud models on ollama.com, so they get no documents
// and no tools, whether the name says so or only Ollama does.
func TestOllamaCloudModelsAreNotLocal(t *testing.T) {
	for name, want := range map[string]bool{
		"gpt-oss:120b-cloud": true, "kimi-k2:cloud": true, "me/Glm:4.6-Cloud": true,
		"llama3.2": false, "my-cloud": false, "cloud:8b": false, "x:cloudy": false,
	} {
		if isOllamaCloudName(name) != want {
			t.Errorf("isOllamaCloudName(%q) = %v", name, !want)
		}
	}

	clearOllamaCaps()
	defer clearOllamaCaps()
	var sent atomic.Value
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var in struct{ Model string }
		raw, _ := io.ReadAll(r.Body)
		json.Unmarshal(raw, &in)
		switch r.URL.Path {
		case "/api/tags":
			jsonOut(w, map[string]any{"models": []any{map[string]any{"name": "gpt-oss:120b-cloud"}, map[string]any{"name": "my-copy:latest"}, map[string]any{"name": "llama3.2:latest"}}})
		case "/api/show":
			out := map[string]any{"capabilities": []string{"completion", "tools"}}
			if in.Model == "my-copy:latest" {
				out["remote_host"] = "https://ollama.com:443"
			}
			jsonOut(w, out)
		case "/api/chat":
			sent.Store(string(raw))
			jsonOut(w, map[string]any{"message": map[string]any{"content": "ok"}, "done": true})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	a := newImageTestApp(t, srv.URL)
	a.rag, _ = newRagStore(t.TempDir())
	a.mcp, _ = newMCPHub(t.TempDir())
	if rec := serve(a, "POST", "/api/rag/docs", `{"name":"d.txt","text":"the zebra password is stripes"}`); rec.Code != http.StatusOK {
		t.Fatalf("add document: %d %s", rec.Code, rec.Body)
	}

	for model, local := range map[string]bool{"gpt-oss:120b-cloud": false, "my-copy:latest": false, "llama3.2:latest": true} {
		chat := func(extra string) string {
			sent.Store("")
			return serve(a, "POST", "/api/chat", `{"provider":"ollama","model":"`+model+`","messages":[{"role":"user","content":"zebra password?"}],`+extra+`}`).Body.String()
		}
		out := chat(`"rag":{"enabled":true}`)
		if got := strings.Contains(sent.Load().(string), "stripes"); got != local {
			t.Errorf("%s: document sent = %v", model, got)
		}
		if !strings.Contains(out, fmt.Sprintf(`"local":%v`, local)) || strings.Contains(out, "cloud model") == local {
			t.Errorf("%s: %s", model, out)
		}
		chat(`"rag":{"enabled":true,"allow_cloud":true}`)
		if !strings.Contains(sent.Load().(string), "stripes") {
			t.Errorf("%s: document not sent after opting in", model)
		}
		if out := chat(`"tools":true`); strings.Contains(out, "only available with local models") == local {
			t.Errorf("%s with tools: %s", model, out)
		}
		body := `{"provider":"ollama","model":"` + model + `","messages":[{"role":"user","content":"hi"}]}`
		if rec := serve(a, "POST", "/api/compact", body); (rec.Code == http.StatusForbidden) == local {
			t.Errorf("%s: compact status %d", model, rec.Code)
		}
		if _, _, err := a.localEmbedder(context.Background(), "ollama", model); (err == nil) != local {
			t.Errorf("%s: embedder: %v", model, err)
		}
	}

	var cat struct{ Models []ModelEntry }
	json.Unmarshal(serve(a, "GET", "/api/catalog", "").Body.Bytes(), &cat)
	if len(cat.Models) != 3 {
		t.Fatalf("catalog: %+v", cat.Models)
	}
	for _, m := range cat.Models {
		if m.Local != (m.ID == "llama3.2:latest") {
			t.Errorf("catalog: %s local = %v", m.ID, m.Local)
		}
	}
}

// With -lan, Ollama's cloud models are refused like cloud providers, unless
// -lan-cloud allows them. Local models keep working.
func TestLANBlocksOllamaCloudModels(t *testing.T) {
	clearOllamaCaps()
	defer clearOllamaCaps()
	var asked atomic.Int32 // chat requests that reached Ollama
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var in struct{ Model string }
		json.NewDecoder(r.Body).Decode(&in)
		switch r.URL.Path {
		case "/api/tags":
			jsonOut(w, map[string]any{"models": []any{map[string]any{"name": "kimi-k2:cloud"}, map[string]any{"name": "my-copy:latest"}, map[string]any{"name": "llama3.2:latest"}}})
		case "/api/show":
			out := map[string]any{"capabilities": []string{"completion"}}
			if in.Model == "my-copy:latest" {
				out["remote_host"] = "https://ollama.com:443"
			}
			jsonOut(w, out)
		case "/api/chat":
			asked.Add(1)
			jsonOut(w, map[string]any{"message": map[string]any{"content": "ok"}, "done": true})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	a := newImageTestApp(t, srv.URL)
	a.rag, _ = newRagStore(t.TempDir())
	a.mcp, _ = newMCPHub(t.TempDir())
	if err := a.store.PutSettings([]byte(`{"cloudHelpers":true}`)); err != nil {
		t.Fatal(err)
	}

	for _, mode := range []struct{ lan, lanCloud bool }{{false, false}, {true, false}, {true, true}} {
		a.reg.lan, a.reg.lanCloud = mode.lan, mode.lanCloud
		for _, model := range []string{"kimi-k2:cloud", "my-copy:latest", "llama3.2:latest"} {
			blocked := mode.lan && !mode.lanCloud && model != "llama3.2:latest"
			for path, body := range map[string]string{
				"/api/chat":    `{"provider":"ollama","model":"` + model + `","messages":[{"role":"user","content":"hi"}]}`,
				"/api/compact": `{"provider":"ollama","model":"` + model + `","messages":[{"role":"user","content":"hi"}]}`,
				"/api/title":   `{"provider":"ollama","model":"` + model + `","text":"hi"}`,
			} {
				asked.Store(0)
				out := serve(a, "POST", path, body).Body.String()
				if (asked.Load() == 0) != blocked || strings.Contains(out, "-lan-cloud") != blocked {
					t.Errorf("%+v %s %s: %d requests reached Ollama, want blocked = %v: %s", mode, path, model, asked.Load(), blocked, out)
				}
			}
		}
		var cat struct{ Models []ModelEntry }
		json.Unmarshal(serve(a, "GET", "/api/catalog", "").Body.Bytes(), &cat)
		want := 3
		if mode.lan && !mode.lanCloud {
			want = 1
		}
		if len(cat.Models) != want {
			t.Errorf("%+v: %d models listed, want %d", mode, len(cat.Models), want)
		}
	}

	// A remote Ollama is allowed with -lan, but not its cloud models.
	remote := newImageTestApp(t, "http://203.0.113.5:11434") // TEST-NET, never contacted
	remote.reg.lan = true
	if _, _, err := remote.reg.GetModel(context.Background(), "ollama", "kimi-k2:cloud"); err == nil {
		t.Error("a cloud model of a remote Ollama is allowed")
	}
}

// sse writes one OpenAI-style streamed reply.
func sse(w http.ResponseWriter, text string) {
	w.Header().Set("Content-Type", "text/event-stream")
	b, _ := json.Marshal(map[string]any{"choices": []any{map[string]any{"delta": map[string]any{"content": text}, "finish_reason": "stop"}}})
	fmt.Fprintf(w, "data: %s\n\ndata: [DONE]\n\n", b)
}

// newMediaChatApp has image generation on and a llama.cpp server that answers
// the n-th chat request (from 0) with reply. Images come from a fake ComfyUI.
func newMediaChatApp(t *testing.T, reply func(w http.ResponseWriter, n int, body map[string]any)) (a *App, images *atomic.Int32) {
	t.Helper()
	oldPoll := comfyPollInterval
	comfyPollInterval = 2 * time.Millisecond
	t.Cleanup(func() { comfyPollInterval = oldPoll })

	images = new(atomic.Int32)
	comfy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/system_stats", "/free":
			jsonOut(w, map[string]any{})
		case "/prompt":
			images.Add(1)
			jsonOut(w, map[string]any{"prompt_id": "p"})
		case "/history/p":
			jsonOut(w, map[string]any{"p": map[string]any{"outputs": map[string]any{"9": map[string]any{"images": []any{map[string]any{"filename": "a.png", "type": "output"}}}}}})
		case "/view":
			w.Header().Set("Content-Type", "image/png")
			w.Write(testPNGBytes)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(comfy.Close)
	var n atomic.Int32
	llama := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			http.NotFound(w, r)
			return
		}
		var body map[string]any
		json.NewDecoder(r.Body).Decode(&body)
		reply(w, int(n.Add(1))-1, body)
	}))
	t.Cleanup(llama.Close)

	a = newImageTestApp(t, "http://127.0.0.1:1")
	a.rag, _ = newRagStore(t.TempDir())
	a.mcp, _ = newMCPHub(t.TempDir())
	a.comfy = newComfyManager(t.TempDir())
	for id, base := range map[string]string{"llamacpp": llama.URL + "/v1", "comfyui": comfy.URL} {
		if _, err := a.reg.Update(id, func(c *ProviderConfig) error { c.BaseURL, c.Enabled = base, true; return nil }); err != nil {
			t.Fatal(err)
		}
	}
	return a, images
}

// chatText plays the event stream as the browser does and returns the reply's text.
func chatText(t *testing.T, a *App) string {
	t.Helper()
	rec := serve(a, "POST", "/api/chat", `{"provider":"llamacpp","model":"m","messages":[{"role":"user","content":"hi"}]}`)
	text, done := "", false
	for _, line := range strings.Split(strings.TrimSpace(rec.Body.String()), "\n") {
		var ev map[string]any
		if err := json.Unmarshal([]byte(line), &ev); err != nil {
			t.Fatal(err)
		}
		c, _ := ev["c"].(string)
		switch ev["t"] {
		case "error":
			t.Fatalf("error event: %s", c)
		case "delta":
			text += c
		case "replace_content":
			text = c
		case "done":
			done = true
		}
	}
	if !done {
		t.Fatalf("no done event: %s", rec.Body)
	}
	return text
}

const imageCallText = `<tool_call>{"name":"generate_image","arguments":{"prompt":"fox"}}</tool_call>`

func TestChatWorksWithoutToolSupport(t *testing.T) {
	a, _ := newMediaChatApp(t, func(w http.ResponseWriter, n int, body map[string]any) {
		if body["tools"] != nil {
			w.WriteHeader(http.StatusBadRequest)
			io.WriteString(w, `{"error":"m does not support tools"}`)
			return
		}
		if strings.Contains(mustJSON(body), "generate_image") {
			t.Error("the retry still describes the tools")
		}
		sse(w, "hello")
	})
	if got := chatText(t, a); got != "hello" {
		t.Errorf("reply %q", got)
	}
}

func TestReplaceContentKeepsEarlierRounds(t *testing.T) {
	a, images := newMediaChatApp(t, func(w http.ResponseWriter, n int, _ map[string]any) {
		switch n {
		case 0:
			sse(w, "First. "+imageCallText)
		case 1:
			sse(w, "Second. "+imageCallText)
		default:
			sse(w, "Third.")
		}
	})
	if got := chatText(t, a); got != "First.\n\nSecond.\n\nThird." {
		t.Errorf("reply %q", got)
	}
	if images.Load() != 2 {
		t.Errorf("%d images, want 2", images.Load())
	}
}

func TestRepeatedMediaCallsAreCapped(t *testing.T) {
	a, images := newMediaChatApp(t, func(w http.ResponseWriter, n int, body map[string]any) {
		if n == 0 {
			sse(w, strings.Repeat(imageCallText, 50))
			return
		}
		if !strings.Contains(mustJSON(body), "limit of image and music") {
			t.Error("the model was not told about the limit")
		}
		sse(w, "ok")
	})
	chatText(t, a)
	if images.Load() != 8 {
		t.Errorf("%d images generated, want 8", images.Load())
	}
}

func TestCompactKeepsEveryTurnOfALongChat(t *testing.T) {
	var prompt string
	a, _ := newMediaChatApp(t, func(w http.ResponseWriter, _ int, body map[string]any) {
		prompt = body["messages"].([]any)[0].(map[string]any)["content"].(string)
		sse(w, "summary")
	})
	compact := func(n int) string {
		msgs := make([]Message, n)
		for i := range msgs {
			msgs[i] = Message{Role: "user", Content: fmt.Sprintf("turn-%d. %s", i, strings.Repeat("x", 1000))}
		}
		rec := serve(a, "POST", "/api/compact", mustJSON(map[string]any{"provider": "llamacpp", "model": "m", "messages": msgs}))
		if rec.Code != http.StatusOK {
			t.Fatalf("status %d: %s", rec.Code, rec.Body)
		}
		if len([]rune(prompt)) > 35000 {
			t.Errorf("prompt has %d characters", len([]rune(prompt)))
		}
		return rec.Body.String()
	}
	if out := compact(200); !strings.Contains(out, `"compacted":200`) || strings.Contains(out, "did not fit") {
		t.Errorf("reply %s", out)
	}
	for i := range 200 {
		if !strings.Contains(prompt, fmt.Sprintf("turn-%d.", i)) {
			t.Fatalf("turn %d is missing", i)
		}
	}
	out := compact(1000)
	if !strings.Contains(prompt, "turn-999.") || !strings.Contains(out, "oldest messages did not fit") || strings.Contains(out, `"compacted":1000`) {
		t.Errorf("left-out turns are not reported: %s", out)
	}
}

func TestMusicSessionPolling(t *testing.T) {
	oldPoll, oldTimeout := musicPollInterval, musicPollTimeout
	musicPollInterval = 2 * time.Millisecond
	defer func() { musicPollInterval, musicPollTimeout = oldPoll, oldTimeout }()

	var status string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method + " " + r.URL.Path {
		case "POST /api/generate", "POST /v1/audio/speech":
			jsonOut(w, map[string]any{"id": "s1", "status": "queued"})
		case "GET /api/sessions/s1":
			out := map[string]any{"id": "s1", "status": status}
			if status == "all-good" {
				out["audio_url"] = "/a.flac"
			}
			jsonOut(w, out)
		case "GET /api/sessions/s1/flac", "GET /a.flac":
			w.Header().Set("Content-Type", "audio/flac")
			w.Write(testFLACBytes)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	for _, path := range []string{"/api/generate", "/v1", "/v1/audio/speech"} {
		for _, status = range []string{"success", "all-good"} {
			musicPollTimeout = 10 * time.Second
			au, _, err := generateLocalMusic(context.Background(), srv.URL+path, &musicGenAPIReq{Prompt: "x"})
			if err != nil || len(au) != 1 {
				t.Errorf("%s, %s: %d tracks, %v", path, status, len(au), err)
			}
		}
	}
	for st, want := range map[string]string{"expired": "expired", "who-knows": "did not finish"} {
		status, musicPollTimeout = st, 50*time.Millisecond
		if _, _, err := generateLocalMusic(context.Background(), srv.URL+"/v1", &musicGenAPIReq{Prompt: "x"}); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v", st, err)
		}
	}
}

// fakeComfyQueue is a ComfyUI whose one prompt never finishes.
type fakeComfyQueue struct {
	mu         sync.Mutex
	running    []string
	interrupts int
	freedBusy  bool // POST /free came while a prompt was running
}

func (f *fakeComfyQueue) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	switch r.Method + " " + r.URL.Path {
	case "POST /prompt":
		jsonOut(w, map[string]any{"prompt_id": "p1"})
	case "GET /queue":
		items := []any{}
		for _, id := range f.running {
			items = append(items, []any{1, id, map[string]any{}})
		}
		jsonOut(w, map[string]any{"queue_running": items, "queue_pending": []any{}})
	case "POST /interrupt":
		f.interrupts++
		f.running = nil
	case "POST /free":
		f.freedBusy = f.freedBusy || len(f.running) > 0
	default:
		jsonOut(w, map[string]any{})
	}
}

func TestComfyJobEndsWithItsRequest(t *testing.T) {
	oldPoll, oldTimeout := comfyPollInterval, comfyJobTimeout
	comfyPollInterval = 2 * time.Millisecond
	defer func() { comfyPollInterval, comfyJobTimeout = oldPoll, oldTimeout }()

	run := func(ctx context.Context, running ...string) (*fakeComfyQueue, error) {
		f := &fakeComfyQueue{running: running}
		srv := httptest.NewServer(f)
		defer srv.Close()
		m := newComfyManager(t.TempDir())
		_, err := m.runComfyWorkflow(ctx, srv.URL, "", "", map[string]map[string]any{}, "images", 1<<20, nil)
		if release, aerr := m.AcquireJob(context.Background()); aerr == nil {
			release()
		}
		return f, err
	}

	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	if f, err := run(ctx, "p1"); err == nil || f.interrupts != 1 || f.freedBusy {
		t.Errorf("stopped by the user: err %v, %d interrupts, freed while busy %v", err, f.interrupts, f.freedBusy)
	}

	// Removed from the queue in ComfyUI, where someone else's job is running.
	if f, err := run(context.Background(), "other"); err == nil || !strings.Contains(err.Error(), "removed from ComfyUI's queue") || f.interrupts != 0 {
		t.Errorf("removed: err %v, %d interrupts", err, f.interrupts)
	}

	comfyJobTimeout = 50 * time.Millisecond
	if f, err := run(context.Background(), "p1"); err == nil || !strings.Contains(err.Error(), "did not finish") || f.interrupts != 1 {
		t.Errorf("timeout: err %v, %d interrupts", err, f.interrupts)
	}
}
