package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// ───────────────────────── normalized types ─────────────────────────

// Image accepts either a bare base64 string (legacy / Ollama style) or {"mime","data"}.
type Image struct {
	Mime string `json:"mime,omitempty"`
	Data string `json:"data"`
}

func (im *Image) UnmarshalJSON(b []byte) error {
	if len(b) > 0 && b[0] == '"' {
		return json.Unmarshal(b, &im.Data)
	}
	type raw Image
	return json.Unmarshal(b, (*raw)(im))
}

// MimeType returns the declared type, or sniffs it from the bytes.
//
// Cloud vision APIs accept only JPEG, PNG, GIF and WebP, so "image/jpg" is
// corrected to "image/jpeg", and a declared type outside that set is replaced
// by what the bytes actually are. Data may be standard or URL-safe base64.
func (im Image) MimeType() string {
	if m := strings.ToLower(strings.TrimSpace(im.Mime)); m != "" {
		if m == "image/jpg" || m == "image/pjpeg" {
			m = "image/jpeg"
		}
		if supportedImageMime[m] {
			return m
		}
	}
	head := strings.TrimRight(im.Data[:min(len(im.Data), 64)], "=")
	head = strings.NewReplacer("-", "+", "_", "/").Replace(head)
	head = head[:len(head)/4*4]
	b, _ := base64.StdEncoding.DecodeString(head)
	if t := http.DetectContentType(b); supportedImageMime[t] {
		return t
	}
	return "image/png"
}

var supportedImageMime = map[string]bool{"image/jpeg": true, "image/png": true, "image/gif": true, "image/webp": true}

// Audio carries a base64-encoded audio clip (MP3, WAV, FLAC, or OGG).
type Audio struct {
	Format string `json:"format,omitempty"` // "mp3" | "wav" | "flac" | "ogg"
	Mime   string `json:"mime,omitempty"`
	Data   string `json:"data"`
}

// AudioFormat returns the normalized audio format ("mp3", "wav", "flac", or "ogg"),
// inferring from Format, Mime, or magic bytes.
func (a Audio) AudioFormat() string {
	switch strings.ToLower(strings.TrimSpace(a.Format)) {
	case "wav", "wave":
		return "wav"
	case "mp3", "mpeg":
		return "mp3"
	case "flac":
		return "flac"
	case "ogg", "opus":
		return "ogg"
	}
	switch strings.ToLower(strings.TrimSpace(a.Mime)) {
	case "audio/wav", "audio/x-wav", "audio/wave":
		return "wav"
	case "audio/mpeg", "audio/mp3":
		return "mp3"
	case "audio/flac", "audio/x-flac":
		return "flac"
	case "audio/ogg":
		return "ogg"
	}
	head := strings.TrimRight(a.Data[:min(len(a.Data), 64)], "=")
	head = strings.NewReplacer("-", "+", "_", "/").Replace(head)
	head = head[:len(head)/4*4]
	b, _ := base64.StdEncoding.DecodeString(head)
	if len(b) >= 4 && string(b[:4]) == "fLaC" {
		return "flac"
	}
	if len(b) >= 4 && string(b[:4]) == "OggS" {
		return "ogg"
	}
	if len(b) >= 12 && string(b[:4]) == "RIFF" && string(b[8:12]) == "WAVE" {
		return "wav"
	}
	return "mp3"
}

// MimeType returns the standard MIME type for this audio attachment.
func (a Audio) MimeType() string {
	switch a.AudioFormat() {
	case "wav":
		return "audio/wav"
	case "flac":
		return "audio/flac"
	case "ogg":
		return "audio/ogg"
	default:
		return "audio/mpeg"
	}
}

// flattenToolTurns rewrites tool-call history as plain text for APIs we have no
// tool adapter for (Anthropic, Gemini). Without it a thread that used tools
// with a local model fails with HTTP 400 as soon as it is continued on them.
func flattenToolTurns(msgs []Message) []Message {
	out := make([]Message, 0, len(msgs))
	for _, m := range msgs {
		switch {
		case m.Role == "tool":
			name := m.Name
			if name == "" {
				name = "tool"
			}
			out = append(out, Message{Role: "user", Content: "[Result of tool " + name + "]\n" + m.Content})
		case len(m.ToolCalls) > 0:
			var sb strings.Builder
			sb.WriteString(m.Content)
			for _, tc := range m.ToolCalls {
				fmt.Fprintf(&sb, "\n[Called tool %s with %s]", tc.Name, argsOrEmpty(tc.Args))
			}
			m.Content, m.ToolCalls = strings.TrimSpace(sb.String()), nil
			out = append(out, m)
		default:
			out = append(out, m)
		}
	}
	return out
}

type Message struct {
	Role       string     `json:"role"` // system | user | assistant | tool
	Content    string     `json:"content"`
	Images     []Image    `json:"images,omitempty"`
	Audio      []Audio    `json:"audio,omitempty"`
	ToolCalls  []ToolCall `json:"tool_calls,omitempty"`   // assistant asked to call tools
	ToolCallID string     `json:"tool_call_id,omitempty"` // role "tool": which call this answers
	Name       string     `json:"name,omitempty"`         // role "tool": the tool's (namespaced) name
}

// ToolCall is a model's request to run a tool. Args is a JSON object.
type ToolCall struct {
	ID   string          `json:"id,omitempty"`
	Name string          `json:"name"`
	Args json.RawMessage `json:"args,omitempty"`
}

