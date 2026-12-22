package main

import (
	"context"
	"crypto/rand"
	_ "embed"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

//go:embed workflows/zimage_api.json
var defaultZImageWorkflowJSON []byte

//go:embed workflows/acestep_api.json
var defaultACEStepWorkflowJSON []byte

const (
	comfyZImageModelID  = "z-image-turbo"
	comfyACEStepModelID = "ace-step-1.5"
)

var (
	comfyPollInterval = 500 * time.Millisecond
	comfyJobTimeout   = time.Hour        // one queued prompt, waiting in ComfyUI's queue included
	comfyStopTimeout  = 10 * time.Second // for ComfyUI to drop a cancelled prompt
)

// comfyQueueCheckEvery is how many history polls pass between looks at the queue.
const comfyQueueCheckEvery = 4

// comfyProvider exposes ComfyUI's built-in workflows (Z-Image-Turbo and
// ACE-Step 1.5) in the unified provider registry and model catalog.
type comfyProvider struct {
	id   string
	base string
}

func (p *comfyProvider) Models(ctx context.Context) ([]ModelEntry, error) {
	return []ModelEntry{
		{
			Provider:   p.id,
			ID:         comfyZImageModelID,
			Name:       "Z-Image-Turbo (ComfyUI)",
			Local:      true,
			ImageGen:   boolp(true),
			Modalities: []string{"image-gen"},
		},
		{
			Provider:   p.id,
			ID:         comfyACEStepModelID,
			Name:       "ACE-Step 1.5 (ComfyUI)",
			Local:      true,
			MusicGen:   boolp(true),
			Modalities: []string{"music-gen"},
		},
	}, nil
}

func (p *comfyProvider) Stream(ctx context.Context, req *ChatRequest, onDelta func(Delta)) (*Stats, error) {
	return nil, errors.New("ComfyUI generates images and music — use /image, /music, or ask a chat model with tools enabled")
}

// Test probes GET <base>/system_stats for the "Test connection" button.
func (p *comfyProvider) Test(ctx context.Context) (int, error) {
	u := strings.TrimRight(strings.TrimSpace(p.base), "/") + "/system_stats"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return 0, err
	}
	resp, err := localHTTPClient.Do(req)
	if err != nil {
		return 0, fmt.Errorf("cannot reach ComfyUI at %s (it will auto-start on generation if configured)", p.base)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return 0, apiError(resp)
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<20))
	return 2, nil
}

// randomComfySeed returns a positive 53-bit random seed (safe for JSON float64 & ComfyUI).
func randomComfySeed() int64 {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return time.Now().UnixNano() & ((1 << 50) - 1)
	}
	v := int64(binary.LittleEndian.Uint64(b[:]) & ((1 << 50) - 1))
	if v == 0 {
		v = 1
	}
	return v
}

func comfyLinkTarget(v any) (string, bool) {
	arr, ok := v.([]any)
	if !ok || len(arr) < 2 {
		return "", false
	}
	id, ok := arr[0].(string)
	return id, ok && id != ""
}

func parseWorkflowJSON(raw []byte) (map[string]map[string]any, error) {
	var wf map[string]map[string]any
	if err := json.Unmarshal(raw, &wf); err != nil {
		return nil, fmt.Errorf("invalid ComfyUI workflow JSON: %w", err)
	}
	if len(wf) == 0 {
		return nil, errors.New("ComfyUI workflow JSON is empty")
	}
	return wf, nil
}

