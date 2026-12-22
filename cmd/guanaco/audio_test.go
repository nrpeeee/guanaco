package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
)

func TestAudioFormatAndMime(t *testing.T) {
	wavHeader := base64.StdEncoding.EncodeToString([]byte("RIFF\x24\x00\x00\x00WAVEfmt "))
	cases := []struct {
		in         Audio
		wantFormat string
		wantMime   string
	}{
		{Audio{Format: "mp3", Data: "AAAA"}, "mp3", "audio/mpeg"},
		{Audio{Format: "wav", Data: "AAAA"}, "wav", "audio/wav"},
		{Audio{Mime: "audio/x-wav", Data: "AAAA"}, "wav", "audio/wav"},
		{Audio{Mime: "audio/mpeg", Data: "AAAA"}, "mp3", "audio/mpeg"},
		{Audio{Data: wavHeader}, "wav", "audio/wav"},
		{Audio{Data: "SUQz"}, "mp3", "audio/mpeg"},
	}
	for _, tc := range cases {
		if got := tc.in.AudioFormat(); got != tc.wantFormat {
			t.Errorf("AudioFormat(%+v) = %q, want %q", tc.in, got, tc.wantFormat)
		}
		if got := tc.in.MimeType(); got != tc.wantMime {
			t.Errorf("MimeType(%+v) = %q, want %q", tc.in, got, tc.wantMime)
		}
	}
}

func TestOpenAIProviderInputAudio(t *testing.T) {
	p := &openAIProvider{id: "openai"}
	body := p.body(&ChatRequest{
		Model: "gpt-4o-audio-preview",
		Messages: []Message{{
			Role:    "user",
			Content: "Transcribe this",
			Audio: []Audio{
				{Format: "mp3", Data: "bXAzZGF0YQ=="},
				{Mime: "audio/wav", Data: "d2F2ZGF0YQ=="},
			},
		}},
	})
	b, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	var decoded struct {
		Messages []struct {
			Role    string `json:"role"`
			Content []struct {
				Type       string `json:"type"`
				Text       string `json:"text"`
				InputAudio *struct {
					Data   string `json:"data"`
					Format string `json:"format"`
				} `json:"input_audio"`
			} `json:"content"`
		} `json:"messages"`
	}
	if err := json.Unmarshal(b, &decoded); err != nil {
		t.Fatal(err)
	}
	if len(decoded.Messages) != 1 || len(decoded.Messages[0].Content) != 3 {
		t.Fatalf("unexpected content parts: %s", b)
	}
	parts := decoded.Messages[0].Content
	if parts[0].Type != "text" || parts[0].Text != "Transcribe this" {
		t.Fatalf("part 0 = %+v", parts[0])
	}
	if parts[1].Type != "input_audio" || parts[1].InputAudio == nil || parts[1].InputAudio.Format != "mp3" || parts[1].InputAudio.Data != "bXAzZGF0YQ==" {
		t.Fatalf("part 1 = %+v", parts[1])
	}
	if parts[2].Type != "input_audio" || parts[2].InputAudio == nil || parts[2].InputAudio.Format != "wav" || parts[2].InputAudio.Data != "d2F2ZGF0YQ==" {
		t.Fatalf("part 2 = %+v", parts[2])
	}
}

func TestGeminiProviderInlineAudio(t *testing.T) {
	p := &geminiProvider{id: "gemini"}
	body := p.body(&ChatRequest{
		Model: "gemini-2.5-flash",
		Messages: []Message{{
			Role:    "user",
			Content: "Listen",
			Audio:   []Audio{{Format: "wav", Data: "d2F2ZGF0YQ=="}},
		}},
	})
	b, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	var decoded struct {
		Contents []struct {
			Parts []struct {
				Text       string `json:"text"`
				InlineData *struct {
					MimeType string `json:"mime_type"`
					Data     string `json:"data"`
				} `json:"inline_data"`
			} `json:"parts"`
		} `json:"contents"`
	}
	if err := json.Unmarshal(b, &decoded); err != nil {
		t.Fatal(err)
	}
	if len(decoded.Contents) != 1 || len(decoded.Contents[0].Parts) != 2 {
		t.Fatalf("unexpected gemini contents: %s", b)
	}
	part := decoded.Contents[0].Parts[1]
	if part.InlineData == nil || part.InlineData.MimeType != "audio/wav" || part.InlineData.Data != "d2F2ZGF0YQ==" {
		t.Fatalf("unexpected inline_data: %+v", part.InlineData)
	}
}

func TestOllamaProviderAudioPayload(t *testing.T) {
	var gotAudio []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Messages []struct {
				Audio []string `json:"audio"`
			} `json:"messages"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Errorf("decode ollama req: %v", err)
		}
		if len(req.Messages) > 0 {
			gotAudio = req.Messages[0].Audio
		}
		w.Header().Set("Content-Type", "application/x-ndjson")
		w.Write([]byte(`{"message":{"content":"heard it"},"done":true,"done_reason":"stop"}` + "\n"))
	}))
	defer srv.Close()

	p := &ollamaProvider{id: "ollama", base: srv.URL}
	_, err := p.Stream(context.Background(), &ChatRequest{
		Model: "gemma3n",
		Messages: []Message{{
			Role:    "user",
			Content: "What is this sound?",
			Audio:   []Audio{{Format: "mp3", Data: "bXAzZGF0YQ=="}},
		}},
	}, func(Delta) {})
	if err != nil {
		t.Fatal(err)
	}
	if len(gotAudio) != 1 || gotAudio[0] != "bXAzZGF0YQ==" {
		t.Fatalf("ollama audio = %v, want [bXAzZGF0YQ==]", gotAudio)
	}
}

func TestNativeAudioSinglePickAllowedFolderWalkExcluded(t *testing.T) {
	dir := t.TempDir()
	mp3 := filepath.Join(dir, "clip.mp3")
	wav := filepath.Join(dir, "voice.wav")
	txt := filepath.Join(dir, "notes.txt")
	if err := os.WriteFile(mp3, []byte("ID3\x03\x00\x00\x00\x00\x00\x00"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(wav, []byte("RIFF\x24\x00\x00\x00WAVEfmt "), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(txt, []byte("hello world"), 0644); err != nil {
		t.Fatal(err)
	}

	// Single file picks must allow .mp3 and .wav.
	picked := registerPickedEntries([]string{mp3, wav})
	if len(picked) != 2 {
		t.Fatalf("single pick audio count = %d, want 2", len(picked))
	}
	if picked[0].Name != "clip.mp3" || picked[1].Name != "voice.wav" {
		t.Fatalf("unexpected picked names: %+v", picked)
	}

	// Bulk folder walks must exclude .mp3 and .wav while keeping text files.
	walked := walkDirForPicked(dir)
	if len(walked) != 1 || walked[0].Name != "notes.txt" {
		t.Fatalf("walkDirForPicked = %+v, want only notes.txt", walked)
	}
}
