package main

import (
	"context"
	"fmt"
	"io"
	"io/fs"
	"log"
	"math"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"
)

type llamaConfig struct {
	llamaDir    string
	modelsDir   string
	port        int
	ctx         int
	maxModels   int
	gpuLayers   string // "auto" or an integer string
	cpuMoe      string // "auto" or an integer string
	kvCacheType string // e.g. "q8_0", "" to disable
	extraArgs   []string
}

type llamaManager struct {
	mu       sync.Mutex
	stopped  bool
	finished bool
	cancel   context.CancelFunc
	cmd      *exec.Cmd
	job      *llamaJob
	done     chan struct{}
}

func (m *llamaManager) isActive() bool {
	if m == nil {
		return false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return !m.stopped && !m.finished
}

// startManagedLlama starts a managed llama-server for baseURL unless -no-llama
// is set or a managed process is already active on the same baseURL.
func (a *App) startManagedLlama(baseURL string) {
	a.llamaMu.Lock()
	if a.noLlama || (a.startLlamaFn == nil && a.dataDir == "") {
		a.llamaMu.Unlock()
		return
	}
	base := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if a.llama != nil && a.llama.isActive() && a.llamaBase == base {
		a.llamaMu.Unlock()
		return
	}
	prev := a.llama
	a.llama = nil
	a.llamaBase = ""
	a.llamaMu.Unlock()

	if prev != nil {
		prev.Stop()
	}

	startFn := a.startLlamaFn
	if startFn == nil {
		startFn = startLlama
	}
	mgr := startFn(a.dataDir, base)

	a.llamaMu.Lock()
	// Re-check persisted state in case a concurrent toggle turned it off while stopping prev.
	if a.reg != nil {
		if cfg, ok := a.reg.Config("llamacpp"); ok && (!cfg.Enabled || !cfg.isLocal()) {
			a.llamaMu.Unlock()
			if mgr != nil {
				mgr.Stop()
			}
			return
		}
	}
	a.llama = mgr
	a.llamaBase = base
	a.llamaMu.Unlock()
}

// stopManagedLlama stops and clears any managed llama-server process,
// releasing its port and GPU VRAM.
func (a *App) stopManagedLlama() {
	a.llamaMu.Lock()
	prev := a.llama
	a.llama = nil
	a.llamaBase = ""
	a.llamaMu.Unlock()
	if prev != nil {
		prev.Stop()
	}
}

// syncLlamaProcess reconciles the managed llama-server lifecycle with the
// persisted llama.cpp provider config (stopping immediately when toggled off,
// starting cleanly when toggled on for a local URL).
func (a *App) syncLlamaProcess(c ProviderConfig) {
	if c.Kind != "llamacpp" {
		return
	}
	if !c.Enabled || !c.isLocal() {
		a.stopManagedLlama()
		return
	}
	a.startManagedLlama(c.base())
}

var (
	llamaProbeClient = &http.Client{
		Transport: &http.Transport{
			Proxy: nil, // never route loopback probes through HTTP_PROXY
		},
		Timeout: 1500 * time.Millisecond,
	}
	reLlamaShard = regexp.MustCompile(`(?i)-(\d+)-of-\d+\.gguf$`)
)

// startLlama probes for an already-running local llama-server and, if none is
// found, launches llama-server.exe asynchronously in the background. It
// returns nil immediately when baseURL is not a loopback address.
func startLlama(dataDir, baseURL string) *llamaManager {
	if !isLoopbackBase(baseURL) {
		log.Printf("llama-server: %s is not a loopback address; skipping auto-start", baseURL)
		return nil
	}
	ctx, cancel := context.WithCancel(context.Background())
	m := &llamaManager{cancel: cancel}
	go m.boot(ctx, dataDir, baseURL)
	return m
}

// Stop shuts down an owned llama-server process and cancels any in-flight
// startup probe. If Guanaco attached to an external server, Stop is a no-op.
// Safe to call more than once or on a nil receiver.
func (m *llamaManager) Stop() {
	if m == nil {
		return
	}
	m.mu.Lock()
	if m.stopped {
		m.mu.Unlock()
		return
	}
	m.stopped = true
	m.finished = true
	cancel := m.cancel
	cmd, job, done := m.cmd, m.job, m.done
	m.job = nil
	m.cmd = nil
	m.done = nil
	m.mu.Unlock()

	if cancel != nil {
		cancel()
	}
	if cmd == nil && job == nil {
		return
	}
	if job != nil {
		// Closing the Windows Job Object immediately terminates llama-server
		// (and any children) via JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE.
		job.Close()
	} else if cmd != nil && cmd.Process != nil {
		select {
		case <-done:
			return
		default:
			if cmd.Cancel != nil {
				_ = cmd.Cancel()
			} else {
				_ = terminateProcess(cmd.Process)
			}
		}
	}
	if done == nil {
		return
	}
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		if cmd != nil && cmd.Process != nil {
			_ = cmd.Process.Kill()
		}
		select {
		case <-done:
		case <-time.After(2 * time.Second):
		}
	}
}