func sortedNodeIDs(wf map[string]map[string]any) []string {
	ids := make([]string, 0, len(wf))
	for id := range wf {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return ids
}

func nodeClassType(node map[string]any) string {
	s, _ := node["class_type"].(string)
	return s
}

func nodeTitle(node map[string]any) string {
	meta, _ := node["_meta"].(map[string]any)
	s, _ := meta["title"].(string)
	return s
}

func nodeInputs(node map[string]any) map[string]any {
	if node == nil {
		return nil
	}
	in, ok := node["inputs"].(map[string]any)
	if !ok || in == nil {
		in = map[string]any{}
		node["inputs"] = in
	}
	return in
}

func setSeedInput(wf map[string]map[string]any, inputs map[string]any, seed int64) {
	if inputs == nil {
		return
	}
	if targetID, ok := comfyLinkTarget(inputs["seed"]); ok {
		if targetNode, exists := wf[targetID]; exists {
			tIn := nodeInputs(targetNode)
			if _, hasVal := tIn["value"]; hasVal {
				tIn["value"] = seed
				return
			}
			if _, hasSeed := tIn["seed"]; hasSeed {
				tIn["seed"] = seed
				return
			}
		}
	}
	inputs["seed"] = seed
}

type zImagePatchMeta struct {
	Seed   int64
	Steps  int
	Width  int
	Height int
}

// patchZImageWorkflow clones the Z-Image-Turbo workflow (built-in default or
// custom override) and dynamically injects prompt, negative prompt, size
// (default 1024x1024), steps=12 (configurable via --steps), cfg=1.0, euler,
// simple, and a randomized (or explicit) seed.
func patchZImageWorkflow(customJSON string, req *ImageGenRequest) (map[string]map[string]any, zImagePatchMeta, error) {
	raw := defaultZImageWorkflowJSON
	if s := strings.TrimSpace(customJSON); s != "" {
		raw = []byte(s)
	}
	wf, err := parseWorkflowJSON(raw)
	if err != nil {
		return nil, zImagePatchMeta{}, err
	}

	seed := randomComfySeed()
	if req.Seed != nil && *req.Seed >= 0 {
		seed = int64(*req.Seed)
	}
	steps := req.Steps
	if steps <= 0 {
		steps = 12
	}
	width, height := req.Width, req.Height
	if (width <= 0 || height <= 0) && strings.TrimSpace(req.Size) != "" {
		if w, h, perr := parseImageSize(req.Size); perr == nil && w > 0 && h > 0 {
			width, height = w, h
		}
	}
	if width <= 0 || height <= 0 {
		width, height = 1024, 1024
	}

	ids := sortedNodeIDs(wf)
	var samplerID string
	for _, id := range ids {
		ct := nodeClassType(wf[id])
		if ct == "KSampler" || ct == "KSamplerAdvanced" {
			samplerID = id
			break
		}
	}

	var posID, negID, latentID string
	if samplerID != "" {
		sIn := nodeInputs(wf[samplerID])
		setSeedInput(wf, sIn, seed)
		sIn["steps"] = steps
		sIn["cfg"] = 1.0
		sIn["sampler_name"] = "euler"
		sIn["scheduler"] = "simple"

		posID, _ = comfyLinkTarget(sIn["positive"])
		negID, _ = comfyLinkTarget(sIn["negative"])
		latentID, _ = comfyLinkTarget(sIn["latent_image"])
	}

	// Inject positive prompt (follow KSampler.positive link, else fallback by class_type).
	if posID != "" && wf[posID] != nil {
		nodeInputs(wf[posID])["text"] = req.Prompt
	} else {
		for _, id := range ids {
			if id == negID {
				continue
			}
			if nodeClassType(wf[id]) == "CLIPTextEncode" {
				title := strings.ToLower(nodeTitle(wf[id]))
				if !strings.Contains(title, "negative") {
					nodeInputs(wf[id])["text"] = req.Prompt
					posID = id
					break
				}
			}
		}
	}

	// Inject negative prompt only if explicitly provided; otherwise keep workflow default.
	if neg := strings.TrimSpace(req.NegativePrompt); neg != "" {
		if negID != "" && wf[negID] != nil {
			nodeInputs(wf[negID])["text"] = neg
		} else {
			for _, id := range ids {
				if id == posID {
					continue
				}
				if nodeClassType(wf[id]) == "CLIPTextEncode" {
					nodeInputs(wf[id])["text"] = neg
					break
				}
			}
		}
	}

	// Inject image size & batch size into EmptySD3LatentImage / EmptyLatentImage.
	if latentID == "" {
		for _, id := range ids {
			ct := nodeClassType(wf[id])
			if ct == "EmptySD3LatentImage" || ct == "EmptyLatentImage" {
				latentID = id
				break
			}
		}
	}
	if latentID != "" && wf[latentID] != nil {
		lIn := nodeInputs(wf[latentID])
		if width > 0 && height > 0 {
			lIn["width"] = width
			lIn["height"] = height
		} else {
			if w, ok := lIn["width"].(float64); ok && w > 0 {
				width = int(w)
			}
			if h, ok := lIn["height"].(float64); ok && h > 0 {
				height = int(h)
			}
		}
		if req.N > 0 {
			lIn["batch_size"] = req.N
		}
	}

	return wf, zImagePatchMeta{
		Seed:   seed,
		Steps:  steps,
		Width:  width,
		Height: height,
	}, nil
}

var (
	reMusicBPM     = regexp.MustCompile(`(?i)\b(\d{2,3})\s*bpm\b`)
	reMusicKey     = regexp.MustCompile(`(?i)\b([A-G](?:#|b)?)\s+(major|minor|maj|min)\b`)
	reMusicSection = regexp.MustCompile(`(?i)\[(?:intro|verse|pre-?chorus|chorus|bridge|outro|hook|drop|solo|break|interlude)[^\]]*\]`)
)

func resolveACEStepBPM(explicit int, rawTags string) int {
	if explicit > 0 {
		return explicit
	}
	if m := reMusicBPM.FindStringSubmatch(rawTags); len(m) == 2 {
		if n, err := strconv.Atoi(m[1]); err == nil && n >= 40 && n <= 240 {
			return n
		}
	}
	return 110
}

func resolveACEStepKeyscale(explicit, rawTags string) string {
	if ks := strings.TrimSpace(explicit); ks != "" {
		return ks
	}
	if m := reMusicKey.FindStringSubmatch(rawTags); len(m) == 3 {
		note := strings.ToUpper(m[1][:1]) + m[1][1:]
		qual := strings.ToLower(m[2])
		if strings.HasPrefix(qual, "maj") {
			return note + " major"
		}
		return note + " minor"
	}
	l := strings.ToLower(rawTags)
	for _, bright := range []string{"happy", "upbeat", "bright", "cheerful", "pop", "summer", "sunny", "funk", "disco", "folk", "uplifting", "joyful", "acoustic"} {
		if strings.Contains(l, bright) {
			return "F major"
		}
	}
	return "C minor"
}

func resolveACEStepTimeSignature(explicit string) string {
	ts := strings.TrimSpace(explicit)
	if ts == "" {
		return "4"
	}
	if num, _, ok := strings.Cut(ts, "/"); ok && strings.TrimSpace(num) != "" {
		return strings.TrimSpace(num)
	}
	return ts
}

func isShortCasualMusicPrompt(rawTags string) bool {
	s := strings.TrimSpace(rawTags)
	if s == "" {
		return false
	}
	nonEmptyParts := 0
	for _, p := range strings.Split(s, ",") {
		if strings.TrimSpace(p) != "" {
			nonEmptyParts++
		}
	}
	return nonEmptyParts < 3 && len(strings.Fields(s)) <= 12
}

func studioMixTagsForPrompt(rawTags string) string {
	l := strings.ToLower(rawTags)
	switch {
	case strings.Contains(l, "lofi") || strings.Contains(l, "lo-fi") || strings.Contains(l, "chillhop"):
		return "lo-fi hip hop, warm Rhodes electric piano, dusty vinyl crackle, mellow boom-bap drums, deep sub bass, relaxed atmosphere, warm analog studio mix"
	case strings.Contains(l, "synthwave") || strings.Contains(l, "retrowave") || strings.Contains(l, "cyberpunk") || strings.Contains(l, "80s"):
		return "synthwave, lush analog poly-synths, arpeggiated synth bass, punchy gated reverb drums, shimmering lead synth, nostalgic neon atmosphere, wide stereo studio mix"
	case strings.Contains(l, "jazz") || strings.Contains(l, "bossa") || strings.Contains(l, "swing"):
		return "smooth jazz, expressive grand piano, warm upright double bass, brushed acoustic drums, mellow brass accents, intimate room acoustics, warm studio master"
	case strings.Contains(l, "rock") || strings.Contains(l, "metal") || strings.Contains(l, "punk") || strings.Contains(l, "indie"):
		return "dynamic rock arrangement, layered electric guitars, punchy acoustic drum kit, driving bass guitar, energetic dynamics, crisp wide stereo studio mix"
	case strings.Contains(l, "orchestra") || strings.Contains(l, "cinematic") || strings.Contains(l, "epic") || strings.Contains(l, "soundtrack") || strings.Contains(l, "cello") || strings.Contains(l, "violin") || strings.Contains(l, "piano"):
		return "cinematic orchestral production, lush legato strings, expressive acoustic piano, resonant low brass swells, subtle atmospheric percussion, wide concert hall reverb, rich dynamic mix"
	case strings.Contains(l, "techno") || strings.Contains(l, "house") || strings.Contains(l, "edm") || strings.Contains(l, "electronic") || strings.Contains(l, "trance") || strings.Contains(l, "dnb") || strings.Contains(l, "dubstep"):
		return "electronic production, punchy kick drum, crisp hi-hats, evolving analog synth leads, deep sub bass, lush atmospheric pads, polished club-ready stereo mix"
	case strings.Contains(l, "hip hop") || strings.Contains(l, "hip-hop") || strings.Contains(l, "rap") || strings.Contains(l, "trap") || strings.Contains(l, "drill") || strings.Contains(l, "beat"):
		return "modern hip-hop production, deep 808 sub bass, crisp hi-hats, snappy snare, moody melodic keys, atmospheric synth pads, clean punchy studio mix"
	case strings.Contains(l, "acoustic") || strings.Contains(l, "folk") || strings.Contains(l, "country") || strings.Contains(l, "ballad") || strings.Contains(l, "guitar"):
		return "warm acoustic production, fingerpicked steel-string guitar, soft shaker percussion, gentle upright bass, intimate studio room tone, natural balanced mix"
	case strings.Contains(l, "ambient") || strings.Contains(l, "meditation") || strings.Contains(l, "sleep") || strings.Contains(l, "rain"):
		return "lush ambient soundscape, warm evolving synth pads, shimmering reverb tails, subtle organic textures, spacious wide stereo mix"
	case strings.Contains(l, "pop") || strings.Contains(l, "funk") || strings.Contains(l, "disco") || strings.Contains(l, "r&b") || strings.Contains(l, "soul"):
		return "polished studio pop production, groovy bassline, crisp tight drums, shimmering electric keys, layered melodic hooks, radio-ready balanced mix"
	default:
		return "rich layered instrumentation, expressive melodic lead, supportive bassline, crisp tight percussion, atmospheric texture, polished studio mix, clear stereo separation"
	}
}

func appendMissingTags(base string, extras ...string) string {
	lower := strings.ToLower(base)
	out := strings.TrimSpace(base)
	for _, ex := range extras {
		for _, tok := range strings.Split(ex, ",") {
			t := strings.TrimSpace(tok)
			if t == "" {
				continue
			}
			if strings.Contains(lower, strings.ToLower(t)) {
				continue
			}
			if out == "" {
				out = t
			} else {
				out += ", " + t
			}
			lower += ", " + strings.ToLower(t)
		}
	}
	return out
}

func structureLyricsWithSections(lyrics string) string {
	lyrics = strings.TrimSpace(lyrics)
	if lyrics == "" || reMusicSection.MatchString(lyrics) {
		return lyrics
	}
	lines := []string{}
	for _, ln := range strings.Split(lyrics, "\n") {
		if t := strings.TrimSpace(ln); t != "" {
			lines = append(lines, t)
		}
	}
	if len(lines) <= 2 {
		return "[intro]\n[verse]\n" + strings.Join(lines, "\n") + "\n[chorus]\n" + strings.Join(lines, "\n") + "\n[outro]"
	}
	mid := len(lines) / 2
	return "[intro]\n[verse]\n" + strings.Join(lines[:mid], "\n") + "\n[chorus]\n" + strings.Join(lines[mid:], "\n") + "\n[outro]"
}

// normalizeACEStepInputs enforces ACE-Step 1.5 vocal-mode conventions and
// auto-enriches short casual prompts with structured genre/instrumentation/mix
// tags and [intro] [verse] [chorus] [outro] section cues.
func normalizeACEStepInputs(tags, lyrics string, instrumental bool, bpm int, keyscale string) (string, string) {
	tags = strings.TrimSpace(tags)
	lyrics = strings.TrimSpace(lyrics)
	casual := isShortCasualMusicPrompt(tags)

	if casual {
		extras := []string{studioMixTagsForPrompt(tags)}
		if bpm > 0 && !reMusicBPM.MatchString(tags) {
			extras = append(extras, fmt.Sprintf("%d BPM", bpm))
		}
		if keyscale != "" && !reMusicKey.MatchString(tags) {
			extras = append(extras, keyscale)
		}
		tags = appendMissingTags(tags, extras...)
	}

	if instrumental || lyrics == "" || strings.EqualFold(lyrics, "[instrumental]") {
		if casual {
			lyrics = "[intro]\n[instrumental]\n[verse]\n[instrumental]\n[chorus]\n[instrumental]\n[outro]"
		} else {
			lyrics = "[instrumental]"
		}
		tags = appendMissingTags(tags, "instrumental")
	} else {
		lyrics = structureLyricsWithSections(lyrics)
	}
	return tags, lyrics
}

type aceStepPatchMeta struct {
	Tags          string
	Lyrics        string
	Seed          int64
	Steps         int
	Duration      int
	BPM           int
	Keyscale      string
	TimeSignature string
}

// patchACEStepWorkflow clones the ACE-Step 1.5 workflow (built-in default or
// custom override) and dynamically injects production-quality settings:
// generate_audio_codes=true on TextEncodeAceStepAudio1.5, KSampler steps=16
// and cfg=1.5, bpm (default 110), keyscale (default C minor / F major),
// timesignature="4", enriched tags/section cues, duration, and seed.
func patchACEStepWorkflow(customJSON string, req *musicGenAPIReq) (map[string]map[string]any, aceStepPatchMeta, error) {
	raw := defaultACEStepWorkflowJSON
	if s := strings.TrimSpace(customJSON); s != "" {
		raw = []byte(s)
	}
	wf, err := parseWorkflowJSON(raw)
	if err != nil {
		return nil, aceStepPatchMeta{}, err
	}

	rawTags := strings.TrimSpace(req.Tags)
	if rawTags == "" {
		rawTags = strings.TrimSpace(req.Prompt)
	}
	bpm := resolveACEStepBPM(req.BPM, rawTags)
	keyscale := resolveACEStepKeyscale(req.Keyscale, rawTags)
	timeSig := resolveACEStepTimeSignature(req.TimeSignature)
	tags, lyrics := normalizeACEStepInputs(rawTags, req.Lyrics, req.Instrumental, bpm, keyscale)

	seed := randomComfySeed()
	if req.Seed != nil && *req.Seed >= 0 {
		seed = int64(*req.Seed)
	}
	steps := req.Steps
	if steps <= 0 {
		steps = 16
	}
	duration := req.Duration

	ids := sortedNodeIDs(wf)
	var samplerID, encodeID, latentID string
	for _, id := range ids {
		ct := nodeClassType(wf[id])
		switch {
		case samplerID == "" && (ct == "KSampler" || ct == "KSamplerAdvanced"):
			samplerID = id
		case encodeID == "" && strings.Contains(ct, "TextEncodeAceStepAudio"):
			encodeID = id
		case latentID == "" && (strings.Contains(ct, "EmptyAceStep") || strings.Contains(ct, "LatentAudio")):
			latentID = id
		}
	}

	if samplerID != "" {
		sIn := nodeInputs(wf[samplerID])
		setSeedInput(wf, sIn, seed)
		sIn["steps"] = steps
		sIn["cfg"] = 1.5
		if posID, ok := comfyLinkTarget(sIn["positive"]); ok && wf[posID] != nil && strings.Contains(nodeClassType(wf[posID]), "TextEncodeAceStepAudio") {
			encodeID = posID
		}
		if latID, ok := comfyLinkTarget(sIn["latent_image"]); ok && wf[latID] != nil {
			latentID = latID
		}
	}

	if encodeID != "" && wf[encodeID] != nil {
		eIn := nodeInputs(wf[encodeID])
		eIn["tags"] = tags
		eIn["lyrics"] = lyrics
		eIn["generate_audio_codes"] = true
		eIn["bpm"] = bpm
		eIn["keyscale"] = keyscale
		eIn["timesignature"] = timeSig
		setSeedInput(wf, eIn, seed)
		if duration > 0 {
			eIn["duration"] = duration
		} else if d, ok := eIn["duration"].(float64); ok && d > 0 {
			duration = int(d)
		}
		if lang := strings.TrimSpace(req.Language); lang != "" {
			eIn["language"] = lang
		}
	}

	if latentID != "" && wf[latentID] != nil {
		lIn := nodeInputs(wf[latentID])
		if duration > 0 {
			lIn["seconds"] = duration
		} else if s, ok := lIn["seconds"].(float64); ok && s > 0 {
			duration = int(s)
		}
	}

	return wf, aceStepPatchMeta{
		Tags:          tags,
		Lyrics:        lyrics,
		Seed:          seed,
		Steps:         steps,
		Duration:      duration,
		BPM:           bpm,
		Keyscale:      keyscale,
		TimeSignature: timeSig,
	}, nil
}

type comfyOutputFile struct {
	Filename  string `json:"filename"`
	Subfolder string `json:"subfolder"`
	Type      string `json:"type"`
}

type comfyDownloadedFile struct {
	Filename    string
	ContentType string
	Data        []byte
}

// unloadLlamaVRAM queries GET <llamaRoot>/models on a local router-mode
// llama-server and calls POST <llamaRoot>/models/unload?wait=1 ({"model": id})
// for any loaded/loading/sleeping model so llama-server releases all GPU VRAM
// before ComfyUI allocates weights (preventing CUDA OOM on 8 GB GPUs).
func unloadLlamaVRAM(ctx context.Context, llamaBaseURL string, onStatus func(string)) {
	root := llamaRoot(strings.TrimSpace(llamaBaseURL))
	if root == "" || !baseIsLocal(root) {
		return
	}
	listCtx, cancelList := context.WithTimeout(ctx, 5*time.Second)
	defer cancelList()
	req, err := http.NewRequestWithContext(listCtx, http.MethodGet, root+"/models", nil)
	if err != nil {
		return
	}
	resp, err := localHTTPClient.Do(req)
	if err != nil {
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4<<10))
		return
	}
	var out struct {
		Data []struct {
			ID     string `json:"id"`
			Status *struct {
				Value string `json:"value"`
			} `json:"status"`
		} `json:"data"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 8<<20)).Decode(&out); err != nil {
		return
	}

	var toUnload []string
	for _, d := range out.Data {
		if d.ID == "" || d.Status == nil {
			continue
		}
		switch strings.ToLower(strings.TrimSpace(d.Status.Value)) {
		case "loaded", "loading", "sleeping":
			toUnload = append(toUnload, d.ID)
		}
	}
	if len(toUnload) == 0 {
		return
	}
	if onStatus != nil {
		onStatus("Unloading llama.cpp model to free GPU VRAM…")
	}

	unloadedAny := false
	for _, id := range toUnload {
		uCtx, cancelU := context.WithTimeout(ctx, 30*time.Second)
		uResp, uErr := postJSONWith(uCtx, localHTTPClient, root+"/models/unload?wait=1", map[string]string{"model": id}, nil)
		cancelU()
		if uErr != nil {
			log.Printf("comfyui: POST %s/models/unload for %q failed: %v", root, id, uErr)
			continue
		}
		_, _ = io.Copy(io.Discard, io.LimitReader(uResp.Body, 4<<10))
		uResp.Body.Close()
		if uResp.StatusCode == http.StatusOK {
			unloadedAny = true
			log.Printf("comfyui: unloaded llama.cpp model %q before ComfyUI job", id)
		} else {
			log.Printf("comfyui: POST %s/models/unload for %q returned %d", root, id, uResp.StatusCode)
		}
	}
	if unloadedAny {
		llamaCtxCache.Clear()
	}
}

// freeComfyVRAM sends POST <baseURL>/free {"unload_models": true, "free_memory": true}
// using a fresh short-lived context so VRAM is returned to llama.cpp even when
// the caller's context timed out or was cancelled.
func freeComfyVRAM(baseURL string) {
	root := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if root == "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	resp, err := postJSONWith(ctx, localHTTPClient, root+"/free", map[string]bool{
		"unload_models": true,
		"free_memory":   true,
	}, nil)
	if err != nil {
		log.Printf("comfyui: POST %s/free failed: %v", root, err)
		return
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4<<10))
	resp.Body.Close()
}

// runComfyWorkflow executes a patched workflow against ComfyUI:
//  1. Serializes all ComfyUI image/music jobs via a single shared VRAM queue
//  2. Unloads any loaded llama.cpp model so GPU VRAM is free before ComfyUI runs
//  3. Auto-starts ComfyUI headlessly on localhost if not listening
//  4. Queues POST /prompt, polls GET /history/{id}, downloads GET /view bytes
//  5. Resets the comfyManager handle & reports comfyui.log tail on crash
//  6. Always triggers POST /free on return (unless ComfyUI crashed)
func (m *comfyManager) runComfyWorkflow(
	ctx context.Context,
	baseURL string,
	customCmd string,
	llamaBaseURL string,
	workflow map[string]map[string]any,
	outputKind string, // "images" | "audio"
	maxBytes int64,
	onStatus func(string),
) ([]comfyDownloadedFile, error) {
	release, err := m.AcquireJob(ctx)
	if err != nil {
		return nil, err
	}
	defer release()

	if llamaBaseURL != "" {
		unloadLlamaVRAM(ctx, llamaBaseURL, onStatus)
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
	}

	root := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if root == "" {
		root = defaultComfyUIURL
	}
	if err := m.EnsureRunning(ctx, root, customCmd, onStatus); err != nil {
		return nil, err
	}
	// Always free ComfyUI VRAM back to llama.cpp once this job ends, even on error/timeout.
	crashed := false
	defer func() {
		if !crashed {
			freeComfyVRAM(root)
		}
	}()

	if onStatus != nil {
		if outputKind == "audio" {
			onStatus("Generating music with ComfyUI (ACE-Step 1.5)…")
		} else {
			onStatus("Generating image with ComfyUI (Z-Image-Turbo)…")
		}
	}

	clientID := "guanaco-" + randID()
	resp, err := postJSONWith(ctx, localAPIClient, root+"/prompt", map[string]any{
		"prompt":    workflow,
		"client_id": clientID,
	}, map[string]string{"Accept": "application/json"})
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, fmt.Errorf("cannot submit prompt to ComfyUI at %s: %w", root, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("ComfyUI /prompt error: %w", apiError(resp))
	}

	var qResp struct {
		PromptID   string          `json:"prompt_id"`
		Error      json.RawMessage `json:"error"`
		NodeErrors map[string]any  `json:"node_errors"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(&qResp); err != nil {
		return nil, fmt.Errorf("unexpected ComfyUI /prompt response: %w", err)
	}
	if len(qResp.NodeErrors) > 0 {
		b, _ := json.Marshal(qResp.NodeErrors)
		return nil, fmt.Errorf("ComfyUI workflow node error: %s", truncateRunes(string(b), 400))
	}
	if len(qResp.Error) > 0 && string(qResp.Error) != "null" && string(qResp.Error) != `""` {
		return nil, fmt.Errorf("ComfyUI error: %s", truncateRunes(string(qResp.Error), 400))
	}
	if strings.TrimSpace(qResp.PromptID) == "" {
		return nil, errors.New("ComfyUI did not return a prompt_id")
	}

	files, didCrash, err := m.pollComfyHistory(ctx, root, qResp.PromptID, outputKind)
	if didCrash {
		crashed = true
	} else if err != nil {
		// Stopped or given up on: ComfyUI must be off the GPU before the job slot is released.
		cancelComfyPrompt(root, qResp.PromptID)
	}
	if err != nil {
		return nil, err
	}
	if len(files) == 0 {
		return nil, fmt.Errorf("ComfyUI completed prompt %s but produced no %s output", qResp.PromptID, outputKind)
	}

	out := make([]comfyDownloadedFile, 0, len(files))
	for _, f := range files {
		dl, err := fetchComfyView(ctx, root, f, maxBytes)
		if err != nil {
			return nil, err
		}
		out = append(out, dl)
	}
	return out, nil
}

