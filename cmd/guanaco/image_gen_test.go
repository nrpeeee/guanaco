package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// Minimal valid 1x1 PNG bytes for testing MIME sniffing and base64 round-trips.
var testPNGBytes = []byte{
	0x89, 0x50, 0x4E, 0x47, 0x0D, 0x0A, 0x1A, 0x0A,
	0x00, 0x00, 0x00, 0x0D, 0x49, 0x48, 0x44, 0x52,
	0x00, 0x00, 0x00, 0x01, 0x00, 0x00, 0x00, 0x01,
	0x08, 0x06, 0x00, 0x00, 0x00, 0x1F, 0x15, 0xC4,
	0x89, 0x00, 0x00, 0x00, 0x0A, 0x49, 0x44, 0x41,
	0x54, 0x78, 0x9C, 0x63, 0x00, 0x01, 0x00, 0x00,
	0x05, 0x00, 0x01, 0x0D, 0x0A, 0x2D, 0xB4, 0x00,
	0x00, 0x00, 0x00, 0x49, 0x45, 0x4E, 0x44, 0xAE,
	0x42, 0x60, 0x82,
}

func newImageTestApp(t *testing.T, ollamaURL string) *App {
	t.Helper()
	dir := t.TempDir()
	st, err := NewStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	creds, err := NewCredStore(dir, dir)
	if err != nil {
		t.Fatal(err)
	}
	oll := NewOllamaRef(ollamaURL)
	reg, err := NewRegistry(dir, oll, creds, false, false)
	if err != nil {
		t.Fatal(err)
	}
	return &App{store: st, creds: creds, oll: oll, reg: reg}
}

func TestOllamaImageGenerationEndpoint(t *testing.T) {
	pngB64 := base64.StdEncoding.EncodeToString(testPNGBytes)
	var gotReq map[string]any

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/generate" {
			http.NotFound(w, r)
			return
		}
		if err := json.NewDecoder(r.Body).Decode(&gotReq); err != nil {
			t.Errorf("decode request: %v", err)
		}
		jsonOut(w, map[string]any{
			"images":         []string{pngB64},
			"total_duration": int64(2_500_000_000),
			"load_duration":  int64(300_000_000),
			"done":           true,
		})
	}))
	defer srv.Close()

	a := newImageTestApp(t, srv.URL)
	rec := serve(a, "POST", "/api/images/generate", `{"provider":"ollama","model":"x/flux2-klein","prompt":"a red fox","size":"768x512","steps":12,"seed":42}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d: %s", rec.Code, rec.Body)
	}
	if gotReq["stream"] != false {
		t.Fatalf("ollama stream = %v, want false", gotReq["stream"])
	}
	if gotReq["model"] != "x/flux2-klein" || gotReq["prompt"] != "a red fox" {
		t.Fatalf("unexpected ollama payload: %+v", gotReq)
	}
	if gotReq["width"] != float64(768) || gotReq["height"] != float64(512) || gotReq["steps"] != float64(12) {
		t.Fatalf("unexpected dimensions/steps: %+v", gotReq)
	}

	var resp struct {
		Images   []Image `json:"images"`
		Provider string  `json:"provider"`
		Model    string  `json:"model"`
		Size     string  `json:"size"`
		Steps    int     `json:"steps"`
		TotalMs  int64   `json:"total_ms"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if len(resp.Images) != 1 || resp.Images[0].Mime != "image/png" || resp.Images[0].Data != pngB64 {
		t.Fatalf("unexpected images response: %+v", resp.Images)
	}
	if resp.Provider != "ollama" || resp.Model != "x/flux2-klein" || resp.Size != "768x512" || resp.Steps != 12 || resp.TotalMs != 2500 {
		t.Fatalf("unexpected metadata: %+v", resp)
	}
}