type ToolDef struct {
	Name        string
	Description string
	Schema      json.RawMessage
}

func argsOrEmpty(a json.RawMessage) json.RawMessage {
	if len(a) == 0 || string(a) == "null" {
		return json.RawMessage("{}")
	}
	return a
}

// GenParams is the union of generation settings. Nil means "not set";
// each adapter forwards only the fields its API supports.
type GenParams struct {
	Temperature   *float64 `json:"temperature,omitempty"`
	TopP          *float64 `json:"top_p,omitempty"`
	TopK          *int     `json:"top_k,omitempty"`
	RepeatPenalty *float64 `json:"repeat_penalty,omitempty"`
	NumCtx        *int     `json:"num_ctx,omitempty"`
	MaxTokens     *int     `json:"max_tokens,omitempty"`
	Seed          *int     `json:"seed,omitempty"`
}

type ChatRequest struct {
	Model      string
	Messages   []Message
	Params     GenParams
	Think      *bool
	KeepAlive  string // Ollama only
	Aux        bool   // helper request (title / query rewrite): keep it cheap and short
	Tools      []ToolDef
	JSONSchema json.RawMessage
}

type Delta struct {
	Content   string
	Thinking  string
	ToolCalls []ToolCall
}

type Stats struct {
	InputTokens  int
	OutputTokens int
	TPS          float64
	TotalMs      int64
	LoadMs       int64
	DoneReason   string
}

type ModelEntry struct {
	Provider   string          `json:"provider"`
	ID         string          `json:"id"`
	Name       string          `json:"name"`
	Local      bool            `json:"local"`
	Size       int64           `json:"size,omitempty"`
	Details    json.RawMessage `json:"details,omitempty"`
	Vision     *bool           `json:"vision,omitempty"`
	Audio      *bool           `json:"audio,omitempty"`
	Thinking   *bool           `json:"thinking,omitempty"`
	ImageGen   *bool           `json:"image_gen,omitempty"`
	MusicGen   *bool           `json:"music_gen,omitempty"`
	Modalities []string        `json:"modalities,omitempty"`
	Context    int             `json:"context,omitempty"`
}

type ImageGenRequest struct {
	Model          string
	Prompt         string
	NegativePrompt string
	Size           string
	Width          int
	Height         int
	Steps          int
	Seed           *int
	N              int
}

type ImageGenResult struct {
	Images  []Image `json:"images"`
	Model   string  `json:"model,omitempty"`
	TotalMs int64   `json:"total_ms,omitempty"`
	LoadMs  int64   `json:"load_ms,omitempty"`
}

// ImageGenerator is implemented by local providers that can generate images.
type ImageGenerator interface {
	GenerateImage(ctx context.Context, req *ImageGenRequest) (*ImageGenResult, error)
}

type Provider interface {
	Models(ctx context.Context) ([]ModelEntry, error)
	Stream(ctx context.Context, req *ChatRequest, onDelta func(Delta)) (*Stats, error)
}

// ───────────────────────── provider kinds ─────────────────────────

type kindSpec struct {
	Name        string
	Local       bool
	NeedsKey    bool
	DefaultBase string
	EnvKeys     []string
	Params      []string // generation params this API honors (others are dropped)
}

var kinds = map[string]kindSpec{
	"ollama":            {Name: "Ollama", Local: true, Params: []string{"temperature", "top_p", "top_k", "repeat_penalty", "num_ctx", "max_tokens", "seed", "keep_alive"}},
	"openai":            {Name: "OpenAI", NeedsKey: true, DefaultBase: "https://api.openai.com/v1", EnvKeys: []string{"OPENAI_API_KEY"}, Params: []string{"temperature", "top_p", "max_tokens", "seed"}},
	"anthropic":         {Name: "Anthropic", NeedsKey: true, DefaultBase: "https://api.anthropic.com", EnvKeys: []string{"ANTHROPIC_API_KEY"}, Params: []string{"temperature", "max_tokens"}},
	"gemini":            {Name: "Google Gemini", NeedsKey: true, DefaultBase: "https://generativelanguage.googleapis.com", EnvKeys: []string{"GEMINI_API_KEY", "GOOGLE_API_KEY"}, Params: []string{"temperature", "top_p", "top_k", "max_tokens", "seed"}},
	"llamacpp":          {Name: "llama.cpp", Local: true, DefaultBase: "http://127.0.0.1:8080/v1", Params: []string{"temperature", "top_p", "top_k", "repeat_penalty", "max_tokens", "seed"}},
	"comfyui":           {Name: "ComfyUI", Local: true, DefaultBase: "http://127.0.0.1:8188"},
	"openai-compatible": {Name: "OpenAI-compatible", Params: []string{"temperature", "top_p", "max_tokens", "seed"}},
}

// ProviderConfig is the non-secret configuration, persisted to providers.json.
type ProviderConfig struct {
	ID      string `json:"id"`
	Kind    string `json:"kind"`
	Name    string `json:"name"`
	BaseURL string `json:"base_url,omitempty"` // empty = kind default
	Enabled bool   `json:"enabled"`

	oll        *OllamaRef // where Ollama is now; set by the Registry on the ollama entry
	cloudModel bool       // about a model that Ollama passes on to its cloud: see Registry.forModel
}

func (c ProviderConfig) spec() kindSpec { return kinds[c.Kind] }

