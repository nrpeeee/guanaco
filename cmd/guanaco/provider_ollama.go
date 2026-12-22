package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"
)

// ollamaProvider keeps everything Ollama-specific: native options (top_k,
// repeat_penalty, num_ctx…), keep_alive, think, and Ollama's own timing stats.
type ollamaProvider struct {
	id   string
	base string
}

type ollamaModelMeta struct {
	caps     []string
	imageGen bool
	remote   bool // runs on another host (ollama.com); this Ollama only passes requests on
}

var (
	ollamaCapsMu sync.Mutex
	ollamaCaps   = map[string]ollamaModelMeta{}
)

func isOllamaImageGen(caps []string, family string, families []string, arch string) bool {
	hasCompletion := false
	for _, c := range caps {
		switch strings.ToLower(strings.TrimSpace(c)) {
		case "image", "image_generation", "image-generation", "generate_image", "diffusion":
			return true
		case "completion":
			hasCompletion = true
		}
	}
	if hasCompletion {
		return false
	}
	isDiffusionName := func(s string) bool {
		s = strings.ToLower(strings.TrimSpace(s))
		switch s {
		case "flux", "flux2", "zimage", "z-image", "sd", "sdxl", "sd3", "stable-diffusion", "diffusion", "lumina", "pixart", "auraflow", "qwen-image", "imagen":
			return true
		}
		return strings.Contains(s, "diffusion") || strings.HasPrefix(s, "flux") || strings.HasPrefix(s, "zimage") || strings.HasPrefix(s, "z-image")
	}
	if isDiffusionName(family) || isDiffusionName(arch) {
		return true
	}
	for _, f := range families {
		if isDiffusionName(f) {
			return true
		}
	}
	return false
}

func (p *ollamaProvider) modelMeta(ctx context.Context, model string) (ollamaModelMeta, bool) {
	ollamaCapsMu.Lock()
	meta, ok := ollamaCaps[p.base+"|"+model]
	ollamaCapsMu.Unlock()
	if ok {
		return meta, true
	}
	bb, _ := json.Marshal(map[string]string{"model": model})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.base+"/api/show", bytes.NewReader(bb))
	if err != nil {
		return ollamaModelMeta{}, false
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := ollamaClient.Do(req)
	if err != nil {
		return ollamaModelMeta{}, false
	}
	defer resp.Body.Close()
	var s struct {
		Capabilities []string `json:"capabilities"`
		Details      struct {
			Family   string   `json:"family"`
			Families []string `json:"families"`
		} `json:"details"`
		ModelInfo  map[string]any `json:"model_info"`
		RemoteHost string         `json:"remote_host"`
	}
	// Only a good answer is remembered: a 500 while the model loads, or a 404
	// before it is pulled, must not switch thinking off until restart.
	if resp.StatusCode != http.StatusOK || json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&s) != nil {
		return ollamaModelMeta{}, false
	}
	arch, _ := s.ModelInfo["general.architecture"].(string)
	meta = ollamaModelMeta{
		caps:     s.Capabilities,
		imageGen: isOllamaImageGen(s.Capabilities, s.Details.Family, s.Details.Families, arch),
		remote:   s.RemoteHost != "",
	}
	ollamaCapsMu.Lock()
	ollamaCaps[p.base+"|"+model] = meta
	ollamaCapsMu.Unlock()
	return meta, true
}

func (p *ollamaProvider) capabilities(ctx context.Context, model string) []string {
	meta, ok := p.modelMeta(ctx, model)
	if !ok {
		return nil
	}
	return meta.caps
}

// clearOllamaCaps forgets cached capabilities (after a pull or delete the
// answer for that model may change).
func clearOllamaCaps() {
	ollamaCapsMu.Lock()
	ollamaCaps = map[string]ollamaModelMeta{}
	ollamaCapsMu.Unlock()
}

