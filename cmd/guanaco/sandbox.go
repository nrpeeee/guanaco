package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"math"
	"os"
	"os/exec"
	"os/signal"
	"path"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

// `guanaco mcp-sandbox` is a small MCP tool server (JSON-RPC over stdio) that
// runs code in throwaway containers of WSL (wslc), Docker or Podman. Guanaco starts it like
// any other tool server, so every call still goes through the approval card.
//
// The containers are the boundary, not this program:
//
//	--network none          no network unless -network is passed; only
//	                        install_packages has one (see sandbox_images.go)
//	--read-only, tmpfs /tmp  the image can't be changed; scratch space is RAM
//	--cap-drop ALL, no-new-privileges, a non-root user
//	--memory/--cpus/--pids-limit  a runaway program can't take the machine down
//
// wslc has no equivalent of some of these; sandbox_helpers.go says what it gets instead.
//
// The only host folder they see is the workspace (mounted at /work), which
// keeps files between calls. The file tools work on that folder from the host,
// through os.Root (sandbox_files.go): a symlink the code plants there can't
// lead them outside it.

type sandboxOpts struct {
	engine    string            // wslc | docker | podman
	cli       string            // its program, when that isn't simply called like the engine
	workspace string            // host folder mounted at /work
	network   bool              // allow network access from the containers
	autoStart bool              // launch Docker Desktop if daemon isn't running
	memory    string            // --memory (and --memory-swap)
	cpus      string            // --cpus
	pidsLimit int               // --pids-limit (or nproc ulimit on wslc)
	images    map[string]string // runtime -> image
	builds    map[string]string // runtime -> Dockerfile that adds the usual packages to that image
	volume    string            // volume with installed packages; "" turns install_packages off
}

// sandboxLang says how run_code runs one language: which runtime image, the
// source file name, and shell to build and run it. $D is the program's folder
// in /tmp; the program itself runs with /work as its working directory.
// These strings are fixed here, never built from model input.
type sandboxLang struct{ runtime, file, build, run string }

type engineInit struct {
	ready chan struct{}
	err   error
}

var sandboxLangs = map[string]sandboxLang{
	"python":     {"python", "main.py", "", `python3 "$D/main.py"`},
	"javascript": {"node", "main.js", "", `node "$D/main.js"`},
	"typescript": {"node", "main.ts", "", `node "$D/main.ts"`},
	"bash":       {"python", "main.sh", "", `bash "$D/main.sh"`},
	"c":          {"gcc", "main.c", `gcc -O2 -Wall -std=gnu17 -o "$D/prog" "$D/main.c" -lm`, `"$D/prog"`},
	"cpp":        {"gcc", "main.cpp", `g++ -O2 -Wall -std=gnu++20 -o "$D/prog" "$D/main.cpp"`, `"$D/prog"`},
	"go":         {"go", "main.go", `(cd "$D" && go build -o prog main.go)`, `"$D/prog"`}, // apart from a go.mod in /work
	"rust":       {"rust", "main.rs", `rustc -O --edition 2021 -o "$D/prog" "$D/main.rs"`, `"$D/prog"`},
	"java":       {"java", "Main.java", "", `java "$D/Main.java"`}, // source-file mode compiles and runs in one step
}

// sandboxRuntimes are the images run_command can use, with their default image.
var sandboxRuntimes = []struct{ name, image, about, build string }{
	{"python", "python:3.12-slim", "Python 3.12, bash and coreutils", pythonDockerfile},
	{"node", "node:22-slim", "Node.js 22 (JavaScript and TypeScript)", nodeDockerfile},
	{"gcc", "gcc:15", "GCC (C and C++), make", gccDockerfile},
	{"go", "golang:1", "Go", ""},
	{"rust", "rust:1-slim", "Rust (rustc, cargo)", ""},
	{"java", "eclipse-temurin:25-jdk", "Java 25 (JDK)", ""},
}

// sandboxAliases are other names models use for a language or a runtime.
var sandboxAliases = map[string]string{
	"py": "python", "python3": "python", "js": "javascript", "nodejs": "javascript", "node": "javascript", "node.js": "javascript",
	"ts": "typescript", "sh": "bash", "shell": "bash", "c++": "cpp", "golang": "go", "rs": "rust",
}

func languageName(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	if a := sandboxAliases[s]; a != "" {
		return a
	}
	return s
}

// runtimeName accepts a language where a runtime is meant: "bash" runs in the
// python image, "cpp" in gcc. Empty means python.
func runtimeName(s string) string {
	n := languageName(s)
	if n == "" || n == "linux" {
		return "python"
	}
	if l, ok := sandboxLangs[n]; ok {
		return l.runtime
	}
	return n // gcc, or unknown
}

// sandboxBuildFailed is the exit code run_code uses when compiling failed.
const sandboxBuildFailed = 199

func langNames() []string {
	return []string{"python", "javascript", "typescript", "bash", "c", "cpp", "go", "rust", "java"}
}

func runtimeNames() []string {
	out := make([]string, len(sandboxRuntimes))
	for i, r := range sandboxRuntimes {
		out[i] = r.name
	}
	return out
}

const (
	sandboxLabel        = "guanaco.sandbox=1"
	sandboxDefMemory    = "1g"
	sandboxDefCPUs      = "4.0"
	sandboxDefPidsLimit = 128
	sandboxDefTimeout   = 30
	sandboxMaxTimeout   = 300
	sandboxMaxStdout    = 12 << 10 // of a program; Guanaco keeps ~20k characters of a tool result
	sandboxMaxStderr    = 6 << 10
	sandboxMaxWrite     = 2 << 20
	sandboxMaxRead      = 60 << 10
	sandboxMaxCode      = 1 << 20
)

type execResult struct {
	stdout, stderr     string
	code               int // exit code; -1 when the engine could not be run
	outTrunc, errTrunc bool
	err                error // the engine CLI itself failed to start
}

type sandbox struct {
	opts sandboxOpts
	tag  string // makes container names unique to this process

	mu      sync.Mutex
	eng     *engineInit
	ctrs    map[string]*sandboxCtr   // runtime -> container
	rtLocks map[string]chan struct{} // runtime -> held while a program runs in it
	seq     int                      // containers started so far
	closed  bool                     // set by removeAll: start nothing more

	installs             map[string]*sandboxInstall
	building, installing chan struct{} // held while doing so

	// engine runs the container CLI; tests replace it.
	engine func(ctx context.Context, stdin io.Reader, args ...string) execResult
}

type sandboxCtr struct {
	name   string
	cancel context.CancelFunc // gives up on a start that is still running
	ready  chan struct{}
	note   string // what is missing from its image, for the model
	err    error

	active   int       // calls running in it (under sandbox.mu)
	lastUsed time.Time // when the last one ended
}

// sandboxIdle is how long an unused container is kept. Removing it also ends
// whatever a program left running in the background.
const sandboxIdle = 15 * time.Minute

