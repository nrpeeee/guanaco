package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
	"time"
)

// openAIProvider talks the Chat Completions protocol. With compat=true it is a
// generic "OpenAI-compatible" endpoint (LM Studio, llama.cpp server, vLLM,
// OpenRouter, Groq, …) and only sends the most widely supported fields.
type openAIProvider struct {
	id     string
	base   string
	key    string
	compat bool
	local  bool
	llama  bool // llama.cpp server: also accepts top_k / repeat_penalty
}

// client is the HTTP client for this endpoint: one without a response-header
// timeout for a server on this machine or the LAN (see localAPIClient).
func (p *openAIProvider) client() *http.Client {
	if p.local {
		return localAPIClient
	}
	return cloudClient
}

func (p *openAIProvider) headers() map[string]string {
	h := map[string]string{"Accept": "text/event-stream"}
	if p.key != "" {
		h["Authorization"] = "Bearer " + p.key
	}
	return h
}

func (p *openAIProvider) Models(ctx context.Context) ([]ModelEntry, error) {
	var out struct {
		Data []struct {
			ID   string `json:"id"`
			Meta struct {
				NCtxTrain int `json:"n_ctx_train"`
			} `json:"meta"`
			Modalities *struct {
				Vision *bool `json:"vision"`
				Audio  *bool `json:"audio"`
			} `json:"modalities"`
		} `json:"data"`
	}
	if err := getJSONWith(ctx, p.client(), p.base+"/models", p.headers(), &out); err != nil {
		return nil, err
	}
	var ms []ModelEntry
	for _, m := range out.Data {
		id := m.ID
		if p.compat {
			// Embedding models can't chat, and ggml-vocab / mmproj GGUFs are auxiliary files
			// (vocabulary fixtures or multimodal projectors), not standalone runnable models.
			if l := strings.ToLower(id); strings.Contains(l, "embed") || strings.Contains(l, "ggml-vocab") || strings.HasPrefix(l, "mmproj-") || strings.Contains(l, "/mmproj-") {
				continue
			}
			entry := ModelEntry{Provider: p.id, ID: id, Name: id, Local: p.local, Context: m.Meta.NCtxTrain}
			if m.Modalities != nil {
				entry.Vision = m.Modalities.Vision
				entry.Audio = m.Modalities.Audio
			}
			if p.llama || p.local {
				if entry.Vision == nil {
					entry.Vision = boolp(isVisionModelName(id))
				}
				if entry.Audio == nil {
					entry.Audio = boolp(reAudioModelName.MatchString(id))
				}
			} else if entry.Audio == nil {
				entry.Audio = boolp(reAudioModelName.MatchString(id))
			}
			annotateModelEntry(&entry)
			ms = append(ms, entry)
			continue
		}
		if !reOpenAIChat.MatchString(id) || (reOpenAISkip.MatchString(id) && !reOpenAIAudioChat.MatchString(id)) {
			continue
		}
		reasoning := reOpenAIReasoning.MatchString(id)
		vision := strings.HasPrefix(id, "gpt-4o") || strings.HasPrefix(id, "gpt-4.1") || strings.HasPrefix(id, "gpt-5") || (reasoning && !strings.HasPrefix(id, "o1-mini") && !strings.HasPrefix(id, "o3-mini"))
		audio := reOpenAIAudioChat.MatchString(id)
		entry := ModelEntry{Provider: p.id, ID: id, Name: id, Vision: boolp(vision), Audio: boolp(audio), Thinking: boolp(reasoning)}
		annotateModelEntry(&entry)
		ms = append(ms, entry)
	}
	return ms, nil
}

