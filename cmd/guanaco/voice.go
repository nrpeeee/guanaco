package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// Dictation through a LOCAL speech-to-text server (whisper.cpp's server or any
// OpenAI-compatible /audio/transcriptions endpoint). The browser sends 16 kHz
// mono WAV here and we forward it; the target must be on this machine or LAN so
// audio can never be sent to a remote service by accident.

// requireLocalURL checks a speech-to-text URL up front, for a clear error
// message. It is not the security boundary: localHTTPClient re-checks the
// address of every actual connection, so a name that is rebound after this
// check still can't be reached.
func requireLocalURL(raw string) (*url.URL, error) {
	if err := validBaseURL(raw); err != nil || raw == "" {
		if err == nil {
			err = errors.New("no speech-to-text URL set")
		}
		return nil, err
	}
	u, _ := url.Parse(raw)
	if !hostIsLocal(u.Hostname()) {
		return nil, errors.New("speech-to-text must run on this computer or your local network")
	}
	return u, nil
}

const maxAudioBytes = 48 << 20

// transcribe: POST /api/transcribe?style=inference|openai&model=…&lang=…  body = audio/wav
//
// The server's address always comes from the saved "whisperUrl" setting, never
// from the request. The audio is streamed through to the speech server without
// being copied: only the small multipart header and footer are built here.
func (a *App) transcribe(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	raw := a.savedSetting("whisperUrl")
	if raw == "" {
		raw = "http://127.0.0.1:8081" // the UI's default
	}
	base, err := requireLocalURL(raw)
	if err != nil {
		jsonErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if r.ContentLength > maxAudioBytes {
		jsonErr(w, http.StatusRequestEntityTooLarge, "request body is too large")
		return
	}
	body := http.MaxBytesReader(w, r.Body, maxAudioBytes)
	br := bufio.NewReaderSize(body, 64<<10)
	head, err := br.Peek(64)
	if err != nil && !errors.Is(err, io.EOF) {
		bodyReadError(w, err)
		return
	}
	if len(head) < 64 {
		jsonErr(w, http.StatusBadRequest, "no audio received")
		return
	}
	// With a known length the audio streams straight through; otherwise
	// (chunked upload) read it once so the upstream request has a length too.
	var audio io.Reader = br
	audioLen := r.ContentLength
	if audioLen <= 0 || audioLen > maxAudioBytes {
		b, err := io.ReadAll(br)
		if err != nil {
			bodyReadError(w, err)
			return
		}
		audio, audioLen = bytes.NewReader(b), int64(len(b))
	}

	target := strings.TrimRight(base.String(), "/")
	fields := [][2]string{}
	if q.Get("style") == "openai" {
		if strings.HasSuffix(target, "/v1") {
			target += "/audio/transcriptions"
		} else {
			target += "/v1/audio/transcriptions"
		}
		model := q.Get("model")
		if model == "" {
			model = "whisper-1"
		}
		fields = append(fields, [2]string{"model", model}, [2]string{"response_format", "json"})
	} else {
		if !strings.HasSuffix(target, "/inference") {
			target += "/inference"
		}
		fields = append(fields, [2]string{"response_format", "json"}, [2]string{"temperature", "0.0"})
	}
	if lang := strings.TrimSpace(q.Get("lang")); lang != "" && len(lang) <= 12 {
		fields = append(fields, [2]string{"language", lang})
	}

	// Multipart framing: fields first, then the file part's header, [audio], footer.
	var framing bytes.Buffer
	mw := multipart.NewWriter(&framing)
	for _, f := range fields {
		if err := mw.WriteField(f[0], f[1]); err != nil {
			jsonErr(w, http.StatusBadRequest, "could not build the request: "+err.Error())
			return
		}
	}
	if _, err := mw.CreateFormFile("file", "audio.wav"); err != nil {
		jsonErr(w, http.StatusBadRequest, "could not build the request: "+err.Error())
		return
	}
	headLen := framing.Len()
	if err := mw.Close(); err != nil {
		jsonErr(w, http.StatusBadRequest, "could not build the request: "+err.Error())
		return
	}
	head, foot := framing.Bytes()[:headLen], framing.Bytes()[headLen:]

	ctx, cancel := context.WithTimeout(r.Context(), 3*time.Minute)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, target, io.MultiReader(bytes.NewReader(head), audio, bytes.NewReader(foot)))
	if err != nil {
		jsonErr(w, http.StatusBadRequest, "could not build the request: "+err.Error())
		return
	}
	req.ContentLength = int64(len(head)) + audioLen + int64(len(foot))
	req.Header.Set("Content-Type", mw.FormDataContentType())
	resp, err := localHTTPClient.Do(req)
	if err != nil {
		if r.Context().Err() != nil {
			return
		}
		jsonErr(w, http.StatusBadGateway, "can't reach the speech-to-text server: "+err.Error())
		return
	}
	defer resp.Body.Close()
	rb, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode != http.StatusOK {
		jsonErr(w, http.StatusBadGateway, fmt.Sprintf("speech-to-text server returned %d: %s", resp.StatusCode, truncateRunes(strings.TrimSpace(string(rb)), 200)))
		return
	}
	var out struct {
		Text string `json:"text"`
	}
	if err := json.Unmarshal(rb, &out); err != nil {
		jsonErr(w, http.StatusBadGateway, "unexpected reply from the speech-to-text server")
		return
	}
	jsonOut(w, map[string]string{"text": strings.TrimSpace(out.Text)})
}