type comfyHistoryEntry struct {
	Outputs map[string]map[string]json.RawMessage `json:"outputs"`
	Status  *struct {
		StatusStr string `json:"status_str"`
		Completed bool   `json:"completed"`
		Messages  [][]any `json:"messages"`
	} `json:"status"`
}

// comfyQueueState reports whether a prompt is running or waiting in ComfyUI.
// ok is false when the queue could not be read.
func comfyQueueState(ctx context.Context, root, promptID string) (running, pending, ok bool) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, root+"/queue", nil)
	if err != nil {
		return false, false, false
	}
	resp, err := localAPIClient.Do(req)
	if err != nil {
		return false, false, false
	}
	defer resp.Body.Close()
	// Each item is [number, prompt_id, workflow, …].
	var q struct {
		Running [][]json.RawMessage `json:"queue_running"`
		Pending [][]json.RawMessage `json:"queue_pending"`
	}
	if resp.StatusCode != http.StatusOK || json.NewDecoder(io.LimitReader(resp.Body, 64<<20)).Decode(&q) != nil || q.Running == nil || q.Pending == nil {
		return false, false, false
	}
	holds := func(items [][]json.RawMessage) bool {
		for _, it := range items {
			var id string
			if len(it) > 1 && json.Unmarshal(it[1], &id) == nil && id == promptID {
				return true
			}
		}
		return false
	}
	return holds(q.Running), holds(q.Pending), true
}