func (m *llamaManager) boot(ctx context.Context, dataDir, baseURL string) {
	started := false
	defer func() {
		if !started {
			m.mu.Lock()
			m.finished = true
			m.mu.Unlock()
		}
	}()
	cfg, basePort := resolveLlamaConfig(baseURL)
	cfgRoot := llamaRoot(baseURL)
	targetRoot := "http://" + net.JoinHostPort("127.0.0.1", strconv.Itoa(cfg.port))

	// Probe the configured provider URL first; attach without owning it if up.
	if probeLlamaHealth(ctx, cfgRoot) {
		log.Printf("llama-server: already running at %s; attaching without owning it", cfgRoot)
		return
	}
	if ctx.Err() != nil {
		return
	}
	if targetRoot != cfgRoot && probeLlamaHealth(ctx, targetRoot) {
		log.Printf("llama-server: already running at %s; attaching without owning it", targetRoot)
		return
	}
	if ctx.Err() != nil {
		return
	}
	if basePort > 0 && cfg.port != basePort {
		log.Printf("llama-server: LLAMA_PORT (%d) differs from provider base URL port (%d in %s)", cfg.port, basePort, baseURL)
	}

	if portInUse(cfg.port) {
		log.Printf("llama-server: port %d is already in use by another process; not starting", cfg.port)
		return
	}

	exe, err := findLlamaExe(cfg.llamaDir)
	if err != nil {
		log.Printf("llama-server: %v", err)
		return
	}
	if st, err := os.Stat(cfg.modelsDir); err != nil || !st.IsDir() {
		log.Printf("llama-server: models folder not found: %s (set LLAMA_MODELS)", cfg.modelsDir)
		return
	}

	supports := llamaFlagChecker(ctx, exe)
	if ctx.Err() != nil {
		return
	}
	if !supports("--models-dir") {
		log.Printf("llama-server: this build has no router mode (--models-dir); update llama.cpp")
		return
	}

	models := listLlamaModels(cfg.modelsDir)
	log.Printf("llama-server: %d model(s) found in %s", len(models), cfg.modelsDir)
	if len(models) == 0 {
		log.Printf("llama-server: warning: no GGUF models found")
	}

	args := buildLlamaArgs(cfg, supports)
	logFile, logPath, err := openLlamaLog(dataDir, exe, args)
	if err != nil {
		log.Printf("llama-server: cannot open log file: %v", err)
		return
	}

	// Do not bind to rootCtx: main.go cancels rootCtx before srv.Shutdown,
	// and we want in-flight replies to finish before Stop() terminates it.
	cmd := exec.CommandContext(context.Background(), exe, args...) // setProcessGroup sets Cancel
	cmd.Dir = filepath.Dir(exe)
	cmd.Stdout = logFile
	cmd.Stderr = logFile
	hideWindow(cmd)
	setProcessGroup(cmd)

	// Hold m.mu across the stopped check, Start, and Job Object assignment so
	// Stop() can never miss a process that started concurrently.
	m.mu.Lock()
	if m.stopped {
		m.mu.Unlock()
		_ = logFile.Close()
		return
	}
	if err := cmd.Start(); err != nil {
		m.mu.Unlock()
		_ = logFile.Close()
		log.Printf("llama-server: failed to start %s: %v", exe, err)
		return
	}
	job, jobErr := attachLlamaJob(cmd.Process.Pid)
	done := make(chan struct{})
	m.cmd = cmd
	m.job = job
	m.done = done
	started = true
	m.mu.Unlock()

	if jobErr != nil {
		log.Printf("llama-server: warning: could not attach Job Object (crash cleanup disabled): %v", jobErr)
	}
	log.Printf("llama-server: started pid %d on %s (log: %s)", cmd.Process.Pid, targetRoot, logPath)

	go m.waitProcess(cmd, done, logFile)
	m.logWhenReady(ctx, targetRoot, done)
}

func (m *llamaManager) waitProcess(cmd *exec.Cmd, done chan struct{}, logFile *os.File) {
	defer close(done)
	defer logFile.Close()

	err := cmd.Wait()
	m.mu.Lock()
	wasStopped := m.stopped
	var job *llamaJob
	if m.cmd == cmd {
		job = m.job
		m.job = nil
		m.cmd = nil
		m.done = nil
	}
	m.finished = true
	m.mu.Unlock()

	if job != nil {
		job.Close()
	}
	if !wasStopped {
		if err != nil {
			log.Printf("llama-server: exited unexpectedly: %v (see llama-server.log)", err)
		} else {
			log.Printf("llama-server: exited")
		}
	}
}

