package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

var testMP3Bytes = []byte("ID3\x03\x00\x00\x00\x00\x00\x00fake-mp3-audio-payload")

func TestPatchZImageWorkflow(t *testing.T) {
	seed := 1337
	wf, meta, err := patchZImageWorkflow("", &ImageGenRequest{
		Prompt:         "a luminous cyberpunk fox in Kyoto rain",
		NegativePrompt: "blurry, watermark",
		Size:           "1280x720",
		Seed:           &seed,
		N:              2,
	})
	if err != nil {
		t.Fatal(err)
	}
	if meta.Seed != 1337 || meta.Steps != 12 || meta.Width != 1280 || meta.Height != 720 {
		t.Fatalf("unexpected meta: %+v", meta)
	}
	// Exact node IDs from cmd/guanaco/workflows/zimage_api.json
	if got := nodeInputs(wf["67"])["text"]; got != "a luminous cyberpunk fox in Kyoto rain" {
		t.Fatalf("node 67 positive text = %v", got)
	}
	if got := nodeInputs(wf["71"])["text"]; got != "blurry, watermark" {
		t.Fatalf("node 71 negative text = %v", got)
	}
	lIn := nodeInputs(wf["68"])
	if lIn["width"] != 1280 || lIn["height"] != 720 || lIn["batch_size"] != 2 {
		t.Fatalf("node 68 latent = %+v", lIn)
	}
	kIn := nodeInputs(wf["70"])
	if kIn["seed"] != int64(1337) || kIn["steps"] != 12 || kIn["cfg"] != 1.0 || kIn["sampler_name"] != "euler" || kIn["scheduler"] != "simple" {
		t.Fatalf("node 70 ksampler = %+v", kIn)
	}

	// Omitted seed randomizes; omitted size defaults to 1024x1024; explicit --steps overrides default 12.
	wf2, meta2, err := patchZImageWorkflow("", &ImageGenRequest{Prompt: "sunset over alpine lake", Steps: 18})
	if err != nil {
		t.Fatal(err)
	}
	if meta2.Seed <= 0 || meta2.Steps != 18 || meta2.Width != 1024 || meta2.Height != 1024 {
		t.Fatalf("unexpected meta2: %+v", meta2)
	}
	if neg, _ := nodeInputs(wf2["71"])["text"].(string); !strings.Contains(neg, "low quality") {
		t.Fatalf("default negative prompt overwritten: %q", neg)
	}

	// Custom workflow override with different node IDs maps dynamically via links,
	// and omitted size still defaults to 1024x1024.
	custom := `{
		"10": {"class_type": "CLIPTextEncode", "inputs": {"text": "old pos"}},
		"11": {"class_type": "CLIPTextEncode", "inputs": {"text": "old neg"}},
		"12": {"class_type": "EmptySD3LatentImage", "inputs": {"width": 512, "height": 512, "batch_size": 1}},
		"20": {"class_type": "KSampler", "inputs": {"seed": 1, "steps": 20, "cfg": 7, "sampler_name": "dpmpp", "scheduler": "karras", "positive": ["10", 0], "negative": ["11", 0], "latent_image": ["12", 0]}}
	}`
	wf3, meta3, err := patchZImageWorkflow(custom, &ImageGenRequest{Prompt: "custom prompt"})
	if err != nil {
		t.Fatal(err)
	}
	if nodeInputs(wf3["10"])["text"] != "custom prompt" {
		t.Fatalf("custom positive node not patched: %+v", wf3["10"])
	}
	if nodeInputs(wf3["12"])["width"] != 1024 || nodeInputs(wf3["12"])["height"] != 1024 {
		t.Fatalf("custom latent node did not default to 1024x1024: %+v", wf3["12"])
	}
	if nodeInputs(wf3["20"])["steps"] != 12 || nodeInputs(wf3["20"])["cfg"] != 1.0 || nodeInputs(wf3["20"])["sampler_name"] != "euler" || nodeInputs(wf3["20"])["scheduler"] != "simple" {
		t.Fatalf("custom sampler not patched: %+v", wf3["20"])
	}
	if meta3.Seed <= 0 || meta3.Steps != 12 || meta3.Width != 1024 || meta3.Height != 1024 {
		t.Fatalf("unexpected custom meta3: %+v", meta3)
	}
}