// cancelComfyPrompt takes a prompt out of ComfyUI's queue, interrupts it if it
// is running, and waits briefly for it to stop. It has its own context, since
// the caller's is usually the one that was cancelled.
func cancelComfyPrompt(root, promptID string) {
	ctx, cancel := context.WithTimeout(context.Background(), comfyStopTimeout)
	defer cancel()
	post := func(path string, body any) {
		resp, err := postJSONWith(ctx, localAPIClient, root+path, body, nil)
		if err != nil {
			log.Printf("comfyui: POST %s%s failed: %v", root, path, err)
			return
		}
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4<<10))
		resp.Body.Close()
	}
	post("/queue", map[string]any{"delete": []string{promptID}})
	// Older versions ignore prompt_id and interrupt whatever is running, so ask
	// only when that is this prompt, not one queued from ComfyUI's own page.
	running, _, ok := comfyQueueState(ctx, root, promptID)
	if ok && !running {
		return
	}
	post("/interrupt", map[string]string{"prompt_id": promptID})
	for ok && running {
		select {
		case <-ctx.Done():
			log.Printf("comfyui: prompt %s is still running after it was interrupted", promptID)
			return
		case <-time.After(comfyPollInterval):
		}
		running, _, ok = comfyQueueState(ctx, root, promptID)
	}
}

