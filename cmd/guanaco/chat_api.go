package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"
)

type chatReq struct {
	Provider   string          `json:"provider"`
	Model      string          `json:"model"`
	System     string          `json:"system,omitempty"`
	Messages   []Message       `json:"messages"`
	Params     GenParams       `json:"params"`
	Think      *bool           `json:"think,omitempty"`
	KeepAlive  string          `json:"keep_alive,omitempty"`
	Search     *searchOpts     `json:"search,omitempty"`
	RAG        *ragOpts        `json:"rag,omitempty"`
	Tools      bool            `json:"tools,omitempty"`
	JSONSchema json.RawMessage `json:"json_schema,omitempty"`
}

type ragOpts struct {
	Enabled    bool     `json:"enabled"`
	K          int      `json:"k,omitempty"`
	AllowCloud bool     `json:"allow_cloud,omitempty"` // user opted in to sending excerpts to a cloud chat model
	DocIDs     []string `json:"doc_ids,omitempty"`     // optional per-chat document IDs; empty uses globally enabled docs
}

type searchOpts struct {
	Enabled  bool   `json:"enabled"`
	Query    string `json:"query,omitempty"`
	Results  int    `json:"results,omitempty"`
	Engine   string `json:"engine,omitempty"` // "duckduckgo" | "searxng"
	SearxURL string `json:"searx_url,omitempty"`
	Rewrite  bool   `json:"rewrite,omitempty"` // ask the model for a search query first
}

// doneInterrupted is the done_reason of a reply whose stream ended before the
// provider said it was complete.
const doneInterrupted = "interrupted"

// providerID defaults to Ollama for requests from older clients. That is the
// ONLY default: anything named explicitly must resolve exactly or fail.
func providerID(id string) string {
	if id == "" {
		return "ollama"
	}
	return id
}

// Events streamed to the browser as NDJSON (unchanged across providers):
//
//	{"t":"status","c":"Searching the web…"}
//	{"t":"sources","sources":[...]}
//	{"t":"docs","docs":[...],"skipped":"reason"}
//	{"t":"tool_calls","calls":[{id,ns,server,tool,args,read_only,known}],"replace_content":"text"}
//	    replace_content, when present, replaces the reply's text so far: the
//	    calls were written into it as JSON and have been taken out.
//	{"t":"delta","c":"text","th":"thinking text"}
//	{"t":"done","stats":{...}}
//	{"t":"error","c":"message"}
func (a *App) chat(w http.ResponseWriter, r *http.Request) {
	var cr chatReq
	if !decodeJSON(w, r, 64<<20, &cr) { // 413 when over the limit, instead of a confusing parse error
		return
	}
	flusher, _ := w.(http.Flusher)
	w.Header().Set("Content-Type", "application/x-ndjson")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("X-Accel-Buffering", "no")
	enc := json.NewEncoder(w)
	emit := func(v any) {
		enc.Encode(v)
		if flusher != nil {
			flusher.Flush()
		}
	}

	// Narrowed to the model: documents and tools depend on where it runs.
	prov, cfg, err := a.reg.GetModel(r.Context(), providerID(cr.Provider), cr.Model)
	if err != nil {
		emit(map[string]any{"t": "error", "c": err.Error()})
		return
	}
	if strings.TrimSpace(cr.Model) == "" {
		emit(map[string]any{"t": "error", "c": "no model selected"})
		return
	}
	if isMusicGenModelName(cr.Model) {
		emit(map[string]any{"t": "error", "c": cr.Model + " is a music generation model and cannot answer text chat — use /music <prompt> instead"})
		return
	}
	if isImageGenModelName(cr.Model) {
		emit(map[string]any{"t": "error", "c": cr.Model + " is an image generation model and cannot answer text chat — use /image <prompt> instead"})
		return
	}
	if !has(cfg.spec().Params, "keep_alive") {
		cr.KeepAlive = ""
	}
	cr.Params = filterParams(cr.Params, cfg.spec().Params)
	schema, err := validateJSONSchema(cr.JSONSchema)
	if err != nil {
		emit(map[string]any{"t": "error", "c": err.Error()})
		return
	}

	msgs := sliceFromCompacted(cr.Messages)
	msgs = a.applySystemPrompt(msgs, cr.System, providerID(cr.Provider), cr.Model)
	msgs = a.enrichWithRAG(r.Context(), emit, cfg, cr.RAG, msgs)
	msgs, searchStatus := a.enrichWithSearch(r.Context(), emit, prov, &cr, msgs)
	defs, toolMap, note, ok := a.resolveMCPTools(r.Context(), emit, cfg, cr.Tools)
	if !ok {
		return
	}
	msgs = withSystemNote(msgs, note)
	mcpDefs, plainMsgs := len(defs), msgs
	mediaDefs, mediaTools, mediaNote := a.resolveMediaTools(cfg, len(schema) > 0)
	for _, md := range mediaDefs {
		if _, exists := toolMap[md.Name]; !exists {
			defs = append(defs, md)
			toolMap[md.Name] = mediaTools[md.Name]
		}
	}
	msgs = withSystemNote(msgs, mediaNote)
	emit(map[string]any{"t": "status", "c": searchStatus})
	req := &ChatRequest{Model: cr.Model, Messages: msgs, Params: cr.Params, Think: cr.Think, KeepAlive: cr.KeepAlive, Tools: defs, JSONSchema: schema}
	asked := time.Now()
	var ttft time.Duration // until the model's first output, thinking included
	emitCalls := func(tcs []ToolCall, replaceContent *string) {
		calls := make([]map[string]any, 0, len(tcs))
		for _, tc := range tcs {
			ns, t, ok := resolveTool(tc.Name, toolMap)
			calls = append(calls, map[string]any{
				"id": tc.ID, "ns": ns, "server": t.Server, "tool": t.Name,
				"args": normalizeToolArgs(tc.Args), "read_only": t.ReadOnly, "known": ok,
			})
		}
		ev := map[string]any{"t": "tool_calls", "calls": calls}
		if replaceContent != nil {
			ev["replace_content"] = *replaceContent
		}
		emit(ev)
	}

	const (
		maxBuiltinToolRounds = 4
		maxMediaCalls        = 8 // per request: each one is a GPU job, and a model can get stuck repeating itself
	)
	var finalStats *Stats
	hadPriorContent := false
	priorText := "" // the reply's text from earlier rounds, as the browser has it
	// replyText is the whole reply so far when this round's text is s.
	replyText := func(s string) string {
		if s != "" && hadPriorContent {
			s = "\n\n" + s
		}
		return priorText + s
	}
	mediaRun := 0
	for round := 0; round < maxBuiltinToolRounds; round++ {
		var fullText strings.Builder // the reply's text, for finding tool calls written into it
		var roundCalls []ToolCall
		needSep := hadPriorContent
		st, err := prov.Stream(r.Context(), req, func(d Delta) {
			if ttft == 0 {
				ttft = max(time.Since(asked), 1)
			}
			if len(d.ToolCalls) > 0 {
				roundCalls = append(roundCalls, d.ToolCalls...)
			}
			if len(defs) > 0 && fullText.Len() < 1<<20 {
				fullText.WriteString(d.Content)
			}
			if d.Content != "" || d.Thinking != "" {
				content := d.Content
				if needSep && content != "" {
					content = "\n\n" + content
					needSep = false
				}
				emit(map[string]any{"t": "delta", "c": content, "th": d.Thinking})
			}
		})
		// The media tools are offered without the user asking for tools, so a model
		// or server that can't take tools must still be able to chat.
		if err != nil && round == 0 && ttft == 0 && mcpDefs == 0 && len(defs) > 0 && r.Context().Err() == nil && strings.Contains(strings.ToLower(err.Error()), "tool") {
			defs, toolMap = nil, map[string]mcpTool{}
			msgs = plainMsgs
			req.Tools, req.Messages = nil, msgs
			round--
			continue
		}
		if err != nil {
			if r.Context().Err() == nil {
				emit(map[string]any{"t": "error", "c": err.Error()})
			}
			return
		}
		if r.Context().Err() != nil {
			return
		}
		// Every provider says how a reply ended. Without that the connection was closed early, which must
		// not look like a finished answer.
		if st.DoneReason == "" {
			if ttft == 0 {
				emit(map[string]any{"t": "error", "c": "The model server closed the connection without answering."})
				return
			}
			st.DoneReason = doneInterrupted
		}
		finalStats = st

		// Some local models write their tool calls into the text as JSON instead of
		// using the API's tool calling. Take them out of the text and run them.
		var replaceContent *string // this round's text only: see replyText
		if len(roundCalls) == 0 && len(defs) > 0 {
			think, text := splitLeadingThink(fullText.String())
			if tcs, cleaned := extractTextToolCalls(text, toolMap); len(tcs) > 0 {
				cleaned = think + cleaned
				roundCalls = tcs
				replaceContent = &cleaned
			}
		}
		if len(roundCalls) == 0 {
			break
		}

		var mediaCalls, externalCalls []ToolCall
		for i, tc := range roundCalls {
			if tc.ID == "" {
				tc.ID = fmt.Sprintf("call_%s_%d_%d", randID(), round+1, i+1)
			}
			ns, t, ok := resolveTool(tc.Name, toolMap)
			if ok && t.Server == builtinMediaServer {
				tc.Name = ns
				tc.Args = normalizeToolArgs(tc.Args)
				mediaCalls = append(mediaCalls, tc)
			} else {
				externalCalls = append(externalCalls, tc)
			}
		}
		if len(mediaCalls) == 0 {
			if replaceContent != nil {
				whole := replyText(*replaceContent)
				replaceContent = &whole
			}
			emitCalls(externalCalls, replaceContent)
			break
		}

		assistantText := fullText.String()
		if replaceContent != nil {
			assistantText = *replaceContent
			emit(map[string]any{"t": "replace_content", "c": replyText(assistantText)})
		}
		priorText = replyText(assistantText)
		if strings.TrimSpace(assistantText) != "" {
			hadPriorContent = true
		}

		if len(mediaCalls) > maxMediaCalls+1 { // one over, to tell the model about the limit
			mediaCalls = mediaCalls[:maxMediaCalls+1]
		}
		msgs = append(msgs, Message{Role: "assistant", Content: assistantText, ToolCalls: mediaCalls})
		for _, tc := range mediaCalls {
			toolOut := `{"ok":false,"error":"not run: the limit of image and music generations for one reply is reached"}`
			if mediaRun < maxMediaCalls {
				mediaRun++
				toolOut = a.execMediaToolCall(r.Context(), emit, tc)
			}
			msgs = append(msgs, Message{Role: "tool", ToolCallID: tc.ID, Name: tc.Name, Content: toolOut})
		}
		if len(externalCalls) > 0 {
			emitCalls(externalCalls, nil)
			break
		}
		if r.Context().Err() != nil {
			return
		}
		emit(map[string]any{"t": "status", "c": ""})
		req.Messages = msgs
	}
	st := finalStats
	if st == nil {
		st = &Stats{DoneReason: "stop"}
	}
	stats := map[string]any{
		"ttft_ms":    ttft.Milliseconds(),
		"eval_count": st.OutputTokens, "prompt_eval_count": st.InputTokens,
		"tps": st.TPS, "total_ms": st.TotalMs, "load_ms": st.LoadMs,
		"done_reason": st.DoneReason, "provider": cfg.ID, "local": cfg.isLocal(),
	}
	// The context size llama-server runs this model with, for the "ctx used /
	// max" gauge Ollama replies have. The model has just answered, so it is
	// loaded and asking costs nothing.
	if cfg.Kind == "llamacpp" && cfg.isLocal() {
		cctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
		if n := llamaCtxMax(cctx, llamaRoot(cfg.base()), cr.Model); n > 0 {
			stats["ctx_max"] = n
		}
		cancel()
	}
	emit(map[string]any{"t": "done", "stats": stats})
}