func TestOllamaModelsAutoDetectImageCapable(t *testing.T) {
	clearOllamaCaps()
	defer clearOllamaCaps()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/tags":
			jsonOut(w, map[string]any{
				"models": []map[string]any{
					{"name": "x/flux2-klein:latest", "size": 1234},
					{"name": "llava:latest", "size": 2345},
					{"name": "llama3.2:latest", "size": 3456},
				},
			})
		case "/api/show":
			var in struct {
				Model string `json:"model"`
			}
			_ = json.NewDecoder(r.Body).Decode(&in)
			switch in.Model {
			case "x/flux2-klein:latest":
				jsonOut(w, map[string]any{"capabilities": []string{"image"}})
			case "llava:latest":
				jsonOut(w, map[string]any{"capabilities": []string{"completion", "vision"}})
			default:
				jsonOut(w, map[string]any{"capabilities": []string{"completion"}})
			}
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	p := &ollamaProvider{id: "ollama", base: srv.URL}
	models, err := p.Models(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	byID := map[string]ModelEntry{}
	for _, m := range models {
		byID[m.ID] = m
	}
	if byID["x/flux2-klein:latest"].ImageGen == nil || !*byID["x/flux2-klein:latest"].ImageGen {
		t.Fatalf("expected x/flux2-klein to have ImageGen=true, got %+v", byID["x/flux2-klein:latest"])
	}
	if byID["llava:latest"].ImageGen != nil && *byID["llava:latest"].ImageGen {
		t.Fatalf("vision model llava must not be marked ImageGen")
	}
	if byID["llama3.2:latest"].ImageGen != nil && *byID["llama3.2:latest"].ImageGen {
		t.Fatalf("chat model llama3.2 must not be marked ImageGen")
	}
}

func TestOpenAICompatImageGenB64AndURL(t *testing.T) {
	pngB64 := base64.StdEncoding.EncodeToString(testPNGBytes)
	var gotPath string
	var gotBody map[string]any
	mode := "b64"

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/images/generations":
			gotPath = r.URL.Path
			_ = json.NewDecoder(r.Body).Decode(&gotBody)
			if mode == "b64" {
				jsonOut(w, map[string]any{
					"data": []map[string]any{{"b64_json": pngB64}},
				})
			} else {
				jsonOut(w, map[string]any{
					"data": []map[string]any{{"url": "/outputs/gen.png"}},
				})
			}
		case "/outputs/gen.png":
			w.Header().Set("Content-Type", "image/png")
			w.Write(testPNGBytes)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	a := newImageTestApp(t, "http://127.0.0.1:11434")
	// Save imageGenUrl without /v1 to verify normalization.
	if err := a.store.PutSettings([]byte(`{"imageGenUrl":"` + srv.URL + `","imageGenModel":"sdxl"}`)); err != nil {
		t.Fatal(err)
	}

	// 1. b64_json mode
	rec := serve(a, "POST", "/api/images/generate", `{"provider":"local-image","prompt":"mountain sunrise","size":"512x512","steps":20}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("b64 status %d: %s", rec.Code, rec.Body)
	}
	if gotPath != "/v1/images/generations" {
		t.Fatalf("target path = %q, want /v1/images/generations", gotPath)
	}
	if gotBody["model"] != "sdxl" || gotBody["size"] != "512x512" || gotBody["steps"] != float64(20) {
		t.Fatalf("unexpected openai image body: %+v", gotBody)
	}
	var resp struct {
		Images []Image `json:"images"`
		Model  string  `json:"model"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if len(resp.Images) != 1 || resp.Images[0].Mime != "image/png" || resp.Images[0].Data != pngB64 {
		t.Fatalf("b64 images = %+v", resp.Images)
	}

	// 2. relative URL mode
	mode = "url"
	rec = serve(a, "POST", "/api/images/generate", `{"provider":"local-image","prompt":"ocean waves"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("url status %d: %s", rec.Code, rec.Body)
	}
	resp = struct {
		Images []Image `json:"images"`
		Model  string  `json:"model"`
	}{}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if len(resp.Images) != 1 || resp.Images[0].Mime != "image/png" || resp.Images[0].Data != pngB64 {
		t.Fatalf("url images = %+v", resp.Images)
	}

	// 3. Registered custom local openai-compatible provider
	c, err := a.reg.Add(ProviderConfig{Kind: "openai-compatible", Name: "Forge", BaseURL: srv.URL + "/v1", Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	mode = "b64"
	rec = serve(a, "POST", "/api/images/generate", `{"provider":"`+c.ID+`","model":"flux-schnell","prompt":"forest"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("custom provider status %d: %s", rec.Code, rec.Body)
	}
}

func TestImageGenRejectsRemoteAndInvalidRequests(t *testing.T) {
	a := newImageTestApp(t, "http://127.0.0.1:11434")

	// Empty prompt
	if rec := serve(a, "POST", "/api/images/generate", `{"provider":"ollama","model":"x/flux","prompt":"   "}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("empty prompt status = %d, want 400", rec.Code)
	}
	// Bad size
	if rec := serve(a, "POST", "/api/images/generate", `{"provider":"ollama","model":"x/flux","prompt":"cat","size":"huge"}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("bad size status = %d, want 400", rec.Code)
	}
	// Non-local imageGenUrl rejected
	if err := a.store.PutSettings([]byte(`{"imageGenUrl":"https://example.com/v1"}`)); err != nil {
		t.Fatal(err)
	}
	if rec := serve(a, "POST", "/api/images/generate", `{"provider":"local-image","prompt":"cat"}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("remote imageGenUrl status = %d, want 400: %s", rec.Code, rec.Body)
	}
	// Invalid URL scheme in settings rejected
	if rec := serve(a, "PUT", "/api/settings", `{"imageGenUrl":"file:///etc/passwd"}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("bad imageGenUrl setting status = %d, want 400", rec.Code)
	}
	// Remote image URL returned by local image server rejected (SSRF protection)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		jsonOut(w, map[string]any{"data": []map[string]any{{"url": "https://example.com/evil.png"}}})
	}))
	defer srv.Close()
	if err := a.store.PutSettings([]byte(`{"imageGenUrl":"` + srv.URL + `"}`)); err != nil {
		t.Fatal(err)
	}
	rec := serve(a, "POST", "/api/images/generate", `{"provider":"local-image","prompt":"cat"}`)
	if rec.Code != http.StatusBadGateway || !strings.Contains(rec.Body.String(), "non-local") {
		t.Fatalf("remote image url fetch: status %d body %s", rec.Code, rec.Body)
	}
}