func (m *comfyManager) pollComfyHistory(ctx context.Context, root, promptID, outputKind string) ([]comfyOutputFile, bool, error) {
	ctx, cancel := context.WithTimeoutCause(ctx, comfyJobTimeout, fmt.Errorf("ComfyUI did not finish within %s", comfyJobTimeout))
	defer cancel()
	histURL := root + "/history/" + url.PathEscape(promptID)
	procDone := m.processDone()
	missing := 0 // looks in a row that found the prompt neither finished nor queued
	for poll := 1; ; poll++ {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, histURL, nil)
		if err != nil {
			return nil, false, err
		}
		req.Header.Set("Accept", "application/json")
		resp, err := localAPIClient.Do(req)
		if err != nil {
			if ctx.Err() != nil {
				return nil, false, context.Cause(ctx)
			}
			m.resetAfterCrash()
			if tail := m.logTail(1200); tail != "" {
				return nil, true, fmt.Errorf("ComfyUI crashed while polling history (%w)\n\ncomfyui.log tail:\n%s", err, tail)
			}
			return nil, true, fmt.Errorf("lost connection to ComfyUI while polling history: %w", err)
		}
		if resp.StatusCode >= 200 && resp.StatusCode < 300 {
			var hist map[string]comfyHistoryEntry
			decErr := json.NewDecoder(io.LimitReader(resp.Body, 16<<20)).Decode(&hist)
			resp.Body.Close()
			if decErr == nil {
				if entry, ok := hist[promptID]; ok {
					if entry.Status != nil && strings.EqualFold(entry.Status.StatusStr, "error") {
						return nil, false, errors.New(extractComfyHistoryError(entry))
					}
					files := extractComfyOutputs(entry.Outputs, outputKind)
					if len(files) > 0 {
						return files, false, nil
					}
					if entry.Status != nil && entry.Status.Completed {
						return nil, false, nil
					}
				}
			}
		} else {
			err := apiError(resp)
			resp.Body.Close()
			return nil, false, fmt.Errorf("ComfyUI /history error: %w", err)
		}

		// A prompt removed from the queue in ComfyUI's own page never gets a
		// history entry. Look twice: it may have finished since the poll above.
		if missing > 0 || poll%comfyQueueCheckEvery == 0 {
			if running, pending, ok := comfyQueueState(ctx, root, promptID); ok && !running && !pending {
				if missing++; missing > 1 {
					return nil, false, errors.New("the job was removed from ComfyUI's queue before it finished")
				}
			} else {
				missing = 0
			}
		}

		timer := time.NewTimer(comfyPollInterval)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil, false, context.Cause(ctx)
		case <-procDone:
			timer.Stop()
			m.resetAfterCrash()
			if tail := m.logTail(1200); tail != "" {
				return nil, true, fmt.Errorf("ComfyUI process crashed while polling history\n\ncomfyui.log tail:\n%s", tail)
			}
			return nil, true, errors.New("ComfyUI process crashed while polling history (see comfyui.log)")
		case <-timer.C:
		}
	}
}