// splitLeadingThink separates a <think>…</think> block at the start of a reply
// (models that write their reasoning into the text) from the rest.
func splitLeadingThink(s string) (think, rest string) {
	t := strings.TrimLeft(s, " \t\r\n")
	if !strings.HasPrefix(t, "<think>") {
		return "", s
	}
	i := strings.Index(t, "</think>")
	if i < 0 {
		return "", s
	}
	i += len("</think>")
	return s[:len(s)-len(t)+i] + "\n\n", t[i:]
}

// resolveTool matches exact "server__tool" first, then falls back to a unique
// bare tool name (e.g. "run_code") or mangled separator ("sandbox.run_code").
func resolveTool(name string, toolMap map[string]mcpTool) (string, mcpTool, bool) {
	if t, ok := toolMap[name]; ok {
		return name, t, true
	}
	bare := name
	if i := strings.LastIndexAny(bare, ".:/"); i >= 0 {
		bare = bare[i+1:]
	}
	if i := strings.LastIndex(bare, "__"); i >= 0 {
		bare = bare[i+2:]
	}
	if bare == "" {
		return name, mcpTool{}, false
	}
	var hitNS string
	var hitTool mcpTool
	matches := 0
	for ns, t := range toolMap {
		if strings.EqualFold(t.Name, bare) || strings.EqualFold(ns, name) {
			hitNS, hitTool = ns, t
			matches++
		}
	}
	if matches == 1 {
		return hitNS, hitTool, true
	}
	return name, mcpTool{}, false
}

// normalizeToolArgs unwraps double-encoded JSON string arguments into an object.
func normalizeToolArgs(raw json.RawMessage) json.RawMessage {
	raw = argsOrEmpty(raw)
	if len(raw) > 0 && raw[0] == '"' {
		var s string
		if json.Unmarshal(raw, &s) == nil {
			s = strings.TrimSpace(s)
			if json.Valid([]byte(s)) && strings.HasPrefix(s, "{") {
				return json.RawMessage(s)
			}
		}
	}
	return raw
}

var (
	reToolCallTag   = regexp.MustCompile(`(?s)<tool_call>\s*(.*?)\s*</tool_call>`)
	reToolCallFence = regexp.MustCompile("(?s)```(?:json)?\\s*(\\{.*?\\}|\\[.*?\\])\\s*```")
)

// extractTextToolCalls parses tool calls that a local model printed as JSON in
// content. Returns the extracted calls and the remaining prose (if any).
func extractTextToolCalls(text string, toolMap map[string]mcpTool) ([]ToolCall, string) {
	type rawCall struct {
		Name       string          `json:"name"`
		Tool       string          `json:"tool"`
		Arguments  json.RawMessage `json:"arguments"`
		Parameters json.RawMessage `json:"parameters"`
		Args       json.RawMessage `json:"args"`
	}
	parseChunk := func(s string) ([]ToolCall, bool) {
		s = strings.TrimSpace(s)
		var raws []rawCall
		if strings.HasPrefix(s, "[") {
			if json.Unmarshal([]byte(s), &raws) != nil {
				return nil, false
			}
		} else if strings.HasPrefix(s, "{") {
			var one rawCall
			if json.Unmarshal([]byte(s), &one) != nil {
				return nil, false
			}
			raws = []rawCall{one}
		} else {
			return nil, false
		}
		var out []ToolCall
		for i, rc := range raws {
			n := rc.Name
			if n == "" {
				n = rc.Tool
			}
			ns, _, ok := resolveTool(n, toolMap)
			if !ok {
				return nil, false
			}
			args := rc.Arguments
			if len(args) == 0 {
				args = rc.Parameters
			}
			if len(args) == 0 {
				args = rc.Args
			}
			out = append(out, ToolCall{
				ID:   fmt.Sprintf("call_%s_%d", randID(), i+1),
				Name: ns,
				Args: normalizeToolArgs(args),
			})
		}
		return out, len(out) > 0
	}

	var found []ToolCall
	strip := func(re *regexp.Regexp, src string) string {
		return re.ReplaceAllStringFunc(src, func(m string) string {
			sub := re.FindStringSubmatch(m)
			if len(sub) > 1 {
				if tcs, ok := parseChunk(sub[1]); ok {
					found = append(found, tcs...)
					return ""
				}
			}
			return m
		})
	}

	rest := strip(reToolCallTag, text)
	rest = strip(reToolCallFence, rest)
	if len(found) > 0 {
		return found, strings.TrimSpace(rest)
	}
	// Bare JSON object/array as the whole reply
	if tcs, ok := parseChunk(text); ok {
		return tcs, ""
	}
	return nil, text
}

const compactedSummaryPrefix = "[Compacted summary of earlier conversation]\n\n"

// sliceFromCompacted keeps any system messages and slices conversation turns
// from the latest compacted summary node onward so summarized turns are never
// forwarded to the model.
func sliceFromCompacted(msgs []Message) []Message {
	compactIdx := -1
	for i := len(msgs) - 1; i >= 0; i-- {
		if msgs[i].Role == "assistant" && strings.HasPrefix(msgs[i].Content, compactedSummaryPrefix) {
			compactIdx = i
			break
		}
	}
	if compactIdx <= 0 {
		return msgs
	}
	out := make([]Message, 0, len(msgs)-compactIdx+1)
	for _, m := range msgs[:compactIdx] {
		if m.Role == "system" {
			out = append(out, m)
		}
	}
	out = append(out, msgs[compactIdx:]...)
	return out
}

// hasSystemMessage reports whether msgs already includes a non-empty system message.
func hasSystemMessage(msgs []Message) bool {
	for _, m := range msgs {
		if m.Role == "system" && strings.TrimSpace(m.Content) != "" {
			return true
		}
	}
	return false
}