func validateSandboxMemory(s string) (string, error) {
	s = strings.TrimSpace(s)
	if s == "" || strings.ContainsAny(s, " \t\r\n") || strings.HasPrefix(s, "-") || memoryBytes(s) <= 0 {
		return "", fmt.Errorf("invalid memory limit %q (use a positive size such as 1g or 512m)", s)
	}
	return s, nil
}

func validateSandboxCPUs(s string) (string, error) {
	s = strings.TrimSpace(s)
	n, err := strconv.ParseFloat(s, 64)
	if err != nil || strings.ContainsAny(s, " \t\r\n") || strings.HasPrefix(s, "-") || math.IsNaN(n) || math.IsInf(n, 0) || n <= 0 {
		return "", fmt.Errorf("invalid CPU limit %q (use a positive number such as 4.0 or 1.5)", s)
	}
	return s, nil
}

func validateSandboxPidsLimit(n int) (int, error) {
	if n <= 0 {
		return 0, fmt.Errorf("invalid pids limit %d (must be a positive integer)", n)
	}
	return n, nil
}

func newSandbox(o sandboxOpts) *sandbox {
	if m, err := validateSandboxMemory(o.memory); err == nil {
		o.memory = m
	} else {
		o.memory = sandboxDefMemory
	}
	if c, err := validateSandboxCPUs(o.cpus); err == nil {
		o.cpus = c
	} else {
		o.cpus = sandboxDefCPUs
	}
	if p, err := validateSandboxPidsLimit(o.pidsLimit); err == nil {
		o.pidsLimit = p
	} else {
		o.pidsLimit = sandboxDefPidsLimit
	}
	s := &sandbox{opts: o, tag: randID() + "-p" + strconv.Itoa(os.Getpid()), ctrs: map[string]*sandboxCtr{}, rtLocks: map[string]chan struct{}{}, installs: map[string]*sandboxInstall{},
		building: make(chan struct{}, 1), installing: make(chan struct{}, 1)}
	s.engine = s.runEngine
	return s
}

// acquireRuntime lets one program at a time run in a runtime's container, so
// the reset after a timeout or Stop can't kill another call half way.
func (s *sandbox) acquireRuntime(ctx context.Context, rt string) (func(), error) {
	s.mu.Lock()
	ch := s.rtLocks[rt]
	if ch == nil {
		ch = make(chan struct{}, 1)
		s.rtLocks[rt] = ch
	}
	s.mu.Unlock()
	select {
	case ch <- struct{}{}:
		return func() { <-ch }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// readyAlone waits for a runtime's container and then for the program running
// in it to end. release must be called when the caller's program is done.
func (s *sandbox) readyAlone(ctx context.Context, rt string) (release func(), err error) {
	if _, err := s.ready(ctx, rt); err != nil {
		return nil, err
	}
	if release, err = s.acquireRuntime(ctx, rt); err != nil {
		return nil, err
	}
	if _, err := s.ready(ctx, rt); err != nil { // the call before may have reset it
		release()
		return nil, err
	}
	return release, nil
}

// ensureEngine verifies the container daemon is reachable, launching Docker
// Desktop in the background if needed. Concurrent callers share the startup.
func (s *sandbox) ensureEngine(ctx context.Context) error {
	s.mu.Lock()
	e := s.eng
	if e == nil {
		e = &engineInit{ready: make(chan struct{})}
		s.eng = e
		go s.initEngine(e)
	}
	s.mu.Unlock()

	select {
	case <-e.ready:
	case <-ctx.Done():
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return fmt.Errorf("%s is still starting up; try again in a moment", s.opts.engine)
		}
		return ctx.Err()
	}
	if e.err != nil {
		s.mu.Lock()
		if s.eng == e { // allow retry on the next call
			s.eng = nil
		}
		s.mu.Unlock()
		return e.err
	}
	return nil
}

func (s *sandbox) initEngine(e *engineInit) {
	defer close(e.ready)
	defer func() { // a failed check is not kept: the next call checks again
		if e.err != nil {
			s.mu.Lock()
			if s.eng == e {
				s.eng = nil
			}
			s.mu.Unlock()
		}
	}()
	chkCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	r := s.engine(chkCtx, nil, "info")
	cancel()
	if r.err != nil && s.opts.engine == "wslc" {
		e.err = errors.New(wslcMissing)
		return
	}
	if r.err != nil {
		e.err = fmt.Errorf("can't run %s (is it installed?): %v", s.opts.engine, r.err)
		return
	}
	if r.code == 0 {
		return // already running
	}
	if s.opts.engine == "wslc" { // nothing to start: it runs on demand
		e.err = fmt.Errorf("%s. (%s)", wslcMissing, truncateRunes(strings.TrimSpace(r.stderr+r.stdout), 200))
		return
	}
	if !s.opts.autoStart {
		e.err = fmt.Errorf("%s isn't running — start Docker Desktop (or the engine) and try again", s.opts.engine)
		return
	}
	fmt.Fprintf(os.Stderr, "guanaco sandbox: starting %s in the background...\n", s.opts.engine)
	if err := s.launchEngine(); err != nil {
		e.err = fmt.Errorf("%s isn't running and auto-start failed (%v) — start Docker Desktop manually", s.opts.engine, err)
		return
	}
	deadline := time.Now().Add(90 * time.Second)
	for time.Now().Before(deadline) {
		time.Sleep(2 * time.Second)
		pctx, pcancel := context.WithTimeout(context.Background(), 5*time.Second)
		pr := s.engine(pctx, nil, "info")
		pcancel()
		if pr.code == 0 {
			fmt.Fprintf(os.Stderr, "guanaco sandbox: %s is ready\n", s.opts.engine)
			return
		}
	}
	e.err = fmt.Errorf("timed out waiting for %s to start — check Docker Desktop and try again", s.opts.engine)
}

func (s *sandbox) launchEngine() error {
	if s.opts.engine != "docker" {
		return errors.New("auto-start is only supported for docker")
	}
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "windows":
		exe := findDockerDesktopWindows()
		if exe == "" {
			return errors.New("could not find Docker Desktop.exe")
		}
		cmd = exec.Command(exe)
	case "darwin":
		cmd = exec.Command("open", "-g", "-a", "Docker")
	case "linux":
		cmd = exec.Command("systemctl", "--user", "start", "docker-desktop")
	default:
		return fmt.Errorf("auto-start unsupported on %s", runtime.GOOS)
	}
	hideWindow(cmd)
	if err := cmd.Start(); err != nil {
		return err
	}
	go func() { _ = cmd.Wait() }()
	return nil
}

func findDockerDesktopWindows() string {
	var candidates []string
	if p, err := exec.LookPath("docker"); err == nil {
		// docker.exe usually lives at <DockerDir>\resources\bin\docker.exe
		candidates = append(candidates, filepath.Join(filepath.Dir(filepath.Dir(filepath.Dir(p))), "Docker Desktop.exe"))
	}
	for _, env := range []string{"ProgramFiles", "ProgramW6432"} {
		if dir := os.Getenv(env); dir != "" {
			candidates = append(candidates, filepath.Join(dir, "Docker", "Docker", "Docker Desktop.exe"))
		}
	}
	if dir := os.Getenv("LocalAppData"); dir != "" {
		candidates = append(candidates, filepath.Join(dir, "Programs", "Docker", "Docker", "Docker Desktop.exe"))
	}
	for _, c := range candidates {
		if st, err := os.Stat(c); err == nil && !st.IsDir() {
			return c
		}
	}
	return ""
}