func extractComfyHistoryError(entry comfyHistoryEntry) string {
	if entry.Status != nil {
		for _, msg := range entry.Status.Messages {
			if len(msg) >= 2 {
				if tag, _ := msg[0].(string); tag == "execution_error" {
					if detail, ok := msg[1].(map[string]any); ok {
						if em, _ := detail["exception_message"].(string); strings.TrimSpace(em) != "" {
							return "ComfyUI execution error: " + strings.TrimSpace(em)
						}
					}
				}
			}
		}
	}
	return "ComfyUI workflow execution failed"
}

func extractComfyOutputs(outputs map[string]map[string]json.RawMessage, outputKind string) []comfyOutputFile {
	keys := []string{"images"}
	if outputKind == "audio" {
		keys = []string{"audio", "audios"}
	}
	nodeIDs := make([]string, 0, len(outputs))
	for id := range outputs {
		nodeIDs = append(nodeIDs, id)
	}
	sort.Strings(nodeIDs)

	var primary, fallback []comfyOutputFile
	for _, id := range nodeIDs {
		nodeOut := outputs[id]
		for _, k := range keys {
			raw, ok := nodeOut[k]
			if !ok || len(raw) == 0 {
				continue
			}
			var items []comfyOutputFile
			if json.Unmarshal(raw, &items) != nil {
				continue
			}
			for _, it := range items {
				if strings.TrimSpace(it.Filename) == "" {
					continue
				}
				if it.Type == "" || it.Type == "output" {
					primary = append(primary, it)
				} else {
					fallback = append(fallback, it)
				}
			}
		}
	}
	if len(primary) > 0 {
		return primary
	}
	return fallback
}