// isLocal is decided by where the endpoint lives (see netsafe.go), never by a
// flag the client sends: for user-configurable endpoints it is true only when
// the base URL's host is loopback, link-local or private. Ollama's address comes
// from -ollama, OLLAMA_HOST or detection, and may name a remote host too. Whether
// text for one model stays local also depends on the model: see Registry.forModel.
func (c ProviderConfig) isLocal() bool {
	if c.cloudModel {
		return false
	}
	switch c.Kind {
	case "ollama":
		if c.oll != nil {
			return baseIsLocal(c.oll.Get())
		}
		return baseIsLocal(c.base())
	case "openai-compatible", "llamacpp", "comfyui":
		return baseIsLocal(c.base())
	}
	return c.spec().Local
}
func (c ProviderConfig) base() string {
	if c.BaseURL != "" {
		return strings.TrimRight(c.BaseURL, "/")
	}
	return c.spec().DefaultBase
}

// ───────────────────────── registry ─────────────────────────

var errNoProvider = errors.New("provider not found")

type Registry struct {
	mu       sync.RWMutex
	path     string
	cfgs     []ProviderConfig
	creds    *CredStore
	oll      *OllamaRef
	lan      bool
	lanCloud bool

	cacheMu sync.Mutex
	cache   map[string]cachedModels
}

type cachedModels struct {
	at     time.Time
	models []ModelEntry
}

func NewRegistry(dataDir string, oll *OllamaRef, creds *CredStore, lan, lanCloud bool) (*Registry, error) {
	r := &Registry{path: filepath.Join(dataDir, "providers.json"), creds: creds, oll: oll, lan: lan, lanCloud: lanCloud, cache: map[string]cachedModels{}}
	b, err := os.ReadFile(r.path)
	switch {
	case err == nil:
		if err := json.Unmarshal(b, &r.cfgs); err != nil {
			return nil, fmt.Errorf("providers.json: %w", err)
		}
	case !errors.Is(err, os.ErrNotExist):
		// Starting with defaults here would overwrite the user's custom
		// providers on the next save.
		return nil, fmt.Errorf("providers.json: %w", err)
	}
	// make sure built-ins exist, in a stable order
	for _, id := range []string{"ollama", "llamacpp", "comfyui", "openai", "anthropic", "gemini"} {
		if r.find(id) < 0 {
			r.cfgs = append(r.cfgs, ProviderConfig{ID: id, Kind: id, Name: kinds[id].Name, Enabled: id == "ollama"})
		}
	}
	return r, nil
}

// isOllamaCloudName reports whether name has one of the tags of the models that
// run on ollama.com, such as "kimi-k2:cloud" and "gpt-oss:120b-cloud".
func isOllamaCloudName(name string) bool {
	_, tag, _ := strings.Cut(strings.ToLower(strings.TrimSpace(name)), ":")
	return tag == "cloud" || strings.HasSuffix(tag, "-cloud")
}

// forModel narrows c to one of its models, so that isLocal is false for a model
// a local Ollama only passes on to ollama.com. The name tells for the published
// ones; Ollama itself is asked too, as a copy can have any name.
func (r *Registry) forModel(ctx context.Context, c ProviderConfig, model string) ProviderConfig {
	// For a remote Ollama only the -lan rule below still depends on the model.
	if c.Kind != "ollama" || !c.isLocal() && !r.lanNoCloud() {
		return c
	}
	c.cloudModel = isOllamaCloudName(model)
	if !c.cloudModel && strings.TrimSpace(model) != "" {
		ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		meta, ok := (&ollamaProvider{id: c.ID, base: r.oll.Get()}).modelMeta(ctx, model)
		c.cloudModel = ok && meta.remote
	}
	return c
}

// lanNoCloud reports whether people on the network may use local models only.
func (r *Registry) lanNoCloud() bool { return r.lan && !r.lanCloud }

// GetModel is Get for a request to one model: the config is narrowed to it (see
// forModel), and Ollama's cloud models are refused where cloud providers are.
func (r *Registry) GetModel(ctx context.Context, id, model string) (Provider, ProviderConfig, error) {
	p, c, err := r.Get(id)
	if err != nil {
		return nil, c, err
	}
	c = r.forModel(ctx, c, model)
	if c.cloudModel && r.lanNoCloud() {
		return nil, c, fmt.Errorf("%s runs in Ollama's cloud and is blocked while Guanaco runs with -lan (anyone on the network could use up your Ollama account); restart with -lan-cloud to allow it", model)
	}
	return p, c, nil
}

// bind gives the ollama entry the live Ollama address, which isLocal needs.
func (r *Registry) bind(c ProviderConfig) ProviderConfig {
	if c.Kind == "ollama" {
		c.oll = r.oll
	}
	return c
}

func (r *Registry) find(id string) int {
	for i, c := range r.cfgs {
		if c.ID == id {
			return i
		}
	}
	return -1
}

func (r *Registry) saveLocked() error {
	b, _ := json.MarshalIndent(r.cfgs, "", "  ")
	if err := writeAtomic(r.path, b); err != nil {
		return fmt.Errorf("%w: %w", errStorage, err)
	}
	return nil
}

func (r *Registry) Config(id string) (ProviderConfig, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	if i := r.find(id); i >= 0 {
		return r.bind(r.cfgs[i]), true
	}
	return ProviderConfig{}, false
}

func (r *Registry) Configs() []ProviderConfig {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]ProviderConfig, len(r.cfgs))
	for i, c := range r.cfgs {
		out[i] = r.bind(c)
	}
	return out
}