func (s *sandbox) runEngine(ctx context.Context, stdin io.Reader, args ...string) execResult {
	cli := s.opts.cli
	if cli == "" {
		cli = s.opts.engine
	}
	cmd := exec.CommandContext(ctx, cli, args...)
	hideWindow(cmd)
	setProcessGroup(cmd)
	cmd.Stdin = stdin
	cmd.WaitDelay = 5 * time.Second // a helper the CLI started must not hold up a cancelled call
	// What report shows of a program's output, so it isn't shortened twice. The
	// end of each stream is kept too: errors are usually there.
	outHead, outTail := 4<<10, sandboxMaxStdout-4<<10
	if len(args) > 0 && args[0] == "ps" { // a list of names is needed whole
		outHead, outTail = 64<<10, 0
	}
	out, errw := newHeadTail(outHead, outTail), newHeadTail(2<<10, sandboxMaxStderr-2<<10)
	cmd.Stdout, cmd.Stderr = out, errw
	var jobMu sync.Mutex
	var job *llamaJob
	origCancel := cmd.Cancel
	cmd.Cancel = func() error {
		jobMu.Lock()
		if job != nil {
			job.Close()
		}
		jobMu.Unlock()
		if origCancel != nil {
			return origCancel()
		}
		if cmd.Process != nil {
			return cmd.Process.Kill()
		}
		return nil
	}
	err := cmd.Start()
	if err == nil {
		if j, jerr := attachLlamaJob(cmd.Process.Pid); jerr == nil && j != nil {
			jobMu.Lock()
			job = j
			if ctx.Err() != nil {
				job.Close()
			}
			jobMu.Unlock()
		}
		err = cmd.Wait()
		jobMu.Lock()
		if job != nil {
			job.Close()
		}
		jobMu.Unlock()
	}
	r := execResult{stdout: out.String(), stderr: errw.String(), outTrunc: out.cut(), errTrunc: errw.cut()}
	var ee *exec.ExitError
	switch {
	case err == nil:
	case errors.As(err, &ee):
		r.code = ee.ExitCode()
	default:
		r.code, r.err = -1, err
	}
	return r
}

// user is the uid:gid the code runs as: the host user on Linux/macOS, so files
// in the bind-mounted workspace stay theirs; a plain non-root id elsewhere.
func (s *sandbox) user() string {
	if uid := os.Getuid(); uid > 0 {
		return fmt.Sprintf("%d:%d", uid, os.Getgid())
	}
	return "1000:1000"
}

func (s *sandbox) runArgs(name, image string) []string {
	net := "none"
	if s.opts.network {
		net = "bridge"
	}
	args := []string{"run", "-d", "--rm", "--name", name, "--label", sandboxLabel,
		"--network", net,
		"--memory", s.opts.memory, "--cpus", s.opts.cpus,
		"--tmpfs", "/tmp:rw,exec,size=1g", "--cap-drop", "ALL",
		"--user", s.user(), "-e", "HOME=/tmp", "-e", "PYTHONDONTWRITEBYTECODE=1",
		// The user may have no name in the image; programs that ask for it read these first.
		"-e", "USER=sandbox", "-e", "LOGNAME=sandbox",
		// Node 22 warns on every TypeScript run that type stripping is experimental.
		"-e", "NODE_OPTIONS=--disable-warning=ExperimentalWarning",
		// Go: caches in /tmp, and never try to download a toolchain.
		"-e", "GOCACHE=/tmp/.gocache", "-e", "GOPATH=/tmp/go", "-e", "GOTOOLCHAIN=local",
	}
	args = append(args, s.lockdown()...)
	if s.opts.engine == "wslc" {
		args = append(args, wslcLimits(s.opts.memory, s.opts.pidsLimit)...)
	}
	if n, err := strconv.ParseFloat(s.opts.cpus, 64); err == nil && n > 0 {
		// Number crunching starts a thread per core of the machine otherwise, not per core it may use.
		t := strconv.Itoa(int(math.Ceil(n)))
		args = append(args,
			"-e", "OMP_NUM_THREADS="+t,
			"-e", "OPENBLAS_NUM_THREADS="+t,
			"-e", "MKL_NUM_THREADS="+t,
			"-e", "NUMEXPR_NUM_THREADS="+t,
			"-e", "GOMAXPROCS="+t,
		)
	}
	if s.opts.volume != "" {
		args = append(args, "--mount", "type=volume,source="+s.opts.volume+",target=/pkgs,readonly",
			"-e", "PYTHONPATH=/pkgs/python/site", "-e", "NODE_PATH=/pkgs/node/node_modules")
	}
	if !s.opts.network {
		args = append(args, "-e", "GOPROXY=off")
	}
	args = append(args,
		"--mount", "type=bind,"+csvField("source="+s.opts.workspace)+",target=/work",
		"-w", "/work")
	if s.opts.engine == "podman" {
		args = append(args, "--userns=keep-id") // rootless: map the host user, so /work stays writable
	}
	if s.opts.engine == "wslc" {
		return append(args, image, "sh", "-c", wslcIdle)
	}
	// --init: a first process that collects ended children, which would count
	// against --pids-limit forever, and that stops at once when told to.
	return append(args, "--init", image, "sleep", "infinity")
}

// lockdown returns the cgroup and security limits that wslc has no options for.
// OOM killer stays enabled (never passing --oom-kill-disable) so hitting --memory
// kills the offending process cleanly instead of hanging the container.
func (s *sandbox) lockdown() []string {
	if s.opts.engine == "wslc" {
		return nil
	}
	return []string{
		"--memory-swap", s.opts.memory,
		"--pids-limit", strconv.Itoa(s.opts.pidsLimit),
		"--read-only",
		"--security-opt", "no-new-privileges",
	}
}

// csvField quotes one field of a --mount value (it is parsed as CSV), so a
// workspace path containing a comma can't add options of its own.
func csvField(f string) string {
	if !strings.ContainsAny(f, ",\"\n") {
		return f
	}
	return `"` + strings.ReplaceAll(f, `"`, `""`) + `"`
}

// ensure returns the running container for a runtime, starting it (and
// pulling its image) once; concurrent callers share the startup.
func (s *sandbox) ensure(ctx context.Context, rt string) (string, error) {
	if s.opts.images[rt] == "" {
		return "", fmt.Errorf("no image configured for %s", rt)
	}
	s.mu.Lock()
	c := s.ctrs[rt]
	if c == nil {
		if s.closed {
			s.mu.Unlock()
			return "", errors.New("the sandbox is shutting down")
		}
		// Numbered, so a replacement never shares its name with a container
		// that is still being removed. cleanupStale looks at the suffix.
		s.seq++
		sctx, cancel := context.WithTimeout(context.Background(), sandboxStartLimit)
		c = &sandboxCtr{name: fmt.Sprintf("guanaco-sbx-%s-%d-%s", rt, s.seq, s.tag), cancel: cancel, ready: make(chan struct{})}
		s.ctrs[rt] = c
		go s.start(sctx, c, rt)
	}
	s.mu.Unlock()
	select {
	case <-c.ready:
	case <-ctx.Done():
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return "", fmt.Errorf("the %s sandbox is still being set up (a one-time download of a few minutes); try again in a minute", rt)
		}
		return "", ctx.Err()
	}
	if c.err != nil {
		s.mu.Lock()
		if s.ctrs[rt] == c { // let the next call try again
			delete(s.ctrs, rt)
		}
		s.mu.Unlock()
		return "", c.err
	}
	return c.name, nil
}