func fetchComfyView(ctx context.Context, root string, f comfyOutputFile, maxBytes int64) (comfyDownloadedFile, error) {
	q := url.Values{}
	q.Set("filename", f.Filename)
	if f.Subfolder != "" {
		q.Set("subfolder", f.Subfolder)
	}
	typ := f.Type
	if typ == "" {
		typ = "output"
	}
	q.Set("type", typ)

	u := root + "/view?" + q.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return comfyDownloadedFile{}, err
	}
	resp, err := localAPIClient.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return comfyDownloadedFile{}, ctx.Err()
		}
		return comfyDownloadedFile{}, fmt.Errorf("failed to fetch ComfyUI /view output %q: %w", f.Filename, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return comfyDownloadedFile{}, fmt.Errorf("ComfyUI /view returned %d for %q", resp.StatusCode, f.Filename)
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, maxBytes+1))
	if err != nil {
		return comfyDownloadedFile{}, err
	}
	if len(b) == 0 {
		return comfyDownloadedFile{}, fmt.Errorf("ComfyUI /view returned empty file %q", f.Filename)
	}
	if int64(len(b)) > maxBytes {
		return comfyDownloadedFile{}, fmt.Errorf("ComfyUI output %q exceeds size limit", f.Filename)
	}
	ct := resp.Header.Get("Content-Type")
	if semi := strings.IndexByte(ct, ';'); semi >= 0 {
		ct = strings.TrimSpace(ct[:semi])
	}
	return comfyDownloadedFile{
		Filename:    f.Filename,
		ContentType: ct,
		Data:        b,
	}, nil
}

