package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"
)

const defaultComfyUIURL = "http://127.0.0.1:8188"

var (
	comfyProbeClient = &http.Client{
		Transport: &http.Transport{
			Proxy: nil, // never route loopback probes through HTTP_PROXY
		},
		Timeout: 1500 * time.Millisecond,
	}
	comfyStartTimeout      = 120 * time.Second
	comfyStartPollInterval = 500 * time.Millisecond
)

// comfyManager coordinates headless ComfyUI process lifecycle (auto-start on
// demand, clean termination on exit) and serializes all ComfyUI image/music
// jobs behind a single VRAM queue so they never overlap on an 8 GB GPU.
type comfyManager struct {
	dataDir string

	// jobSem is a 1-slot semaphore serializing all ComfyUI image and music jobs.
	jobSem chan struct{}

	mu      sync.Mutex
	stopped bool
	cmd     *exec.Cmd
	job     *llamaJob
	done    chan struct{}
	logPath string

	// Test hooks (nil in production).
	probeFn func(ctx context.Context, baseURL string) bool
	startFn func(ctx context.Context, exe string, args []string, workDir string, logFile *os.File) (*exec.Cmd, error)
}

func newComfyManager(dataDir string) *comfyManager {
	return &comfyManager{
		dataDir: dataDir,
		jobSem:  make(chan struct{}, 1),
	}
}