func (r *Registry) Update(id string, fn func(*ProviderConfig) error) (ProviderConfig, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	i := r.find(id)
	if i < 0 {
		return ProviderConfig{}, errNoProvider
	}
	c := r.bind(r.cfgs[i])
	if err := fn(&c); err != nil {
		return ProviderConfig{}, err
	}
	prev := r.cfgs[i]
	r.cfgs[i] = c
	if err := r.saveLocked(); err != nil {
		r.cfgs[i] = prev
		return ProviderConfig{}, err
	}
	r.invalidate(id)
	return c, nil
}

func (r *Registry) Add(c ProviderConfig) (ProviderConfig, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	c.ID = "c-" + randID()
	r.cfgs = append(r.cfgs, c)
	if err := r.saveLocked(); err != nil {
		r.cfgs = r.cfgs[:len(r.cfgs)-1]
		return ProviderConfig{}, err
	}
	return c, nil
}

func (r *Registry) Remove(id string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	i := r.find(id)
	if i < 0 {
		return errNoProvider
	}
	if r.cfgs[i].Kind != "openai-compatible" {
		return errors.New("built-in providers can't be removed (disable them instead)")
	}
	old := append([]ProviderConfig(nil), r.cfgs...)
	r.cfgs = append(r.cfgs[:i], r.cfgs[i+1:]...)
	if err := r.saveLocked(); err != nil {
		r.cfgs = old
		return err
	}
	r.invalidate(id)
	_ = r.creds.Delete(id)
	return nil
}

func (r *Registry) invalidate(id string) {
	r.cacheMu.Lock()
	delete(r.cache, id)
	r.cacheMu.Unlock()
}

// KeyFor returns the API key and where it came from ("stored", "env:NAME" or "").
func (r *Registry) KeyFor(c ProviderConfig) (string, string) {
	if k, ok := r.creds.Get(c.ID); ok && k != "" {
		return k, "stored"
	}
	for _, e := range c.spec().EnvKeys {
		if v := strings.TrimSpace(os.Getenv(e)); v != "" {
			return v, "env:" + e
		}
	}
	return "", ""
}

// Get resolves a provider strictly: no defaults, no fallbacks. A disabled,
// unknown or unconfigured provider is an error — the caller never silently
// lands on a different (possibly paid) backend.
func (r *Registry) Get(id string) (Provider, ProviderConfig, error) {
	c, ok := r.Config(id)
	if !ok {
		return nil, c, fmt.Errorf("unknown provider %q", id)
	}
	return r.build(c, true)
}

// build constructs the adapter. requireEnabled=false is used by "Test connection".
func (r *Registry) build(c ProviderConfig, requireEnabled bool) (Provider, ProviderConfig, error) {
	if requireEnabled && !c.Enabled {
		return nil, c, fmt.Errorf("%s is disabled — enable it under Providers", c.Name)
	}
	// A remote Ollama was named by whoever started Guanaco and spends no API credits.
	if r.lanNoCloud() && c.Kind != "ollama" && !c.isLocal() {
		return nil, c, fmt.Errorf("%s is blocked while Guanaco runs with -lan (anyone on the network could spend your API credits); restart with -lan-cloud to allow it", c.Name)
	}
	if err := validProviderBase(c.Kind, c.BaseURL); err != nil {
		return nil, c, fmt.Errorf("%s: %v", c.Name, err)
	}
	key, _ := r.KeyFor(c)
	if c.spec().NeedsKey && key == "" {
		return nil, c, fmt.Errorf("%s has no API key — add one under Providers", c.Name)
	}
	switch c.Kind {
	case "ollama":
		return &ollamaProvider{id: c.ID, base: r.oll.Get()}, c, nil
	case "openai":
		return &openAIProvider{id: c.ID, base: c.base(), key: key}, c, nil
	case "openai-compatible":
		if c.base() == "" {
			return nil, c, fmt.Errorf("%s has no base URL", c.Name)
		}
		return &openAIProvider{id: c.ID, base: c.base(), key: key, compat: true, local: c.isLocal()}, c, nil
	case "llamacpp":
		return &openAIProvider{id: c.ID, base: c.base(), key: key, compat: true, local: c.isLocal(), llama: true}, c, nil
	case "comfyui":
		return &comfyProvider{id: c.ID, base: c.base()}, c, nil
	case "anthropic":
		return &anthropicProvider{id: c.ID, base: c.base(), key: key}, c, nil
	case "gemini":
		return &geminiProvider{id: c.ID, base: c.base(), key: key}, c, nil
	}
	return nil, c, fmt.Errorf("unsupported provider kind %q", c.Kind)
}

// Models lists a provider's models, caching remote catalogs for a few minutes.
func (r *Registry) Models(ctx context.Context, c ProviderConfig, fresh bool) ([]ModelEntry, error) {
	ttl := 10 * time.Minute
	if c.Kind == "ollama" || c.isLocal() { // its models come and go with pull and delete
		ttl = 0
	}
	if !fresh && ttl > 0 {
		r.cacheMu.Lock()
		cm, ok := r.cache[c.ID]
		r.cacheMu.Unlock()
		if ok && time.Since(cm.at) < ttl {
			// Hand out a copy: callers annotate entries (catalog sets Local),
			// and mutating the shared cache races with concurrent readers.
			return append([]ModelEntry(nil), cm.models...), nil
		}
	}
	p, _, err := r.build(c, true)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	ms, err := p.Models(ctx)
	if err != nil {
		return nil, err
	}
	for i := range ms {
		annotateModelEntry(&ms[i])
	}
	sort.SliceStable(ms, func(i, j int) bool { return ms[i].ID < ms[j].ID })
	if ttl > 0 {
		r.cacheMu.Lock()
		r.cache[c.ID] = cachedModels{at: time.Now(), models: append([]ModelEntry(nil), ms...)} // a copy, as above
		r.cacheMu.Unlock()
	}
	return ms, nil
}