func (s *sandbox) start(ctx context.Context, c *sandboxCtr, rt string) {
	defer close(c.ready)
	defer c.cancel()
	defer func() { // a failed start is not kept: the next call tries again
		if c.err != nil {
			s.mu.Lock()
			if s.ctrs[rt] == c {
				delete(s.ctrs, rt)
			}
			s.mu.Unlock()
		}
	}()
	if err := s.ensureEngine(ctx); err != nil {
		c.err = err
		return
	}
	if err := os.MkdirAll(s.opts.workspace, 0o755); err != nil {
		c.err = fmt.Errorf("workspace %s: %v", s.opts.workspace, err)
		return
	}
	image, note := s.image(ctx, rt, false)
	c.note = note
	r := s.engine(ctx, nil, s.runArgs(c.name, image)...)
	if ctx.Err() != nil {
		// Given up on, but the engine may have got as far as creating it.
		s.rm(c.name)
		c.err = errors.New("the sandbox was stopped before it had started")
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			c.err = fmt.Errorf("starting the sandbox (%s) took too long", image)
		}
		return
	}
	if r.err != nil {
		c.err = fmt.Errorf("can't run %s (is it installed?): %v", s.opts.engine, r.err)
		return
	}
	if r.code != 0 {
		msg := strings.TrimSpace(r.stderr)
		if s.opts.engine == "wslc" {
			msg = truncateRunes(msg, 600)
		} else if strings.Contains(msg, "daemon") || strings.Contains(msg, "pipe") || strings.Contains(msg, "connect") {
			msg = s.opts.engine + " isn't running — start Docker Desktop (or the engine) and try again. (" + truncateRunes(msg, 200) + ")"
		}
		c.err = fmt.Errorf("starting the sandbox (%s) failed: %s", image, msg)
		return
	}
	// A warmed container that is never called still gets reaped.
	s.mu.Lock()
	c.lastUsed = time.Now()
	s.mu.Unlock()
}

func (s *sandbox) rmArgs(names ...string) []string {
	if s.opts.engine == "podman" {
		// Podman's `rm -f` waits 10 s after SIGTERM unless -t 0 is passed.
		return append([]string{"rm", "-f", "-t", "0"}, names...)
	}
	return append([]string{"rm", "-f"}, names...)
}

func (s *sandbox) rm(name string) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	s.engine(ctx, nil, s.rmArgs(name)...)
}

// removeIf stops rt's container if it is the one called name (any if name is
// ""), also one that is still starting. It waits for the engine.
func (s *sandbox) removeIf(rt, name string) {
	s.mu.Lock()
	c := s.ctrs[rt]
	if c == nil || (name != "" && c.name != name) {
		s.mu.Unlock()
		return
	}
	delete(s.ctrs, rt)
	s.mu.Unlock()
	// Removing a container before it exists does nothing, and it would then be
	// left running: end the start first.
	c.cancel()
	<-c.ready
	s.rm(c.name)
}

func (s *sandbox) remove(rt string) { s.removeIf(rt, "") }

// removeAll stops every container, for good: nothing is started after it.
func (s *sandbox) removeAll() {
	s.mu.Lock()
	s.closed = true
	rts := make([]string, 0, len(s.ctrs))
	for rt := range s.ctrs {
		rts = append(rts, rt)
	}
	var wg sync.WaitGroup
	for _, in := range s.installs {
		wg.Add(1)
		go func() { defer wg.Done(); in.cancel(); <-in.done }()
	}
	s.mu.Unlock()
	for _, rt := range rts {
		wg.Add(1)
		go func() { defer wg.Done(); s.remove(rt) }()
	}
	wg.Wait()
}

// cleanupStale removes containers left by an earlier sandbox process that was
// killed before it could clean up (Guanaco restarts a tool server when its
// configuration changes, and kills it if it doesn't exit in time).
func (s *sandbox) cleanupStale() {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	format := "{{.Names}}"
	if s.opts.engine == "wslc" {
		format = "json"
	}
	r := s.engine(ctx, nil, "ps", "-a", "--filter", "label="+sandboxLabel, "--format", format)
	if r.err != nil || r.code != 0 {
		return
	}
	names := strings.Fields(r.stdout)
	if s.opts.engine == "wslc" {
		names = wslcNames(r.stdout)
	}
	var stale []string
	for _, n := range names {
		// Never this process's own containers, nor those of another Guanaco that is open.
		if !strings.HasSuffix(n, "-"+s.tag) && !ownerAlive(n) {
			stale = append(stale, n)
		}
	}
	if len(stale) > 0 {
		s.engine(ctx, nil, s.rmArgs(stale...)...)
	}
}

// pullImages pulls configured runtime images so first use doesn't stall on a download.
// When onlyMissing is true, already-cached local images are skipped.
func (s *sandbox) pullImages(ctx context.Context, onlyMissing, verbose bool) error {
	for _, rt := range sandboxRuntimes {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		img := s.opts.images[rt.name]
		if img == "" {
			continue
		}
		if s.opts.builds[rt.name] != "" {
			if verbose {
				fmt.Fprintf(os.Stderr, "setting up %s...\n", rt.name)
			}
			if _, note := s.image(ctx, rt.name, !onlyMissing); note != "" && !onlyMissing {
				return fmt.Errorf("building the %s image failed", rt.name)
			}
			continue
		}
		if onlyMissing {
			chk := s.engine(ctx, nil, "image", "inspect", img)
			if chk.err != nil {
				return chk.err
			}
			if chk.code == 0 {
				continue
			}
		}
		if verbose {
			fmt.Fprintf(os.Stderr, "pulling %s (%s)...\n", rt.name, img)
		}
		r := s.engine(ctx, nil, "pull", img)
		if r.err != nil {
			return fmt.Errorf("pull %s: %v", img, r.err)
		}
		if r.code != 0 {
			return fmt.Errorf("pull %s failed: %s", img, strings.TrimSpace(r.stderr))
		}
	}
	return nil
}

// warm starts the Python container in the background, so the first call
// doesn't wait for it. Other runtimes are set up when they are first used:
// all of them together are several GB (-pull sets them all up at once).
func (s *sandbox) warm(ctx context.Context) {
	wctx, cancel := context.WithTimeout(ctx, time.Hour)
	defer cancel()
	if err := s.ensureEngine(wctx); err != nil {
		return
	}
	s.cleanupStale()
	s.ensure(wctx, "python")
}