// openAIBody builds the request; exported to tests via the function itself.
func (p *openAIProvider) body(cr *ChatRequest) map[string]any {
	type audioInput struct {
		Data   string `json:"data"`
		Format string `json:"format"`
	}
	type part struct {
		Type       string            `json:"type"`
		Text       string            `json:"text,omitempty"`
		ImageURL   map[string]string `json:"image_url,omitempty"`
		InputAudio *audioInput       `json:"input_audio,omitempty"`
	}
	msgs := make([]map[string]any, 0, len(cr.Messages))
	for _, m := range cr.Messages {
		if m.Role == "tool" {
			tm := map[string]any{"role": "tool", "tool_call_id": m.ToolCallID, "content": m.Content}
			if p.compat && m.Name != "" {
				tm["name"] = m.Name
			}
			msgs = append(msgs, tm)
			continue
		}
		if len(m.ToolCalls) > 0 {
			var tcs []map[string]any
			for _, tc := range m.ToolCalls {
				tcs = append(tcs, map[string]any{"id": tc.ID, "type": "function", "function": map[string]any{"name": tc.Name, "arguments": string(argsOrEmpty(tc.Args))}})
			}
			msgs = append(msgs, map[string]any{"role": "assistant", "content": m.Content, "tool_calls": tcs})
			continue
		}
		if (len(m.Images) == 0 && len(m.Audio) == 0) || m.Role != "user" {
			msgs = append(msgs, map[string]any{"role": m.Role, "content": m.Content})
			continue
		}
		parts := []part{}
		if m.Content != "" {
			parts = append(parts, part{Type: "text", Text: m.Content})
		}
		for _, im := range m.Images {
			parts = append(parts, part{Type: "image_url", ImageURL: map[string]string{"url": "data:" + im.MimeType() + ";base64," + im.Data}})
		}
		for _, au := range m.Audio {
			parts = append(parts, part{Type: "input_audio", InputAudio: &audioInput{Data: au.Data, Format: au.AudioFormat()}})
		}
		msgs = append(msgs, map[string]any{"role": m.Role, "content": parts})
	}
	b := map[string]any{"model": cr.Model, "messages": msgs, "stream": true}
	reasoning := !p.compat && reOpenAIReasoning.MatchString(cr.Model)
	pr := cr.Params
	if !reasoning { // o-series / gpt-5 reject sampling params
		if pr.Temperature != nil {
			b["temperature"] = *pr.Temperature
		}
		if pr.TopP != nil {
			b["top_p"] = *pr.TopP
		}
	}
	maxTok := pr.MaxTokens
	if reasoning && cr.Aux { // reasoning tokens count against the cap
		n := 2048
		maxTok = &n
	}
	if maxTok != nil && *maxTok > 0 {
		if p.compat {
			b["max_tokens"] = *maxTok
		} else {
			b["max_completion_tokens"] = *maxTok
		}
	}
	if pr.Seed != nil {
		b["seed"] = *pr.Seed
	}
	if p.llama {
		if pr.TopK != nil {
			b["top_k"] = *pr.TopK
		}
		if pr.RepeatPenalty != nil {
			b["repeat_penalty"] = *pr.RepeatPenalty
		}
		if cr.Think != nil && !*cr.Think { // thinking off (helper calls, the Think toggle): llama-server's jinja templates honor this
			b["chat_template_kwargs"] = map[string]any{"enable_thinking": false}
		}
	}
	if reasoning && cr.Think != nil {
		if *cr.Think {
			b["reasoning_effort"] = "high"
		} else {
			b["reasoning_effort"] = "low"
		}
	}
	// llama-server reports token counts only when asked, like OpenAI. Other
	// OpenAI-compatible servers are not sent it: some reject unknown fields.
	if !p.compat || p.llama {
		b["stream_options"] = map[string]bool{"include_usage": true}
	}
	if len(cr.Tools) > 0 {
		var tl []map[string]any
		for _, t := range cr.Tools {
			params := t.Schema
			if len(params) == 0 || string(params) == "null" {
				params = json.RawMessage(`{"type":"object","properties":{}}`)
			}
			tl = append(tl, map[string]any{"type": "function", "function": map[string]any{"name": t.Name, "description": t.Description, "parameters": params}})
		}
		b["tools"] = tl
		b["tool_choice"] = "auto"
	}
	if len(cr.JSONSchema) > 0 {
		b["response_format"] = openAIResponseFormat(cr.JSONSchema)
	}
	return b
}

