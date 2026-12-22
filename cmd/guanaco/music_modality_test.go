package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

var (
	testFLACBytes = []byte("fLaC\x00\x00\x00\x22fake-flac-audio-payload")
	testWAVBytes  = []byte("RIFF\x24\x00\x00\x00WAVEfmt \x10\x00\x00\x00data\x04\x00\x00\x00\x00\x00\x00\x00")
)

func TestSharedFolderModalityClassification(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/models", "/models":
			jsonOut(w, map[string]any{
				"data": []map[string]any{
					{"id": "llama-3.2-3b-instruct.gguf", "status": map[string]any{"value": "unloaded"}},
					{"id": "gemma-3-1b-it.gguf", "status": map[string]any{"value": "unloaded"}},
					{"id": "qwen2.5-vl-7b-q4_k_m.gguf", "status": map[string]any{"value": "unloaded"}},
					{"id": "gemma-3n-e4b-it.gguf", "status": map[string]any{"value": "unloaded"}},
					{"id": "ace-music-v1-flash-q4_0.gguf", "status": map[string]any{"value": "unloaded"}},
					{"id": "flux1-dev-q4_k_m.gguf", "status": map[string]any{"value": "unloaded"}},
					{"id": "sd-v1-5.gguf", "status": map[string]any{"value": "unloaded"}},
					{"id": "sdxl-turbo.gguf", "status": map[string]any{"value": "unloaded"}},
					{"id": "z-image-turbo.gguf", "status": map[string]any{"value": "unloaded"}},
					{"id": "mmproj-qwen2.5-vl-f16.gguf", "status": map[string]any{"value": "unloaded"}},
					{"id": "ggml-vocab-llama.gguf", "status": map[string]any{"value": "unloaded"}},
				},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	p := &openAIProvider{id: "llamacpp", base: srv.URL + "/v1", compat: true, local: true, llama: true}
	models, err := p.Models(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	byID := map[string]ModelEntry{}
	for _, m := range models {
		byID[m.ID] = m
	}
	if _, exists := byID["mmproj-qwen2.5-vl-f16.gguf"]; exists {
		t.Fatal("mmproj projector file must be excluded from runnable models")
	}
	if _, exists := byID["ggml-vocab-llama.gguf"]; exists {
		t.Fatal("ggml-vocab fixture must be excluded from runnable models")
	}

	want := map[string][]string{
		"llama-3.2-3b-instruct.gguf":   {"text"},
		"gemma-3-1b-it.gguf":           {"text"},
		"qwen2.5-vl-7b-q4_k_m.gguf":    {"text", "vision"},
		"gemma-3n-e4b-it.gguf":         {"text", "vision", "audio"},
		"ace-music-v1-flash-q4_0.gguf": {"music-gen"},
		"flux1-dev-q4_k_m.gguf":        {"image-gen"},
		"sd-v1-5.gguf":                 {"image-gen"},
		"sdxl-turbo.gguf":              {"image-gen"},
		"z-image-turbo.gguf":           {"image-gen"},
	}
	for id, wantMods := range want {
		got, ok := byID[id]
		if !ok {
			t.Fatalf("missing model %s in catalog", id)
		}
		if !slices.Equal(got.Modalities, wantMods) {
			t.Errorf("%s modalities = %v, want %v", id, got.Modalities, wantMods)
		}
	}
	if byID["ace-music-v1-flash-q4_0.gguf"].MusicGen == nil || !*byID["ace-music-v1-flash-q4_0.gguf"].MusicGen {
		t.Fatalf("expected ace-music to have MusicGen=true")
	}
	if byID["z-image-turbo.gguf"].ImageGen == nil || !*byID["z-image-turbo.gguf"].ImageGen {
		t.Fatalf("expected z-image to have ImageGen=true")
	}

	// Verify /api/llamacpp/models also exposes classified modalities and excludes auxiliary GGUFs.
	a := newImageTestApp(t, "http://127.0.0.1:1")
	if _, err := a.reg.Update("llamacpp", func(c *ProviderConfig) error {
		c.BaseURL, c.Enabled = srv.URL+"/v1", true
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	rec := serve(a, "GET", "/api/llamacpp/models", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("llamacpp/models status %d: %s", rec.Code, rec.Body)
	}
	var lmResp struct {
		Models []llamaModel `json:"models"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &lmResp); err != nil {
		t.Fatal(err)
	}
	lmByID := map[string]llamaModel{}
	for _, m := range lmResp.Models {
		lmByID[m.ID] = m
	}
	if !slices.Equal(lmByID["ace-music-v1-flash-q4_0.gguf"].Modalities, []string{"music-gen"}) {
		t.Errorf("llamaModels ace-music modalities = %v", lmByID["ace-music-v1-flash-q4_0.gguf"].Modalities)
	}
	if !slices.Equal(lmByID["flux1-dev-q4_k_m.gguf"].Modalities, []string{"image-gen"}) {
		t.Errorf("llamaModels flux modalities = %v", lmByID["flux1-dev-q4_k_m.gguf"].Modalities)
	}
}

func TestChatAndLlamaLoadRejectNonChatModels(t *testing.T) {
	a, f := newLlamaApp(t)
	a.rag, _ = newRagStore(t.TempDir())

	for _, model := range []string{"ace-music-v1-flash.gguf", "flux1-dev.gguf", "sd-v1-5.gguf", "z-image-turbo.gguf"} {
		rec := serve(a, "POST", "/api/chat", `{"provider":"llamacpp","model":"`+model+`","messages":[{"role":"user","content":"hello"}]}`)
		if !strings.Contains(rec.Body.String(), `"t":"error"`) {
			t.Fatalf("chat with %s must emit error event, got: %s", model, rec.Body.String())
		}
		recLoad := serve(a, "POST", "/api/llamacpp/load", `{"model":"`+model+`"}`)
		if recLoad.Code != http.StatusBadRequest {
			t.Fatalf("llamacpp/load with %s = %d, want 400: %s", model, recLoad.Code, recLoad.Body)
		}
	}
	if len(f.calls) != 0 {
		t.Fatalf("non-chat models must never hit llama-server, got calls: %v", f.calls)
	}
}

func TestMusicGenerationAsyncSessionFlow(t *testing.T) {
	oldInterval := musicPollInterval
	musicPollInterval = 5 * time.Millisecond
	defer func() { musicPollInterval = oldInterval }()

	var polls atomic.Int32
	var gotBody map[string]any

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/api/sessions":
			_ = json.NewDecoder(r.Body).Decode(&gotBody)
			jsonOut(w, map[string]any{"id": "sess-42", "status": "running", "model": "ace-music-v1-flash"})
		case r.Method == http.MethodGet && r.URL.Path == "/api/sessions/sess-42":
			n := polls.Add(1)
			if n < 2 {
				jsonOut(w, map[string]any{"id": "sess-42", "status": "running"})
			} else {
				jsonOut(w, map[string]any{"id": "sess-42", "status": "complete"})
			}
		case r.Method == http.MethodGet && r.URL.Path == "/api/sessions/sess-42/flac":
			w.Header().Set("Content-Type", "audio/flac")
			w.Write(testFLACBytes)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	a := newImageTestApp(t, "http://127.0.0.1:11434")
	if err := a.store.PutSettings([]byte(`{"musicGenUrl":"` + srv.URL + `"}`)); err != nil {
		t.Fatal(err)
	}

	rec := serve(a, "POST", "/api/music/generate", `{"prompt":"warm jazz piano, brushed drums","duration":30,"steps":50,"seed":7,"lyrics":"la la la"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("music generate status %d: %s", rec.Code, rec.Body)
	}
	if gotBody["caption"] != "warm jazz piano, brushed drums" || gotBody["duration"] != float64(30) || gotBody["seed"] != float64(7) || gotBody["lyrics"] != "la la la" {
		t.Fatalf("unexpected acemusic session payload: %+v", gotBody)
	}
	opts, _ := gotBody["audiocpp_options"].(map[string]any)
	if opts == nil || opts["num_steps"] != float64(50) {
		t.Fatalf("expected audiocpp_options.num_steps=50, got %+v", gotBody)
	}

	var resp struct {
		Audio    []Audio `json:"audio"`
		Provider string  `json:"provider"`
		Model    string  `json:"model"`
		Duration int     `json:"duration"`
		Steps    int     `json:"steps"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	wantB64 := base64.StdEncoding.EncodeToString(testFLACBytes)
	if len(resp.Audio) != 1 || resp.Audio[0].Format != "flac" || resp.Audio[0].Mime != "audio/flac" || resp.Audio[0].Data != wantB64 {
		t.Fatalf("unexpected audio response: %+v", resp.Audio)
	}
	if resp.Provider != "local-music" || resp.Model != "ace-music-v1-flash" || resp.Duration != 30 || resp.Steps != 50 {
		t.Fatalf("unexpected music metadata: %+v", resp)
	}
}

func TestMusicGenerationDirectAudioFallback(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/audio/speech" && r.Method == http.MethodPost {
			w.Header().Set("Content-Type", "audio/wav")
			w.Write(testWAVBytes)
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()

	a := newImageTestApp(t, "http://127.0.0.1:11434")
	if err := a.store.PutSettings([]byte(`{"musicGenUrl":"` + srv.URL + `"}`)); err != nil {
		t.Fatal(err)
	}

	rec := serve(a, "POST", "/api/music/generate", `{"prompt":"lo-fi synthwave"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("fallback status %d: %s", rec.Code, rec.Body)
	}
	var resp struct {
		Audio []Audio `json:"audio"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	wantB64 := base64.StdEncoding.EncodeToString(testWAVBytes)
	if len(resp.Audio) != 1 || resp.Audio[0].Format != "wav" || resp.Audio[0].Mime != "audio/wav" || resp.Audio[0].Data != wantB64 {
		t.Fatalf("unexpected fallback audio: %+v", resp.Audio)
	}
}

func TestMusicGenerationSSRFAndLANPinning(t *testing.T) {
	a := newImageTestApp(t, "http://127.0.0.1:11434")

	// Empty prompt rejected
	if rec := serve(a, "POST", "/api/music/generate", `{"prompt":"  "}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("empty prompt status = %d, want 400", rec.Code)
	}
	// Bad duration rejected
	if rec := serve(a, "POST", "/api/music/generate", `{"prompt":"jazz","duration":9999}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("bad duration status = %d, want 400", rec.Code)
	}
	// Remote musicGenUrl rejected
	if err := a.store.PutSettings([]byte(`{"musicGenUrl":"https://example.com"}`)); err != nil {
		t.Fatal(err)
	}
	if rec := serve(a, "POST", "/api/music/generate", `{"prompt":"jazz"}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("remote musicGenUrl status = %d, want 400: %s", rec.Code, rec.Body)
	}
	// Invalid URL scheme rejected on PUT /api/settings
	if rec := serve(a, "PUT", "/api/settings", `{"musicGenUrl":"file:///etc/passwd"}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("bad musicGenUrl setting status = %d, want 400", rec.Code)
	}
	// Remote audio_url returned by local music server rejected (SSRF protection)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		jsonOut(w, map[string]any{"status": "complete", "audio_url": "https://example.com/evil.flac"})
	}))
	defer srv.Close()
	if err := a.store.PutSettings([]byte(`{"musicGenUrl":"` + srv.URL + `"}`)); err != nil {
		t.Fatal(err)
	}
	rec := serve(a, "POST", "/api/music/generate", `{"prompt":"jazz"}`)
	if rec.Code != http.StatusBadGateway || !strings.Contains(rec.Body.String(), "non-local") {
		t.Fatalf("remote audio url fetch: status %d body %s", rec.Code, rec.Body)
	}
	// LAN mode pinning preserves saved musicGenUrl
	a.store.SetSettingsSanitizer(a.pinLANSettings)
	if err := a.store.PutSettings([]byte(`{"musicGenUrl":"http://127.0.0.1:9999"}`)); err != nil {
		t.Fatal(err)
	}
	if got := a.savedSetting("musicGenUrl"); got != srv.URL {
		t.Fatalf("LAN pinning failed: musicGenUrl = %q, want %q", got, srv.URL)
	}
}

func TestStorePersistsAndSearchesGeneratedMusic(t *testing.T) {
	st, err := NewStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	flacB64 := base64.StdEncoding.EncodeToString(testFLACBytes)
	chatJSON := `{
		"id": "muschat1",
		"title": "Beats",
		"model": "llama3.2",
		"provider": "ollama",
		"created": 1000,
		"updated": 2000,
		"messages": [
			{"id": "u1", "role": "user", "content": "/music ambient midnight cello"},
			{
				"id": "a1",
				"role": "assistant",
				"content": "",
				"provider": "local-music",
				"model": "ace-music-v1-flash",
				"musicGen": {"prompt": "ambient midnight cello", "duration": 30},
				"attachments": [{"kind": "audio", "name": "ambient-midnight-cello.flac", "size": 34, "mime": "audio/flac", "format": "flac"}],
				"audio": [{"format": "flac", "mime": "audio/flac", "data": "` + flacB64 + `"}]
			}
		]
	}`
	if err := st.Put("muschat1", []byte(chatJSON)); err != nil {
		t.Fatal(err)
	}
	got, err := st.Get("muschat1")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(got), flacB64) {
		t.Fatal("stored chat missing generated music base64 payload")
	}
	hits, err := st.Search("midnight cello", 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(hits) != 1 || hits[0].ID != "muschat1" || len(hits[0].Matches) < 2 {
		t.Fatalf("expected both user and assistant generated-music messages to match search, got %+v", hits)
	}
}