// validProviderBase is validBaseURL plus the rule that API keys never travel
// in cleartext: providers that need a key, and any endpoint that is not on a
// loopback/private address, must use https.
func validProviderBase(kind, s string) error {
	if err := validBaseURL(s); err != nil || s == "" {
		return err
	}
	u, _ := url.Parse(s)
	if u.Scheme == "https" {
		return nil
	}
	if kinds[kind].NeedsKey {
		return errors.New("this provider sends an API key, so its base URL must use https")
	}
	if kind != "ollama" && !hostIsLocal(u.Hostname()) {
		return errors.New("a remote endpoint must use https (plain http is only for this machine or your local network)")
	}
	return nil
}

func validBaseURL(s string) error {
	if s == "" {
		return nil
	}
	u, err := url.Parse(s)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" {
		return errors.New("base URL must be an http(s) URL")
	}
	if u.User != nil || u.Fragment != "" || u.RawQuery != "" {
		return errors.New("base URL cannot contain credentials, a query string or a fragment")
	}
	return nil
}

// ───────────────────────── shared HTTP helpers ─────────────────────────

// cloudClient carries API keys, so it never follows a redirect: Go drops only
// Authorization and cookies when a redirect changes host, and would forward
// custom key headers (x-api-key, x-goog-api-key) to the new host, even over
// plain http. A provider API answering with a redirect is reported as an error.
var cloudClient = &http.Client{
	Transport: &http.Transport{
		Proxy:                 http.ProxyFromEnvironment,
		DialContext:           (&net.Dialer{Timeout: 15 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
		TLSHandshakeTimeout:   10 * time.Second,
		ResponseHeaderTimeout: 5 * time.Minute,
		IdleConnTimeout:       90 * time.Second,
	},
	CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	},
}

func postJSON(ctx context.Context, u string, body any, hdr map[string]string) (*http.Response, error) {
	return postJSONWith(ctx, cloudClient, u, body, hdr)
}

func postJSONWith(ctx context.Context, client *http.Client, u string, body any, hdr map[string]string) (*http.Response, error) {
	b, err := json.Marshal(body)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, "POST", u, bytes.NewReader(b))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	return client.Do(req)
}

func getJSON(ctx context.Context, u string, hdr map[string]string, out any) error {
	return getJSONWith(ctx, cloudClient, u, hdr, out)
}

func getJSONWith(ctx context.Context, client *http.Client, u string, hdr map[string]string, out any) error {
	req, err := http.NewRequestWithContext(ctx, "GET", u, nil)
	if err != nil {
		return err
	}
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return apiError(resp)
	}
	return json.NewDecoder(io.LimitReader(resp.Body, 32<<20)).Decode(out)
}

// apiError turns any provider's error body into a readable message.
func apiError(resp *http.Response) error {
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	var e struct {
		Error json.RawMessage `json:"error"`
		Msg   string          `json:"message"`
	}
	msg := ""
	if json.Unmarshal(b, &e) == nil {
		var obj struct {
			Message string `json:"message"`
		}
		var s string
		switch {
		case json.Unmarshal(e.Error, &obj) == nil && obj.Message != "":
			msg = obj.Message
		case json.Unmarshal(e.Error, &s) == nil && s != "":
			msg = s
		case e.Msg != "":
			msg = e.Msg
		}
	}
	if msg == "" {
		msg = strings.TrimSpace(string(b))
		msg = truncateRunes(msg, 300)
	}
	if resp.StatusCode >= 300 && resp.StatusCode < 400 {
		return fmt.Errorf("the server redirected to %q (%d); redirects are not followed, so the API key is never sent elsewhere — check the base URL", resp.Header.Get("Location"), resp.StatusCode)
	}
	switch resp.StatusCode {
	case 401, 403:
		return fmt.Errorf("authentication failed (%d): %s", resp.StatusCode, msg)
	case 429:
		return fmt.Errorf("rate limited or out of credits (429): %s", msg)
	}
	if msg == "" {
		msg = resp.Status
	}
	return fmt.Errorf("%s (%d)", msg, resp.StatusCode)
}

// readSSE calls fn for each server-sent event. Returning errStopSSE ends cleanly.
var errStopSSE = errors.New("stop")

func readSSE(r io.Reader, fn func(event, data string) error) error {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 1<<20), 16<<20)
	var event string
	var data strings.Builder
	flush := func() error {
		if data.Len() == 0 {
			event = ""
			return nil
		}
		d := strings.TrimSuffix(data.String(), "\n")
		data.Reset()
		ev := event
		event = ""
		return fn(ev, d)
	}
	for sc.Scan() {
		line := sc.Text()
		switch {
		case line == "":
			if err := flush(); err != nil {
				if err == errStopSSE {
					return nil
				}
				return err
			}
		case strings.HasPrefix(line, ":"):
		case strings.HasPrefix(line, "event:"):
			event = strings.TrimSpace(line[6:])
		case strings.HasPrefix(line, "data:"):
			data.WriteString(strings.TrimPrefix(line[5:], " "))
			data.WriteByte('\n')
		}
	}
	if err := sc.Err(); err != nil {
		return err
	}
	if err := flush(); err != nil && err != errStopSSE {
		return err
	}
	return nil
}