// ready waits for a runtime's container, but not for a whole first download:
// that carries on in the background.
func (s *sandbox) ready(ctx context.Context, rt string) (string, error) {
	ectx, cancel := context.WithTimeout(ctx, sandboxStartWait)
	defer cancel()
	return s.ensure(ectx, rt)
}

// reapIdle removes containers that have not been used for a while.
func (s *sandbox) reapIdle(ctx context.Context, idle time.Duration) {
	t := time.NewTicker(time.Minute)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		s.mu.Lock()
		old := map[string]*sandboxCtr{}
		for rt, c := range s.ctrs {
			select {
			case <-c.ready:
				if c.err == nil && c.active == 0 && !c.lastUsed.IsZero() && time.Since(c.lastUsed) > idle {
					old[rt] = c
				}
			default:
			}
		}
		s.mu.Unlock()
		for rt, c := range old {
			s.removeIdle(rt, c, idle)
		}
	}
}

// removeIdle removes target if it is still rt's container and still unused.
func (s *sandbox) removeIdle(rt string, target *sandboxCtr, idle time.Duration) {
	s.mu.Lock()
	c := s.ctrs[rt]
	if c == nil || c != target || c.active > 0 || time.Since(c.lastUsed) <= idle {
		s.mu.Unlock()
		return
	}
	delete(s.ctrs, rt)
	s.mu.Unlock()
	s.rm(c.name)
}

// use marks a container busy until done is called, so it isn't reaped mid-call.
func (s *sandbox) use(rt, name string) (done func()) {
	s.mu.Lock()
	defer s.mu.Unlock()
	c := s.ctrs[rt]
	if c == nil || c.name != name {
		return func() {}
	}
	c.active++
	return func() {
		s.mu.Lock()
		c.active--
		c.lastUsed = time.Now()
		s.mu.Unlock()
	}
}

// shell runs script with sh -c inside the runtime's container; extra are its $1, $2…
func (s *sandbox) shell(ctx context.Context, rt string, stdin io.Reader, script string, extra ...string) (execResult, error) {
	if s.opts.volume != "" { // commands that came with installed packages
		script = `PATH="$PATH:/pkgs/python/bin:/pkgs/node/node_modules/.bin"; ` + script
	}
	var r execResult
	var name string
	for try := 0; ; try++ {
		// Don't keep the call waiting for a whole download; it carries on in the background.
		var err error
		name, err = s.ready(ctx, rt)
		if err != nil {
			return execResult{}, err
		}
		args := []string{"exec", "-i", "-w", "/work", name, "sh", "-c", script, "sh"}
		if s.opts.engine == "wslc" {
			args = append(args[:len(args)-2], wslcNoNewPrivs, script)
		}
		done := s.use(rt, name)
		r = s.engine(ctx, stdin, append(args, extra...)...)
		done()
		if try > 0 || !containerGone(s.opts.engine, r) {
			break
		}
		s.removeIf(rt, name) // Docker or WSL was restarted, say: start another
		if sk, ok := stdin.(io.Seeker); ok {
			sk.Seek(0, io.SeekStart)
		}
	}
	if ctx.Err() != nil {
		// The host gave up waiting, or the user pressed Stop. A program inside may still be running
		// (killing the CLI doesn't stop it), so throw the container away even if the CLI wait
		// returned an error such as exec.ErrWaitDelay.
		// Done before returning: the next call must not get this container.
		s.removeIf(rt, name)
		return r, errors.New("the sandbox stopped responding and was reset (files in /work are kept)")
	}
	if r.err != nil {
		return r, fmt.Errorf("%s exec: %v", s.opts.engine, r.err)
	}
	if r.code == 124 || r.code == 137 {
		// Timed out (124) or SIGKILL/OOM-killed (137): destroy the container
		// synchronously so its entire cgroup and any detached/orphaned background
		// processes (e.g. setsid children) are terminated before the next call.
		s.removeIf(rt, name)
	}
	return r, nil
}

// ───────────────────────── tools ─────────────────────────

func (s *sandbox) tools() []map[string]any {
	netNote, cmdNetNote := "Programs have NO network access.", "No network access."
	cmdExtras := ""
	if s.opts.builds["python"] != "" {
		cmdExtras = "python also has pytest, ruff, mypy, git, sqlite3, jq and a C compiler. "
	}
	if s.opts.builds["node"] != "" {
		cmdExtras += "node has tsc, tsx and jest. "
	}
	if s.opts.builds["gcc"] != "" {
		cmdExtras += "gcc has cmake and gdb. "
	}
	if s.opts.network {
		netNote, cmdNetNote = "Network access is enabled.", "Network access is enabled."
	}
	if s.opts.builds["python"] != "" {
		netNote += " Python already has: " + pythonExtras + "."
	} else {
		netNote += " Python has its standard library."
	}
	if s.opts.volume != "" {
		netNote += " For any other Python or Node.js package, call install_packages first; pip and npm can't download from inside a program."
	}
	list := []map[string]any{
		{
			"name": "run_code",
			"description": "Run a program in an isolated Linux sandbox and return its exit code, stdout and stderr. " +
				"Languages: python (3.12), javascript (Node.js 22), typescript (Node.js 22 native type-stripping; erasable types only), " +
				"bash, c (GCC, C17), cpp (G++, C++20), go, rust (2021 edition), java (Java 25; put main in the first class of the file). " +
				"Compiled languages are built and run in one step; the time limit covers both, and a failed build reports the compiler errors. " +
				netNote + " The working directory is /work, which keeps files between calls; /tmp is scratch space. Output is cut off past ~12 KB. " +
				"The first use of a language downloads its toolchain; if told the sandbox is still starting, try again a minute later.",
			"inputSchema": map[string]any{"type": "object", "required": []string{"language", "code"}, "properties": map[string]any{
				"language":        map[string]any{"type": "string", "enum": langNames()},
				"code":            map[string]any{"type": "string", "description": "The full program source."},
				"stdin":           map[string]any{"type": "string", "description": "Optional standard input for the program."},
				"timeout_seconds": map[string]any{"type": "integer", "minimum": 1, "maximum": sandboxMaxTimeout, "description": "Default 30."},
			}},
		},
		{
			"name": "run_command",
			"description": "Run a shell command (sh -c) in the sandbox's /work folder, e.g. to run tests or build projects: " +
				"\"python3 -m unittest\", \"make && ./app\", \"go test ./...\", \"cargo test --offline\". " +
				cmdExtras +
				"Pick the runtime that has the tools you need. " + cmdNetNote,
			"inputSchema": map[string]any{"type": "object", "required": []string{"command"}, "properties": map[string]any{
				"command":         map[string]any{"type": "string"},
				"runtime":         map[string]any{"type": "string", "enum": runtimeNames(), "description": "Which toolchain image to run in: python (default; also bash, coreutils), node (JS/TS), gcc (C/C++, make), go, rust, java."},
				"stdin":           map[string]any{"type": "string", "description": "Optional standard input piped to the command."},
				"timeout_seconds": map[string]any{"type": "integer", "minimum": 1, "maximum": sandboxMaxTimeout, "description": "Default 30."},
			}},
		},
		{
			"name":        "write_file",
			"description": "Create or overwrite a text file in the sandbox's /work folder (path relative to /work; folders are created).",
			"inputSchema": map[string]any{"type": "object", "required": []string{"path", "content"}, "properties": map[string]any{
				"path":    map[string]any{"type": "string"},
				"content": map[string]any{"type": "string"},
			}},
		},
		{
			"name":        "edit_file",
			"description": "Replace an exact, unique text snippet in an existing file in /work without rewriting the whole file. Fails if old_text is not found or matches more than once.",
			"inputSchema": map[string]any{"type": "object", "required": []string{"path", "old_text", "new_text"}, "properties": map[string]any{
				"path":     map[string]any{"type": "string", "description": "Path relative to /work."},
				"old_text": map[string]any{"type": "string", "description": "Exact text to replace (must match once)."},
				"new_text": map[string]any{"type": "string", "description": "Replacement text."},
			}},
		},
		{
			"name":        "delete_file",
			"description": "Delete a file or subfolder inside /work (path relative to /work).",
			"inputSchema": map[string]any{"type": "object", "required": []string{"path"}, "properties": map[string]any{
				"path": map[string]any{"type": "string"},
			}},
		},
		{
			"name":        "read_file",
			"description": "Read a text file from the sandbox's /work folder (path relative to /work). Up to 60 KB at a time; for a longer file, read it in parts with start_line and line_count.",
			"annotations": map[string]any{"readOnlyHint": true},
			"inputSchema": map[string]any{"type": "object", "required": []string{"path"}, "properties": map[string]any{
				"path":       map[string]any{"type": "string"},
				"start_line": map[string]any{"type": "integer", "minimum": 1, "description": "First line to read, counted from 1. Default 1."},
				"line_count": map[string]any{"type": "integer", "minimum": 1, "description": "How many lines to read. Default: as many as fit."},
			}},
		},
		{
			"name":        "list_files",
			"description": "List files in the sandbox's /work folder (or a subfolder), up to 3 levels deep. Hidden files are left out.",
			"annotations": map[string]any{"readOnlyHint": true},
			"inputSchema": map[string]any{"type": "object", "properties": map[string]any{
				"path": map[string]any{"type": "string", "description": "Subfolder of /work; default the whole workspace."},
			}},
		},
	}
	if s.opts.volume != "" {
		list = append(list, map[string]any{
			"name": "install_packages",
			"description": "Install packages for Python (from PyPI) or Node.js (from npm) into the sandbox. Use it when an import fails. " +
				"They stay installed for later calls and chats. Only ready-made packages work: Python wheels, and npm packages that need no install script.",
			"inputSchema": map[string]any{"type": "object", "required": []string{"packages"}, "properties": map[string]any{
				"packages": map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "Package names, optionally with a version: [\"polars\", \"duckdb==1.1.0\"]."},
				"language": map[string]any{"type": "string", "enum": []string{"python", "node"}, "description": "Default python."},
			}},
		})
	}
	return list
}