func requireLocalServiceURL(raw, label string) (*url.URL, error) {
	if err := validBaseURL(raw); err != nil || raw == "" {
		if err == nil {
			err = fmt.Errorf("no %s URL set", label)
		}
		return nil, err
	}
	u, _ := url.Parse(raw)
	if !hostIsLocal(u.Hostname()) {
		return nil, fmt.Errorf("%s must run on this computer or your local network", label)
	}
	return u, nil
}

func ttsTarget(base *url.URL, suffix string) string {
	t := strings.TrimRight(base.String(), "/")
	if strings.HasSuffix(t, "/v1") {
		return t + "/audio/" + suffix
	}
	return t + "/v1/audio/" + suffix
}

func (a *App) savedTTSBase() (*url.URL, error) {
	raw := a.savedSetting("ttsUrl")
	if raw == "" {
		raw = "http://127.0.0.1:8880"
	}
	return requireLocalServiceURL(raw, "text-to-speech")
}

// ttsVoices: GET /api/tts/voices — lists voices from the saved local TTS server.
func (a *App) ttsVoices(w http.ResponseWriter, r *http.Request) {
	base, err := a.savedTTSBase()
	if err != nil {
		jsonErr(w, http.StatusBadRequest, err.Error())
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, ttsTarget(base, "voices"), nil)
	if err != nil {
		jsonErr(w, http.StatusBadRequest, "could not build request: "+err.Error())
		return
	}
	resp, err := localHTTPClient.Do(req)
	if err != nil {
		if r.Context().Err() != nil {
			return
		}
		jsonErr(w, http.StatusBadGateway, "can't reach the text-to-speech server: "+err.Error())
		return
	}
	defer resp.Body.Close()
	rb, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode != http.StatusOK {
		jsonErr(w, http.StatusBadGateway, fmt.Sprintf("text-to-speech server returned %d: %s", resp.StatusCode, truncateRunes(strings.TrimSpace(string(rb)), 200)))
		return
	}
	var parsed struct {
		Voices []any `json:"voices"`
	}
	if err := json.Unmarshal(rb, &parsed); err != nil {
		jsonErr(w, http.StatusBadGateway, "unexpected reply from the text-to-speech server")
		return
	}
	out := make([]string, 0, len(parsed.Voices))
	for _, v := range parsed.Voices {
		switch x := v.(type) {
		case string:
			if x != "" {
				out = append(out, x)
			}
		case map[string]any:
			if id, ok := x["id"].(string); ok && id != "" {
				out = append(out, id)
			}
		}
	}
	jsonOut(w, map[string]any{"voices": out})
}

// ttsSpeak: POST /api/tts — proxies OpenAI-compatible /v1/audio/speech to the saved local server.
func (a *App) ttsSpeak(w http.ResponseWriter, r *http.Request) {
	base, err := a.savedTTSBase()
	if err != nil {
		jsonErr(w, http.StatusBadRequest, err.Error())
		return
	}
	var in struct {
		Input string  `json:"input"`
		Voice string  `json:"voice"`
		Model string  `json:"model"`
		Speed float64 `json:"speed"`
	}
	if !decodeJSON(w, r, 64<<10, &in) {
		return
	}
	in.Input = strings.TrimSpace(in.Input)
	if in.Input == "" {
		jsonErr(w, http.StatusBadRequest, "no text provided")
		return
	}
	if in.Model == "" {
		in.Model = "kokoro"
	}
	if in.Voice == "" {
		in.Voice = "af_heart"
	}
	if in.Speed <= 0 {
		in.Speed = 1
	}
	payload, _ := json.Marshal(map[string]any{
		"model":           in.Model,
		"input":           in.Input,
		"voice":           in.Voice,
		"response_format": "mp3",
		"speed":           in.Speed,
	})
	ctx, cancel := context.WithTimeout(r.Context(), 60*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, ttsTarget(base, "speech"), bytes.NewReader(payload))
	if err != nil {
		jsonErr(w, http.StatusBadRequest, "could not build request: "+err.Error())
		return
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := localHTTPClient.Do(req)
	if err != nil {
		if r.Context().Err() != nil {
			return
		}
		jsonErr(w, http.StatusBadGateway, "can't reach the text-to-speech server: "+err.Error())
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		rb, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
		jsonErr(w, http.StatusBadGateway, fmt.Sprintf("text-to-speech server returned %d: %s", resp.StatusCode, truncateRunes(strings.TrimSpace(string(rb)), 200)))
		return
	}
	ct := resp.Header.Get("Content-Type")
	if ct == "" {
		ct = "audio/mpeg"
	}
	w.Header().Set("Content-Type", ct)
	io.Copy(w, io.LimitReader(resp.Body, 16<<20))
}