// ───────────────────────── App helpers for ComfyUI ─────────────────────────

func (a *App) comfyMgr() *comfyManager {
	if a.comfy != nil {
		return a.comfy
	}
	a.comfyOnce.Do(func() {
		a.comfyLazy = newComfyManager("")
	})
	return a.comfyLazy
}

// resolveComfyUIURL returns the configured ComfyUI base URL, defaulting to
// http://127.0.0.1:8188.
func (a *App) resolveComfyUIURL() string {
	if a.reg != nil {
		if c, ok := a.reg.Config("comfyui"); ok && strings.TrimSpace(c.BaseURL) != "" {
			return strings.TrimRight(strings.TrimSpace(c.BaseURL), "/")
		}
	}
	if u := a.savedSetting("comfyuiUrl"); u != "" {
		return strings.TrimRight(u, "/")
	}
	return defaultComfyUIURL
}

func (a *App) isComfyUIEnabled() bool {
	if a.reg != nil {
		if c, ok := a.reg.Config("comfyui"); ok && c.Enabled {
			return true
		}
	}
	return false
}

func (a *App) comfyLaunchCommand() string {
	return a.savedSetting("comfyuiCommand")
}

func (a *App) resolveLocalLlamaRoot() string {
	if a.reg == nil {
		return ""
	}
	root, ok := a.localLlama()
	if !ok {
		return ""
	}
	return root
}

// generateComfyImage executes the embedded (or overridden) Z-Image-Turbo
// workflow on ComfyUI and returns the generated image bytes + metadata.
func (a *App) generateComfyImage(ctx context.Context, req *ImageGenRequest, onStatus func(string)) (*ImageGenResult, zImagePatchMeta, error) {
	rawURL := a.resolveComfyUIURL()
	base, err := requireLocalServiceURL(rawURL, "ComfyUI")
	if err != nil {
		return nil, zImagePatchMeta{}, err
	}
	wf, meta, err := patchZImageWorkflow(a.savedSetting("comfyuiImageWorkflow"), req)
	if err != nil {
		return nil, meta, err
	}
	started := time.Now()
	files, err := a.comfyMgr().runComfyWorkflow(ctx, strings.TrimRight(base.String(), "/"), a.comfyLaunchCommand(), a.resolveLocalLlamaRoot(), wf, "images", maxGeneratedImageBytes, onStatus)
	if err != nil {
		return nil, meta, err
	}
	imgs := make([]Image, 0, len(files))
	for _, f := range files {
		im := Image{Mime: f.ContentType, Data: base64.StdEncoding.EncodeToString(f.Data)}
		im.Mime = im.MimeType()
		imgs = append(imgs, im)
	}
	return &ImageGenResult{
		Images:  imgs,
		Model:   comfyZImageModelID,
		TotalMs: time.Since(started).Milliseconds(),
	}, meta, nil
}

// generateComfyMusic executes the embedded (or overridden) ACE-Step 1.5
// workflow on ComfyUI and returns the generated audio bytes + metadata.
func (a *App) generateComfyMusic(ctx context.Context, req *musicGenAPIReq, onStatus func(string)) ([]Audio, aceStepPatchMeta, int64, error) {
	rawURL := a.resolveComfyUIURL()
	base, err := requireLocalServiceURL(rawURL, "ComfyUI")
	if err != nil {
		return nil, aceStepPatchMeta{}, 0, err
	}
	wf, meta, err := patchACEStepWorkflow(a.savedSetting("comfyuiMusicWorkflow"), req)
	if err != nil {
		return nil, meta, 0, err
	}
	started := time.Now()
	files, err := a.comfyMgr().runComfyWorkflow(ctx, strings.TrimRight(base.String(), "/"), a.comfyLaunchCommand(), a.resolveLocalLlamaRoot(), wf, "audio", maxGeneratedAudioBytes, onStatus)
	if err != nil {
		return nil, meta, 0, err
	}
	audios := make([]Audio, 0, len(files))
	for _, f := range files {
		m, fmtName := detectGeneratedAudioMime(f.ContentType, f.Data)
		audios = append(audios, Audio{
			Format: fmtName,
			Mime:   m,
			Data:   base64.StdEncoding.EncodeToString(f.Data),
		})
	}
	return audios, meta, time.Since(started).Milliseconds(), nil
}