// workPath turns a model-supplied path into one relative to /work. Absolute
// paths and anything that climbs out of /work are refused; the container
// confines what's left anyway.
func workPath(p string, allowRoot bool) (string, error) {
	p = strings.TrimSpace(strings.ReplaceAll(p, "\\", "/"))
	p = strings.TrimPrefix(p, "/work/")
	if p == "/work" {
		p = ""
	}
	if strings.ContainsRune(p, 0) || len(p) > 400 {
		return "", errors.New("invalid path")
	}
	if strings.HasPrefix(p, "/") {
		return "", errors.New("use a path relative to /work")
	}
	c := path.Clean("/" + p)[1:]
	if c == "" || c == "." {
		if allowRoot {
			return ".", nil
		}
		return "", errors.New("a file path is required")
	}
	for _, seg := range strings.Split(p, "/") { // "a..b" is a name; ".." climbs
		if seg == ".." {
			return "", errors.New("the path must stay inside /work")
		}
	}
	return c, nil
}

// withNote tells the model when a runtime lacks the packages it was told about.
func (s *sandbox) withNote(rt, text string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if c := s.ctrs[rt]; c != nil && c.note != "" {
		return text + "\n" + c.note
	}
	return text
}

func timeoutArg(raw *int) int {
	if raw == nil || *raw <= 0 {
		return sandboxDefTimeout
	}
	return min(*raw, sandboxMaxTimeout)
}

// report formats a finished run for the model.
func report(r execResult, timeout int, took time.Duration) string {
	if !r.outTrunc { // else runEngine has shortened it already
		if s, cut := headTailOf(r.stdout, 4<<10, sandboxMaxStdout-4<<10); cut {
			r.stdout, r.outTrunc = s, true
		}
	}
	var sb strings.Builder
	switch r.code {
	case 124:
		fmt.Fprintf(&sb, "Timed out after %d s and was stopped.\n", timeout)
	case 137:
		sb.WriteString("Killed (exit 137): it ran out of memory or time.\n")
	case sandboxBuildFailed:
		sb.WriteString("Compilation failed; the compiler's messages are below.\n")
	default:
		fmt.Fprintf(&sb, "Exit code %d (%.2f s)\n", r.code, took.Seconds())
	}
	section := func(name, s string, cut bool) {
		if s == "" && !cut {
			return
		}
		fmt.Fprintf(&sb, "--- %s ---\n%s", name, s)
		if !strings.HasSuffix(s, "\n") {
			sb.WriteString("\n")
		}
		if cut {
			fmt.Fprintf(&sb, "[%s was too long: its start and end are shown]\n", name)
		}
	}
	section("stdout", r.stdout, r.outTrunc)
	section("stderr", r.stderr, r.errTrunc)
	if r.stdout == "" && r.stderr == "" {
		sb.WriteString("(no output)\n")
	}
	return strings.TrimRight(sb.String(), "\n")
}