// savedSystemPrompt resolves any configured per-model or default system prompt
// from settings.json.
func (a *App) savedSystemPrompt(provider, model string) string {
	if a.store == nil {
		return ""
	}
	if raw := a.store.Setting("modelSystems"); len(raw) > 0 {
		var byModel map[string]string
		if json.Unmarshal(raw, &byModel) == nil {
			for _, k := range []string{provider + "|" + model, model} {
				if s := strings.TrimSpace(byModel[k]); s != "" {
					return s
				}
			}
		}
	}
	if s := a.savedSetting("system"); s != "" {
		return s
	}
	if pid := a.savedSetting("presetId"); pid != "" && pid != "default" && pid != "custom" {
		if raw := a.store.Setting("presets"); len(raw) > 0 {
			var presets []struct {
				ID     string `json:"id"`
				Prompt string `json:"prompt"`
			}
			if json.Unmarshal(raw, &presets) == nil {
				for _, p := range presets {
					if p.ID == pid {
						return strings.TrimSpace(p.Prompt)
					}
				}
			}
		}
	}
	return ""
}

// applySystemPrompt injects the effective system prompt (request-level System or
// saved default/model setting) at the start of msgs when no system message is
// already present.
func (a *App) applySystemPrompt(msgs []Message, explicit, provider, model string) []Message {
	if hasSystemMessage(msgs) {
		return msgs
	}
	sys := strings.TrimSpace(explicit)
	if sys == "" {
		sys = a.savedSystemPrompt(provider, model)
	}
	if sys == "" {
		return msgs
	}
	out := make([]Message, 0, len(msgs)+1)
	out = append(out, Message{Role: "system", Content: sys})
	out = append(out, msgs...)
	return out
}

// insertBeforeLast returns a copy of msgs with m placed just before the final
// message (the user's question), so context comes first without mutating msgs.
func insertBeforeLast(msgs []Message, m Message) []Message {
	if len(msgs) == 0 {
		return []Message{m}
	}
	return slices.Insert(slices.Clone(msgs), len(msgs)-1, m)
}

// enrichWithRAG adds retrieved document excerpts as a system message. Excerpts
// only go to local models unless the user opted in to sending them to the cloud.
func (a *App) enrichWithRAG(ctx context.Context, emit func(any), cfg ProviderConfig, opts *ragOpts, msgs []Message) []Message {
	if opts == nil || !opts.Enabled || len(msgs) == 0 || msgs[len(msgs)-1].Role != "user" {
		return msgs
	}
	if !cfg.isLocal() && !opts.AllowCloud {
		emit(map[string]any{"t": "docs", "docs": []ragHit{}, "skipped": "Documents were not used: " + cfg.Name + " is a cloud model and sending document excerpts there is off (Preferences → Documents)."})
		return msgs
	}
	q := truncateRunes(strings.TrimSpace(msgs[len(msgs)-1].Content), 1000)
	if q == "" || len(a.rag.List()) == 0 {
		return msgs
	}
	emit(map[string]any{"t": "status", "c": "Searching your documents…"})
	k := opts.K
	if k <= 0 || k > 12 {
		k = 5
	}
	hits, notes := a.ragSearch(ctx, q, k, opts.DocIDs)
	ev := map[string]any{"t": "docs", "docs": hits}
	if len(hits) == 0 && len(notes) > 0 {
		ev["skipped"] = "Documents were not used: " + notes[0]
	}
	emit(ev)
	if len(hits) == 0 {
		return msgs
	}
	return insertBeforeLast(msgs, Message{Role: "system", Content: buildRagContext(hits)})
}

// enrichWithSearch runs a web search and adds the pages as a system message.
// The SearXNG URL always comes from the saved settings: honoring one sent with
// the request would let any caller aim the server at internal addresses (SSRF).
func (a *App) enrichWithSearch(ctx context.Context, emit func(any), prov Provider, cr *chatReq, msgs []Message) ([]Message, string) {
	s := cr.Search
	if s == nil {
		return msgs, ""
	}
	s.SearxURL = a.savedSetting("searxUrl") // see lan.go
	if !s.Enabled || len(msgs) == 0 || msgs[len(msgs)-1].Role != "user" {
		return msgs, ""
	}
	q := strings.TrimSpace(s.Query)
	if q == "" && s.Rewrite {
		emit(map[string]any{"t": "status", "c": "Writing search query…"})
		q = a.rewriteQuery(ctx, prov, cr.Model, msgs)
	}
	if q == "" {
		q = msgs[len(msgs)-1].Content
	}
	q = truncateRunes(strings.TrimSpace(q), 300)
	emit(map[string]any{"t": "status", "c": "Searching the web for “" + truncateRunes(q, 80) + "”"})
	n := s.Results
	if n <= 0 || n > 8 {
		n = 4
	}
	results, err := webSearch(ctx, q, n, s.Engine, s.SearxURL)
	if err != nil {
		msg := "Search failed: " + err.Error()
		emit(map[string]any{"t": "status", "c": msg})
		return msgs, msg
	}
	if len(results) == 0 {
		msg := "No search results"
		emit(map[string]any{"t": "status", "c": msg})
		return msgs, msg
	}
	emit(map[string]any{"t": "status", "c": fmt.Sprintf("Reading %d pages…", len(results))})
	fetchPages(ctx, results)
	slim := make([]SearchResult, len(results))
	for i, r := range results {
		slim[i] = SearchResult{Title: r.Title, URL: r.URL, Snippet: r.Snippet}
	}
	emit(map[string]any{"t": "sources", "query": q, "sources": slim})
	return insertBeforeLast(msgs, Message{Role: "system", Content: buildSearchContext(q, results)}), ""
}

// resolveMCPTools lists the tools offered to the model. ok is false when the
// request must stop (an error event has been emitted). note is for the system
// prompt: see sandbox_helpers.go.
func (a *App) resolveMCPTools(ctx context.Context, emit func(any), cfg ProviderConfig, want bool) (defs []ToolDef, toolMap map[string]mcpTool, note string, ok bool) {
	toolMap = map[string]mcpTool{}
	if !want {
		return nil, toolMap, "", true
	}
	// Tool results can contain local files, so tools are for local models only.
	if a.allowLAN || !cfg.isLocal() || (cfg.Kind != "ollama" && cfg.Kind != "llamacpp" && cfg.Kind != "openai-compatible") {
		emit(map[string]any{"t": "error", "c": "Tools are only available with local models (Ollama, llama.cpp or a local OpenAI-compatible server)."})
		return nil, nil, "", false
	}
	emit(map[string]any{"t": "status", "c": "Starting tool servers…"})
	tools, note := sandboxFirst(a.mcp.Tools(ctx), a.mcp.isSandboxServer)
	for _, t := range tools {
		ns := nsName(t.Server, t.Name)
		toolMap[ns] = t
		defs = append(defs, ToolDef{Name: ns, Description: t.Description, Schema: t.Schema})
	}
	return defs, toolMap, note, true
}

// filterParams drops every generation setting the provider's API doesn't
// support, so Ollama-only knobs never reach cloud APIs.
func filterParams(p GenParams, allowed []string) GenParams {
	if !has(allowed, "temperature") {
		p.Temperature = nil
	}
	if !has(allowed, "top_p") {
		p.TopP = nil
	}
	if !has(allowed, "top_k") {
		p.TopK = nil
	}
	if !has(allowed, "repeat_penalty") {
		p.RepeatPenalty = nil
	}
	if !has(allowed, "num_ctx") {
		p.NumCtx = nil
	}
	if !has(allowed, "max_tokens") {
		p.MaxTokens = nil
	}
	if !has(allowed, "seed") {
		p.Seed = nil
	}
	return p
}

// validateJSONSchema ensures a non-empty json_schema field is a valid JSON object.
func validateJSONSchema(raw json.RawMessage) (json.RawMessage, error) {
	s := strings.TrimSpace(string(raw))
	if s == "" || s == "null" {
		return nil, nil
	}
	var obj map[string]any
	if err := json.Unmarshal([]byte(s), &obj); err != nil || obj == nil {
		return nil, fmt.Errorf("invalid JSON schema: must be a valid JSON object")
	}
	return json.RawMessage(s), nil
}

// openAIResponseFormat formats a validated JSON schema for OpenAI-compatible
// and llama.cpp response_format payloads. If the schema already wraps
// {"name": "...", "schema": {...}}, it is used as-is; otherwise it is wrapped
// with name "response" and strict: true.
func openAIResponseFormat(schema json.RawMessage) map[string]any {
	var m map[string]json.RawMessage
	if json.Unmarshal(schema, &m) == nil {
		if _, hasSchema := m["schema"]; hasSchema {
			if _, hasName := m["name"]; hasName {
				if _, hasType := m["type"]; !hasType {
					return map[string]any{"type": "json_schema", "json_schema": schema}
				}
			}
		}
	}
	return map[string]any{
		"type": "json_schema",
		"json_schema": map[string]any{
			"name":   "response",
			"strict": true,
			"schema": schema,
		},
	}
}