func (p *openAIProvider) Stream(ctx context.Context, cr *ChatRequest, onDelta func(Delta)) (*Stats, error) {
	t := newTimer()
	resp, err := postJSONWith(ctx, p.client(), p.base+"/chat/completions", p.body(cr), p.headers())
	if err != nil {
		return nil, fmt.Errorf("cannot reach %s: %w", p.base, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return nil, apiError(resp)
	}
	st := &Stats{}
	var streamErr error
	type toolAcc struct {
		id, name string
		args     strings.Builder
	}
	acc := map[int]*toolAcc{}
	var order []int
	var ended bool        // the server said the reply is complete
	var serverTPS float64 // llama-server's own generation speed, tokens/s
	err = readSSE(resp.Body, func(_, data string) error {
		if data == "[DONE]" {
			ended = true
			return errStopSSE
		}
		var ch struct {
			Choices []struct {
				Delta struct {
					Content          string `json:"content"`
					ReasoningContent string `json:"reasoning_content"` // DeepSeek / vLLM
					Reasoning        string `json:"reasoning"`         // OpenRouter / LM Studio
					ToolCalls        []struct {
						Index    int    `json:"index"`
						ID       string `json:"id"`
						Function struct {
							Name      string `json:"name"`
							Arguments string `json:"arguments"`
						} `json:"function"`
					} `json:"tool_calls"`
				} `json:"delta"`
				FinishReason *string `json:"finish_reason"`
			} `json:"choices"`
			Usage *struct {
				Prompt     int `json:"prompt_tokens"`
				Completion int `json:"completion_tokens"`
			} `json:"usage"`
			Error *struct {
				Message string `json:"message"`
			} `json:"error"`
			// llama-server's own measurements, on its last chunk.
			Timings *struct {
				PredictedN         int     `json:"predicted_n"`
				PredictedPerSecond float64 `json:"predicted_per_second"`
			} `json:"timings"`
		}
		if json.Unmarshal([]byte(data), &ch) != nil {
			return nil
		}
		if ch.Error != nil {
			streamErr = fmt.Errorf("%s", ch.Error.Message)
			return errStopSSE
		}
		for _, c := range ch.Choices {
			for _, tc := range c.Delta.ToolCalls { // arguments arrive in fragments, keyed by index
				t.tick()
				a := acc[tc.Index]
				if a == nil {
					a = &toolAcc{}
					acc[tc.Index] = a
					order = append(order, tc.Index)
				}
				if tc.ID != "" {
					a.id = tc.ID
				}
				if tc.Function.Name != "" {
					a.name = tc.Function.Name
				}
				a.args.WriteString(tc.Function.Arguments)
			}
			// Some gateways fill both fields with the same text: take one.
			th := c.Delta.ReasoningContent
			if th == "" {
				th = c.Delta.Reasoning
			}
			if c.Delta.Content != "" || th != "" {
				t.tick()
				onDelta(Delta{Content: c.Delta.Content, Thinking: th})
			}
			if c.FinishReason != nil && *c.FinishReason != "" {
				st.DoneReason, ended = *c.FinishReason, true
			}
		}
		if ch.Usage != nil {
			st.InputTokens, st.OutputTokens = ch.Usage.Prompt, ch.Usage.Completion
		}
		if ch.Timings != nil {
			serverTPS = ch.Timings.PredictedPerSecond
			if st.OutputTokens == 0 {
				st.OutputTokens = ch.Timings.PredictedN
			}
		}
		return nil
	})
	if streamErr != nil {
		return nil, streamErr
	}
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, fmt.Errorf("stream interrupted: %w", err)
	}
	// A reply that was cut off may hold half of a tool call: that must not run.
	if len(order) > 0 && ended {
		var tcs []ToolCall
		for i, idx := range order {
			a := acc[idx]
			id := a.id
			if id == "" {
				id = fmt.Sprintf("call_%s_%d", randID(), i+1)
			}
			args := json.RawMessage(strings.TrimSpace(a.args.String()))
			if !json.Valid(args) {
				args = json.RawMessage("{}")
			}
			tcs = append(tcs, ToolCall{ID: id, Name: a.name, Args: argsOrEmpty(args)})
		}
		onDelta(Delta{ToolCalls: tcs})
	}
	if ended {
		switch st.DoneReason {
		case "length", "max_tokens", "model_length":
			st.DoneReason = "length"
		default:
			st.DoneReason = "stop"
		}
	}
	t.finish(st)
	if serverTPS > 0 { // measured by the server itself: excludes network and prompt time
		st.TPS = serverTPS
	}
	return st, nil
}