// call runs one tool. A returned error is a sandbox problem (shown as a failed
// tool call); a program that fails is a normal result the model should read.
func (s *sandbox) call(ctx context.Context, name string, raw json.RawMessage) (string, error) {
	var in struct {
		Language string `json:"language"`
		Code     string `json:"code"`
		Stdin    string `json:"stdin"`
		Command  string `json:"command"`
		Runtime  string `json:"runtime"`
		Path     string `json:"path"`
		Content  string `json:"content"`
		OldText  string `json:"old_text"`
		NewText  string `json:"new_text"`
		Timeout  *int   `json:"timeout_seconds"`

		StartLine *int `json:"start_line"`
		LineCount *int `json:"line_count"`

		Packages json.RawMessage `json:"packages"`
	}
	if len(raw) > 0 && string(raw) != "null" {
		if err := json.Unmarshal(raw, &in); err != nil {
			return "", fmt.Errorf("invalid arguments: %v", err)
		}
	}
	switch name {
	case "run_code":
		lang, ok := sandboxLangs[languageName(in.Language)]
		if !ok {
			return "", errors.New("language must be one of: " + strings.Join(langNames(), ", "))
		}
		if strings.TrimSpace(in.Code) == "" || len(in.Code) > sandboxMaxCode {
			return "", errors.New("code is empty or larger than 1 MB")
		}
		t := timeoutArg(in.Timeout)
		dir := "/tmp/run/" + randID()
		script := lang.run
		if lang.build != "" {
			script = fmt.Sprintf("{ %s; } || exit %d; %s", lang.build, sandboxBuildFailed, lang.run)
		}
		// The time limit is for running, not for setting up the toolchain.
		release, err := s.readyAlone(ctx, lang.runtime)
		if err != nil {
			return "", err
		}
		defer release()
		// The program's source arrives on stdin. Without input of its own it is
		// written and run in one step; otherwise it is written first and then
		// run with the input. Its folder is removed whatever happens.
		run := `export D="$3"; timeout -k 2 "$1" sh -c "$2"; c=$?; rm -rf "$D"; exit $c`
		var stdin io.Reader = strings.NewReader(in.Stdin)
		if in.Stdin == "" {
			run = `export D="$3"; mkdir -p "$D" && cat > "$D/$4" || exit 125; timeout -k 2 "$1" sh -c "$2" </dev/null; c=$?; rm -rf "$D"; exit $c`
			stdin = strings.NewReader(in.Code)
		} else if r, err := s.shell(ctx, lang.runtime, strings.NewReader(in.Code), `mkdir -p "$1" && cat > "$1/$2"`, dir, lang.file); err != nil {
			return "", err
		} else if r.code != 0 {
			return "", fmt.Errorf("couldn't write the program: %s", strings.TrimSpace(r.stderr))
		}
		rctx, cancel := context.WithTimeout(ctx, time.Duration(t+15)*time.Second)
		defer cancel()
		start := time.Now()
		r, err := s.shell(rctx, lang.runtime, stdin, run, strconv.Itoa(t), script, dir, lang.file)
		if err != nil {
			return "", err
		}
		return s.withNote(lang.runtime, report(r, t, time.Since(start))), nil

	case "run_command":
		if strings.TrimSpace(in.Command) == "" || len(in.Command) > 20000 {
			return "", errors.New("command is empty or too long")
		}
		rt := runtimeName(in.Runtime)
		if s.opts.images[rt] == "" {
			return "", errors.New("runtime must be one of: " + strings.Join(runtimeNames(), ", "))
		}
		t := timeoutArg(in.Timeout)
		release, err := s.readyAlone(ctx, rt) // the time limit is for running
		if err != nil {
			return "", err
		}
		defer release()
		rctx, cancel := context.WithTimeout(ctx, time.Duration(t+15)*time.Second)
		defer cancel()
		start := time.Now()
		r, err := s.shell(rctx, rt, strings.NewReader(in.Stdin), `exec timeout -k 2 "$1" sh -c "$2"`, strconv.Itoa(t), in.Command)
		if err != nil {
			return "", err
		}
		return s.withNote(rt, report(r, t, time.Since(start))), nil

	case "install_packages":
		return s.install(ctx, in.Language, in.Packages)

	case "write_file":
		p, err := workPath(in.Path, false)
		if err != nil {
			return "", err
		}
		if len(in.Content) > sandboxMaxWrite {
			return "", errors.New("content is larger than 2 MB")
		}
		return s.writeFile(p, in.Content)

	case "edit_file":
		p, err := workPath(in.Path, false)
		if err != nil {
			return "", err
		}
		if in.OldText == "" {
			return "", errors.New("old_text must not be empty")
		}
		if in.OldText == in.NewText {
			return "", errors.New("old_text and new_text are identical")
		}
		if len(in.OldText) > sandboxMaxWrite || len(in.NewText) > sandboxMaxWrite {
			return "", errors.New("old_text or new_text is larger than 2 MB")
		}
		return s.editFile(p, in.OldText, in.NewText)

	case "delete_file":
		p, err := workPath(in.Path, false)
		if err != nil {
			return "", err
		}
		return s.deleteFile(p)

	case "read_file":
		p, err := workPath(in.Path, false)
		if err != nil {
			return "", err
		}
		from, count := 0, 0
		if in.StartLine != nil && *in.StartLine > 1 {
			from = *in.StartLine
		}
		if in.LineCount != nil && *in.LineCount > 0 {
			count = *in.LineCount
		}
		return s.readFile(p, from, count)

	case "list_files":
		p, err := workPath(in.Path, true)
		if err != nil {
			return "", err
		}
		return s.listFiles(p)
	}
	return "", fmt.Errorf("unknown tool %q", name)
}

// ───────────────────────── MCP over stdio ─────────────────────────

func (s *sandbox) serve(in io.Reader, out io.Writer) error {
	return s.serveContext(context.Background(), in, out)
}

// serveContext answers requests until the input ends or parent is done.
func (s *sandbox) serveContext(parent context.Context, in io.Reader, out io.Writer) error {
	var wmu sync.Mutex
	write := func(v any) {
		b, _ := json.Marshal(v)
		wmu.Lock()
		out.Write(append(b, '\n'))
		wmu.Unlock()
	}
	ctx, cancel := context.WithCancel(parent)
	defer cancel()
	type input struct {
		line []byte
		err  error
	}
	lines := make(chan input)
	go func() {
		br := bufio.NewReaderSize(in, 64<<10)
		for {
			line, err := readLine(br, mcpMaxLine)
			select {
			case lines <- input{line, err}:
			case <-ctx.Done():
				return
			}
			if err != nil {
				return
			}
		}
	}()
	var wg sync.WaitGroup
	var cmu sync.Mutex
	running := map[string]context.CancelFunc{} // request id -> stops it
	for {
		var line []byte
		var err error
		select {
		case <-ctx.Done():
			wg.Wait()
			return nil
		case got := <-lines:
			line, err = got.line, got.err
		}
		if len(bytes.TrimSpace(line)) > 0 {
			var m rpcMsg
			if json.Unmarshal(line, &m) != nil {
				write(map[string]any{"jsonrpc": "2.0", "id": nil, "error": map[string]any{"code": -32700, "message": "parse error"}})
			} else if m.Method != "" && len(m.ID) > 0 { // notifications need no answer
				id := string(m.ID)
				rctx, stop := context.WithCancel(ctx)
				cmu.Lock()
				running[id] = stop
				cmu.Unlock()
				wg.Add(1)
				go func() {
					defer wg.Done()
					defer func() { cmu.Lock(); delete(running, id); cmu.Unlock(); stop() }()
					write(s.handle(rctx, m))
				}()
			} else if m.Method == "notifications/cancelled" {
				var p struct {
					RequestID json.RawMessage `json:"requestId"`
				}
				json.Unmarshal(m.Params, &p)
				cmu.Lock()
				stop := running[string(p.RequestID)]
				cmu.Unlock()
				if stop != nil {
					stop() // shell then throws the container away, which ends the program in it
				}
			}
		}
		if err != nil {
			cancel()
			wg.Wait()
			if errors.Is(err, io.EOF) {
				return nil
			}
			return err
		}
	}
}