// ollamaSchemaFormat returns the raw JSON schema object expected by Ollama's
// /api/chat "format" field, unwrapping an OpenAI-style {"name", "schema"} wrapper
// if one was provided.
func ollamaSchemaFormat(schema json.RawMessage) json.RawMessage {
	var m map[string]json.RawMessage
	if json.Unmarshal(schema, &m) == nil {
		if inner, hasSchema := m["schema"]; hasSchema {
			if _, hasName := m["name"]; hasName {
				if _, hasType := m["type"]; !hasType {
					return inner
				}
			}
		}
	}
	return schema
}

var thinkTagRe = regexp.MustCompile(`(?s)<think>.*?</think>`)

// complete runs a short non-interactive request (titles, query rewriting) on
// the SAME provider/model the user chose — never a different one.
func complete(ctx context.Context, p Provider, model string, msgs []Message, maxTok int) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	temp := 0.2
	req := &ChatRequest{Model: model, Messages: msgs, Params: GenParams{Temperature: &temp, MaxTokens: &maxTok}, Think: boolp(false), Aux: true}
	var sb strings.Builder
	if _, err := p.Stream(ctx, req, func(d Delta) { sb.WriteString(d.Content) }); err != nil {
		return "", err
	}
	s := thinkTagRe.ReplaceAllString(sb.String(), "")
	if i := strings.Index(s, "</think>"); i >= 0 {
		s = s[i+8:]
	}
	return strings.TrimSpace(s), nil
}

func (a *App) rewriteQuery(ctx context.Context, p Provider, model string, msgs []Message) string {
	var convo strings.Builder
	start := len(msgs) - 6
	if start < 0 {
		start = 0
	}
	for _, m := range msgs[start:] {
		if m.Role == "system" {
			continue
		}
		fmt.Fprintf(&convo, "%s: %s\n", m.Role, truncateRunes(m.Content, 1500))
	}
	prompt := "Today is " + time.Now().Format("January 2, 2006") + ". Given this conversation, write the single best web search query to answer the user's latest message. Reply with ONLY the query, no quotes or explanation.\n\n" + convo.String()
	q, err := complete(ctx, p, model, []Message{{Role: "user", Content: prompt}}, 60)
	if err != nil {
		return ""
	}
	return strings.Trim(strings.SplitN(q, "\n", 2)[0], "\"'` ")
}

func (a *App) title(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Provider string `json:"provider"`
		Model    string `json:"model"`
		Text     string `json:"text"`
	}
	if !decodeJSON(w, r, 1<<20, &in) {
		return
	}
	if strings.TrimSpace(in.Model) == "" {
		jsonErr(w, http.StatusBadRequest, "no model selected")
		return
	}
	p, _, err := a.reg.GetModel(r.Context(), providerID(in.Provider), in.Model)
	if err != nil {
		jsonErr(w, http.StatusBadRequest, err.Error())
		return
	}
	prompt := "Write a concise title (3-6 words) for a conversation that starts with the message below. Reply with ONLY the title — no quotes, no punctuation at the end.\n\nMessage:\n" + truncateRunes(in.Text, 2000)
	t, err := complete(r.Context(), p, in.Model, []Message{{Role: "user", Content: prompt}}, 40)
	if err != nil {
		jsonErr(w, http.StatusBadGateway, err.Error())
		return
	}
	t = cleanTitle(t)
	// A real title is a few words. A long answer is the model reasoning out loud
	// (a thinking model that ignored "no thinking"): send nothing and the client keeps its fallback.
	if len(strings.Fields(t)) > 12 {
		t = ""
	}
	jsonOut(w, map[string]string{"title": truncateRunes(t, 80)})
}

var titleMarkup = strings.NewReplacer("**", "", "__", "", "`", "", "#", "")

// cleanTitle keeps the first line and strips markdown/quotes models like to add.
func cleanTitle(t string) string {
	t = strings.TrimSpace(strings.SplitN(strings.TrimSpace(t), "\n", 2)[0])
	t = strings.TrimPrefix(strings.TrimPrefix(t, "Title:"), "title:")
	t = titleMarkup.Replace(t)
	return strings.Trim(strings.TrimSpace(t), "\"'*“”. ")
}

const compactPrompt = `You are compacting earlier turns of a conversation so a fresh session can continue seamlessly without losing important context.

Produce a concise, structured technical handoff in Markdown using only the sections that apply:
## Goal & Context
- Core objective, constraints, and environment details.

## Key Decisions & Findings
- Architectural choices, root causes, conclusions, and facts established so far.

## Code, Files & Artifacts
- Exact file paths, symbol/function names, commands, config values, or APIs referenced or modified.

## Current State & Open Items
- What is completed, what failed or was ruled out, and immediate next steps or open questions.

Rules:
- Be factual and dense; preserve exact identifiers, paths, error messages, numbers, and constraints.
- Omit pleasantries, filler, and meta-commentary.
- Reply with ONLY the structured handoff.

Conversation to compact:
`

func (a *App) compact(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Provider string    `json:"provider"`
		Model    string    `json:"model"`
		Messages []Message `json:"messages"`
		Keep     int       `json:"keep,omitempty"`
	}
	if !decodeJSON(w, r, 64<<20, &in) {
		return
	}
	if strings.TrimSpace(in.Model) == "" {
		jsonErr(w, http.StatusBadRequest, "no model selected")
		return
	}
	p, cfg, err := a.reg.GetModel(r.Context(), providerID(in.Provider), in.Model)
	if err != nil {
		jsonErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if !cfg.isLocal() && !a.savedBoolSetting("cloudHelpers") {
		jsonErr(w, http.StatusForbidden, "Helper requests to cloud models are disabled (enable in Providers → Helper requests to cloud models).")
		return
	}

	flat := flattenToolTurns(in.Messages)
	turns := make([]Message, 0, len(flat))
	for _, m := range flat {
		if m.Role == "system" {
			continue
		}
		if strings.TrimSpace(m.Content) == "" && len(m.Images) == 0 && len(m.Audio) == 0 {
			continue
		}
		turns = append(turns, m)
	}
	if in.Keep > 0 && len(turns) > in.Keep {
		turns = turns[:len(turns)-in.Keep]
	}
	if len(turns) == 0 {
		jsonErr(w, http.StatusBadRequest, "no messages to compact")
		return
	}

	// Every turn gets an equal share of the budget, and what a short turn leaves
	// over goes to the turns before it. Only when the shares would become too
	// small to say anything are the oldest turns left out, which the summary says.
	const (
		maxTranscriptRunes = 32000
		maxTurnRunes       = 4000
		minTurnRunes       = 40
		turnOverhead       = 16 // role, line breaks, "…"
	)
	omitted := max(0, len(turns)-maxTranscriptRunes/(minTurnRunes+turnOverhead))
	turns = turns[omitted:]
	parts := make([]string, len(turns))
	left := maxTranscriptRunes
	for i := len(turns) - 1; i >= 0; i-- {
		m := turns[i]
		content := strings.TrimSpace(m.Content)
		if len(m.Images) > 0 {
			note := fmt.Sprintf("[%d image(s) attached]", len(m.Images))
			if content == "" {
				content = note
			} else {
				content = note + "\n" + content
			}
		}
		if len(m.Audio) > 0 {
			note := fmt.Sprintf("[%d audio clip(s) attached]", len(m.Audio))
			if content == "" {
				content = note
			} else {
				content = note + "\n" + content
			}
		}
		content = truncateRunes(content, min(maxTurnRunes, left/(i+1)-turnOverhead))
		left -= utf8.RuneCountInString(content) + turnOverhead
		parts[i] = m.Role + ":\n" + content + "\n\n"
	}

	prompt := compactPrompt + strings.Join(parts, "")
	summary, err := complete(r.Context(), p, in.Model, []Message{{Role: "user", Content: prompt}}, 1500)
	if err != nil {
		jsonErr(w, http.StatusBadGateway, err.Error())
		return
	}
	summary = strings.TrimSpace(summary)
	if summary == "" {
		jsonErr(w, http.StatusBadGateway, "model returned an empty summary")
		return
	}
	if omitted > 0 {
		summary += fmt.Sprintf("\n\n_The %d oldest messages did not fit and are not part of this summary._", omitted)
	}
	jsonOut(w, map[string]any{"summary": summary, "compacted": len(turns)})
}

func (a *App) searchOnly(w http.ResponseWriter, r *http.Request) {
	var in searchOpts
	if !decodeJSON(w, r, 1<<20, &in) {
		return
	}
	in.SearxURL = a.savedSetting("searxUrl") // never from the request: SSRF, see lan.go
	q := truncateRunes(strings.TrimSpace(in.Query), 300)
	if q == "" {
		jsonErr(w, http.StatusBadRequest, "empty query")
		return
	}
	n := in.Results
	if n <= 0 || n > 8 {
		n = 5
	}
	res, err := webSearch(r.Context(), q, n, in.Engine, in.SearxURL)
	if err != nil {
		jsonErr(w, http.StatusBadGateway, err.Error())
		return
	}
	jsonOut(w, res)
}