func has(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

func (p *ollamaProvider) Models(ctx context.Context) ([]ModelEntry, error) {
	var tags struct {
		Models []struct {
			Name    string          `json:"name"`
			Size    int64           `json:"size"`
			Details json.RawMessage `json:"details"`
		} `json:"models"`
	}
	req, err := http.NewRequestWithContext(ctx, "GET", p.base+"/api/tags", nil)
	if err != nil {
		return nil, fmt.Errorf("invalid Ollama URL: %w", err)
	}
	resp, err := ollamaClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("cannot reach Ollama at %s", p.base)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return nil, fmt.Errorf("%s", ollamaError(resp))
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 32<<20)).Decode(&tags); err != nil {
		return nil, err
	}
	out := make([]ModelEntry, len(tags.Models))
	for i, m := range tags.Models {
		out[i] = ModelEntry{Provider: p.id, ID: m.Name, Name: m.Name, Local: !isOllamaCloudName(m.Name), Size: m.Size, Details: m.Details}
	}
	// Probe cached /api/show metadata concurrently so image-capable Ollama models
	// are auto-detected in the catalog without slowing down listing.
	if len(out) > 0 && len(out) <= 64 {
		showCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
		defer cancel()
		sem := make(chan struct{}, 6)
		var wg sync.WaitGroup
		for i := range out {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				select {
				case sem <- struct{}{}:
					defer func() { <-sem }()
				case <-showCtx.Done():
					return
				}
				if meta, ok := p.modelMeta(showCtx, out[idx].ID); ok {
					if meta.remote {
						out[idx].Local = false
					}
					if meta.imageGen {
						out[idx].ImageGen = boolp(true)
					} else {
						out[idx].Vision = boolp(has(meta.caps, "vision"))
						out[idx].Audio = boolp(has(meta.caps, "audio") || reAudioModelName.MatchString(out[idx].ID))
					}
					if has(meta.caps, "thinking") {
						out[idx].Thinking = boolp(true)
					}
					return
				}
				// Fallback to /api/tags details when /api/show is unavailable.
				var d struct {
					Family   string   `json:"family"`
					Families []string `json:"families"`
				}
				if len(out[idx].Details) > 0 && json.Unmarshal(out[idx].Details, &d) == nil {
					if isOllamaImageGen(nil, d.Family, d.Families, "") {
						out[idx].ImageGen = boolp(true)
					}
				}
			}(i)
		}
		wg.Wait()
	}
	for i := range out {
		annotateModelEntry(&out[i])
	}
	return out, nil
}