func TestPatchACEStepWorkflowVocalModes(t *testing.T) {
	seed := 9001

	// 1. Structured instrumental-only prompt when lyrics omitted.
	wf, meta, err := patchACEStepWorkflow("", &musicGenAPIReq{
		Tags:     "warm lo-fi hip hop, 85 BPM, dusty vinyl, rhodes piano",
		Duration: 45,
		Seed:     &seed,
	})
	if err != nil {
		t.Fatal(err)
	}
	if meta.Lyrics != "[instrumental]" || !strings.Contains(strings.ToLower(meta.Tags), "instrumental") {
		t.Fatalf("instrumental normalization failed: tags=%q lyrics=%q", meta.Tags, meta.Lyrics)
	}
	if meta.Steps != 16 || meta.Duration != 45 || meta.Seed != 9001 || meta.BPM != 85 || meta.TimeSignature != "4" || meta.Keyscale != "C minor" {
		t.Fatalf("unexpected meta: %+v", meta)
	}
	// Exact node IDs from cmd/guanaco/workflows/acestep_api.json:
	// "109" = PrimitiveInt seed, "94" = TextEncodeAceStepAudio1.5, "98" = EmptyAceStep1.5LatentAudio, "3" = KSampler
	if got := nodeInputs(wf["109"])["value"]; got != int64(9001) {
		t.Fatalf("node 109 PrimitiveInt seed = %v, want 9001", got)
	}
	e94 := nodeInputs(wf["94"])
	if e94["lyrics"] != "[instrumental]" || e94["duration"] != 45 || e94["generate_audio_codes"] != true || e94["bpm"] != 85 || e94["keyscale"] != "C minor" || e94["timesignature"] != "4" {
		t.Fatalf("node 94 inputs = %+v", e94)
	}
	if got := nodeInputs(wf["98"])["seconds"]; got != 45 {
		t.Fatalf("node 98 seconds = %v", got)
	}
	k3 := nodeInputs(wf["3"])
	if k3["steps"] != 16 || k3["cfg"] != 1.5 {
		t.Fatalf("node 3 ksampler = %+v, want steps=16 cfg=1.5", k3)
	}

	// 2. Short casual prompt auto-enriches with genre/instrumentation/mix tags,
	//    [intro] [verse] [chorus] [outro] section cues, default bpm=110, keyscale, and timesignature="4".
	wfCasual, metaCasual, err := patchACEStepWorkflow("", &musicGenAPIReq{
		Prompt:   "upbeat synthwave drive",
		Duration: 30,
	})
	if err != nil {
		t.Fatal(err)
	}
	if metaCasual.BPM != 110 || metaCasual.Keyscale != "F major" || metaCasual.TimeSignature != "4" || metaCasual.Steps != 16 {
		t.Fatalf("casual defaults wrong: %+v", metaCasual)
	}
	for _, wantTag := range []string{"upbeat synthwave drive", "analog", "mix", "110 BPM", "instrumental"} {
		if !strings.Contains(strings.ToLower(metaCasual.Tags), strings.ToLower(wantTag)) {
			t.Fatalf("enriched tags %q missing %q", metaCasual.Tags, wantTag)
		}
	}
	for _, cue := range []string{"[intro]", "[verse]", "[chorus]", "[outro]", "[instrumental]"} {
		if !strings.Contains(metaCasual.Lyrics, cue) {
			t.Fatalf("enriched lyrics %q missing %q", metaCasual.Lyrics, cue)
		}
	}
	if nodeInputs(wfCasual["94"])["generate_audio_codes"] != true {
		t.Fatalf("generate_audio_codes not enabled on node 94")
	}

	// 3. Explicit --instrumental flag overrides non-empty lyrics.
	_, metaInst, err := patchACEStepWorkflow("", &musicGenAPIReq{
		Tags:         "synthwave, 110 BPM",
		Lyrics:       "[verse]\nignored",
		Instrumental: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(metaInst.Lyrics, "[instrumental]") || strings.Contains(metaInst.Lyrics, "ignored") || !strings.Contains(metaInst.Tags, "instrumental") {
		t.Fatalf("instrumental flag failed: %+v", metaInst)
	}

	// 4. Vocal-only / a cappella mode with explicit --bpm and --key overrides.
	wfAcap, metaAcap, err := patchACEStepWorkflow("", &musicGenAPIReq{
		Tags:     "a cappella, solo female vocals, intimate reverb, 88 BPM",
		Lyrics:   "[verse]\nSing into the quiet night\n[chorus]\nVoices rising into light",
		Duration: 60,
		BPM:      88,
		Keyscale: "D minor",
	})
	if err != nil {
		t.Fatal(err)
	}
	if metaAcap.Lyrics != "[verse]\nSing into the quiet night\n[chorus]\nVoices rising into light" {
		t.Fatalf("a cappella lyrics altered: %q", metaAcap.Lyrics)
	}
	if nodeInputs(wfAcap["94"])["bpm"] != 88 || nodeInputs(wfAcap["94"])["keyscale"] != "D minor" {
		t.Fatalf("optional bpm/keyscale not injected: %+v", wfAcap["94"])
	}

	// 5. Full vocal track.
	_, metaFull, err := patchACEStepWorkflow("", &musicGenAPIReq{
		Tags:     "indie rock, 120 BPM, electric guitar, driving drums, warm male vocals",
		Lyrics:   "[verse]\nDriving down the coastal road\n[chorus]\nTurn the radio up loud",
		Duration: 90,
	})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(strings.ToLower(metaFull.Tags), "instrumental") || !strings.Contains(metaFull.Lyrics, "[chorus]") {
		t.Fatalf("full vocal track corrupted: %+v", metaFull)
	}
}

func TestComfyUIImageMusicVRAMSerializationAndFree(t *testing.T) {
	oldPoll := comfyPollInterval
	comfyPollInterval = 5 * time.Millisecond
	defer func() { comfyPollInterval = oldPoll }()

	var (
		mu          sync.Mutex
		inFlight    atomic.Int32
		maxInFlight atomic.Int32
		freeCalls   atomic.Int32
		failNext    atomic.Bool
		promptSeq   atomic.Int32
		prompts     = map[string]string{} // promptID -> "images"|"audio"
		gotPromptWF map[string]map[string]any
	)

	comfySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/system_stats":
			jsonOut(w, map[string]any{"system": map[string]any{"os": "windows"}})
		case r.Method == http.MethodPost && r.URL.Path == "/prompt":
			cur := inFlight.Add(1)
			for {
				prev := maxInFlight.Load()
				if cur <= prev || maxInFlight.CompareAndSwap(prev, cur) {
					break
				}
			}
			var body struct {
				Prompt map[string]map[string]any `json:"prompt"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			time.Sleep(35 * time.Millisecond) // hold job open to catch any concurrent overlap
			if failNext.Swap(false) {
				inFlight.Add(-1)
				http.Error(w, `{"error":"simulated OOM"}`, http.StatusInternalServerError)
				return
			}
			pid := fmt.Sprintf("p-%d", promptSeq.Add(1))
			kind := "images"
			for _, node := range body.Prompt {
				if ct, _ := node["class_type"].(string); strings.Contains(ct, "AceStep") {
					kind = "audio"
				}
			}
			mu.Lock()
			prompts[pid] = kind
			gotPromptWF = body.Prompt
			mu.Unlock()
			jsonOut(w, map[string]any{"prompt_id": pid})
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/history/"):
			pid := strings.TrimPrefix(r.URL.Path, "/history/")
			mu.Lock()
			kind := prompts[pid]
			mu.Unlock()
			if kind == "audio" {
				jsonOut(w, map[string]any{
					pid: map[string]any{
						"status": map[string]any{"status_str": "success", "completed": true},
						"outputs": map[string]any{
							"111": map[string]any{
								"audio": []map[string]any{{"filename": "track.mp3", "subfolder": "audio", "type": "output"}},
							},
						},
					},
				})
			} else {
				jsonOut(w, map[string]any{
					pid: map[string]any{
						"status": map[string]any{"status_str": "success", "completed": true},
						"outputs": map[string]any{
							"9": map[string]any{
								"images": []map[string]any{{"filename": "out.png", "subfolder": "", "type": "output"}},
							},
						},
					},
				})
			}
		case r.Method == http.MethodGet && r.URL.Path == "/view":
			if r.URL.Query().Get("filename") == "track.mp3" {
				w.Header().Set("Content-Type", "audio/mpeg")
				w.Write(testMP3Bytes)
			} else {
				w.Header().Set("Content-Type", "image/png")
				w.Write(testPNGBytes)
			}
			inFlight.Add(-1)
		case r.Method == http.MethodPost && r.URL.Path == "/free":
			var body map[string]bool
			_ = json.NewDecoder(r.Body).Decode(&body)
			if !body["unload_models"] || !body["free_memory"] {
				t.Errorf("unexpected /free payload: %+v", body)
			}
			freeCalls.Add(1)
			w.WriteHeader(http.StatusOK)
		default:
			http.NotFound(w, r)
		}
	}))
	defer comfySrv.Close()

	a := newImageTestApp(t, "http://127.0.0.1:1")
	a.comfy = newComfyManager(t.TempDir())
	if _, err := a.reg.Update("comfyui", func(c *ProviderConfig) error {
		c.BaseURL = comfySrv.URL
		c.Enabled = true
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	// Run image and music generation concurrently: shared mutex must serialize them.
	var wg sync.WaitGroup
	var imgRec, musRec *httptest.ResponseRecorder
	wg.Add(2)
	go func() {
		defer wg.Done()
		imgRec = serve(a, "POST", "/api/images/generate", `{"provider":"comfyui","prompt":"golden retriever in snow","size":"1024x768"}`)
	}()
	go func() {
		defer wg.Done()
		musRec = serve(a, "POST", "/api/music/generate", `{"provider":"comfyui","prompt":"ambient cello and rain","duration":30}`)
	}()
	wg.Wait()

	if imgRec.Code != http.StatusOK {
		t.Fatalf("comfy image status %d: %s", imgRec.Code, imgRec.Body)
	}
	if musRec.Code != http.StatusOK {
		t.Fatalf("comfy music status %d: %s", musRec.Code, musRec.Body)
	}
	if maxInFlight.Load() != 1 {
		t.Fatalf("VRAM guardrail violated: maxInFlight = %d, want 1", maxInFlight.Load())
	}
	if freeCalls.Load() != 2 {
		t.Fatalf("expected 2 /free calls after 2 jobs, got %d", freeCalls.Load())
	}

	var imgResp imageGenAPIResp
	if err := json.Unmarshal(imgRec.Body.Bytes(), &imgResp); err != nil {
		t.Fatal(err)
	}
	if len(imgResp.Images) != 1 || imgResp.Images[0].Mime != "image/png" || imgResp.Images[0].Data != base64.StdEncoding.EncodeToString(testPNGBytes) {
		t.Fatalf("unexpected comfy image response: %+v", imgResp)
	}
	if imgResp.Steps != 12 || imgResp.Size != "1024x768" || imgResp.Provider != "comfyui" {
		t.Fatalf("unexpected comfy image meta: %+v", imgResp)
	}

	var musResp musicGenAPIResp
	if err := json.Unmarshal(musRec.Body.Bytes(), &musResp); err != nil {
		t.Fatal(err)
	}
	if len(musResp.Audio) != 1 || musResp.Audio[0].Format != "mp3" || musResp.Audio[0].Data != base64.StdEncoding.EncodeToString(testMP3Bytes) {
		t.Fatalf("unexpected comfy music response: %+v", musResp)
	}
	if musResp.Steps != 16 || musResp.Duration != 30 || musResp.BPM != 110 || musResp.TimeSignature != "4" || !strings.Contains(musResp.Lyrics, "[instrumental]") || !strings.Contains(musResp.Lyrics, "[intro]") || !strings.Contains(musResp.Tags, "instrumental") {
		t.Fatalf("unexpected comfy music meta: %+v", musResp)
	}
	_ = gotPromptWF

	// Verify /free is STILL triggered when ComfyUI returns an error.
	failNext.Store(true)
	errRec := serve(a, "POST", "/api/images/generate", `{"provider":"comfyui","prompt":"should fail"}`)
	if errRec.Code != http.StatusBadGateway {
		t.Fatalf("expected 502 on ComfyUI error, got %d: %s", errRec.Code, errRec.Body)
	}
	if freeCalls.Load() != 3 {
		t.Fatalf("expected /free to be called even on job error (got %d calls, want 3)", freeCalls.Load())
	}
}

func TestResolveComfyLaunchAutoDetectWindowsDesktop(t *testing.T) {
	// 1. Newer Windows ComfyUI Desktop layout: ComfyUI-Installs\ComfyUI\ComfyUI + ComfyUI-Shared\models
	localApp := t.TempDir()
	desktopRoot := filepath.Join(localApp, "Comfy-Desktop")
	installRoot := filepath.Join(desktopRoot, "ComfyUI-Installs", "ComfyUI", "ComfyUI")
	pyPath := filepath.Join(installRoot, ".venv", "Scripts", "python.exe")
	mainPath := filepath.Join(installRoot, "main.py")
	modelsDir := filepath.Join(desktopRoot, "ComfyUI-Shared", "models")
	if err := os.MkdirAll(filepath.Dir(pyPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(modelsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(pyPath, []byte("stub"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(mainPath, []byte("# main"), 0o600); err != nil {
		t.Fatal(err)
	}

	env := func(k string) string {
		if k == "LOCALAPPDATA" {
			return localApp
		}
		return ""
	}
	exe, args, workDir, err := resolveComfyLaunch("", "127.0.0.1", 8188, "windows", env)
	if err != nil {
		t.Fatalf("auto-detect failed: %v", err)
	}
	if exe != pyPath || workDir != filepath.Dir(mainPath) {
		t.Fatalf("exe=%q workDir=%q", exe, workDir)
	}
	joined := strings.Join(args, " ")
	for _, want := range []string{mainPath, "--listen 127.0.0.1", "--port 8188", "--models-directory " + modelsDir} {
		if !strings.Contains(joined, want) {
			t.Fatalf("args %q missing %q", joined, want)
		}
	}
	if strings.Contains(joined, "--normalvram") {
		t.Fatalf("args %q must not include --normalvram by default", joined)
	}

	// 2. Legacy layout without ComfyUI-Shared\models omits --models-directory and still omits --normalvram.
	legacyLocal := t.TempDir()
	legacyRoot := filepath.Join(legacyLocal, "Comfy-Desktop")
	legacyPy := filepath.Join(legacyRoot, ".venv", "Scripts", "python.exe")
	legacyMain := filepath.Join(legacyRoot, "ComfyUI", "main.py")
	if err := os.MkdirAll(filepath.Dir(legacyPy), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(legacyMain), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(legacyPy, []byte("stub"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(legacyMain, []byte("# main"), 0o600); err != nil {
		t.Fatal(err)
	}
	exeLeg, argsLeg, _, err := resolveComfyLaunch("", "127.0.0.1", 8188, "windows", func(k string) string {
		if k == "LOCALAPPDATA" {
			return legacyLocal
		}
		return ""
	})
	if err != nil {
		t.Fatalf("legacy auto-detect failed: %v", err)
	}
	joinedLeg := strings.Join(argsLeg, " ")
	if exeLeg != legacyPy || strings.Contains(joinedLeg, "--models-directory") || strings.Contains(joinedLeg, "--normalvram") {
		t.Fatalf("unexpected legacy launch: exe=%q args=%v", exeLeg, argsLeg)
	}

	// 3. Custom directory path works the same way, and COMFYUI_VRAM_FLAG=--highvram is honored opt-in.
	envHigh := func(k string) string {
		if k == "COMFYUI_VRAM_FLAG" {
			return "--highvram"
		}
		return ""
	}
	exe2, args2, _, err := resolveComfyLaunch(desktopRoot, "127.0.0.1", 8189, "windows", envHigh)
	if err != nil {
		t.Fatalf("custom dir failed: %v", err)
	}
	joined2 := strings.Join(args2, " ")
	if exe2 != pyPath || !strings.Contains(joined2, "--highvram") || !strings.Contains(joined2, "--port 8189") || !strings.Contains(joined2, "--models-directory "+modelsDir) {
		t.Fatalf("custom dir launch: exe=%q args=%v", exe2, args2)
	}

	// 4. Custom quoted command line preserves Windows backslashes and appends missing --listen/--port.
	exe3, args3, _, err := resolveComfyLaunch(`"C:\My Comfy\.venv\Scripts\python.exe" "C:\My Comfy\ComfyUI\main.py" --highvram`, "127.0.0.1", 8188, "windows", func(string) string { return "" })
	if err != nil {
		t.Fatalf("custom cmd failed: %v", err)
	}
	if exe3 != `C:\My Comfy\.venv\Scripts\python.exe` || args3[0] != `C:\My Comfy\ComfyUI\main.py` {
		t.Fatalf("custom cmd parsed wrong: exe=%q args=%v", exe3, args3)
	}
	if !strings.Contains(strings.Join(args3, " "), "--listen 127.0.0.1 --port 8188") {
		t.Fatalf("custom cmd missing listen/port: %v", args3)
	}
}

func TestComfyHelperProcess(t *testing.T) {
	if os.Getenv("GO_WANT_COMFY_HELPER") != "1" {
		return
	}
	time.Sleep(30 * time.Second)
}

func TestComfyAutoStartPollsSystemStatsAndStopsCleanly(t *testing.T) {
	oldTimeout := comfyStartTimeout
	oldPoll := comfyStartPollInterval
	comfyStartTimeout = 5 * time.Second
	comfyStartPollInterval = 15 * time.Millisecond
	defer func() {
		comfyStartTimeout = oldTimeout
		comfyStartPollInterval = oldPoll
	}()

	var ready atomic.Bool
	var started atomic.Int32
	m := newComfyManager(t.TempDir())
	m.probeFn = func(ctx context.Context, baseURL string) bool {
		return ready.Load()
	}
	m.startFn = func(ctx context.Context, exe string, args []string, workDir string, logFile *os.File) (*exec.Cmd, error) {
		started.Add(1)
		cmd := exec.CommandContext(context.Background(), os.Args[0], "-test.run=^TestComfyHelperProcess$")
		cmd.Env = append(os.Environ(), "GO_WANT_COMFY_HELPER=1")
		cmd.Stdout = logFile
		cmd.Stderr = logFile
		hideWindow(cmd)
		setProcessGroup(cmd)
		if err := cmd.Start(); err != nil {
			return nil, err
		}
		go func() {
			time.Sleep(30 * time.Millisecond)
			ready.Store(true)
		}()
		return cmd, nil
	}

	var statusMsgs []string
	// Pick a high ephemeral unused loopback port.
	if err := m.EnsureRunning(context.Background(), "http://127.0.0.1:59887", "python main.py --normalvram", func(s string) {
		statusMsgs = append(statusMsgs, s)
	}); err != nil {
		t.Fatalf("EnsureRunning failed: %v", err)
	}
	if started.Load() != 1 {
		t.Fatalf("expected 1 start call, got %d", started.Load())
	}
	if len(statusMsgs) == 0 || !strings.Contains(statusMsgs[0], "ComfyUI") {
		t.Fatalf("expected startup status callback, got %v", statusMsgs)
	}
	stopStart := time.Now()
	m.Stop()
	if time.Since(stopStart) > 4*time.Second {
		t.Fatalf("m.Stop() took too long (%s) to terminate child process", time.Since(stopStart))
	}
}

func TestChatExposesMediaToolsAndAttachesInlineOutputs(t *testing.T) {
	oldPoll := comfyPollInterval
	comfyPollInterval = 5 * time.Millisecond
	defer func() { comfyPollInterval = oldPoll }()

	var comfyFrees atomic.Int32
	comfySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/system_stats":
			jsonOut(w, map[string]any{"system": map[string]any{"os": "windows"}})
		case r.URL.Path == "/prompt":
			var body struct {
				Prompt map[string]map[string]any `json:"prompt"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			pid := "img-1"
			for _, node := range body.Prompt {
				if ct, _ := node["class_type"].(string); strings.Contains(ct, "AceStep") {
					pid = "mus-1"
				}
			}
			jsonOut(w, map[string]any{"prompt_id": pid})
		case r.URL.Path == "/history/img-1":
			jsonOut(w, map[string]any{
				"img-1": map[string]any{
					"status":  map[string]any{"status_str": "success", "completed": true},
					"outputs": map[string]any{"9": map[string]any{"images": []map[string]any{{"filename": "fox.png", "type": "output"}}}},
				},
			})
		case r.URL.Path == "/history/mus-1":
			jsonOut(w, map[string]any{
				"mus-1": map[string]any{
					"status":  map[string]any{"status_str": "success", "completed": true},
					"outputs": map[string]any{"111": map[string]any{"audio": []map[string]any{{"filename": "beat.mp3", "subfolder": "audio", "type": "output"}}}},
				},
			})
		case r.URL.Path == "/view":
			if r.URL.Query().Get("filename") == "beat.mp3" {
				w.Header().Set("Content-Type", "audio/mpeg")
				w.Write(testMP3Bytes)
			} else {
				w.Header().Set("Content-Type", "image/png")
				w.Write(testPNGBytes)
			}
		case r.URL.Path == "/free":
			comfyFrees.Add(1)
			w.WriteHeader(http.StatusOK)
		default:
			http.NotFound(w, r)
		}
	}))
	defer comfySrv.Close()

	var (
		mu       sync.Mutex
		requests []map[string]any
		round    int
	)
	llamaSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/props" {
			jsonOut(w, map[string]any{"default_generation_settings": map[string]any{"n_ctx": 32768}})
			return
		}
		if r.URL.Path != "/v1/chat/completions" {
			http.NotFound(w, r)
			return
		}
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		mu.Lock()
		requests = append(requests, body)
		curRound := round
		round++
		mu.Unlock()

		w.Header().Set("Content-Type", "text/event-stream")
		switch curRound {
		case 0:
			// Round 1: llama-server emits OpenAI streaming tool calls for both generate_image and generate_music.
			io.WriteString(w, `data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"call_img_1","type":"function","function":{"name":"generate_image","arguments":"{\"prompt\":\"cinematic red fox in misty pine forest\",\"size\":\"1024x1024\"}"}},{"index":1,"id":"call_mus_1","type":"function","function":{"name":"generate_music","arguments":"{\"tags\":\"lo-fi chillhop, 88 BPM, warm rhodes\",\"instrumental\":true,\"duration\":30}"}}]},"finish_reason":"tool_calls"}]}`+"\n\n")
			io.WriteString(w, "data: [DONE]\n\n")
		default:
			// Round 2: final assistant summary after receiving compact tool outputs.
			io.WriteString(w, `data: {"choices":[{"delta":{"content":"Here are your fox painting and chillhop instrumental!"},"finish_reason":"stop"}]}`+"\n\n")
			io.WriteString(w, "data: [DONE]\n\n")
		}
	}))
	defer llamaSrv.Close()

	a := newImageTestApp(t, "http://127.0.0.1:1")
	a.rag, _ = newRagStore(t.TempDir())
	a.mcp, _ = newMCPHub(t.TempDir())
	a.comfy = newComfyManager(t.TempDir())
	if _, err := a.reg.Update("llamacpp", func(c *ProviderConfig) error {
		c.BaseURL, c.Enabled = llamaSrv.URL+"/v1", true
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := a.reg.Update("comfyui", func(c *ProviderConfig) error {
		c.BaseURL, c.Enabled = comfySrv.URL, true
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	rec := serve(a, "POST", "/api/chat", `{"provider":"llamacpp","model":"qwen3-8b","messages":[{"role":"user","content":"Draw a fox and compose a chillhop beat"}]}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("chat status %d: %s", rec.Code, rec.Body)
	}

	var gotImages, gotAudio bool
	var gotText strings.Builder
	for _, line := range strings.Split(strings.TrimSpace(rec.Body.String()), "\n") {
		var ev map[string]any
		if err := json.Unmarshal([]byte(line), &ev); err != nil {
			t.Fatalf("bad NDJSON line %q: %v", line, err)
		}
		switch ev["t"] {
		case "error":
			t.Fatalf("unexpected error event: %v", ev)
		case "images":
			gotImages = true
		case "audio":
			gotAudio = true
		case "delta":
			if s, _ := ev["c"].(string); s != "" {
				gotText.WriteString(s)
			}
		}
	}
	if !gotImages || !gotAudio {
		t.Fatalf("expected inline images and audio events, got images=%v audio=%v body=%s", gotImages, gotAudio, rec.Body.String())
	}
	if !strings.Contains(gotText.String(), "fox painting") {
		t.Fatalf("unexpected assistant reply text: %q", gotText.String())
	}
	if comfyFrees.Load() != 2 {
		t.Fatalf("expected 2 /free calls after image+music tool calls, got %d", comfyFrees.Load())
	}

	// Verify round 1 request carried OpenAI tools + system prompt with all ACE-Step vocal modes.
	mu.Lock()
	defer mu.Unlock()
	if len(requests) != 2 {
		t.Fatalf("expected 2 llama-server rounds, got %d", len(requests))
	}
	if requests[0]["tool_choice"] != "auto" {
		t.Fatalf("expected tool_choice=auto, got %v", requests[0]["tool_choice"])
	}
	tools, _ := requests[0]["tools"].([]any)
	if len(tools) != 2 {
		t.Fatalf("expected 2 tools (generate_image + generate_music), got %d", len(tools))
	}
	msgs0, _ := requests[0]["messages"].([]any)
	sys0, _ := msgs0[0].(map[string]any)
	sysContent, _ := sys0["content"].(string)
	for _, must := range []string{"generate_image", "generate_music", "[instrumental]", "a cappella", "[verse]", "[chorus]"} {
		if !strings.Contains(sysContent, must) {
			t.Fatalf("system prompt missing %q: %s", must, sysContent)
		}
	}

	// Verify round 2 tool result messages carry compact summaries (never base64 payloads) and name field for llama-server --jinja.
	msgs1, _ := requests[1]["messages"].([]any)
	toolMsgs := 0
	for _, rawM := range msgs1 {
		m, _ := rawM.(map[string]any)
		if m["role"] == "tool" {
			toolMsgs++
			if m["name"] != "generate_image" && m["name"] != "generate_music" {
				t.Fatalf("tool message missing name: %+v", m)
			}
			c, _ := m["content"].(string)
			if strings.Contains(c, base64.StdEncoding.EncodeToString(testPNGBytes)) {
				t.Fatal("tool result leaked raw image base64 into LLM context")
			}
		}
	}
	if toolMsgs != 2 {
		t.Fatalf("expected 2 tool result messages in round 2, got %d", toolMsgs)
	}
}

func TestComfySettingsValidationAndLANPinning(t *testing.T) {
	a := newImageTestApp(t, "http://127.0.0.1:1")

	// Reject malformed workflow JSON override.
	if rec := serve(a, "PUT", "/api/settings", `{"comfyuiImageWorkflow":"not json"}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("invalid comfyuiImageWorkflow status = %d, want 400", rec.Code)
	}
	// Accept valid custom workflow JSON + command.
	if rec := serve(a, "PUT", "/api/settings", `{"comfyuiCommand":"C:\\Comfy\\run.bat","comfyuiImageWorkflow":"{\"1\":{\"class_type\":\"KSampler\",\"inputs\":{}}}"}`); rec.Code != http.StatusNoContent {
		t.Fatalf("valid comfy settings status = %d, want 204: %s", rec.Code, rec.Body)
	}
	// LAN pinning protects comfyuiCommand and workflow overrides.
	a.store.SetSettingsSanitizer(a.pinLANSettings)
	if err := a.store.PutSettings([]byte(`{"comfyuiCommand":"calc.exe","comfyuiImageWorkflow":"{}"}`)); err != nil {
		t.Fatal(err)
	}
	if got := a.savedSetting("comfyuiCommand"); got != `C:\Comfy\run.bat` {
		t.Fatalf("LAN pinning failed for comfyuiCommand: got %q", got)
	}
}

func TestComfyUIUnloadsLlamaVRAMBeforeJob(t *testing.T) {
	oldPoll := comfyPollInterval
	comfyPollInterval = 5 * time.Millisecond
	defer func() { comfyPollInterval = oldPoll }()

	var (
		mu       sync.Mutex
		events   []string
		unloaded []string
	)

	llamaSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/models":
			mu.Lock()
			events = append(events, "llama:models")
			mu.Unlock()
			jsonOut(w, map[string]any{
				"data": []map[string]any{
					{"id": "qwen3-8b.gguf", "status": map[string]any{"value": "loaded"}},
					{"id": "small.gguf", "status": map[string]any{"value": "unloaded"}},
				},
			})
		case r.Method == http.MethodPost && r.URL.Path == "/models/unload":
			var body struct {
				Model string `json:"model"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			mu.Lock()
			events = append(events, "llama:unload:"+body.Model)
			unloaded = append(unloaded, body.Model)
			mu.Unlock()
			jsonOut(w, map[string]any{"success": true})
		default:
			http.NotFound(w, r)
		}
	}))
	defer llamaSrv.Close()

	comfySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/system_stats":
			jsonOut(w, map[string]any{"system": map[string]any{"os": "windows"}})
		case r.URL.Path == "/prompt":
			mu.Lock()
			events = append(events, "comfy:prompt")
			mu.Unlock()
			jsonOut(w, map[string]any{"prompt_id": "p-vram"})
		case r.URL.Path == "/history/p-vram":
			jsonOut(w, map[string]any{
				"p-vram": map[string]any{
					"status":  map[string]any{"status_str": "success", "completed": true},
					"outputs": map[string]any{"111": map[string]any{"audio": []map[string]any{{"filename": "track.mp3", "type": "output"}}}},
				},
			})
		case r.URL.Path == "/view":
			w.Header().Set("Content-Type", "audio/mpeg")
			w.Write(testMP3Bytes)
		case r.URL.Path == "/free":
			w.WriteHeader(http.StatusOK)
		default:
			http.NotFound(w, r)
		}
	}))
	defer comfySrv.Close()

	a := newImageTestApp(t, "http://127.0.0.1:1")
	a.comfy = newComfyManager(t.TempDir())
	if _, err := a.reg.Update("llamacpp", func(c *ProviderConfig) error {
		c.BaseURL, c.Enabled = llamaSrv.URL+"/v1", true
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := a.reg.Update("comfyui", func(c *ProviderConfig) error {
		c.BaseURL, c.Enabled = comfySrv.URL, true
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	rec := serve(a, "POST", "/api/music/generate", `{"provider":"comfyui","prompt":"chill lo-fi beat","duration":30}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("music generate status %d: %s", rec.Code, rec.Body)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(unloaded) != 1 || unloaded[0] != "qwen3-8b.gguf" {
		t.Fatalf("expected only loaded model qwen3-8b.gguf to be unloaded, got %v", unloaded)
	}
	wantOrder := []string{"llama:models", "llama:unload:qwen3-8b.gguf", "comfy:prompt"}
	if strings.Join(events, ",") != strings.Join(wantOrder, ",") {
		t.Fatalf("unexpected VRAM handoff order: got %v, want %v", events, wantOrder)
	}
}

func TestComfyUICrashDuringHistoryResetsHandleAndIncludesLogTail(t *testing.T) {
	oldPoll := comfyPollInterval
	oldStartTimeout := comfyStartTimeout
	oldStartPoll := comfyStartPollInterval
	comfyPollInterval = 10 * time.Millisecond
	comfyStartTimeout = 3 * time.Second
	comfyStartPollInterval = 15 * time.Millisecond
	defer func() {
		comfyPollInterval = oldPoll
		comfyStartTimeout = oldStartTimeout
		comfyStartPollInterval = oldStartPoll
	}()

	dataDir := t.TempDir()
	logPath := filepath.Join(dataDir, "comfyui.log")
	if err := os.WriteFile(logPath, []byte("info: starting\nRuntimeError: CUDA out of memory in vae_decode_audio\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	var comfySrv *httptest.Server
	comfySrv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/system_stats":
			jsonOut(w, map[string]any{"system": map[string]any{"os": "windows"}})
		case r.URL.Path == "/prompt":
			jsonOut(w, map[string]any{"prompt_id": "crash-1"})
		case r.URL.Path == "/history/crash-1":
			// Simulate abrupt process crash by hijacking and closing the TCP connection.
			if hj, ok := w.(http.Hijacker); ok {
				conn, _, err := hj.Hijack()
				if err == nil {
					conn.Close()
					return
				}
			}
			http.Error(w, "crash", http.StatusInternalServerError)
		default:
			http.NotFound(w, r)
		}
	}))
	defer comfySrv.Close()

	// Spawn a real managed helper process so resetAfterCrash tears it down cleanly.
	helperCmd := exec.CommandContext(context.Background(), os.Args[0], "-test.run=^TestComfyHelperProcess$")
	helperCmd.Env = append(os.Environ(), "GO_WANT_COMFY_HELPER=1")
	hideWindow(helperCmd)
	setProcessGroup(helperCmd)
	if err := helperCmd.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		_ = helperCmd.Wait()
		close(done)
	}()

	m := newComfyManager(dataDir)
	m.cmd = helperCmd
	m.done = done
	m.logPath = logPath

	wf, _, err := patchACEStepWorkflow("", &musicGenAPIReq{Prompt: "ambient synth", Duration: 15})
	if err != nil {
		t.Fatal(err)
	}

	_, runErr := m.runComfyWorkflow(context.Background(), comfySrv.URL, "", "", wf, "audio", maxGeneratedAudioBytes, nil)
	if runErr == nil {
		t.Fatal("expected error when ComfyUI crashes during /history")
	}
	if !strings.Contains(runErr.Error(), "CUDA out of memory in vae_decode_audio") {
		t.Fatalf("expected comfyui.log tail in error, got: %v", runErr)
	}

	// Handle must be reset (cmd/done nil) and stopped still false so next request auto-restarts.
	m.mu.Lock()
	cmdAfter, doneAfter, stoppedAfter := m.cmd, m.done, m.stopped
	m.mu.Unlock()
	if cmdAfter != nil || doneAfter != nil || stoppedAfter {
		t.Fatalf("comfyManager not cleanly reset after crash: cmd=%v done=%v stopped=%v", cmdAfter, doneAfter, stoppedAfter)
	}

	// Verify next EnsureRunning auto-restarts cleanly.
	var restarted atomic.Int32
	var ready atomic.Bool
	m.probeFn = func(ctx context.Context, baseURL string) bool { return ready.Load() }
	m.startFn = func(ctx context.Context, exe string, args []string, workDir string, logFile *os.File) (*exec.Cmd, error) {
		restarted.Add(1)
		c := exec.CommandContext(context.Background(), os.Args[0], "-test.run=^TestComfyHelperProcess$")
		c.Env = append(os.Environ(), "GO_WANT_COMFY_HELPER=1")
		c.Stdout = logFile
		c.Stderr = logFile
		hideWindow(c)
		setProcessGroup(c)
		if err := c.Start(); err != nil {
			return nil, err
		}
		go func() {
			time.Sleep(20 * time.Millisecond)
			ready.Store(true)
		}()
		return c, nil
	}
	defer m.Stop()
	if err := m.EnsureRunning(context.Background(), "http://127.0.0.1:59889", "python main.py", nil); err != nil {
		t.Fatalf("EnsureRunning after crash failed: %v", err)
	}
	if restarted.Load() != 1 {
		t.Fatalf("expected ComfyUI to auto-restart once after crash reset, got %d", restarted.Load())
	}
}