const (
	builtinMediaServer = "_guanaco_media"
	toolGenerateImage  = "generate_image"
	toolGenerateMusic  = "generate_music"
)

var (
	generateImageToolSchema = json.RawMessage(`{
		"type": "object",
		"properties": {
			"prompt": {
				"type": "string",
				"description": "Rich, expanded visual description specifying subject, pose/action, environment, composition, lighting, color palette, mood, and artistic or photographic style."
			},
			"negative_prompt": {
				"type": "string",
				"description": "Optional elements to avoid (e.g. blurry, low quality, bad anatomy)."
			},
			"size": {
				"type": "string",
				"description": "Image dimensions in WxH format (e.g. '1024x1024', '1280x720', '720x1280', '1024x768', '768x1024'). Defaults to 1024x1024."
			},
			"steps": {
				"type": "integer",
				"description": "Sampling steps (defaults to 12 for Z-Image-Turbo)."
			},
			"seed": {
				"type": "integer",
				"description": "Optional non-negative seed for reproducibility. Omit for a randomized seed."
			}
		},
		"required": ["prompt"]
	}`)

	generateMusicToolSchema = json.RawMessage(`{
		"type": "object",
		"properties": {
			"tags": {
				"type": "string",
				"description": "Comma-separated ACE-Step 1.5 style tags: genre, tempo/BPM, mood, instruments, production style, and vocal mode/style (include 'instrumental' for instrumental-only, 'a cappella, solo vocals' for vocal-only, or vocal style descriptors for full vocal tracks)."
			},
			"lyrics": {
				"type": "string",
				"description": "Structured lyrics with [verse], [chorus], [bridge], [outro] section markers. Omit or set to '[instrumental]' for instrumental-only tracks."
			},
			"instrumental": {
				"type": "boolean",
				"description": "Set true for instrumental-only music with no vocals (sets lyrics to [instrumental] and includes instrumental in tags)."
			},
			"duration": {
				"type": "integer",
				"description": "Track duration in seconds (10 to 600, e.g. 30, 60, or 120)."
			},
			"steps": {
				"type": "integer",
				"description": "Diffusion steps (defaults to 16 for ACE-Step 1.5)."
			},
			"bpm": {
				"type": "integer",
				"description": "Optional tempo in BPM (defaults to 110, e.g. 95, 120)."
			},
			"keyscale": {
				"type": "string",
				"description": "Optional musical key and scale (defaults to 'C minor' or 'F major', e.g. 'E minor', 'C major')."
			},
			"timesignature": {
				"type": "string",
				"description": "Optional time signature numerator (defaults to '4', e.g. '3', '4', '6')."
			},
			"language": {
				"type": "string",
				"description": "Optional lyric language code (e.g. 'en', 'es', 'ja')."
			},
			"seed": {
				"type": "integer",
				"description": "Optional non-negative seed for reproducibility. Omit for a randomized seed."
			}
		},
		"required": ["tags"]
	}`)
)

func supportsToolCalling(kind string) bool {
	switch kind {
	case "llamacpp", "ollama", "openai", "openai-compatible":
		return true
	}
	return false
}

func (a *App) mediaGenCapabilities() (imageReady, musicReady bool) {
	comfyOn := a.isComfyUIEnabled()
	imgProv := a.savedSetting("imageGenProvider")
	musProv := a.savedSetting("musicGenProvider")
	imageReady = comfyOn || imgProv == "comfyui" || a.savedSetting("imageGenUrl") != "" || (imgProv == "ollama" && a.savedSetting("imageGenModel") != "")
	musicReady = comfyOn || musProv == "comfyui" || a.savedSetting("musicGenUrl") != ""
	return imageReady, musicReady
}

func mediaGenSystemNote(imageReady, musicReady bool) string {
	if !imageReady && !musicReady {
		return ""
	}
	var parts []string
	if imageReady {
		parts = append(parts, "Image generation tool (`generate_image`): When the user asks to generate, draw, paint, illustrate, or visualize an image, call `generate_image`. Expand brief user requests into a vivid, detailed visual prompt describing subject, pose/action, environment/background, composition/framing, lighting, color palette, mood, and artistic or photographic style (no meta-instructions like 'generate an image of'). Pick an appropriate `size` (default `1024x1024`, landscape `1280x720`, portrait `720x1280`) and leave `steps` unset (defaults to 12 for Z-Image-Turbo) unless the user specifies otherwise.")
	}
	if musicReady {
		parts = append(parts, "Music generation tool (`generate_music`, ACE-Step 1.5): When the user asks to compose, create, or generate music, beats, or songs, call `generate_music` and format across all vocal modes:\n"+
			"- Instrumental-only (when no vocals/lyrics are requested, lyrics is omitted, or `--instrumental` is passed): set `instrumental: true`, set `lyrics` to `[instrumental]`, and include `instrumental` in `tags` alongside genre, mood, BPM, and instruments.\n"+
			"- Vocal-only / a cappella: include `a cappella` and `solo vocals` (or choir/harmony vocal style) in `tags` without backing instruments, and write structured `[intro]`, `[verse]`, `[chorus]`, `[outro]` lyrics in `lyrics`.\n"+
			"- Full vocal tracks: include vocal style tags (e.g. `male rap vocals`, `warm female vocals`, `breathy harmonies`) plus genre, BPM, mood, and instrumentation in `tags`, and write structured `[intro]`, `[verse]`, `[chorus]`, `[bridge]`, `[outro]` lyrics in `lyrics`.\n"+
			"Leave `steps` unset (defaults to 16 with cfg=1.5 and generate_audio_codes enabled for ACE-Step 1.5) unless specified; `bpm` (default 110), `keyscale` (default C minor / F major), and `timesignature` (default 4) are populated automatically if omitted.")
	}
	parts = append(parts, "Generated images and audio are automatically attached inline to your reply — never output fake file paths, placeholder markdown image links, or base64 data.")
	return strings.Join(parts, "\n\n")
}

func (a *App) resolveMediaTools(cfg ProviderConfig, hasSchema bool) (defs []ToolDef, toolMap map[string]mcpTool, note string) {
	toolMap = map[string]mcpTool{}
	if hasSchema || !supportsToolCalling(cfg.Kind) {
		return nil, toolMap, ""
	}
	imgReady, musReady := a.mediaGenCapabilities()
	if !imgReady && !musReady {
		return nil, toolMap, ""
	}
	if imgReady {
		defs = append(defs, ToolDef{
			Name:        toolGenerateImage,
			Description: "Generate an image locally from a detailed visual prompt and attach it inline to the reply.",
			Schema:      generateImageToolSchema,
		})
		toolMap[toolGenerateImage] = mcpTool{
			Server:      builtinMediaServer,
			Name:        toolGenerateImage,
			Description: "Generate an image locally",
			Schema:      generateImageToolSchema,
			ReadOnly:    true,
		}
	}
	if musReady {
		defs = append(defs, ToolDef{
			Name:        toolGenerateMusic,
			Description: "Generate a music or vocal audio track locally with ACE-Step 1.5 and attach it inline to the reply.",
			Schema:      generateMusicToolSchema,
		})
		toolMap[toolGenerateMusic] = mcpTool{
			Server:      builtinMediaServer,
			Name:        toolGenerateMusic,
			Description: "Generate music locally",
			Schema:      generateMusicToolSchema,
			ReadOnly:    true,
		}
	}
	return defs, toolMap, mediaGenSystemNote(imgReady, musReady)
}