// splitSystem hoists every system message into one string (Anthropic, Gemini).
func splitSystem(msgs []Message) (string, []Message) {
	var sys []string
	var rest []Message
	for _, m := range msgs {
		if m.Role == "system" {
			if s := strings.TrimSpace(m.Content); s != "" {
				sys = append(sys, s)
			}
			continue
		}
		rest = append(rest, m)
	}
	return strings.Join(sys, "\n\n"), rest
}

// streamTimer measures output speed for providers that don't report durations.
type streamTimer struct{ start, first time.Time }

func newTimer() *streamTimer { return &streamTimer{start: time.Now()} }
func (t *streamTimer) tick() {
	if t.first.IsZero() {
		t.first = time.Now()
	}
}
func (t *streamTimer) finish(s *Stats) {
	s.TotalMs = time.Since(t.start).Milliseconds()
	if !t.first.IsZero() {
		s.LoadMs = t.first.Sub(t.start).Milliseconds() // time to first token
		if d := time.Since(t.first).Seconds(); d > 0.05 && s.OutputTokens > 0 {
			s.TPS = float64(s.OutputTokens) / d
		}
	}
}

var (
	reOpenAIReasoning   = regexp.MustCompile(`^(o\d|gpt-5)`)
	reOpenAIChat        = regexp.MustCompile(`^(gpt-|o\d|chatgpt-)`)
	reOpenAIAudioChat   = regexp.MustCompile(`^gpt-(4o(-mini)?-audio|audio)`)
	reOpenAISkip        = regexp.MustCompile(`(audio|realtime|tts|transcribe|image|search|embedding|instruct|moderation|dall-e|whisper|davinci|babbage|codex)`)
	reAudioModelName    = regexp.MustCompile(`(?i)(^|[-_/:.\\])(audio|omni|gemma[-_]?3n|ultravox|voxtral|phi[-_]?4[-_]?multimodal|minicpm[-_]?o|meralion|gemini)`)
	reMusicGenModelName = regexp.MustCompile(`(?i)(^|[-_/:.\\])(ace[-_]?music|ace[-_]?step|musicgen|diffrhythm|heartmula)`)
	reImageGenModelName = regexp.MustCompile(`(?i)(^|[-_/:.\\])(flux([0-9.]|$|[-_.:])|z[-_]?image|sd(xl|1\.?5|2\.?1|3(\.?5)?|$|[-_.:])|stable[-_]?diffusion|qwen[-_]?image|lumina|pixart|auraflow|imagen|dall[-_]?e|hidream)`)
	reVisionModelName   = regexp.MustCompile(`(?i)(^|[-_/:.\\])(vl|vlm|vision|llava|bakllava|moondream|minicpm[-_]?v|minicpm[-_]?o|internvl|pixtral|qwen[0-9.]*[-_]?vl|qwen[0-9.]*[-_]?omni|gemma[-_]?3|gemma[-_]?3n|llama[-_]?3\.2[-_]?vision|llama[-_]?4|phi[-_]?3\.5[-_]?vision|phi[-_]?4[-_]?multimodal|molmo|smolvlm|granite[-_]?vision|mistral[-_]?small[-_]?3\.1|kimi[-_]?vl|glm[-_]?4\.?5v|cogvlm|paligemma)($|[-_/:.\\0-9])`)
	reGemma3TextOnly    = regexp.MustCompile(`(?i)gemma[-_]?3[-_:]?(270m|1b)\b`)
)

func isMusicGenModelName(id string) bool {
	return reMusicGenModelName.MatchString(strings.TrimSpace(id))
}

func isImageGenModelName(id string) bool {
	return reImageGenModelName.MatchString(strings.TrimSpace(id))
}

func isVisionModelName(id string) bool {
	s := strings.TrimSpace(id)
	if !reVisionModelName.MatchString(s) {
		return false
	}
	return !reGemma3TextOnly.MatchString(s)
}

// classifyModelModalities tags a model with its supported modalities:
// "music-gen", "image-gen", or "text" (plus optional "vision" and "audio").
func classifyModelModalities(id string, vision, audio, imageGen, musicGen *bool) []string {
	if (musicGen != nil && *musicGen) || isMusicGenModelName(id) {
		return []string{"music-gen"}
	}
	if (imageGen != nil && *imageGen) || isImageGenModelName(id) {
		return []string{"image-gen"}
	}
	mods := []string{"text"}
	if (vision != nil && *vision) || (vision == nil && isVisionModelName(id)) {
		mods = append(mods, "vision")
	}
	if (audio != nil && *audio) || (audio == nil && reAudioModelName.MatchString(id)) {
		mods = append(mods, "audio")
	}
	return mods
}

// annotateModelEntry normalizes Modalities and modality flags on a ModelEntry
// so music-gen and image-gen models in a shared folder are clearly separated
// from regular text-chat models.
func annotateModelEntry(m *ModelEntry) {
	if m == nil {
		return
	}
	mods := classifyModelModalities(m.ID, m.Vision, m.Audio, m.ImageGen, m.MusicGen)
	m.Modalities = mods
	switch {
	case has(mods, "music-gen"):
		m.MusicGen = boolp(true)
		m.ImageGen = nil
		m.Vision = boolp(false)
		m.Audio = boolp(false)
	case has(mods, "image-gen"):
		m.ImageGen = boolp(true)
		m.MusicGen = nil
		m.Vision = boolp(false)
		m.Audio = boolp(false)
	default:
		if has(mods, "vision") && m.Vision == nil {
			m.Vision = boolp(true)
		}
		if has(mods, "audio") && m.Audio == nil {
			m.Audio = boolp(true)
		}
	}
}