func (s *sandbox) handle(ctx context.Context, m rpcMsg) map[string]any {
	reply := map[string]any{"jsonrpc": "2.0", "id": m.ID}
	switch m.Method {
	case "initialize":
		reply["result"] = map[string]any{
			"protocolVersion": "2024-11-05",
			"capabilities":    map[string]any{"tools": map[string]any{}},
			"serverInfo":      map[string]any{"name": "guanaco-sandbox", "version": version},
		}
	case "ping":
		reply["result"] = map[string]any{}
	case "tools/list":
		reply["result"] = map[string]any{"tools": s.tools()}
	case "tools/call":
		var p struct {
			Name      string          `json:"name"`
			Arguments json.RawMessage `json:"arguments"`
		}
		if err := json.Unmarshal(m.Params, &p); err != nil || p.Name == "" {
			reply["error"] = map[string]any{"code": -32602, "message": "invalid params: a tool name is required"}
			return reply
		}
		text, err := s.call(ctx, p.Name, p.Arguments)
		isErr := err != nil
		if isErr {
			text = err.Error()
		}
		reply["result"] = map[string]any{"content": []map[string]any{{"type": "text", "text": text}}, "isError": isErr}
	default:
		reply["error"] = map[string]any{"code": -32601, "message": "method not found"}
	}
	return reply
}

// parseSandboxFlags parses CLI flags and GUANACO_SANDBOX_* environment
// variables into sandboxOpts. Explicit flags override environment variables,
// which in turn override the safe defaults.
func parseSandboxFlags(args []string, getenv func(string) string) (sandboxOpts, bool, error) {
	if getenv == nil {
		getenv = os.Getenv
	}
	memDef := sandboxDefMemory
	if v := strings.TrimSpace(getenv("GUANACO_SANDBOX_MEMORY")); v != "" {
		memDef = v
	}
	cpuDef := sandboxDefCPUs
	if v := strings.TrimSpace(getenv("GUANACO_SANDBOX_CPUS")); v != "" {
		cpuDef = v
	}
	pidsDef := sandboxDefPidsLimit
	var pidsEnvErr error
	if v := strings.TrimSpace(getenv("GUANACO_SANDBOX_PIDS_LIMIT")); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil {
			pidsEnvErr = fmt.Errorf("invalid GUANACO_SANDBOX_PIDS_LIMIT %q (must be a positive integer)", v)
		} else {
			pidsDef = n
		}
	}

	fs := flag.NewFlagSet("mcp-sandbox", flag.ContinueOnError)
	engine := fs.String("engine", "", "container engine: wslc (WSL containers), docker or podman (default: the first of these that is installed)")
	workspace := fs.String("workspace", "", "host folder mounted at /work (default: a \"sandbox\" folder in Guanaco's data folder)")
	network := fs.Bool("network", false, "give the containers network access (lets code install packages, and reach your network)")
	autoStart := fs.Bool("autostart", true, "automatically start Docker Desktop in the background if it isn't running")
	memory := fs.String("memory", memDef, "memory limit per container (env: GUANACO_SANDBOX_MEMORY)")
	cpus := fs.String("cpus", cpuDef, "CPU limit per container (env: GUANACO_SANDBOX_CPUS)")
	pidsLimit := fs.Int("pids-limit", pidsDef, "max processes/threads per container (env: GUANACO_SANDBOX_PIDS_LIMIT)")
	extras := fs.Bool("extras", true, "add common packages and tools to the default python, node and gcc images (built once, a few minutes)")
	install := fs.Bool("install", true, "offer install_packages, which downloads packages from PyPI and npm after you approve it")
	pull := fs.Bool("pull", false, "pull all configured runtime images and exit")
	images := map[string]*string{}
	for _, r := range sandboxRuntimes {
		images[r.name] = fs.String(r.name+"-image", r.image, "image for "+r.about)
	}
	if err := fs.Parse(args); err != nil {
		return sandboxOpts{}, false, err
	}
	pidsFlagSet := false
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "pids-limit" {
			pidsFlagSet = true
		}
	})
	if pidsEnvErr != nil && !pidsFlagSet {
		return sandboxOpts{}, false, pidsEnvErr
	}
	memVal, err := validateSandboxMemory(*memory)
	if err != nil {
		return sandboxOpts{}, false, err
	}
	cpuVal, err := validateSandboxCPUs(*cpus)
	if err != nil {
		return sandboxOpts{}, false, err
	}
	pidsVal, err := validateSandboxPidsLimit(*pidsLimit)
	if err != nil {
		return sandboxOpts{}, false, err
	}

	wslc := findWSLC()
	if *engine == "" && wslc != "" {
		*engine = "wslc"
	}
	if *engine == "" {
		*engine = "docker"
		if _, err := exec.LookPath("docker"); err != nil {
			if _, err := exec.LookPath("podman"); err == nil {
				*engine = "podman"
			}
		}
	}
	cli := *engine
	switch *engine {
	case "docker", "podman":
	case "wslc":
		if wslc != "" { // if not, the first call says what to do
			cli = wslc
		}
	default:
		return sandboxOpts{}, false, errors.New("-engine must be wslc, docker or podman")
	}
	if *workspace == "" {
		exe, err := os.Executable()
		if err != nil {
			exe = "."
		}
		*workspace = filepath.Join(defaultDataDir(filepath.Dir(exe), runtime.GOOS, getenv, os.UserHomeDir), "sandbox")
	}
	ws, err := filepath.Abs(*workspace)
	if err != nil {
		return sandboxOpts{}, false, err
	}
	opts := sandboxOpts{
		engine:    *engine,
		cli:       cli,
		workspace: ws,
		network:   *network,
		autoStart: *autoStart,
		memory:    memVal,
		cpus:      cpuVal,
		pidsLimit: pidsVal,
		images:    map[string]string{},
		builds:    map[string]string{},
	}
	if *install {
		opts.volume = sandboxVolume
	}
	for _, r := range sandboxRuntimes {
		opts.images[r.name] = *images[r.name]
		if *extras && *images[r.name] == r.image { // an image of your own is used as it is
			opts.builds[r.name] = r.build
		}
	}
	return opts, *pull, nil
}

// runSandboxMCP is the `mcp-sandbox` subcommand.
func runSandboxMCP(args []string) error {
	opts, pull, err := parseSandboxFlags(args, os.Getenv)
	if err != nil {
		return err
	}
	s := newSandbox(opts)
	if pull {
		ctx, cancel := context.WithTimeout(context.Background(), time.Hour)
		defer cancel()
		return s.pullImages(ctx, false, true)
	}
	fmt.Fprintf(os.Stderr, "guanaco sandbox: %s, workspace %s, network %v, limits memory=%s cpus=%s pids=%d\n",
		opts.engine, opts.workspace, opts.network, opts.memory, opts.cpus, opts.pidsLimit)
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	go s.warm(ctx)
	go s.reapIdle(ctx, sandboxIdle)
	// Stopped without its input being closed first, it still removes the containers.
	err = s.serveContext(ctx, os.Stdin, os.Stdout)
	stop()
	s.removeAll()
	return err
}