func (a *App) execMediaToolCall(ctx context.Context, emit func(any), tc ToolCall) string {
	onStatus := func(msg string) {
		if msg != "" {
			emit(map[string]any{"t": "status", "c": msg})
		}
	}
	switch tc.Name {
	case toolGenerateImage:
		var in imageGenAPIReq
		if err := json.Unmarshal(argsOrEmpty(tc.Args), &in); err != nil {
			b, _ := json.Marshal(map[string]any{"ok": false, "error": "invalid generate_image arguments: " + err.Error()})
			return string(b)
		}
		if strings.TrimSpace(in.Size) == "" && in.Width == 0 && in.Height == 0 {
			if defSize := a.savedSetting("imageGenSize"); defSize != "" {
				in.Size = defSize
			}
		}
		onStatus("Generating image…")
		out, _, err := a.runImageGen(ctx, &in, onStatus)
		if err != nil {
			b, _ := json.Marshal(map[string]any{"ok": false, "error": err.Error()})
			return string(b)
		}
		emit(map[string]any{
			"t":      "images",
			"images": out.Images,
			"meta": map[string]any{
				"provider": out.Provider,
				"model":    out.Model,
				"prompt":   out.Prompt,
				"size":     out.Size,
				"steps":    out.Steps,
				"seed":     out.Seed,
				"total_ms": out.TotalMs,
				"load_ms":  out.LoadMs,
			},
		})
		b, _ := json.Marshal(map[string]any{
			"ok":       true,
			"attached": true,
			"count":    len(out.Images),
			"provider": out.Provider,
			"model":    out.Model,
			"size":     out.Size,
			"steps":    out.Steps,
			"seed":     out.Seed,
			"total_ms": out.TotalMs,
		})
		return string(b)

	case toolGenerateMusic:
		var in musicGenAPIReq
		if err := json.Unmarshal(argsOrEmpty(tc.Args), &in); err != nil {
			b, _ := json.Marshal(map[string]any{"ok": false, "error": "invalid generate_music arguments: " + err.Error()})
			return string(b)
		}
		onStatus("Generating music…")
		out, _, err := a.runMusicGen(ctx, &in, onStatus)
		if err != nil {
			b, _ := json.Marshal(map[string]any{"ok": false, "error": err.Error()})
			return string(b)
		}
		emit(map[string]any{
			"t":     "audio",
			"audio": out.Audio,
			"meta": map[string]any{
				"provider": out.Provider,
				"model":    out.Model,
				"prompt":   out.Prompt,
				"tags":     out.Tags,
				"lyrics":   out.Lyrics,
				"duration": out.Duration,
				"steps":    out.Steps,
				"seed":     out.Seed,
				"total_ms": out.TotalMs,
			},
		})
		b, _ := json.Marshal(map[string]any{
			"ok":       true,
			"attached": true,
			"count":    len(out.Audio),
			"provider": out.Provider,
			"model":    out.Model,
			"tags":     out.Tags,
			"lyrics":   out.Lyrics,
			"duration": out.Duration,
			"steps":    out.Steps,
			"seed":     out.Seed,
			"total_ms": out.TotalMs,
		})
		return string(b)

	default:
		b, _ := json.Marshal(map[string]any{"ok": false, "error": "unknown built-in tool: " + tc.Name})
		return string(b)
	}
}

type imageGenAPIReq struct {
	Provider       string `json:"provider,omitempty"`
	Model          string `json:"model,omitempty"`
	Prompt         string `json:"prompt"`
	NegativePrompt string `json:"negative_prompt,omitempty"`
	Size           string `json:"size,omitempty"`
	Width          int    `json:"width,omitempty"`
	Height         int    `json:"height,omitempty"`
	Steps          int    `json:"steps,omitempty"`
	Seed           *int   `json:"seed,omitempty"`
	N              int    `json:"n,omitempty"`
}

type imageGenAPIResp struct {
	Images   []Image `json:"images"`
	Provider string  `json:"provider"`
	Model    string  `json:"model"`
	Prompt   string  `json:"prompt"`
	Size     string  `json:"size,omitempty"`
	Steps    int     `json:"steps,omitempty"`
	Seed     int64   `json:"seed,omitempty"`
	TotalMs  int64   `json:"total_ms,omitempty"`
	LoadMs   int64   `json:"load_ms,omitempty"`
}

func (a *App) useComfyForImage(reqProv string) bool {
	if reqProv == "comfyui" {
		return true
	}
	if reqProv != "" {
		return false
	}
	pref := a.savedSetting("imageGenProvider")
	if pref == "comfyui" {
		return true
	}
	if pref == "local-image" || pref == "ollama" {
		return false
	}
	return a.isComfyUIEnabled()
}

func (a *App) runImageGen(ctx context.Context, in *imageGenAPIReq, onStatus func(string)) (*imageGenAPIResp, int, error) {
	prompt := strings.TrimSpace(in.Prompt)
	if prompt == "" {
		return nil, http.StatusBadRequest, errors.New("prompt is required")
	}
	if in.Steps < 0 || in.Steps > 200 {
		return nil, http.StatusBadRequest, errors.New("steps must be between 1 and 200")
	}
	n := in.N
	if n < 0 || n > 4 {
		return nil, http.StatusBadRequest, errors.New("n must be between 1 and 4")
	}
	if n == 0 {
		n = 1
	}

	var width, height int
	size := strings.TrimSpace(in.Size)
	if size != "" {
		var err error
		width, height, err = parseImageSize(size)
		if err != nil {
			return nil, http.StatusBadRequest, err
		}
		size = fmt.Sprintf("%dx%d", width, height)
	} else if in.Width > 0 || in.Height > 0 {
		if in.Width < 64 || in.Height < 64 || in.Width > 4096 || in.Height > 4096 {
			return nil, http.StatusBadRequest, errors.New("width and height must be between 64 and 4096")
		}
		width, height = in.Width, in.Height
		size = fmt.Sprintf("%dx%d", width, height)
	}

	req := &ImageGenRequest{
		Model:          strings.TrimSpace(in.Model),
		Prompt:         prompt,
		NegativePrompt: strings.TrimSpace(in.NegativePrompt),
		Size:           size,
		Width:          width,
		Height:         height,
		Steps:          in.Steps,
		Seed:           in.Seed,
		N:              n,
	}

	reqProv := strings.TrimSpace(in.Provider)
	if a.useComfyForImage(reqProv) {
		res, meta, err := a.generateComfyImage(ctx, req, onStatus)
		if err != nil {
			status := http.StatusBadGateway
			if strings.Contains(err.Error(), "must run on this computer") || strings.Contains(err.Error(), "invalid ComfyUI workflow JSON") {
				status = http.StatusBadRequest
			}
			return nil, status, err
		}
		sizeOut := size
		if sizeOut == "" && meta.Width > 0 && meta.Height > 0 {
			sizeOut = fmt.Sprintf("%dx%d", meta.Width, meta.Height)
		}
		return &imageGenAPIResp{
			Images:   res.Images,
			Provider: "comfyui",
			Model:    res.Model,
			Prompt:   req.Prompt,
			Size:     sizeOut,
			Steps:    meta.Steps,
			Seed:     meta.Seed,
			TotalMs:  res.TotalMs,
			LoadMs:   res.LoadMs,
		}, http.StatusOK, nil
	}

	if reqProv == "" && a.savedSetting("imageGenUrl") != "" && a.savedSetting("imageGenProvider") != "ollama" {
		reqProv = "local-image"
	}

	var (
		gen    ImageGenerator
		provID string
	)
	if reqProv == "local-image" {
		rawURL := a.savedSetting("imageGenUrl") // never from the request: SSRF, see lan.go
		base, err := requireLocalServiceURL(rawURL, "image generation")
		if err != nil {
			return nil, http.StatusBadRequest, err
		}
		if req.Model == "" {
			req.Model = a.savedSetting("imageGenModel")
		}
		gen = &openAIProvider{id: "local-image", base: strings.TrimRight(base.String(), "/"), compat: true, local: true}
		provID = "local-image"
	} else {
		provID = providerID(reqProv)
		prov, cfg, err := a.reg.Get(provID)
		if err != nil {
			return nil, http.StatusBadRequest, err
		}
		if !cfg.isLocal() {
			return nil, http.StatusBadRequest, errors.New("local image generation only supports local providers (ComfyUI, Ollama, or a local OpenAI-compatible server)")
		}
		ig, ok := prov.(ImageGenerator)
		if !ok {
			return nil, http.StatusBadRequest, errors.New(cfg.Name + " does not support image generation")
		}
		if cfg.Kind == "ollama" && req.Model == "" {
			req.Model = a.savedSetting("imageGenModel")
			if req.Model == "" {
				return nil, http.StatusBadRequest, errors.New("no image model selected")
			}
		}
		if !a.reg.forModel(ctx, cfg, req.Model).isLocal() {
			return nil, http.StatusBadRequest, errors.New(req.Model + " runs in Ollama's cloud; local image generation only supports local models")
		}
		gen = ig
	}

	res, err := gen.GenerateImage(ctx, req)
	if err != nil {
		return nil, http.StatusBadGateway, err
	}
	modelOut := res.Model
	if modelOut == "" {
		modelOut = req.Model
	}
	return &imageGenAPIResp{
		Images:   res.Images,
		Provider: provID,
		Model:    modelOut,
		Prompt:   req.Prompt,
		Size:     size,
		Steps:    req.Steps,
		TotalMs:  res.TotalMs,
		LoadMs:   res.LoadMs,
	}, http.StatusOK, nil
}

// generateImage handles POST /api/images/generate for ComfyUI (Z-Image-Turbo),
// local Ollama image models, and local OpenAI-compatible image servers.
func (a *App) generateImage(w http.ResponseWriter, r *http.Request) {
	var in imageGenAPIReq
	if !decodeJSON(w, r, 1<<20, &in) {
		return
	}
	out, status, err := a.runImageGen(r.Context(), &in, nil)
	if err != nil {
		if r.Context().Err() != nil {
			return
		}
		jsonErr(w, status, err.Error())
		return
	}
	jsonOut(w, out)
}

const defaultMusicGenURL = "http://127.0.0.1:23765"

var (
	musicPollInterval = 500 * time.Millisecond
	musicPollTimeout  = time.Hour // servers name their states freely, so an unknown final one must not poll forever
)