func (m *llamaManager) logWhenReady(ctx context.Context, root string, done <-chan struct{}) {
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		if probeLlamaHealth(ctx, root) {
			log.Printf("llama-server: ready at %s", root)
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-done:
			return
		case <-time.After(250 * time.Millisecond):
		}
	}
	log.Printf("llama-server: not answering on %s after 20s (still starting; check llama-server.log)", root)
}

func resolveLlamaConfig(baseURL string) (cfg llamaConfig, basePort int) {
	home, _ := os.UserHomeDir()
	llamaDir := strings.TrimSpace(os.Getenv("LLAMA_DIR"))
	if llamaDir == "" {
		llamaDir = filepath.Join(home, "llama.cpp")
	}
	modelsDir := strings.TrimSpace(os.Getenv("LLAMA_MODELS"))
	if modelsDir == "" {
		modelsDir = filepath.Join(llamaDir, "models")
	}

	if u, err := url.Parse(baseURL); err == nil && u.Port() != "" {
		if p, perr := strconv.Atoi(u.Port()); perr == nil && p >= 1 && p <= 65535 {
			basePort = p
		}
	}
	defaultPort := 8080
	if basePort > 0 {
		defaultPort = basePort
	}

	cfg = llamaConfig{
		llamaDir:    llamaDir,
		modelsDir:   modelsDir,
		port:        llamaIntSetting("LLAMA_PORT", defaultPort, 1, 65535),
		ctx:         llamaIntSetting("LLAMA_CTX", 32768, 0, math.MaxInt32),
		maxModels:   llamaIntSetting("LLAMA_MAX_MODELS", 1, 0, math.MaxInt32),
		gpuLayers:   "auto",
		cpuMoe:      "auto",
		kvCacheType: "q8_0",
	}
	if extra := strings.TrimSpace(os.Getenv("LLAMA_EXTRA_ARGS")); extra != "" {
		cfg.extraArgs = strings.Fields(extra)
	}
	return cfg, basePort
}

func llamaIntSetting(name string, def, minVal, maxVal int) int {
	v := strings.TrimSpace(os.Getenv(name))
	if v == "" {
		return def
	}
	n, err := strconv.Atoi(v)
	if err != nil || n < minVal || n > maxVal {
		log.Printf("llama-server: %s=%q is not a whole number from %d to %d; using %d", name, v, minVal, maxVal, def)
		return def
	}
	return n
}

func findLlamaExe(llamaDir string) (string, error) {
	var candidates []string
	var exeName string
	if runtime.GOOS == "windows" {
		exeName = "llama-server.exe"
		candidates = append(candidates, filepath.Join(llamaDir, "build", "bin", "Release", exeName))
	} else {
		exeName = "llama-server"
		candidates = append(candidates,
			filepath.Join(llamaDir, "build", "bin", exeName),
			filepath.Join(llamaDir, "build", "bin", "Release", exeName),
		)
	}
	for _, c := range candidates {
		if st, err := os.Stat(c); err == nil && !st.IsDir() {
			return c, nil
		}
	}
	if p, err := exec.LookPath(exeName); err == nil {
		return p, nil
	}
	return "", fmt.Errorf("%s not found (checked %s and PATH; set LLAMA_DIR)", exeName, candidates[0])
}

func listLlamaModels(dir string) []string {
	var found []string
	_ = filepath.WalkDir(dir, func(_ string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		name := d.Name()
		lower := strings.ToLower(name)
		if !strings.HasSuffix(lower, ".gguf") || strings.HasPrefix(lower, "mmproj") {
			return nil
		}
		if m := reLlamaShard.FindStringSubmatch(name); m != nil {
			n, err := strconv.Atoi(m[1])
			if err != nil || n != 1 {
				return nil
			}
		}
		found = append(found, name)
		return nil
	})
	return found
}

func llamaFlagChecker(ctx context.Context, exe string) func(string) bool {
	hctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(hctx, exe, "--help")
	hideWindow(cmd)
	out, _ := cmd.CombinedOutput()
	helpText := strings.ReplaceAll(string(out), "\r\n", "\n")
	if strings.TrimSpace(helpText) == "" {
		// Match llama-server.bat: if help text cannot be read, assume supported.
		return func(string) bool { return true }
	}
	return func(flag string) bool {
		// Only match the option column (e.g. "-fa, --flash-attn [on|off]"),
		// not longer flags sharing a prefix (e.g. "--fit-ctx") or prose.
		// Go's RE2 engine has no lookahead, so use a non-capturing boundary group.
		pat := `(?m)^[ \t]{0,8}(?:-[^\s,]+,\s+)*` + regexp.QuoteMeta(flag) + `(?:[\s,=]|$)`
		re, err := regexp.Compile(pat)
		return err == nil && re.MatchString(helpText)
	}
}