func TestStorePersistsAndSearchesGeneratedImages(t *testing.T) {
	st, err := NewStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	pngB64 := base64.StdEncoding.EncodeToString(testPNGBytes)
	chatJSON := `{
		"id": "imgchat1",
		"title": "Art",
		"model": "x/flux2-klein",
		"provider": "ollama",
		"created": 1000,
		"updated": 2000,
		"messages": [
			{"id": "u1", "role": "user", "content": "/image neon cyberpunk owl"},
			{
				"id": "a1",
				"role": "assistant",
				"content": "",
				"provider": "ollama",
				"model": "x/flux2-klein",
				"imageGen": {"prompt": "neon cyberpunk owl", "size": "1024x1024", "steps": 20},
				"attachments": [{"kind": "image", "name": "neon-cyberpunk-owl.png", "size": 67, "mime": "image/png"}],
				"images": ["` + pngB64 + `"]
			}
		]
	}`
	if err := st.Put("imgchat1", []byte(chatJSON)); err != nil {
		t.Fatal(err)
	}
	got, err := st.Get("imgchat1")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(got), pngB64) {
		t.Fatal("stored chat missing generated image base64 payload")
	}
	hits, err := st.Search("cyberpunk owl", 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(hits) != 1 || hits[0].ID != "imgchat1" || len(hits[0].Matches) < 2 {
		t.Fatalf("expected both user and assistant generated-image message to match search, got %+v", hits)
	}
}