type musicGenAPIReq struct {
	Provider       string `json:"provider,omitempty"`
	Prompt         string `json:"prompt"`
	Tags           string `json:"tags,omitempty"`
	Lyrics         string `json:"lyrics,omitempty"`
	NegativePrompt string `json:"negative_prompt,omitempty"`
	Model          string `json:"model,omitempty"`
	Duration       int    `json:"duration,omitempty"`
	Steps          int    `json:"steps,omitempty"`
	Seed           *int   `json:"seed,omitempty"`
	Instrumental   bool   `json:"instrumental,omitempty"`
	BPM            int    `json:"bpm,omitempty"`
	Keyscale       string `json:"keyscale,omitempty"`
	Language       string `json:"language,omitempty"`
	TimeSignature  string `json:"timesignature,omitempty"`
}

type musicGenAPIResp struct {
	Audio         []Audio `json:"audio"`
	Provider      string  `json:"provider"`
	Model         string  `json:"model"`
	Prompt        string  `json:"prompt"`
	Tags          string  `json:"tags,omitempty"`
	Lyrics        string  `json:"lyrics,omitempty"`
	Duration      int     `json:"duration,omitempty"`
	Steps         int     `json:"steps,omitempty"`
	BPM           int     `json:"bpm,omitempty"`
	Keyscale      string  `json:"keyscale,omitempty"`
	TimeSignature string  `json:"timesignature,omitempty"`
	Seed          int64   `json:"seed,omitempty"`
	TotalMs       int64   `json:"total_ms,omitempty"`
}

func (a *App) useComfyForMusic(reqProv string) bool {
	if reqProv == "comfyui" {
		return true
	}
	if reqProv != "" {
		return false
	}
	pref := a.savedSetting("musicGenProvider")
	if pref == "comfyui" {
		return true
	}
	if pref == "local-music" {
		return false
	}
	u := a.savedSetting("musicGenUrl")
	return a.isComfyUIEnabled() && (u == "" || u == defaultMusicGenURL)
}

func (a *App) runMusicGen(ctx context.Context, in *musicGenAPIReq, onStatus func(string)) (*musicGenAPIResp, int, error) {
	req := *in
	req.Prompt = strings.TrimSpace(req.Prompt)
	req.Tags = strings.TrimSpace(req.Tags)
	if req.Prompt == "" && req.Tags != "" {
		req.Prompt = req.Tags
	}
	if req.Tags == "" && req.Prompt != "" {
		req.Tags = req.Prompt
	}
	if req.Prompt == "" {
		return nil, http.StatusBadRequest, errors.New("prompt is required")
	}
	if req.Duration < 0 || req.Duration > 600 {
		return nil, http.StatusBadRequest, errors.New("duration must be between 1 and 600 seconds")
	}
	if req.Steps < 0 || req.Steps > 500 {
		return nil, http.StatusBadRequest, errors.New("steps must be between 1 and 500")
	}
	if req.BPM < 0 || req.BPM > 300 {
		return nil, http.StatusBadRequest, errors.New("bpm must be between 1 and 300")
	}

	reqProv := strings.TrimSpace(req.Provider)
	if a.useComfyForMusic(reqProv) {
		audios, meta, totalMs, err := a.generateComfyMusic(ctx, &req, onStatus)
		if err != nil {
			status := http.StatusBadGateway
			if strings.Contains(err.Error(), "must run on this computer") || strings.Contains(err.Error(), "invalid ComfyUI workflow JSON") {
				status = http.StatusBadRequest
			}
			return nil, status, err
		}
		return &musicGenAPIResp{
			Audio:         audios,
			Provider:      "comfyui",
			Model:         comfyACEStepModelID,
			Prompt:        req.Prompt,
			Tags:          meta.Tags,
			Lyrics:        meta.Lyrics,
			Duration:      meta.Duration,
			Steps:         meta.Steps,
			BPM:           meta.BPM,
			Keyscale:      meta.Keyscale,
			TimeSignature: meta.TimeSignature,
			Seed:          meta.Seed,
			TotalMs:       totalMs,
		}, http.StatusOK, nil
	}

	rawURL := a.savedSetting("musicGenUrl") // never from the request: SSRF, see lan.go
	if rawURL == "" {
		rawURL = defaultMusicGenURL
	}
	base, err := requireLocalServiceURL(rawURL, "music generation")
	if err != nil {
		return nil, http.StatusBadRequest, err
	}
	req.Model = strings.TrimSpace(req.Model)
	if req.Model == "" {
		req.Model = a.savedSetting("musicGenModel")
	}

	started := time.Now()
	audios, modelOut, err := generateLocalMusic(ctx, strings.TrimRight(base.String(), "/"), &req)
	if err != nil {
		return nil, http.StatusBadGateway, err
	}
	if modelOut == "" {
		modelOut = req.Model
	}
	if modelOut == "" {
		modelOut = "ace-music"
	}
	return &musicGenAPIResp{
		Audio:    audios,
		Provider: "local-music",
		Model:    modelOut,
		Prompt:   req.Prompt,
		Duration: req.Duration,
		Steps:    req.Steps,
		TotalMs:  time.Since(started).Milliseconds(),
	}, http.StatusOK, nil
}

// generateMusic handles POST /api/music/generate via ComfyUI (ACE-Step 1.5)
// or the configured local ACE Music (acemusic / audio.cpp) server.
func (a *App) generateMusic(w http.ResponseWriter, r *http.Request) {
	var in musicGenAPIReq
	if !decodeJSON(w, r, 1<<20, &in) {
		return
	}
	out, status, err := a.runMusicGen(r.Context(), &in, nil)
	if err != nil {
		if r.Context().Err() != nil {
			return
		}
		jsonErr(w, status, err.Error())
		return
	}
	jsonOut(w, out)
}

type musicServerReply struct {
	audios    []Audio
	sessionID string
	status    string
	model     string
	audioURL  string
}

func isBinaryAudioResponse(ct string, body []byte) bool {
	ct = strings.ToLower(strings.TrimSpace(ct))
	if strings.HasPrefix(ct, "audio/") {
		return true
	}
	if len(body) >= 4 && (string(body[:4]) == "fLaC" || string(body[:4]) == "OggS") {
		return true
	}
	if len(body) >= 12 && string(body[:4]) == "RIFF" && string(body[8:12]) == "WAVE" {
		return true
	}
	if len(body) >= 3 && string(body[:3]) == "ID3" {
		return true
	}
	return false
}

func parseMusicReply(ctx context.Context, base string, resp *http.Response) (*musicServerReply, error) {
	b, err := io.ReadAll(io.LimitReader(resp.Body, maxGeneratedAudioBytes+1))
	if err != nil {
		return nil, err
	}
	if len(b) > maxGeneratedAudioBytes {
		return nil, errors.New("generated audio exceeds 64 MB limit")
	}
	ct := resp.Header.Get("Content-Type")
	if isBinaryAudioResponse(ct, b) {
		if len(b) == 0 {
			return nil, errors.New("music server returned empty audio")
		}
		m, f := detectGeneratedAudioMime(ct, b)
		return &musicServerReply{
			audios: []Audio{{Format: f, Mime: m, Data: base64.StdEncoding.EncodeToString(b)}},
		}, nil
	}

	var obj struct {
		ID        string `json:"id"`
		SessionID string `json:"session_id"`
		TaskID    string `json:"task_id"`
		Status    string `json:"status"`
		State     string `json:"state"`
		Model     string `json:"model"`
		Error     string `json:"error"`
		Message   string `json:"message"`
		Audio     string `json:"audio"`
		B64JSON   string `json:"b64_json"`
		Mime      string `json:"mime"`
		AudioURL  string `json:"audio_url"`
		FlacURL   string `json:"flac_url"`
		WavURL    string `json:"wav_url"`
		MP3URL    string `json:"mp3_url"`
		URL       string `json:"url"`
		Data      json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(b, &obj); err != nil {
		return nil, fmt.Errorf("unexpected response from music server: %w", err)
	}
	status := strings.ToLower(strings.TrimSpace(obj.Status))
	if status == "" {
		status = strings.ToLower(strings.TrimSpace(obj.State))
	}
	switch status {
	case "failed", "failure", "error", "cancelled", "canceled", "timeout", "timed_out", "expired", "aborted", "rejected":
		msg := strings.TrimSpace(obj.Error)
		if msg == "" {
			msg = strings.TrimSpace(obj.Message)
		}
		if msg == "" {
			msg = "music generation " + status
		}
		return nil, errors.New(msg)
	}
	if strings.TrimSpace(obj.Error) != "" && status == "" {
		return nil, errors.New(strings.TrimSpace(obj.Error))
	}

	out := &musicServerReply{
		sessionID: firstNonEmpty(obj.ID, obj.SessionID, obj.TaskID),
		status:    status,
		model:     strings.TrimSpace(obj.Model),
		audioURL:  firstNonEmpty(obj.AudioURL, obj.FlacURL, obj.WavURL, obj.MP3URL, obj.URL),
	}

	if raw := firstNonEmpty(obj.Audio, obj.B64JSON); raw != "" {
		au, err := normalizeBase64Audio(raw, obj.Mime)
		if err != nil {
			return nil, fmt.Errorf("invalid audio data from music server: %w", err)
		}
		out.audios = append(out.audios, au)
		return out, nil
	}

	if len(obj.Data) > 0 {
		var items []struct {
			B64JSON  string `json:"b64_json"`
			Audio    string `json:"audio"`
			URL      string `json:"url"`
			AudioURL string `json:"audio_url"`
			Mime     string `json:"mime"`
		}
		if json.Unmarshal(obj.Data, &items) == nil && len(items) > 0 {
			for _, it := range items {
				if raw := firstNonEmpty(it.B64JSON, it.Audio); raw != "" {
					au, err := normalizeBase64Audio(raw, it.Mime)
					if err != nil {
						return nil, fmt.Errorf("invalid audio data from music server: %w", err)
					}
					out.audios = append(out.audios, au)
				} else if u := firstNonEmpty(it.AudioURL, it.URL); u != "" {
					au, err := fetchLocalAudio(ctx, base, u)
					if err != nil {
						return nil, err
					}
					out.audios = append(out.audios, au)
				}
			}
			if len(out.audios) > 0 {
				return out, nil
			}
		}
		var rawStr string
		if json.Unmarshal(obj.Data, &rawStr) == nil && strings.TrimSpace(rawStr) != "" {
			au, err := normalizeBase64Audio(rawStr, obj.Mime)
			if err != nil {
				return nil, fmt.Errorf("invalid audio data from music server: %w", err)
			}
			out.audios = append(out.audios, au)
			return out, nil
		}
	}

	if out.audioURL != "" && (out.sessionID == "" || !isMusicSessionRunning(status)) {
		au, err := fetchLocalAudio(ctx, base, out.audioURL)
		if err != nil {
			return nil, err
		}
		out.audios = append(out.audios, au)
		return out, nil
	}

	return out, nil
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if s := strings.TrimSpace(v); s != "" {
			return s
		}
	}
	return ""
}