func boolp(b bool) *bool { return &b }

func domainOf(u string) string {
	p, err := url.Parse(u)
	if err != nil || p.Host == "" {
		return u
	}
	return strings.TrimPrefix(p.Hostname(), "www.")
}

// parseImageSize parses a "WxH" string (e.g. "1024x1024") into validated dimensions.
func parseImageSize(size string) (int, int, error) {
	s := strings.ToLower(strings.TrimSpace(size))
	if s == "" {
		return 0, 0, nil
	}
	s = strings.ReplaceAll(s, "×", "x")
	parts := strings.Split(s, "x")
	if len(parts) != 2 {
		return 0, 0, fmt.Errorf("invalid image size %q (expected WxH, e.g. 1024x1024)", size)
	}
	w, err1 := strconv.Atoi(strings.TrimSpace(parts[0]))
	h, err2 := strconv.Atoi(strings.TrimSpace(parts[1]))
	if err1 != nil || err2 != nil || w < 64 || h < 64 || w > 4096 || h > 4096 {
		return 0, 0, fmt.Errorf("image size %q must be between 64x64 and 4096x4096", size)
	}
	return w, h, nil
}

// normalizeBase64Image strips optional data-URI prefixes/whitespace, validates
// base64 encoding, and detects the image MIME type.
func normalizeBase64Image(raw string) (Image, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return Image{}, errors.New("empty image data")
	}
	var mime string
	if strings.HasPrefix(strings.ToLower(s), "data:") {
		comma := strings.IndexByte(s, ',')
		if comma < 0 {
			return Image{}, errors.New("malformed image data URI")
		}
		meta := s[5:comma]
		if semi := strings.IndexByte(meta, ';'); semi >= 0 {
			mime = strings.TrimSpace(meta[:semi])
		} else {
			mime = strings.TrimSpace(meta)
		}
		s = s[comma+1:]
	}
	s = strings.Map(func(r rune) rune {
		if r == '\r' || r == '\n' || r == ' ' || r == '\t' {
			return -1
		}
		return r
	}, s)
	if s == "" {
		return Image{}, errors.New("empty image data")
	}
	var decoded []byte
	var err error
	for _, enc := range []*base64.Encoding{base64.StdEncoding, base64.RawStdEncoding, base64.URLEncoding, base64.RawURLEncoding} {
		decoded, err = enc.DecodeString(s)
		if err == nil {
			break
		}
	}
	if err != nil {
		return Image{}, fmt.Errorf("invalid base64 image data: %w", err)
	}
	im := Image{Mime: mime, Data: base64.StdEncoding.EncodeToString(decoded)}
	im.Mime = im.MimeType()
	return im, nil
}

const maxGeneratedImageBytes = 32 << 20

// openAIImagesTarget normalizes a local OpenAI-compatible server base URL to its
// /v1/images/generations endpoint.
func openAIImagesTarget(base string) string {
	t := strings.TrimRight(strings.TrimSpace(base), "/")
	if strings.HasSuffix(t, "/images/generations") {
		return t
	}
	if strings.HasSuffix(t, "/v1") {
		return t + "/images/generations"
	}
	return t + "/v1/images/generations"
}