// AcquireJob serializes all ComfyUI jobs behind a single shared mutex/queue,
// returning a release function. Respects ctx cancellation while waiting.
func (m *comfyManager) AcquireJob(ctx context.Context) (func(), error) {
	select {
	case m.jobSem <- struct{}{}:
		var once sync.Once
		return func() { once.Do(func() { <-m.jobSem }) }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// processDone returns the done channel of the currently managed ComfyUI
// process, or nil if no managed process is active.
func (m *comfyManager) processDone() <-chan struct{} {
	if m == nil {
		return nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.done
}

// logTail returns the trailing bytes of comfyui.log for crash diagnostics.
func (m *comfyManager) logTail(maxBytes int) string {
	if m == nil {
		return ""
	}
	m.mu.Lock()
	lp := m.logPath
	if lp == "" && m.dataDir != "" {
		lp = filepath.Join(m.dataDir, "comfyui.log")
	}
	m.mu.Unlock()
	return readLogTail(lp, maxBytes)
}

// resetAfterCrash tears down any dead or unresponsive managed ComfyUI process
// and clears the handle (keeping m.stopped false) so the next request
// auto-restarts ComfyUI cleanly.
func (m *comfyManager) resetAfterCrash() {
	if m == nil {
		return
	}
	m.mu.Lock()
	cmd, job, done := m.cmd, m.job, m.done
	m.cmd = nil
	m.job = nil
	m.done = nil
	m.mu.Unlock()

	if cmd == nil && job == nil {
		return
	}
	if job != nil {
		job.Close()
	} else if cmd != nil && cmd.Process != nil {
		alreadyDone := false
		if done != nil {
			select {
			case <-done:
				alreadyDone = true
			default:
			}
		}
		if !alreadyDone {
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
	case <-time.After(3 * time.Second):
		if cmd != nil && cmd.Process != nil {
			_ = cmd.Process.Kill()
		}
		select {
		case <-done:
		case <-time.After(1 * time.Second):
		}
	}
}

// Stop terminates an owned ComfyUI child process cleanly. If Guanaco attached
// to an external ComfyUI instance, Stop is a no-op. Safe on nil or repeated calls.
func (m *comfyManager) Stop() {
	if m == nil {
		return
	}
	m.mu.Lock()
	if m.stopped {
		m.mu.Unlock()
		return
	}
	m.stopped = true
	cmd, job, done := m.cmd, m.job, m.done
	m.job = nil
	m.mu.Unlock()

	if cmd == nil && job == nil {
		return
	}
	if job != nil {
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

func (m *comfyManager) probe(ctx context.Context, baseURL string) bool {
	if m != nil && m.probeFn != nil {
		return m.probeFn(ctx, baseURL)
	}
	return probeComfyStats(ctx, baseURL)
}

// probeComfyStats checks whether ComfyUI answers GET /system_stats.
func probeComfyStats(ctx context.Context, baseURL string) bool {
	root := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if root == "" {
		return false
	}
	pctx, cancel := context.WithTimeout(ctx, 1500*time.Millisecond)
	defer cancel()
	req, err := http.NewRequestWithContext(pctx, http.MethodGet, root+"/system_stats", nil)
	if err != nil {
		return false
	}
	client := comfyProbeClient
	if !isLoopbackBase(root) {
		client = localHTTPClient
	}
	resp, err := client.Do(req)
	if err != nil {
		return false
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
	resp.Body.Close()
	return resp.StatusCode == http.StatusOK
}

// EnsureRunning verifies ComfyUI is reachable at baseURL. When baseURL is on
// localhost and not yet listening, it spawns ComfyUI headlessly in the
// background and polls /system_stats until ready.
func (m *comfyManager) EnsureRunning(ctx context.Context, baseURL, customCmd string, onStatus func(string)) error {
	baseURL = strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if baseURL == "" {
		baseURL = defaultComfyUIURL
	}
	if m.probe(ctx, baseURL) {
		return nil
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if !isLoopbackBase(baseURL) {
		return fmt.Errorf("cannot reach ComfyUI at %s (auto-start is only supported for localhost)", baseURL)
	}

	host, port := comfyHostPort(baseURL)

	m.mu.Lock()
	if m.stopped {
		m.mu.Unlock()
		return errors.New("Guanaco is shutting down")
	}
	// If we already spawned a process that is still alive, wait for it to answer.
	if m.cmd != nil && m.done != nil {
		done := m.done
		logPath := m.logPath
		m.mu.Unlock()
		if onStatus != nil {
			onStatus("Waiting for ComfyUI to finish starting…")
		}
		return m.waitForReady(ctx, baseURL, done, logPath)
	}
	m.mu.Unlock()

	// Re-probe before checking port / launching.
	if m.probe(ctx, baseURL) {
		return nil
	}
	if portInUse(port) {
		// Another process is bound to the port (possibly external ComfyUI still booting).
		deadline := time.Now().Add(10 * time.Second)
		for time.Now().Before(deadline) {
			if m.probe(ctx, baseURL) {
				return nil
			}
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(comfyStartPollInterval):
			}
		}
		return fmt.Errorf("port %d is already in use, but ComfyUI /system_stats did not respond at %s", port, baseURL)
	}

	exe, args, workDir, err := resolveComfyLaunch(customCmd, host, port, runtime.GOOS, os.Getenv)
	if err != nil {
		return err
	}

	if onStatus != nil {
		onStatus("Starting ComfyUI headlessly…")
	}

	logFile, logPath, err := openComfyLog(m.dataDir, exe, args)
	if err != nil {
		return fmt.Errorf("comfyui: cannot open log file: %w", err)
	}

	m.mu.Lock()
	if m.stopped {
		m.mu.Unlock()
		_ = logFile.Close()
		return errors.New("Guanaco is shutting down")
	}
	// Double-check if another caller spawned it while we prepared.
	if m.cmd != nil && m.done != nil {
		done := m.done
		lp := m.logPath
		m.mu.Unlock()
		_ = logFile.Close()
		return m.waitForReady(ctx, baseURL, done, lp)
	}

	var cmd *exec.Cmd
	if m.startFn != nil {
		cmd, err = m.startFn(ctx, exe, args, workDir, logFile)
	} else {
		cmd = exec.CommandContext(context.Background(), exe, args...) // setProcessGroup sets Cancel
		cmd.Dir = workDir
		cmd.Stdout = logFile
		cmd.Stderr = logFile
		hideWindow(cmd)
		setProcessGroup(cmd)
		err = cmd.Start()
	}
	if err != nil {
		m.mu.Unlock()
		_ = logFile.Close()
		return fmt.Errorf("failed to start ComfyUI (%s): %w", exe, err)
	}

	var job *llamaJob
	if cmd != nil && cmd.Process != nil {
		var jobErr error
		job, jobErr = attachLlamaJob(cmd.Process.Pid)
		if jobErr != nil {
			log.Printf("comfyui: warning: could not attach Job Object: %v", jobErr)
		}
		log.Printf("comfyui: started pid %d on %s (log: %s)", cmd.Process.Pid, baseURL, logPath)
	}
	done := make(chan struct{})
	m.cmd = cmd
	m.job = job
	m.done = done
	m.logPath = logPath
	m.mu.Unlock()

	go m.waitProcess(cmd, done, logFile)
	return m.waitForReady(ctx, baseURL, done, logPath)
}

func (m *comfyManager) waitProcess(cmd *exec.Cmd, done chan struct{}, logFile *os.File) {
	defer close(done)
	defer logFile.Close()

	var err error
	if cmd != nil && cmd.Process != nil {
		err = cmd.Wait()
	}
	m.mu.Lock()
	wasStopped := m.stopped
	var job *llamaJob
	if m.cmd == cmd {
		job = m.job
		m.cmd = nil
		m.job = nil
		m.done = nil
	}
	m.mu.Unlock()

	if job != nil {
		job.Close()
	}
	if !wasStopped {
		if err != nil {
			log.Printf("comfyui: exited unexpectedly: %v (see comfyui.log)", err)
		} else {
			log.Printf("comfyui: exited")
		}
	}
}

func (m *comfyManager) waitForReady(ctx context.Context, baseURL string, done <-chan struct{}, logPath string) error {
	deadline := time.Now().Add(comfyStartTimeout)
	for time.Now().Before(deadline) {
		if m.probe(ctx, baseURL) {
			log.Printf("comfyui: ready at %s", baseURL)
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-done:
			tail := readLogTail(logPath, 500)
			if tail != "" {
				return fmt.Errorf("ComfyUI exited before becoming ready: %s", tail)
			}
			return errors.New("ComfyUI exited before becoming ready (see comfyui.log)")
		case <-time.After(comfyStartPollInterval):
		}
	}
	return fmt.Errorf("ComfyUI did not become ready at %s within %s (check comfyui.log)", baseURL, comfyStartTimeout)
}

func comfyHostPort(baseURL string) (string, int) {
	host := "127.0.0.1"
	port := 8188
	u, err := url.Parse(baseURL)
	if err != nil {
		return host, port
	}
	if h := strings.TrimSpace(u.Hostname()); h != "" && !strings.EqualFold(h, "localhost") {
		host = h
	}
	if p := u.Port(); p != "" {
		if n, err := strconv.Atoi(p); err == nil && n >= 1 && n <= 65535 {
			port = n
		}
	} else if u.Scheme == "https" {
		port = 443
	} else if u.Scheme == "http" {
		port = 80
	}
	return host, port
}

func openComfyLog(dataDir, exe string, args []string) (*os.File, string, error) {
	if dataDir == "" {
		dataDir = os.TempDir()
	}
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		return nil, "", err
	}
	path := filepath.Join(dataDir, "comfyui.log")
	trimLog(path, logMaxBytes, logKeepBytes)
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return nil, "", err
	}
	fmt.Fprintf(f, "\n=== ComfyUI started %s ===\n%s %s\n\n", time.Now().Format(time.RFC3339), exe, strings.Join(args, " "))
	return f, path, nil
}

func readLogTail(path string, maxBytes int) string {
	if path == "" || maxBytes <= 0 {
		return ""
	}
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil || st.Size() == 0 {
		return ""
	}
	sz := st.Size()
	if sz > int64(maxBytes) {
		_, _ = f.Seek(sz-int64(maxBytes), io.SeekStart)
	}
	b, _ := io.ReadAll(io.LimitReader(f, int64(maxBytes)))
	return strings.TrimSpace(string(b))
}

// resolveComfyLaunch resolves the ComfyUI executable, arguments, and working
// directory from either a user-configured command/directory, environment
// variables (COMFYUI_CMD / COMFYUI_DIR), or Windows ComfyUI Desktop auto-detect.
func resolveComfyLaunch(custom, host string, port int, goos string, getenv func(string) string) (exe string, args []string, workDir string, err error) {
	if getenv == nil {
		getenv = os.Getenv
	}
	raw := strings.TrimSpace(custom)
	if raw == "" {
		raw = strings.TrimSpace(getenv("COMFYUI_CMD"))
	}
	if raw == "" {
		raw = strings.TrimSpace(getenv("COMFYUI_DIR"))
	}
	vramFlag := comfyVRAMFlag(getenv)

	modelsDir := comfySharedModelsDir(goos, getenv)

	if raw != "" {
		// 1. Check if raw is an existing directory path (e.g. C:\Users\me\AppData\Local\Comfy-Desktop).
		unquoted := strings.Trim(raw, `"'`)
		if st, serr := os.Stat(unquoted); serr == nil && st.IsDir() {
			py, mainPy, ok := findComfyInDir(unquoted, goos)
			if !ok {
				return "", nil, "", fmt.Errorf("could not find Python venv and ComfyUI main.py inside %s", unquoted)
			}
			shared := modelsDir
			if shared == "" {
				if cand := filepath.Join(unquoted, "ComfyUI-Shared", "models"); dirExists(cand) {
					shared = cand
				}
			}
			return py, buildComfyArgs(mainPy, host, port, vramFlag, shared), filepath.Dir(mainPy), nil
		}

		// 2. Parse as a custom command line (Windows-backslash safe).
		parts := splitCommandLine(raw)
		if len(parts) == 0 {
			return "", nil, "", errors.New("empty ComfyUI launch command")
		}
		exe = parts[0]
		args = append([]string(nil), parts[1:]...)
		args = ensureComfyListenArgs(args, host, port)
		workDir = filepath.Dir(exe)
		for _, a := range args {
			if strings.EqualFold(filepath.Base(a), "main.py") {
				if d := filepath.Dir(a); d != "" && d != "." {
					workDir = d
				}
				break
			}
		}
		return exe, args, workDir, nil
	}

	// 3. Auto-detect Windows ComfyUI Desktop under %LOCALAPPDATA%\Comfy-Desktop (and standard Desktop locations).
	if py, mainPy, ok := autoDetectComfyDesktop(goos, getenv); ok {
		return py, buildComfyArgs(mainPy, host, port, vramFlag, modelsDir), filepath.Dir(mainPy), nil
	}

	return "", nil, "", errors.New("ComfyUI is not running and could not be auto-detected (checked %LOCALAPPDATA%\\Comfy-Desktop); set a ComfyUI launch command or directory under Providers")
}

func comfyVRAMFlag(getenv func(string) string) string {
	switch strings.ToLower(strings.TrimSpace(getenv("COMFYUI_VRAM_FLAG"))) {
	case "--highvram", "highvram":
		return "--highvram"
	case "--lowvram", "lowvram":
		return "--lowvram"
	case "--novram", "novram":
		return "--novram"
	case "--normalvram", "normalvram":
		return "--normalvram"
	default:
		return ""
	}
}

func comfySharedModelsDir(goos string, getenv func(string) string) string {
	if goos != "windows" {
		return ""
	}
	localAppData := strings.TrimSpace(getenv("LOCALAPPDATA"))
	if localAppData == "" {
		return ""
	}
	p := filepath.Join(localAppData, "Comfy-Desktop", "ComfyUI-Shared", "models")
	if dirExists(p) {
		return p
	}
	return ""
}

func buildComfyArgs(mainPy, host string, port int, vramFlag, modelsDir string) []string {
	args := []string{
		mainPy,
		"--listen", host,
		"--port", strconv.Itoa(port),
	}
	if modelsDir != "" {
		args = append(args, "--models-directory", modelsDir)
	}
	if vramFlag != "" {
		args = append(args, vramFlag)
	}
	return args
}

func ensureComfyListenArgs(args []string, host string, port int) []string {
	hasListen := false
	hasPort := false
	for _, a := range args {
		l := strings.ToLower(a)
		if l == "--listen" || strings.HasPrefix(l, "--listen=") {
			hasListen = true
		}
		if l == "--port" || strings.HasPrefix(l, "--port=") {
			hasPort = true
		}
	}
	if !hasListen {
		args = append(args, "--listen", host)
	}
	if !hasPort {
		args = append(args, "--port", strconv.Itoa(port))
	}
	return args
}

func autoDetectComfyDesktop(goos string, getenv func(string) string) (py, mainPy string, ok bool) {
	if goos == "windows" {
		localAppData := strings.TrimSpace(getenv("LOCALAPPDATA"))
		if localAppData != "" {
			// Primary: %LOCALAPPDATA%\Comfy-Desktop\ComfyUI-Installs\ComfyUI\ComfyUI (.venv\Scripts\python.exe + main.py)
			if p, m, found := findComfyInDir(filepath.Join(localAppData, "Comfy-Desktop", "ComfyUI-Installs", "ComfyUI", "ComfyUI"), goos); found {
				return p, m, true
			}
			// Fallback: %LOCALAPPDATA%\Comfy-Desktop (.venv\Scripts\python.exe + ComfyUI\main.py)
			if p, m, found := findComfyInDir(filepath.Join(localAppData, "Comfy-Desktop"), goos); found {
				return p, m, true
			}
			// Secondary: ComfyUI Desktop Electron app paired with Documents\ComfyUI or Comfy-Desktop venv.
			electronMain := filepath.Join(localAppData, "Programs", "@comfyorgcomfyui-electron", "resources", "ComfyUI", "main.py")
			if fileExists(electronMain) {
				userProf := strings.TrimSpace(getenv("USERPROFILE"))
				pyCandidates := []string{
					filepath.Join(localAppData, "Comfy-Desktop", "ComfyUI-Installs", "ComfyUI", "ComfyUI", ".venv", "Scripts", "python.exe"),
					filepath.Join(localAppData, "Comfy-Desktop", ".venv", "Scripts", "python.exe"),
					filepath.Join(userProf, "Documents", "ComfyUI", ".venv", "Scripts", "python.exe"),
					filepath.Join(localAppData, "Programs", "@comfyorgcomfyui-electron", "resources", ".venv", "Scripts", "python.exe"),
				}
				for _, c := range pyCandidates {
					if c != "" && fileExists(c) {
						return c, electronMain, true
					}
				}
			}
		}
		if userProf := strings.TrimSpace(getenv("USERPROFILE")); userProf != "" {
			for _, sub := range []string{"ComfyUI", filepath.Join("Documents", "ComfyUI")} {
				if p, m, found := findComfyInDir(filepath.Join(userProf, sub), goos); found {
					return p, m, true
				}
			}
		}
		return "", "", false
	}
	if home := strings.TrimSpace(getenv("HOME")); home != "" {
		for _, sub := range []string{"ComfyUI", filepath.Join("Documents", "ComfyUI")} {
			if p, m, found := findComfyInDir(filepath.Join(home, sub), goos); found {
				return p, m, true
			}
		}
	}
	return "", "", false
}

func findComfyInDir(dir, goos string) (py, mainPy string, ok bool) {
	if goos == "windows" {
		nested := filepath.Join(dir, "ComfyUI-Installs", "ComfyUI", "ComfyUI")
		nestedPy := filepath.Join(nested, ".venv", "Scripts", "python.exe")
		nestedMain := filepath.Join(nested, "main.py")
		if fileExists(nestedPy) && fileExists(nestedMain) {
			return nestedPy, nestedMain, true
		}
	}
	parent := filepath.Dir(dir)
	var pyCandidates []string
	if goos == "windows" {
		pyCandidates = []string{
			filepath.Join(dir, ".venv", "Scripts", "python.exe"),
			filepath.Join(dir, "ComfyUI", ".venv", "Scripts", "python.exe"),
			filepath.Join(dir, "venv", "Scripts", "python.exe"),
			filepath.Join(dir, "python_embeded", "python.exe"),
			filepath.Join(parent, ".venv", "Scripts", "python.exe"),
			filepath.Join(parent, "python_embeded", "python.exe"),
		}
	} else {
		pyCandidates = []string{
			filepath.Join(dir, ".venv", "bin", "python"),
			filepath.Join(dir, ".venv", "bin", "python3"),
			filepath.Join(dir, "ComfyUI", ".venv", "bin", "python"),
			filepath.Join(dir, "venv", "bin", "python"),
			filepath.Join(parent, ".venv", "bin", "python"),
		}
	}
	mainCandidates := []string{
		filepath.Join(dir, "ComfyUI", "main.py"),
		filepath.Join(dir, "main.py"),
		filepath.Join(dir, "resources", "ComfyUI", "main.py"),
	}
	for _, c := range pyCandidates {
		if fileExists(c) {
			py = c
			break
		}
	}
	for _, c := range mainCandidates {
		if fileExists(c) {
			mainPy = c
			break
		}
	}
	if py != "" && mainPy != "" {
		return py, mainPy, true
	}
	return "", "", false
}

func fileExists(p string) bool {
	if p == "" {
		return false
	}
	st, err := os.Stat(p)
	return err == nil && !st.IsDir()
}

func dirExists(p string) bool {
	if p == "" {
		return false
	}
	st, err := os.Stat(p)
	return err == nil && st.IsDir()
}

// splitCommandLine splits a command line string into argv tokens respecting
// single and double quotes without treating Windows backslashes as escape chars.
func splitCommandLine(s string) []string {
	var out []string
	var cur strings.Builder
	var quote rune
	hasToken := false
	for _, r := range s {
		switch {
		case quote != 0:
			if r == quote {
				quote = 0
			} else {
				cur.WriteRune(r)
			}
		case r == '"' || r == '\'':
			quote = r
			hasToken = true
		case r == ' ' || r == '\t' || r == '\r' || r == '\n':
			if cur.Len() > 0 || hasToken {
				out = append(out, cur.String())
				cur.Reset()
				hasToken = false
			}
		default:
			cur.WriteRune(r)
		}
	}
	if cur.Len() > 0 || hasToken {
		out = append(out, cur.String())
	}
	return out
}

// Ensure net package stays used if needed across platforms.
var _ = net.JoinHostPort