func isMusicSessionDone(status string) bool {
	switch strings.ToLower(strings.TrimSpace(status)) {
	case "complete", "completed", "succeeded", "success", "successful", "ok", "done", "ready", "finished":
		return true
	}
	return false
}

// isMusicSessionRunning reports whether status says, or may mean, that the track
// is still being made, so an audio URL sent with it is not to be fetched yet.
func isMusicSessionRunning(status string) bool {
	switch strings.ToLower(strings.TrimSpace(status)) {
	case "", "created", "accepted", "submitted", "queued", "pending", "waiting", "starting", "started", "loading",
		"running", "processing", "in_progress", "in-progress", "working", "generating", "decoding", "encoding":
		return true
	}
	return false
}

// musicServerRoot strips the endpoint path musicGenUrl may end in.
func musicServerRoot(base string) string {
	for _, p := range []string{"/v1/audio/speech", "/api/generate", "/api/sessions", "/v1"} {
		if root, ok := strings.CutSuffix(base, p); ok {
			return root
		}
	}
	return base
}

func generateLocalMusic(ctx context.Context, base string, req *musicGenAPIReq) ([]Audio, string, error) {
	sessionBody := map[string]any{
		"caption": req.Prompt,
		"prompt":  req.Prompt,
	}
	if lyrics := strings.TrimSpace(req.Lyrics); lyrics != "" {
		sessionBody["lyrics"] = lyrics
	}
	if req.Duration > 0 {
		sessionBody["duration"] = req.Duration
	}
	if req.Seed != nil {
		sessionBody["seed"] = *req.Seed
	}
	if req.Instrumental {
		sessionBody["instrumental"] = true
	}
	if req.Model != "" {
		sessionBody["model"] = req.Model
	}
	audioOpts := map[string]any{}
	if req.Steps > 0 {
		audioOpts["num_steps"] = req.Steps
	}
	if neg := strings.TrimSpace(req.NegativePrompt); neg != "" {
		audioOpts["negative_prompt"] = neg
	}
	if len(audioOpts) > 0 {
		sessionBody["audiocpp_options"] = audioOpts
	}

	speechBody := map[string]any{
		"input":           req.Prompt,
		"prompt":          req.Prompt,
		"caption":         req.Prompt,
		"response_format": "wav",
	}
	if req.Model != "" {
		speechBody["model"] = req.Model
	}
	if req.Duration > 0 {
		speechBody["duration"] = req.Duration
	}
	if req.Steps > 0 {
		speechBody["steps"] = req.Steps
	}
	if req.Seed != nil {
		speechBody["seed"] = *req.Seed
	}
	if lyrics := strings.TrimSpace(req.Lyrics); lyrics != "" {
		speechBody["lyrics"] = lyrics
	}

	type attempt struct {
		url  string
		body map[string]any
	}
	var attempts []attempt
	switch {
	case strings.HasSuffix(base, "/v1/audio/speech"):
		attempts = []attempt{{url: base, body: speechBody}}
	case strings.HasSuffix(base, "/api/generate") || strings.HasSuffix(base, "/api/sessions"):
		attempts = []attempt{{url: base, body: sessionBody}}
	case strings.HasSuffix(base, "/v1"):
		attempts = []attempt{{url: base + "/audio/speech", body: speechBody}}
	default:
		attempts = []attempt{
			{url: base + "/api/sessions", body: sessionBody},
			{url: base + "/v1/audio/speech", body: speechBody},
			{url: base + "/api/generate", body: sessionBody},
		}
	}

	hdr := map[string]string{"Accept": "application/json, audio/*"}
	var reply *musicServerReply
	var lastErr error
	for i, at := range attempts {
		resp, err := postJSONWith(ctx, localAPIClient, at.url, at.body, hdr)
		if err != nil {
			if ctx.Err() != nil {
				return nil, "", ctx.Err()
			}
			return nil, "", fmt.Errorf("cannot reach music server at %s: %w", base, err)
		}
		if (resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusMethodNotAllowed) && i+1 < len(attempts) {
			resp.Body.Close()
			continue
		}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			err := apiError(resp)
			resp.Body.Close()
			lastErr = err
			break
		}
		reply, lastErr = parseMusicReply(ctx, base, resp)
		resp.Body.Close()
		break
	}
	if lastErr != nil {
		return nil, "", lastErr
	}
	if reply == nil {
		return nil, "", errors.New("music server returned no response")
	}
	if len(reply.audios) > 0 {
		return reply.audios, reply.model, nil
	}
	if reply.sessionID == "" {
		return nil, "", errors.New("music server returned neither audio nor a session id")
	}

	// Poll ACE Music async session until complete.
	sessionURL := musicServerRoot(base) + "/api/sessions/" + url.PathEscape(reply.sessionID)
	cur := reply
	pctx, cancel := context.WithTimeoutCause(ctx, musicPollTimeout, fmt.Errorf("the music server did not finish within %s", musicPollTimeout))
	defer cancel()
	for !isMusicSessionDone(cur.status) {
		timer := time.NewTimer(musicPollInterval)
		select {
		case <-pctx.Done():
			timer.Stop()
			return nil, "", context.Cause(pctx)
		case <-timer.C:
		}
		greq, err := http.NewRequestWithContext(pctx, http.MethodGet, sessionURL, nil)
		if err != nil {
			return nil, "", err
		}
		greq.Header.Set("Accept", "application/json")
		gresp, err := localAPIClient.Do(greq)
		if err != nil {
			if pctx.Err() != nil {
				return nil, "", context.Cause(pctx)
			}
			return nil, "", fmt.Errorf("lost connection to music server while polling: %w", err)
		}
		if gresp.StatusCode < 200 || gresp.StatusCode >= 300 {
			err := apiError(gresp)
			gresp.Body.Close()
			return nil, "", err
		}
		next, err := parseMusicReply(pctx, base, gresp)
		gresp.Body.Close()
		if err != nil {
			if pctx.Err() != nil {
				return nil, "", context.Cause(pctx)
			}
			return nil, "", err
		}
		if next.model == "" {
			next.model = cur.model
		}
		cur = next
		if len(cur.audios) > 0 {
			return cur.audios, cur.model, nil
		}
	}

	if cur.audioURL != "" {
		au, err := fetchLocalAudio(ctx, base, cur.audioURL)
		if err != nil {
			return nil, "", err
		}
		return []Audio{au}, cur.model, nil
	}

	// Download generated audio from standard ACE Music session endpoints.
	for _, ext := range []string{"/flac", "/wav", "/mp3", "/audio"} {
		au, err := fetchLocalAudio(ctx, base, sessionURL+ext)
		if err == nil {
			return []Audio{au}, cur.model, nil
		}
		if ctx.Err() != nil {
			return nil, "", ctx.Err()
		}
		lastErr = err
	}
	if lastErr != nil {
		return nil, "", lastErr
	}
	return nil, "", errors.New("music server completed generation but no audio file was available")
}