func (p *ollamaProvider) Stream(ctx context.Context, cr *ChatRequest, onDelta func(Delta)) (*Stats, error) {
	type ofn struct {
		Name      string          `json:"name"`
		Arguments json.RawMessage `json:"arguments"`
	}
	type otc struct {
		Function ofn `json:"function"`
	}
	type omsg struct {
		Role      string   `json:"role"`
		Content   string   `json:"content"`
		Images    []string `json:"images,omitempty"`
		Audio     []string `json:"audio,omitempty"`
		ToolCalls []otc    `json:"tool_calls,omitempty"`
		ToolName  string   `json:"tool_name,omitempty"`
	}
	msgs := make([]omsg, 0, len(cr.Messages))
	for _, m := range cr.Messages {
		o := omsg{Role: m.Role, Content: m.Content}
		for _, tc := range m.ToolCalls {
			o.ToolCalls = append(o.ToolCalls, otc{Function: ofn{Name: tc.Name, Arguments: argsOrEmpty(tc.Args)}})
		}
		if m.Role == "tool" {
			o.ToolName = m.Name
		}
		for _, im := range m.Images {
			o.Images = append(o.Images, im.Data)
		}
		for _, au := range m.Audio {
			o.Audio = append(o.Audio, au.Data)
		}
		msgs = append(msgs, o)
	}
	opts := map[string]any{}
	pr := cr.Params
	if pr.Temperature != nil {
		opts["temperature"] = *pr.Temperature
	}
	if pr.TopP != nil {
		opts["top_p"] = *pr.TopP
	}
	if pr.TopK != nil {
		opts["top_k"] = *pr.TopK
	}
	if pr.RepeatPenalty != nil {
		opts["repeat_penalty"] = *pr.RepeatPenalty
	}
	if pr.NumCtx != nil && *pr.NumCtx > 0 {
		opts["num_ctx"] = *pr.NumCtx
	}
	if pr.MaxTokens != nil {
		opts["num_predict"] = *pr.MaxTokens
	} else if !cr.Aux {
		// Explicit unlimited output so a model's Modelfile default (often 128–2048)
		// cannot cut off normal or thinking replies mid-sentence.
		opts["num_predict"] = -1
	}
	if pr.Seed != nil {
		opts["seed"] = *pr.Seed
	}
	body := map[string]any{"model": cr.Model, "messages": msgs, "stream": true}
	if len(opts) > 0 {
		body["options"] = opts
	}
	if cr.Think != nil {
		// Sending think to a model without the capability is an error in Ollama;
		// "off" for a non-thinking model is simply a no-op, so skip it.
		if *cr.Think || has(p.capabilities(ctx, cr.Model), "thinking") {
			body["think"] = *cr.Think
		}
	}
	if cr.KeepAlive != "" {
		body["keep_alive"] = cr.KeepAlive
	}
	if len(cr.Tools) > 0 {
		var tl []map[string]any
		for _, t := range cr.Tools {
			tl = append(tl, map[string]any{"type": "function", "function": map[string]any{"name": t.Name, "description": t.Description, "parameters": t.Schema}})
		}
		body["tools"] = tl
	}
	if len(cr.JSONSchema) > 0 {
		body["format"] = ollamaSchemaFormat(cr.JSONSchema)
	}
	bb, _ := json.Marshal(body)
	req, err := http.NewRequestWithContext(ctx, "POST", p.base+"/api/chat", bytes.NewReader(bb))
	if err != nil {
		return nil, fmt.Errorf("invalid Ollama URL: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := ollamaClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("cannot reach Ollama at %s", p.base)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return nil, fmt.Errorf("%s", ollamaError(resp))
	}
	toolSeq := 0
	sc := bufio.NewScanner(resp.Body)
	sc.Buffer(make([]byte, 1<<20), 16<<20)
	for sc.Scan() {
		var ch struct {
			Message struct {
				Content   string `json:"content"`
				Thinking  string `json:"thinking"`
				ToolCalls []struct {
					Function struct {
						Name      string          `json:"name"`
						Arguments json.RawMessage `json:"arguments"`
					} `json:"function"`
				} `json:"tool_calls"`
			} `json:"message"`
			Done            bool   `json:"done"`
			DoneReason      string `json:"done_reason"`
			Error           string `json:"error"`
			TotalDuration   int64  `json:"total_duration"`
			LoadDuration    int64  `json:"load_duration"`
			PromptEvalCount int    `json:"prompt_eval_count"`
			EvalCount       int    `json:"eval_count"`
			EvalDuration    int64  `json:"eval_duration"`
		}
		if json.Unmarshal(sc.Bytes(), &ch) != nil {
			continue
		}
		if ch.Error != "" {
			return nil, fmt.Errorf("%s", ch.Error)
		}
		if ch.Message.Content != "" || ch.Message.Thinking != "" {
			onDelta(Delta{Content: ch.Message.Content, Thinking: ch.Message.Thinking})
		}
		if len(ch.Message.ToolCalls) > 0 {
			var tcs []ToolCall
			for _, tc := range ch.Message.ToolCalls {
				toolSeq++
				tcs = append(tcs, ToolCall{ID: fmt.Sprintf("call_%s_%d", randID(), toolSeq), Name: tc.Function.Name, Args: argsOrEmpty(tc.Function.Arguments)})
			}
			onDelta(Delta{ToolCalls: tcs})
		}
		if ch.Done {
			s := &Stats{InputTokens: ch.PromptEvalCount, OutputTokens: ch.EvalCount, TotalMs: ch.TotalDuration / 1e6, LoadMs: ch.LoadDuration / 1e6, DoneReason: ch.DoneReason}
			if s.DoneReason == "" {
				s.DoneReason = "stop" // older versions don't say
			}
			if ch.EvalDuration > 0 {
				s.TPS = float64(ch.EvalCount) / (float64(ch.EvalDuration) / 1e9)
			}
			return s, nil
		}
	}
	if err := sc.Err(); err != nil && ctx.Err() == nil {
		return nil, fmt.Errorf("stream interrupted: %w", err)
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	return &Stats{}, nil // no "done": the reply was cut off (see Stats.DoneReason)
}

func (p *ollamaProvider) Embed(ctx context.Context, model string, in []string) ([][]float32, error) {
	bb, _ := json.Marshal(map[string]any{"model": model, "input": in, "truncate": true})
	req, err := http.NewRequestWithContext(ctx, "POST", p.base+"/api/embed", bytes.NewReader(bb))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := ollamaClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return nil, errors.New(ollamaError(resp))
	}
	var out struct {
		Embeddings [][]float32 `json:"embeddings"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 256<<20)).Decode(&out); err != nil {
		return nil, err
	}
	if len(out.Embeddings) != len(in) {
		return nil, fmt.Errorf("embedding model returned %d vectors for %d inputs", len(out.Embeddings), len(in))
	}
	return out.Embeddings, nil
}

// GenerateImage invokes an Ollama local image model via POST /api/generate with
// "stream": false and parses the returned base64 "images" array (or "image" field).
func (p *ollamaProvider) GenerateImage(ctx context.Context, ir *ImageGenRequest) (*ImageGenResult, error) {
	if strings.TrimSpace(ir.Model) == "" {
		return nil, errors.New("no image model selected")
	}
	body := map[string]any{
		"model":  ir.Model,
		"prompt": ir.Prompt,
		"stream": false,
	}
	if ir.Width > 0 {
		body["width"] = ir.Width
	}
	if ir.Height > 0 {
		body["height"] = ir.Height
	}
	if ir.Steps > 0 {
		body["steps"] = ir.Steps
	}
	if strings.TrimSpace(ir.NegativePrompt) != "" {
		body["negative_prompt"] = strings.TrimSpace(ir.NegativePrompt)
	}
	if ir.Seed != nil {
		body["options"] = map[string]any{"seed": *ir.Seed}
	}
	bb, err := json.Marshal(body)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.base+"/api/generate", bytes.NewReader(bb))
	if err != nil {
		return nil, fmt.Errorf("invalid Ollama URL: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	started := time.Now()
	resp, err := ollamaClient.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, fmt.Errorf("cannot reach Ollama at %s", p.base)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, errors.New(ollamaError(resp))
	}
	var out struct {
		Images        []string `json:"images"`
		Image         string   `json:"image"`
		Error         string   `json:"error"`
		TotalDuration int64    `json:"total_duration"`
		LoadDuration  int64    `json:"load_duration"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 128<<20)).Decode(&out); err != nil {
		return nil, fmt.Errorf("unexpected response from Ollama: %w", err)
	}
	if out.Error != "" {
		return nil, errors.New(out.Error)
	}
	rawList := out.Images
	if len(rawList) == 0 && strings.TrimSpace(out.Image) != "" {
		rawList = []string{out.Image}
	}
	imgs := make([]Image, 0, len(rawList))
	for _, raw := range rawList {
		im, err := normalizeBase64Image(raw)
		if err != nil {
			return nil, fmt.Errorf("invalid image returned by Ollama: %w", err)
		}
		imgs = append(imgs, im)
	}
	if len(imgs) == 0 {
		return nil, errors.New("Ollama returned no images — make sure this model supports image generation")
	}
	totalMs := out.TotalDuration / 1e6
	if totalMs <= 0 {
		totalMs = time.Since(started).Milliseconds()
	}
	return &ImageGenResult{
		Images:  imgs,
		Model:   ir.Model,
		TotalMs: totalMs,
		LoadMs:  out.LoadDuration / 1e6,
	}, nil
}