func (p *openAIProvider) Embed(ctx context.Context, model string, in []string) ([][]float32, error) {
	// The client for local servers has no timeout of its own, and a stalled
	// one must not hang indexing.
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	bb, _ := json.Marshal(map[string]any{"model": model, "input": in})
	req, err := http.NewRequestWithContext(ctx, "POST", p.base+"/embeddings", bytes.NewReader(bb))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	if p.key != "" {
		req.Header.Set("Authorization", "Bearer "+p.key)
	}
	resp, err := p.client().Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return nil, apiError(resp)
	}
	var out struct {
		Data []struct {
			Index     int       `json:"index"`
			Embedding []float32 `json:"embedding"`
		} `json:"data"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 256<<20)).Decode(&out); err != nil {
		return nil, err
	}
	if len(out.Data) != len(in) {
		return nil, fmt.Errorf("embedding model returned %d vectors for %d inputs", len(out.Data), len(in))
	}
	sort.Slice(out.Data, func(i, j int) bool { return out.Data[i].Index < out.Data[j].Index })
	res := make([][]float32, len(out.Data))
	for i, d := range out.Data {
		res[i] = d.Embedding
	}
	return res, nil
}

// GenerateImage invokes a local OpenAI-compatible image server (sd-server,
// Forge, SwarmUI, …) via POST /v1/images/generations, accepting b64_json or
// local image URLs.
func (p *openAIProvider) GenerateImage(ctx context.Context, ir *ImageGenRequest) (*ImageGenResult, error) {
	if !p.local {
		return nil, errors.New("image generation is only supported for local servers")
	}
	n := ir.N
	if n <= 0 {
		n = 1
	}
	body := map[string]any{
		"prompt":          ir.Prompt,
		"n":               n,
		"response_format": "b64_json",
	}
	if model := strings.TrimSpace(ir.Model); model != "" {
		body["model"] = model
	}
	if ir.Size != "" {
		body["size"] = ir.Size
	} else if ir.Width > 0 && ir.Height > 0 {
		body["size"] = fmt.Sprintf("%dx%d", ir.Width, ir.Height)
	}
	if ir.Steps > 0 {
		body["steps"] = ir.Steps
	}
	if neg := strings.TrimSpace(ir.NegativePrompt); neg != "" {
		body["negative_prompt"] = neg
	}
	if ir.Seed != nil {
		body["seed"] = *ir.Seed
	}
	hdr := map[string]string{"Accept": "application/json"}
	if p.key != "" {
		hdr["Authorization"] = "Bearer " + p.key
	}
	target := openAIImagesTarget(p.base)
	started := time.Now()
	resp, err := postJSONWith(ctx, p.client(), target, body, hdr)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, fmt.Errorf("cannot reach image server at %s: %w", p.base, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, apiError(resp)
	}
	var out struct {
		Data []struct {
			B64JSON string `json:"b64_json"`
			URL     string `json:"url"`
		} `json:"data"`
		Images []string `json:"images"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 128<<20)).Decode(&out); err != nil {
		return nil, fmt.Errorf("unexpected response from image server: %w", err)
	}
	var imgs []Image
	for _, item := range out.Data {
		switch {
		case strings.TrimSpace(item.B64JSON) != "":
			im, err := normalizeBase64Image(item.B64JSON)
			if err != nil {
				return nil, fmt.Errorf("invalid image data from server: %w", err)
			}
			imgs = append(imgs, im)
		case strings.TrimSpace(item.URL) != "":
			im, err := fetchLocalImage(ctx, p.base, item.URL, p.key)
			if err != nil {
				return nil, err
			}
			imgs = append(imgs, im)
		}
	}
	if len(imgs) == 0 && len(out.Images) > 0 {
		for _, raw := range out.Images {
			im, err := normalizeBase64Image(raw)
			if err != nil {
				return nil, fmt.Errorf("invalid image data from server: %w", err)
			}
			imgs = append(imgs, im)
		}
	}
	if len(imgs) == 0 {
		return nil, errors.New("image server returned no images")
	}
	return &ImageGenResult{
		Images:  imgs,
		Model:   strings.TrimSpace(ir.Model),
		TotalMs: time.Since(started).Milliseconds(),
	}, nil
}