func buildLlamaArgs(cfg llamaConfig, supports func(string) bool) []string {
	args := []string{
		"--models-dir", cfg.modelsDir,
		"--host", "127.0.0.1",
		"--port", strconv.Itoa(cfg.port),
		"-c", strconv.Itoa(cfg.ctx),
	}
	if supports("--jinja") {
		args = append(args, "--jinja")
	}
	if supports("--flash-attn") {
		args = append(args, "--flash-attn", "on")
	} else if supports("-fa") {
		args = append(args, "-fa")
	}

	autoFit := cfg.gpuLayers == "auto" && cfg.cpuMoe == "auto" && supports("--fit")
	if autoFit {
		log.Printf("llama-server: GPU offload automatic (--fit) per model")
	} else {
		ngl := cfg.gpuLayers
		if ngl == "auto" {
			ngl = "99"
		}
		args = append(args, "-ngl", ngl)
		if cfg.cpuMoe == "auto" {
			if supports("--cpu-moe") {
				args = append(args, "--cpu-moe")
				log.Printf("llama-server: warning: no --fit in this build; passing --cpu-moe")
			} else {
				log.Printf("llama-server: warning: no --fit or --cpu-moe in this build; update llama.cpp for 28-35B models on 8 GB")
			}
		} else if n, err := strconv.Atoi(cfg.cpuMoe); err == nil && n > 0 {
			if supports("--n-cpu-moe") {
				args = append(args, "--n-cpu-moe", strconv.Itoa(n))
			} else {
				log.Printf("llama-server: warning: --n-cpu-moe not supported; skipping")
			}
		}
	}

	if cfg.maxModels > 0 {
		if supports("--models-max") {
			args = append(args, "--models-max", strconv.Itoa(cfg.maxModels))
		} else {
			log.Printf("llama-server: warning: --models-max not supported; skipping")
		}
	}

	preset := filepath.Join(cfg.modelsDir, "models.ini")
	if st, err := os.Stat(preset); err == nil && !st.IsDir() {
		if supports("--models-preset") {
			args = append(args, "--models-preset", preset)
			log.Printf("llama-server: using model presets: %s", preset)
		} else {
			log.Printf("llama-server: warning: found models.ini, but --models-preset is not supported")
		}
	}

	if cfg.kvCacheType != "" {
		if supports("--cache-type-k") && supports("--cache-type-v") {
			args = append(args, "--cache-type-k", cfg.kvCacheType, "--cache-type-v", cfg.kvCacheType)
		} else {
			log.Printf("llama-server: warning: KV cache types not supported; skipping")
		}
	}

	if len(cfg.extraArgs) > 0 {
		args = append(args, cfg.extraArgs...)
		log.Printf("llama-server: extra arguments: %s", strings.Join(cfg.extraArgs, " "))
	}
	return args
}

func openLlamaLog(dataDir, exe string, args []string) (*os.File, string, error) {
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		return nil, "", err
	}
	path := filepath.Join(dataDir, "llama-server.log")
	trimLog(path, logMaxBytes, logKeepBytes)
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return nil, "", err
	}
	fmt.Fprintf(f, "\n=== llama-server started %s ===\n%s %s\n\n", time.Now().Format(time.RFC3339), exe, strings.Join(args, " "))
	return f, path, nil
}

func probeLlamaHealth(ctx context.Context, root string) bool {
	root = strings.TrimRight(root, "/")
	for _, p := range []string{"/health", "/v1/models"} {
		pctx, cancel := context.WithTimeout(ctx, time.Second)
		req, err := http.NewRequestWithContext(pctx, http.MethodGet, root+p, nil)
		if err != nil {
			cancel()
			continue
		}
		resp, err := llamaProbeClient.Do(req)
		if err != nil {
			cancel()
			continue
		}
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<10))
		resp.Body.Close()
		cancel()
		if resp.StatusCode == http.StatusOK {
			return true
		}
		// llama-server returns 503 while loading a model; one is already running.
		if p == "/health" && resp.StatusCode == http.StatusServiceUnavailable &&
			strings.Contains(strings.ToLower(string(body)), "loading") {
			return true
		}
	}
	return false
}

func portInUse(port int) bool {
	c, err := net.DialTimeout("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)), 300*time.Millisecond)
	if err != nil {
		return false
	}
	_ = c.Close()
	return true
}

func isLoopbackBase(base string) bool {
	u, err := url.Parse(base)
	if err != nil || u.Hostname() == "" {
		return false
	}
	h := u.Hostname()
	if strings.EqualFold(h, "localhost") {
		return true
	}
	addr, err := netip.ParseAddr(h)
	return err == nil && addr.Unmap().IsLoopback()
}