// fetchLocalImage downloads an image URL returned by a local image server and
// converts it into a normalized base64 Image. Non-local URLs are refused.
func fetchLocalImage(ctx context.Context, base, rawURL, key string) (Image, error) {
	s := strings.TrimSpace(rawURL)
	if s == "" {
		return Image{}, errors.New("empty image URL")
	}
	if strings.HasPrefix(strings.ToLower(s), "data:") {
		return normalizeBase64Image(s)
	}
	u, err := url.Parse(s)
	if err != nil {
		return Image{}, fmt.Errorf("invalid image URL: %w", err)
	}
	baseURL, berr := url.Parse(strings.TrimSpace(base))
	if !u.IsAbs() {
		if berr != nil || !baseURL.IsAbs() {
			return Image{}, errors.New("cannot resolve relative image URL")
		}
		u = baseURL.ResolveReference(u)
	}
	if (u.Scheme != "http" && u.Scheme != "https") || !hostIsLocal(u.Hostname()) {
		return Image{}, errors.New("refusing to fetch generated image from non-local address")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return Image{}, err
	}
	if key != "" && berr == nil && strings.EqualFold(u.Host, baseURL.Host) {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	resp, err := localHTTPClient.Do(req)
	if err != nil {
		return Image{}, fmt.Errorf("could not fetch generated image: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return Image{}, fmt.Errorf("image server returned %d when fetching generated image", resp.StatusCode)
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, maxGeneratedImageBytes+1))
	if err != nil {
		return Image{}, err
	}
	if len(b) == 0 {
		return Image{}, errors.New("image server returned empty image")
	}
	if len(b) > maxGeneratedImageBytes {
		return Image{}, errors.New("generated image exceeds 32 MB limit")
	}
	ct := resp.Header.Get("Content-Type")
	if semi := strings.IndexByte(ct, ';'); semi >= 0 {
		ct = strings.TrimSpace(ct[:semi])
	}
	im := Image{Mime: ct, Data: base64.StdEncoding.EncodeToString(b)}
	im.Mime = im.MimeType()
	return im, nil
}

const maxGeneratedAudioBytes = 64 << 20

// detectGeneratedAudioMime sniffs audio bytes (and falls back to Content-Type)
// to return a canonical (mime, format) pair for generated music tracks.
func detectGeneratedAudioMime(ct string, data []byte) (string, string) {
	if len(data) >= 4 && string(data[:4]) == "fLaC" {
		return "audio/flac", "flac"
	}
	if len(data) >= 12 && string(data[:4]) == "RIFF" && string(data[8:12]) == "WAVE" {
		return "audio/wav", "wav"
	}
	if len(data) >= 4 && string(data[:4]) == "OggS" {
		return "audio/ogg", "ogg"
	}
	if (len(data) >= 3 && string(data[:3]) == "ID3") || (len(data) >= 2 && data[0] == 0xFF && (data[1]&0xE0) == 0xE0) {
		return "audio/mpeg", "mp3"
	}
	ct = strings.ToLower(strings.TrimSpace(ct))
	if semi := strings.IndexByte(ct, ';'); semi >= 0 {
		ct = strings.TrimSpace(ct[:semi])
	}
	switch ct {
	case "audio/flac", "audio/x-flac":
		return "audio/flac", "flac"
	case "audio/wav", "audio/x-wav", "audio/wave":
		return "audio/wav", "wav"
	case "audio/ogg", "application/ogg":
		return "audio/ogg", "ogg"
	case "audio/mpeg", "audio/mp3":
		return "audio/mpeg", "mp3"
	}
	return "audio/wav", "wav"
}

// normalizeBase64Audio strips optional data-URI prefixes/whitespace, validates
// base64 encoding, and detects the audio MIME type and format.
func normalizeBase64Audio(raw, hintMime string) (Audio, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return Audio{}, errors.New("empty audio data")
	}
	mime := strings.TrimSpace(hintMime)
	if strings.HasPrefix(strings.ToLower(s), "data:") {
		comma := strings.IndexByte(s, ',')
		if comma < 0 {
			return Audio{}, errors.New("malformed audio data URI")
		}
		meta := s[5:comma]
		if semi := strings.IndexByte(meta, ';'); semi >= 0 {
			mime = strings.TrimSpace(meta[:semi])
		} else {
			mime = strings.TrimSpace(meta)
		}
		s = s[comma+1:]
	}
	s = strings.Map(func(r rune) rune {
		if r == '\r' || r == '\n' || r == ' ' || r == '\t' {
			return -1
		}
		return r
	}, s)
	if s == "" {
		return Audio{}, errors.New("empty audio data")
	}
	var decoded []byte
	var err error
	for _, enc := range []*base64.Encoding{base64.StdEncoding, base64.RawStdEncoding, base64.URLEncoding, base64.RawURLEncoding} {
		decoded, err = enc.DecodeString(s)
		if err == nil {
			break
		}
	}
	if err != nil {
		return Audio{}, fmt.Errorf("invalid base64 audio data: %w", err)
	}
	if len(decoded) > maxGeneratedAudioBytes {
		return Audio{}, errors.New("generated audio exceeds 64 MB limit")
	}
	m, f := detectGeneratedAudioMime(mime, decoded)
	return Audio{Format: f, Mime: m, Data: base64.StdEncoding.EncodeToString(decoded)}, nil
}

// fetchLocalAudio downloads an audio URL returned by a local music server and
// converts it into a normalized base64 Audio. Non-local URLs are refused.
func fetchLocalAudio(ctx context.Context, base, rawURL string) (Audio, error) {
	s := strings.TrimSpace(rawURL)
	if s == "" {
		return Audio{}, errors.New("empty audio URL")
	}
	if strings.HasPrefix(strings.ToLower(s), "data:") {
		return normalizeBase64Audio(s, "")
	}
	u, err := url.Parse(s)
	if err != nil {
		return Audio{}, fmt.Errorf("invalid audio URL: %w", err)
	}
	baseURL, berr := url.Parse(strings.TrimSpace(base))
	if !u.IsAbs() {
		if berr != nil || !baseURL.IsAbs() {
			return Audio{}, errors.New("cannot resolve relative audio URL")
		}
		u = baseURL.ResolveReference(u)
	}
	if (u.Scheme != "http" && u.Scheme != "https") || !hostIsLocal(u.Hostname()) {
		return Audio{}, errors.New("refusing to fetch generated audio from non-local address")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return Audio{}, err
	}
	resp, err := localAPIClient.Do(req)
	if err != nil {
		return Audio{}, fmt.Errorf("could not fetch generated audio: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return Audio{}, fmt.Errorf("music server returned %d when fetching generated audio", resp.StatusCode)
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, maxGeneratedAudioBytes+1))
	if err != nil {
		return Audio{}, err
	}
	if len(b) == 0 {
		return Audio{}, errors.New("music server returned empty audio")
	}
	if len(b) > maxGeneratedAudioBytes {
		return Audio{}, errors.New("generated audio exceeds 64 MB limit")
	}
	m, f := detectGeneratedAudioMime(resp.Header.Get("Content-Type"), b)
	return Audio{Format: f, Mime: m, Data: base64.StdEncoding.EncodeToString(b)}, nil
}
