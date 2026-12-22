package main

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"
)

// fakeEngine records every container CLI call and answers from a script.
type fakeEngine struct {
	mu    sync.Mutex
	calls [][]string
	stdin []string
	infos int // "info" health checks, kept out of calls so tests see the real work
	reply func(args []string) execResult
}

func (f *fakeEngine) run(_ context.Context, stdin io.Reader, args ...string) execResult {
	if len(args) > 0 && args[0] == "info" {
		f.mu.Lock()
		f.infos++
		f.mu.Unlock()
		if f.reply != nil {
			return f.reply(args)
		}
		return execResult{}
	}
	in := ""
	if stdin != nil {
		b, _ := io.ReadAll(stdin)
		in = string(b)
	}
	f.mu.Lock()
	f.calls = append(f.calls, args)
	f.stdin = append(f.stdin, in)
	f.mu.Unlock()
	if f.reply != nil {
		return f.reply(args)
	}
	return execResult{}
}

func testSandbox(reply func([]string) execResult) (*sandbox, *fakeEngine) {
	s := newSandbox(sandboxOpts{engine: "docker", workspace: "/tmp/ws", memory: "1g", cpus: "1",
		images: map[string]string{"python": "py:test", "node": "node:test", "gcc": "gcc:test", "go": "go:test", "rust": "rust:test", "java": "java:test"}})
	f := &fakeEngine{reply: reply}
	s.engine = f.run
	return s, f
}

func TestSandboxContainerIsLockedDown(t *testing.T) {
	s, _ := testSandbox(nil)
	args := strings.Join(s.runArgs("n", "py:test"), " ")
	for _, want := range []string{"--network none", "--read-only", "--cap-drop ALL", "--security-opt no-new-privileges",
		"--memory 1g", "--memory-swap 1g", "--cpus 1", "--pids-limit 128", "type=bind,source=/tmp/ws,target=/work", "--label " + sandboxLabel} {
		if !strings.Contains(args, want) {
			t.Errorf("run args lack %q: %s", want, args)
		}
	}
	if strings.Contains(args, "--user 0") || strings.Contains(args, "--privileged") || strings.Contains(args, "--oom-kill-disable") {
		t.Errorf("container must not run as root, privileged, or with OOM killer disabled: %s", args)
	}
	s.opts.network = true
	if !strings.Contains(strings.Join(s.runArgs("n", "py:test"), " "), "--network bridge") {
		t.Error("-network should switch the network on")
	}
}

// wslc lacks some of Docker's options; asking for one would fail every start.
func TestWSLCOptions(t *testing.T) {
	s, f := testSandbox(nil)
	s.opts.engine = "wslc"
	args := strings.Join(s.runArgs("n", "py:test"), " ")
	for _, want := range []string{"--network none", "--cap-drop ALL", "--memory 1g", "--ulimit nproc=128:128", "--ulimit data=1073741824:1073741824", "--user "} {
		if !strings.Contains(args, want) {
			t.Errorf("run args lack %q: %s", want, args)
		}
	}
	for _, bad := range []string{"--read-only", "--memory-swap", "--pids-limit", "--security-opt"} {
		if strings.Contains(args, bad) {
			t.Errorf("wslc has no %s", bad)
		}
	}
	if _, err := s.call(context.Background(), "run_command", json.RawMessage(`{"command":"id"}`)); err != nil {
		t.Fatal(err)
	}
	if last := strings.Join(f.calls[len(f.calls)-1], " "); !strings.Contains(last, "setpriv --no-new-privs") {
		t.Errorf("a command ran without no-new-privs: %s", last)
	}
	for in, want := range map[string]int64{"2g": 2 << 30, "512m": 512 << 20, "1.5GB": 3 << 29, "1024": 1024, "": 0, "x": 0, "NaN": 0, "Inf": 0} {
		if got := memoryBytes(in); got != want {
			t.Errorf("memoryBytes(%q) = %d, want %d", in, got, want)
		}
	}
	if got := wslcNames("{\"Names\":\"a\"}\r\n{\"Names\":\"b\"}\n"); !slices.Equal(got, []string{"a", "b"}) {
		t.Errorf("names: %v", got)
	}
	for _, c := range []struct {
		engine string
		r      execResult
		want   bool
	}{
		{"wslc", execResult{code: 1, stderr: "Container 'x' not found.\nError code: WSLC_E_CONTAINER_NOT_FOUND\n"}, true},
		{"wslc", execResult{code: 255, stderr: "exec /usr/bin/sh: resource temporarily unavailable\n"}, true},
		{"wslc", execResult{code: 1, stderr: "Container 'x' not found."}, false},
		{"wslc", execResult{code: 1, stdout: "ran", stderr: "Container 'x' WSLC_E_CONTAINER_NOT_FOUND"}, false},
		{"docker", execResult{code: 126, stderr: "OCI runtime exec failed: exec failed: fork/exec /bin/sh: resource temporarily unavailable"}, true},
		{"podman", execResult{code: 126, stderr: "Error: crun: resource temporarily unavailable"}, true},
	} {
		if containerGone(c.engine, c.r) != c.want {
			t.Errorf("containerGone(%s, %+v) should be %v", c.engine, c.r, c.want)
		}
	}
}

func TestSandboxResourceLimitsDefaultsAndConfig(t *testing.T) {
	ws := t.TempDir()
	noEnv := func(string) string { return "" }

	// 1. Defaults: 1g memory + swap, 4.0 CPUs, 128 PIDs, OOM killer enabled.
	opts, _, err := parseSandboxFlags([]string{"-engine", "docker", "-workspace", ws}, noEnv)
	if err != nil {
		t.Fatalf("default flags failed: %v", err)
	}
	if opts.memory != "1g" || opts.cpus != "4.0" || opts.pidsLimit != 128 {
		t.Fatalf("unexpected default limits: memory=%q cpus=%q pids=%d", opts.memory, opts.cpus, opts.pidsLimit)
	}
	s := newSandbox(opts)
	args := strings.Join(s.runArgs("ctr-1", "python:3.12-slim"), " ")
	for _, want := range []string{
		"--memory 1g",
		"--memory-swap 1g",
		"--cpus 4.0",
		"--pids-limit 128",
		"-e OMP_NUM_THREADS=4",
		"-e OPENBLAS_NUM_THREADS=4",
		"-e MKL_NUM_THREADS=4",
		"-e NUMEXPR_NUM_THREADS=4",
		"-e GOMAXPROCS=4",
	} {
		if !strings.Contains(args, want) {
			t.Errorf("default run args missing %q: %s", want, args)
		}
	}
	if strings.Contains(args, "--oom-kill-disable") {
		t.Errorf("OOM killer must remain enabled: %s", args)
	}

	// 2. Environment variables override defaults.
	envMap := map[string]string{
		"GUANACO_SANDBOX_MEMORY":     "512m",
		"GUANACO_SANDBOX_CPUS":       "1.5",
		"GUANACO_SANDBOX_PIDS_LIMIT": "64",
	}
	envFn := func(k string) string { return envMap[k] }
	opts, _, err = parseSandboxFlags([]string{"-engine", "podman", "-workspace", ws}, envFn)
	if err != nil {
		t.Fatalf("env config failed: %v", err)
	}
	if opts.memory != "512m" || opts.cpus != "1.5" || opts.pidsLimit != 64 {
		t.Fatalf("env limits not applied: memory=%q cpus=%q pids=%d", opts.memory, opts.cpus, opts.pidsLimit)
	}
	s = newSandbox(opts)
	podArgs := strings.Join(s.runArgs("ctr-2", "python:3.12-slim"), " ")
	for _, want := range []string{"--memory 512m", "--memory-swap 512m", "--cpus 1.5", "--pids-limit 64", "-e GOMAXPROCS=2", "--userns=keep-id"} {
		if !strings.Contains(podArgs, want) {
			t.Errorf("podman run args missing %q: %s", want, podArgs)
		}
	}

	// 3. Explicit CLI flags override environment variables.
	opts, _, err = parseSandboxFlags([]string{"-engine", "wslc", "-workspace", ws, "-memory", "768m", "-cpus", "2.5", "-pids-limit", "96"}, envFn)
	if err != nil {
		t.Fatalf("flag override failed: %v", err)
	}
	if opts.memory != "768m" || opts.cpus != "2.5" || opts.pidsLimit != 96 {
		t.Fatalf("flag override not applied: memory=%q cpus=%q pids=%d", opts.memory, opts.cpus, opts.pidsLimit)
	}
	s = newSandbox(opts)
	wslcArgs := strings.Join(s.runArgs("ctr-3", "python:3.12-slim"), " ")
	for _, want := range []string{"--memory 768m", "--cpus 2.5", "-e GOMAXPROCS=3", "--ulimit nproc=96:96", "--ulimit data=805306368:805306368"} {
		if !strings.Contains(wslcArgs, want) {
			t.Errorf("wslc run args missing %q: %s", want, wslcArgs)
		}
	}

	// 4. install_packages container also enforces configured cgroup limits.
	s = newSandbox(sandboxOpts{
		engine: "docker", workspace: ws, memory: "512m", cpus: "1.5", pidsLimit: 64,
		volume: "vol", images: map[string]string{"python": "py:test"},
	})
	f := &fakeEngine{}
	s.engine = f.run
	if _, err := s.call(context.Background(), "install_packages", json.RawMessage(`{"packages":["polars"]}`)); err != nil {
		t.Fatalf("install_packages: %v", err)
	}
	instArgs := strings.Join(f.calls[0], " ")
	for _, want := range []string{"--memory 512m", "--memory-swap 512m", "--cpus 1.5", "--pids-limit 64"} {
		if !strings.Contains(instArgs, want) {
			t.Errorf("install container missing %q: %s", want, instArgs)
		}
	}

	// 5. Invalid or uncapped values are rejected.
	badCases := []struct {
		name string
		args []string
		env  map[string]string
	}{
		{"zero memory", []string{"-engine", "docker", "-workspace", ws, "-memory", "0"}, nil},
		{"negative memory", []string{"-engine", "docker", "-workspace", ws, "-memory", "-1g"}, nil},
		{"nan memory", []string{"-engine", "docker", "-workspace", ws, "-memory", "NaN"}, nil},
		{"zero cpus", []string{"-engine", "docker", "-workspace", ws, "-cpus", "0"}, nil},
		{"negative cpus", []string{"-engine", "docker", "-workspace", ws, "-cpus", "-2"}, nil},
		{"inf cpus", []string{"-engine", "docker", "-workspace", ws, "-cpus", "Inf"}, nil},
		{"zero pids", []string{"-engine", "docker", "-workspace", ws, "-pids-limit", "0"}, nil},
		{"unlimited pids", []string{"-engine", "docker", "-workspace", ws, "-pids-limit", "-1"}, nil},
		{"bad pids env", []string{"-engine", "docker", "-workspace", ws}, map[string]string{"GUANACO_SANDBOX_PIDS_LIMIT": "abc"}},
		{"unlimited pids env", []string{"-engine", "docker", "-workspace", ws}, map[string]string{"GUANACO_SANDBOX_PIDS_LIMIT": "-1"}},
	}
	for _, tc := range badCases {
		e := func(k string) string { return tc.env[k] }
		if _, _, err := parseSandboxFlags(tc.args, e); err == nil {
			t.Errorf("%s: expected error, got nil", tc.name)
		}
	}

	// 6. newSandbox enforces safe defaults if caller passes zero/invalid limits.
	s = newSandbox(sandboxOpts{engine: "docker", workspace: ws, memory: "0", cpus: "-1", pidsLimit: -1})
	if s.opts.memory != sandboxDefMemory || s.opts.cpus != sandboxDefCPUs || s.opts.pidsLimit != sandboxDefPidsLimit {
		t.Errorf("newSandbox fallback failed: %+v", s.opts)
	}
}

func TestSandboxTimeoutAndKillDestroyContainerCgroup(t *testing.T) {
	for _, tc := range []struct {
		name       string
		engine     string
		exitCode   int
		wantReport string
		wantRM     []string
	}{
		{"docker timeout 124", "docker", 124, "Timed out", []string{"rm", "-f"}},
		{"docker kill/oom 137", "docker", 137, "Killed (exit 137)", []string{"rm", "-f"}},
		{"podman timeout 124", "podman", 124, "Timed out", []string{"rm", "-f", "-t", "0"}},
		{"wslc timeout 124", "wslc", 124, "Timed out", []string{"rm", "-f"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			execNum := 0
			s, f := testSandbox(func(args []string) execResult {
				if args[0] == "exec" {
					execNum++
					if execNum == 1 {
						return execResult{code: tc.exitCode}
					}
					return execResult{stdout: "fresh\n"}
				}
				return execResult{}
			})
			s.opts.engine = tc.engine

			out, err := s.call(context.Background(), "run_command", json.RawMessage(`{"command":"sleep 60 & sleep 60","timeout_seconds":2}`))
			if err != nil {
				t.Fatalf("call failed: %v", err)
			}
			if !strings.Contains(out, tc.wantReport) {
				t.Errorf("report = %q, want %q", out, tc.wantReport)
			}
			// Calls must be: run (ctr1), exec (timed out / killed), rm -f [-t 0] ctr1.
			if len(f.calls) != 3 {
				t.Fatalf("expected run + exec + rm, got %d calls: %v", len(f.calls), f.calls)
			}
			ctrName := f.calls[0][4]
			wantRM := append(slices.Clone(tc.wantRM), ctrName)
			if !slices.Equal(f.calls[2], wantRM) {
				t.Errorf("cleanup call = %v, want %v", f.calls[2], wantRM)
			}
			s.mu.Lock()
			_, stillTracked := s.ctrs["python"]
			s.mu.Unlock()
			if stillTracked {
				t.Error("timed-out container must be removed from active map")
			}

			// Next call must start a brand-new container rather than reusing the dead one.
			out2, err := s.call(context.Background(), "run_command", json.RawMessage(`{"command":"echo fresh"}`))
			if err != nil || !strings.Contains(out2, "fresh") {
				t.Fatalf("second call after reset failed: %q, %v", out2, err)
			}
			if len(f.calls) != 5 || f.calls[3][0] != "run" || f.calls[3][4] == ctrName {
				t.Errorf("expected a fresh container after timeout reset, got calls: %v", f.calls)
			}
		})
	}

	// Host-side context timeout/cancellation must also destroy the container before returning.
	started := make(chan struct{})
	s, f := testSandbox(nil)
	s.engine = func(ctx context.Context, stdin io.Reader, args ...string) execResult {
		if args[0] == "exec" {
			close(started)
			<-ctx.Done()
			return execResult{code: -1, err: ctx.Err()}
		}
		return f.run(ctx, stdin, args...)
	}
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		<-started
		cancel()
	}()
	_, err := s.call(ctx, "run_code", json.RawMessage(`{"language":"python","code":"import time; time.sleep(60)"}`))
	if err == nil {
		t.Fatal("expected error when host context is cancelled")
	}
	if len(f.calls) < 2 || f.calls[len(f.calls)-1][0] != "rm" {
		t.Errorf("expected rm -f after host cancel, got calls: %v", f.calls)
	}
}

func TestCSVFieldQuotesCommas(t *testing.T) {
	if got := csvField(`source=C:\a,readonly`); got != `"source=C:\a,readonly"` {
		t.Errorf("a comma in the workspace path must not add mount options: %s", got)
	}
	if got := csvField("source=/ws"); got != "source=/ws" {
		t.Errorf("plain path changed: %s", got)
	}
}

func TestWorkPath(t *testing.T) {
	ok := map[string]string{"a.py": "a.py", "./src/x.js": "src/x.js", "/work/t/a.py": "t/a.py", `dir\f.txt`: "dir/f.txt"}
	for in, want := range ok {
		if got, err := workPath(in, false); err != nil || got != want {
			t.Errorf("workPath(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
	for _, bad := range []string{"", "/etc/passwd", "../x", "a/../../x", "a/../b", "x\x00y"} {
		if got, err := workPath(bad, false); err == nil {
			t.Errorf("workPath(%q) = %q, want an error", bad, got)
		}
	}
	if got, err := workPath("", true); err != nil || got != "." {
		t.Errorf("folder root: %q, %v", got, err)
	}
}

func TestRunCodeWritesThenRunsWithTimeout(t *testing.T) {
	s, f := testSandbox(func(args []string) execResult {
		if slices.Contains(args, "exec") && strings.Contains(strings.Join(args, " "), "timeout -k 2") {
			return execResult{stdout: "hi\n"}
		}
		return execResult{}
	})
	out, err := s.call(context.Background(), "run_code", json.RawMessage(`{"language":"python","code":"print('hi')","stdin":"in","timeout_seconds":5}`))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "Exit code 0") || !strings.Contains(out, "hi") {
		t.Errorf("unexpected report: %s", out)
	}
	// run (start container), exec write, exec run
	if len(f.calls) != 3 || f.calls[0][0] != "run" {
		t.Fatalf("calls: %v", f.calls)
	}
	if f.stdin[1] != "print('hi')" || f.stdin[2] != "in" {
		t.Errorf("code and stdin went to the wrong step: %q", f.stdin)
	}
	runArgs := f.calls[2]
	if !slices.Contains(runArgs, "5") || !strings.Contains(strings.Join(runArgs, " "), `python3 "$D/main.py"`) {
		t.Errorf("run step lacks the timeout or interpreter: %v", runArgs)
	}
	// The container is reused for the next call.
	// Without input it is written and run in one step, in the same container.
	s.call(context.Background(), "run_code", json.RawMessage(`{"language":"bash","code":"echo"}`))
	if n := len(f.calls); n != 4 || f.stdin[3] != "echo" || !strings.Contains(strings.Join(f.calls[3], " "), "</dev/null") {
		t.Errorf("want 1 more exec carrying the code, got %d calls: %v", n, f.calls[3:])
	}
}

func TestCompiledLanguagesBuildThenRun(t *testing.T) {
	for lang, wantImage := range map[string]string{"c": "gcc:test", "cpp": "gcc:test", "go": "go:test", "rust": "rust:test"} {
		s, f := testSandbox(func(args []string) execResult {
			if args[0] == "exec" && strings.Contains(strings.Join(args, " "), "timeout") {
				return execResult{code: sandboxBuildFailed, stderr: "main: error: expected ';'"}
			}
			return execResult{}
		})
		out, err := s.call(context.Background(), "run_code", json.RawMessage(`{"language":"`+lang+`","code":"x"}`))
		if err != nil {
			t.Fatalf("%s: %v", lang, err)
		}
		if !slices.Contains(f.calls[0], wantImage) {
			t.Errorf("%s ran in the wrong image: %v", lang, f.calls[0])
		}
		script := strings.Join(f.calls[len(f.calls)-1], " ")
		if !strings.Contains(script, "|| exit 199;") || !strings.Contains(script, `"$D/prog"`) {
			t.Errorf("%s: build-then-run script wrong: %s", lang, script)
		}
		if !strings.Contains(out, "Compilation failed") || !strings.Contains(out, "expected ';'") {
			t.Errorf("%s: a failed build should be reported with the compiler output: %s", lang, out)
		}
	}
}

func TestRunCommandRuntimes(t *testing.T) {
	s, f := testSandbox(nil)
	if _, err := s.call(context.Background(), "run_command", json.RawMessage(`{"command":"make","runtime":"gcc"}`)); err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(f.calls[0], "gcc:test") {
		t.Errorf("runtime gcc should use the gcc image: %v", f.calls[0])
	}
	if _, err := s.call(context.Background(), "run_command", json.RawMessage(`{"command":"x","runtime":"cobol"}`)); err == nil {
		t.Error("an unknown runtime must be refused")
	}
}

func TestRunCodeRejectsBadInput(t *testing.T) {
	s, f := testSandbox(nil)
	for _, args := range []string{`{"language":"ruby","code":"x"}`, `{"language":"python","code":"  "}`, `nope`} {
		if _, err := s.call(context.Background(), "run_code", json.RawMessage(args)); err == nil {
			t.Errorf("%s: want an error", args)
		}
	}
	if len(f.calls) != 0 {
		t.Errorf("bad input must not reach the engine: %v", f.calls)
	}
}

func TestReportTimeoutAndTruncation(t *testing.T) {
	if r := report(execResult{code: 124}, 7, time.Second); !strings.Contains(r, "Timed out after 7 s") {
		t.Errorf("timeout: %s", r)
	}
	r := report(execResult{code: 1, stdout: "partial", outTrunc: true, stderr: "boom"}, 30, time.Second)
	for _, want := range []string{"Exit code 1", "--- stdout ---\npartial", "[stdout was too long: its start and end are shown]", "--- stderr ---\nboom"} {
		if !strings.Contains(r, want) {
			t.Errorf("report lacks %q: %s", want, r)
		}
	}
}

func TestHeadTailKeepsTheEnd(t *testing.T) {
	w := newHeadTail(4, 5)
	w.Write([]byte("abc"))
	w.Write([]byte("defghij"))
	w.Write([]byte("klm"))
	if got := w.String(); !w.cut() || got != "abcd\n[… 4 bytes left out …]\nijklm" {
		t.Errorf("got %q", got)
	}
	w = newHeadTail(4, 5)
	w.Write([]byte("abcdefg"))
	if w.cut() || w.String() != "abcdefg" {
		t.Errorf("short output changed: %q", w.String())
	}
	// No half characters at either edge.
	w = newHeadTail(3, 3)
	w.Write([]byte("aéé" + strings.Repeat("x", 20) + "éé"))
	if s := w.String(); !utf8.ValidString(s) || !strings.HasSuffix(s, "é") {
		t.Errorf("edges: %q", s)
	}
	// The error at the end of a long build log survives.
	log := strings.Repeat("compiling…\n", 5000) + "error: expected ';'\n"
	if s, cut := headTailOf(log, 100, 200); !cut || !strings.HasSuffix(s, "error: expected ';'\n") || len(s) > 400 {
		t.Errorf("headTailOf: %d %q", len(s), s[len(s)-60:])
	}
}

func TestWorkPathAllowsDotsInNames(t *testing.T) {
	for in, want := range map[string]string{"foo..bar/": "foo..bar", "./v1..v2.txt": "v1..v2.txt", "a/..b": "a/..b"} {
		if got, err := workPath(in, false); err != nil || got != want {
			t.Errorf("workPath(%q) = %q, %v", in, got, err)
		}
	}
}

func TestOwnerAlive(t *testing.T) {
	if !ownerAlive("guanaco-sbx-python-1-abc-p" + strconv.Itoa(os.Getpid())) {
		t.Error("this process counts as gone")
	}
	for _, n := range []string{"guanaco-sbx-python-1-abc", "guanaco-sbx-python-1-abc-p999999999", "x-p0"} {
		if ownerAlive(n) {
			t.Errorf("%s counts as alive", n)
		}
	}
}

func TestFailedStartIsNotKept(t *testing.T) {
	var fail atomic.Bool
	fail.Store(true)
	failed := make(chan struct{})
	var failOnce sync.Once
	s, _ := testSandbox(func(args []string) execResult {
		if args[0] == "run" && fail.Load() {
			failOnce.Do(func() { close(failed) })
			return execResult{code: 1, stderr: "boom"}
		}
		return execResult{}
	})
	ctx, cancel := context.WithTimeout(context.Background(), time.Nanosecond)
	s.ensure(ctx, "python") // gives up before the start ends
	cancel()
	<-failed
	// Wait for the background start goroutine to finish and drop the failed entry.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		s.mu.Lock()
		c := s.ctrs["python"]
		s.mu.Unlock()
		if c == nil {
			break
		}
		<-c.ready
		time.Sleep(time.Millisecond)
	}
	fail.Store(false)
	if _, err := s.ensure(context.Background(), "python"); err != nil {
		t.Errorf("a failed start was kept: %v", err)
	}
}

func TestIdleContainerIsRemoved(t *testing.T) {
	s, f := testSandbox(nil)
	if _, err := s.call(context.Background(), "run_command", json.RawMessage(`{"command":"true"}`)); err != nil {
		t.Fatal(err)
	}
	s.mu.Lock()
	s.ctrs["python"].lastUsed = time.Now().Add(-time.Hour)
	s.mu.Unlock()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go s.reapIdle(ctx, time.Minute)
	s.mu.Lock()
	idle := s.ctrs["python"]
	s.mu.Unlock()
	if idle != nil {
		s.removeIdle("python", idle, time.Minute) // what the ticker does after a minute
	}
	if last := f.calls[len(f.calls)-1]; last[0] != "rm" || len(s.ctrs) != 0 {
		t.Errorf("idle container kept: %v", last)
	}
}

func TestEngineDownIsReportedAndRetried(t *testing.T) {
	down := true
	s, f := testSandbox(func(args []string) execResult {
		if args[0] == "run" && down {
			return execResult{code: 1, stderr: "failed to connect to the docker API at npipe:////./pipe/dockerDesktopLinuxEngine"}
		}
		return execResult{}
	})
	_, err := s.call(context.Background(), "run_command", json.RawMessage(`{"command":"true"}`))
	if err == nil || !strings.Contains(err.Error(), "isn't running") {
		t.Fatalf("want a 'not running' hint, got %v", err)
	}
	down = false
	if _, err := s.call(context.Background(), "run_command", json.RawMessage(`{"command":"true"}`)); err != nil {
		t.Fatalf("a later call should start the container: %v", err)
	}
	runs := 0
	for _, c := range f.calls {
		if c[0] == "run" {
			runs++
		}
	}
	if runs != 2 {
		t.Errorf("want 2 start attempts, got %d", runs)
	}
}

func TestEngineCheckedOnceBeforeFirstContainer(t *testing.T) {
	s, f := testSandbox(nil)
	for i := 0; i < 2; i++ {
		if _, err := s.call(context.Background(), "run_command", json.RawMessage(`{"command":"true"}`)); err != nil {
			t.Fatal(err)
		}
	}
	if f.infos != 1 {
		t.Errorf("want one engine check, got %d", f.infos)
	}
}

func TestEngineNotRunningWithoutAutoStart(t *testing.T) {
	s, f := testSandbox(func(args []string) execResult {
		if args[0] == "info" {
			return execResult{code: 1, stderr: "Cannot connect to the Docker daemon"}
		}
		return execResult{}
	})
	_, err := s.call(context.Background(), "run_command", json.RawMessage(`{"command":"true"}`))
	if err == nil || !strings.Contains(err.Error(), "isn't running") {
		t.Fatalf("want a 'not running' error, got %v", err)
	}
	if len(f.calls) != 0 {
		t.Errorf("no container should be started when the engine is down: %v", f.calls)
	}
}

func TestStaleCleanupSparesOwnContainers(t *testing.T) {
	s, f := testSandbox(nil)
	f.reply = func(args []string) execResult {
		if args[0] == "ps" {
			return execResult{stdout: "guanaco-sbx-python-old1\nguanaco-sbx-python-" + s.tag + "\n"}
		}
		return execResult{}
	}
	s.cleanupStale()
	last := f.calls[len(f.calls)-1]
	if last[0] != "rm" || !slices.Contains(last, "guanaco-sbx-python-old1") || slices.Contains(last, "guanaco-sbx-python-"+s.tag) {
		t.Errorf("cleanup removed the wrong containers: %v", last)
	}
}

func TestSandboxServesMCP(t *testing.T) {
	s, _ := testSandbox(nil)
	s.opts.workspace = t.TempDir()
	if _, err := s.writeFile("src/a.py", "print('hi')\n"); err != nil {
		t.Fatal(err)
	}
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	go func() { s.serve(inR, outW); outW.Close() }()
	sc := bufio.NewScanner(outR)
	ask := func(req string) map[string]any {
		t.Helper()
		io.WriteString(inW, req+"\n")
		if !sc.Scan() {
			t.Fatal("no reply")
		}
		var m map[string]any
		json.Unmarshal(sc.Bytes(), &m)
		return m
	}
	init := ask(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`)
	if init["result"].(map[string]any)["serverInfo"].(map[string]any)["name"] != "guanaco-sandbox" {
		t.Errorf("initialize: %v", init)
	}
	io.WriteString(inW, `{"jsonrpc":"2.0","method":"notifications/initialized"}`+"\n") // no reply expected
	list := ask(`{"jsonrpc":"2.0","id":2,"method":"tools/list"}`)
	tools := list["result"].(map[string]any)["tools"].([]any)
	var names []string
	for _, tl := range tools {
		names = append(names, tl.(map[string]any)["name"].(string))
	}
	for _, want := range []string{"run_code", "run_command", "write_file", "edit_file", "delete_file", "read_file", "list_files"} {
		if !slices.Contains(names, want) {
			t.Errorf("tools/list lacks %s: %v", want, names)
		}
	}
	res := ask(`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"list_files","arguments":{}}}`)
	text := res["result"].(map[string]any)["content"].([]any)[0].(map[string]any)["text"].(string)
	if !strings.Contains(text, "src/") || !strings.Contains(text, "src/a.py  (12 bytes)") {
		t.Errorf("list_files: %q", text)
	}
	bad := ask(`{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"read_file","arguments":{"path":"../etc/passwd"}}}`)
	if bad["result"].(map[string]any)["isError"] != true {
		t.Errorf("escaping /work must be an error: %v", bad)
	}
	inW.Close()
}

// engineCLI returns the program of an engine that can be used for a real test,
// or skips the test.
func engineCLI(t *testing.T, engine string) string {
	t.Helper()
	if testing.Short() {
		t.Skip("short mode")
	}
	cli := engine
	if engine == "wslc" {
		if cli = findWSLC(); cli == "" {
			t.Skip("wslc not installed")
		}
	}
	if err := exec.Command(cli, "info").Run(); err != nil {
		t.Skip(engine + " not installed or not running")
	}
	return cli
}

// These run real code. Each is skipped unless its engine is installed and
// running (python:3.12-slim is pulled the first time).
func TestSandboxDocker(t *testing.T) { testRealSandbox(t, "docker") }
func TestSandboxWSLC(t *testing.T)   { testRealSandbox(t, "wslc") }

func testRealSandbox(t *testing.T, engine string) {
	s := newSandbox(sandboxOpts{engine: engine, cli: engineCLI(t, engine), workspace: t.TempDir(), memory: "512m", cpus: "1",
		images: map[string]string{}})
	for _, r := range sandboxRuntimes {
		s.opts.images[r.name] = r.image
	}
	defer s.removeAll()
	ctx := context.Background()
	call := func(name, args string) string {
		t.Helper()
		out, err := s.call(ctx, name, json.RawMessage(args))
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		return out
	}
	if out := call("run_code", `{"language":"python","code":"import sys; print(sum(map(int, sys.stdin.read().split())))","stdin":"2 3"}`); !strings.Contains(out, "5") {
		t.Errorf("python: %s", out)
	}
	call("write_file", `{"path":"pkg/test_x.py","content":"import unittest\nclass T(unittest.TestCase):\n    def test_ok(self): self.assertEqual(1+1, 2)\n"}`)
	if out := call("run_command", `{"command":"cd pkg && python3 -m unittest -q 2>&1"}`); !strings.Contains(out, "OK") {
		t.Errorf("unittest: %s", out)
	}
	if out := call("run_code", `{"language":"python","code":"import urllib.request\nurllib.request.urlopen('http://example.com', timeout=3)"}`); strings.Contains(out, "Exit code 0") {
		t.Errorf("the sandbox reached the network: %s", out)
	}
	if out := call("run_code", `{"language":"bash","code":"touch /etc/x"}`); strings.Contains(out, "Exit code 0") {
		t.Errorf("the root filesystem is writable: %s", out)
	}
	if out := call("run_code", `{"language":"bash","code":"sleep 10","timeout_seconds":2}`); !strings.Contains(out, "Timed out") {
		t.Errorf("timeout: %s", out)
	}
	if out := call("run_code", `{"language":"javascript","code":"console.log([1,2,3].map(x=>x*2).join(','))"}`); !strings.Contains(out, "2,4,6") {
		t.Errorf("node: %s", out)
	}
	// A file longer than a program's output may be, with multi-byte characters.
	long := strings.Repeat("é", 20<<10)
	call("write_file", `{"path":"long.txt","content":"`+long+`"}`)
	if out := call("read_file", `{"path":"long.txt"}`); out != long {
		t.Errorf("read_file returned %d of %d bytes", len(out), len(long))
	}
	call("write_file", `{"path":"run.sh","content":"echo one"}`)
	call("run_command", `{"command":"chmod 750 run.sh; ln -s run.sh link.sh"}`)
	if _, err := s.call(ctx, "edit_file", json.RawMessage(`{"path":"link.sh","old_text":"one","new_text":"two"}`)); err != nil {
		if runtime.GOOS != "windows" || !strings.Contains(err.Error(), "can't follow") {
			t.Fatalf("edit through a link: %v", err)
		}
		call("edit_file", `{"path":"run.sh","old_text":"one","new_text":"two"}`)
	}
	if out := call("run_command", `{"command":"cat run.sh; test -L link.sh && echo still-a-link; ls -A | grep guanaco-edit"}`); !strings.Contains(out, "echo two") || !strings.Contains(out, "still-a-link") || strings.Contains(out, "guanaco-edit") {
		t.Errorf("edit_file: %s", out)
	}
	if out := call("run_code", `{"language":"bash","code":"grep -E '^(CapBnd|NoNewPrivs)' /proc/self/status"}`); !strings.Contains(out, "CapBnd:\t0000000000000000") || !strings.Contains(out, "NoNewPrivs:\t1") {
		t.Errorf("privileges: %s", out)
	}
	if out := call("run_code", `{"language":"python","code":"b = []\nwhile True: b.append(b'x' * (50 << 20))","timeout_seconds":60}`); !strings.Contains(out, "MemoryError") && !strings.Contains(out, "Killed") {
		t.Errorf("memory limit: %s", out)
	}
	// Programs that fill the process limit and stay: the next call has to work again.
	if out := call("run_code", `{"language":"python","code":"import os, time\ntry:\n    for i in range(3000):\n        if os.fork() == 0:\n            os.setsid()\n            time.sleep(60)\n            os._exit(0)\nexcept OSError:\n    print('limited')","timeout_seconds":20}`); !strings.Contains(out, "limited") && !strings.Contains(out, "Timed out") {
		t.Errorf("process limit: %s", out)
	}
	if engine == "wslc" { // Docker keeps such a container; there it is an old limitation
		if out := call("run_code", `{"language":"python","code":"print('back')"}`); !strings.Contains(out, "back") {
			t.Errorf("after filling the process limit: %s", out)
		}
	}
	// The end of a long failing output is what explains it.
	if out := call("run_code", `{"language":"python","code":"for i in range(20000): print('line', i)\nraise SystemExit('the real error')"}`); !strings.Contains(out, "line 19999") || !strings.Contains(out, "the real error") || !strings.Contains(out, "left out") {
		t.Errorf("head and tail: %.300s", out)
	}
	call("write_file", `{"path":"lines.txt","content":"`+strings.Repeat(`0123456789\n`, 9000)+`last\n"}`)
	if out := call("read_file", `{"path":"lines.txt"}`); !strings.Contains(out, "read on with start_line") {
		t.Errorf("long file: %.200s", out[len(out)-100:])
	}
	if out := call("read_file", `{"path":"lines.txt","start_line":9001,"line_count":5}`); out != "last\n" {
		t.Errorf("start_line: %q", out)
	}
	call("run_command", `{"command":"head -c 3000000 /dev/zero | tr '\\0' a > big.txt"}`)
	if _, err := s.call(ctx, "edit_file", json.RawMessage(`{"path":"big.txt","old_text":"aaa","new_text":"b"}`)); err == nil || !strings.Contains(err.Error(), "larger than 2 MB") {
		t.Errorf("editing a huge file: %v", err)
	}
	if _, err := s.call(ctx, "delete_file", json.RawMessage(`{"path":"("}`)); err == nil || !strings.Contains(err.Error(), "no such file") {
		t.Errorf("odd name: %v", err)
	}
	if os.Getenv("GUANACO_SANDBOX_ALL") == "" {
		t.Log("set GUANACO_SANDBOX_ALL=1 to also test C, C++, Go, Rust and Java (downloads ~3 GB of images)")
		return
	}
	// Big first pulls: start each toolchain before calling it, so the call
	// doesn't hit the 150-second wait meant for Guanaco's tool-call limit.
	for _, rt := range []string{"gcc", "go", "rust", "java"} {
		pctx, cancel := context.WithTimeout(ctx, 20*time.Minute)
		if _, err := s.ensure(pctx, rt); err != nil {
			t.Fatalf("starting %s: %v", rt, err)
		}
		cancel()
	}
	langs := map[string]string{
		"c": `#include <stdio.h>
int main(void){int a,b;scanf("%d %d",&a,&b);printf("sum=%d\n",a+b);return 0;}`,
		"cpp": `#include <iostream>
#include <vector>
#include <numeric>
int main(){int a,b;std::cin>>a>>b;std::vector<int> v{a,b};std::cout<<"sum="<<std::accumulate(v.begin(),v.end(),0)<<"\n";}`,
		"go": `package main
import "fmt"
func main(){var a,b int;fmt.Scan(&a,&b);fmt.Printf("sum=%d\n",a+b)}`,
		"rust": `use std::io::Read;
fn main(){let mut s=String::new();std::io::stdin().read_to_string(&mut s).unwrap();let n:i32=s.split_whitespace().map(|x|x.parse::<i32>().unwrap()).sum();println!("sum={}",n);}`,
		"java": `import java.util.Scanner;
public class Prog { public static void main(String[] a){ Scanner s=new Scanner(System.in); System.out.println("sum="+(s.nextInt()+s.nextInt())); } }`,
	}
	for lang, code := range langs {
		args, _ := json.Marshal(map[string]any{"language": lang, "code": code, "stdin": "2 3", "timeout_seconds": 120})
		if out := call("run_code", string(args)); !strings.Contains(out, "sum=5") {
			t.Errorf("%s: %s", lang, out)
		}
	}
	// A go.mod in /work that has nothing to do with the snippet.
	call("write_file", `{"path":"go.mod","content":"module broken\n\ngo 1.99\nrequire nothing/here v9.9.9\n"}`)
	if out := call("run_code", `{"language":"go","code":"package main\nimport \"fmt\"\nfunc main(){ fmt.Println(\"go ok\") }","timeout_seconds":120}`); !strings.Contains(out, "go ok") {
		t.Errorf("go beside a go.mod: %s", out)
	}
	call("delete_file", `{"path":"go.mod"}`)
	if out := call("run_code", `{"language":"typescript","code":"const n: number = 2; console.log(n * 21)"}`); strings.Contains(out, "ExperimentalWarning") || !strings.Contains(out, "42") {
		t.Errorf("typescript: %s", out)
	}
	if out := call("run_code", `{"language":"c","code":"int main(void){ return x; }"}`); !strings.Contains(out, "Compilation failed") {
		t.Errorf("c build error: %s", out)
	}
}

// These stop a sandbox at different moments of a container's start. None may
// be left running.
func TestSandboxDockerStopWhileStarting(t *testing.T) { testStopWhileStarting(t, "docker") }
func TestSandboxWSLCStopWhileStarting(t *testing.T)   { testStopWhileStarting(t, "wslc") }

func testStopWhileStarting(t *testing.T, engine string) {
	cli := engineCLI(t, engine)
	if err := exec.Command(cli, "image", "inspect", "python:3.12-slim").Run(); err != nil {
		t.Skip("python:3.12-slim is not downloaded")
	}
	for wait := time.Duration(0); wait <= 800*time.Millisecond; wait += 100 * time.Millisecond {
		s := newSandbox(sandboxOpts{engine: engine, cli: cli, workspace: t.TempDir(), memory: "512m", cpus: "1",
			images: map[string]string{"python": "python:3.12-slim"}})
		done := make(chan struct{})
		go func() { defer close(done); s.ensure(context.Background(), "python") }()
		time.Sleep(wait)
		s.removeAll()
		<-done
		time.Sleep(500 * time.Millisecond) // the daemon may finish a cancelled request
		out, err := exec.Command(cli, "ps", "-aq", "--filter", "name="+s.tag).Output()
		if err != nil || len(strings.TrimSpace(string(out))) > 0 {
			t.Errorf("stopped after %v: left %q, %v", wait, out, err)
			exec.Command(cli, append([]string{"rm", "-f"}, strings.Fields(string(out))...)...).Run()
		}
	}
}

// The file tools act on the host: nothing may lead them out of the workspace.
func TestHostFileTools(t *testing.T) {
	s, f := testSandbox(nil)
	base := t.TempDir()
	s.opts.workspace = filepath.Join(base, "ws")
	call := func(name, args string) (string, error) {
		return s.call(context.Background(), name, json.RawMessage(args))
	}
	must := func(name, args string) string {
		t.Helper()
		out, err := call(name, args)
		if err != nil {
			t.Fatalf("%s %s: %v", name, args, err)
		}
		return out
	}
	must("write_file", `{"path":"d/f.txt","content":"one two\nthree\n"}`)
	must("edit_file", `{"path":"d/f.txt","old_text":"two","new_text":"2"}`)
	if out := must("read_file", `{"path":"d/f.txt"}`); out != "one 2\nthree\n" {
		t.Errorf("read: %q", out)
	}
	if out := must("read_file", `{"path":"d/f.txt","start_line":2,"line_count":1}`); out != "three\n" {
		t.Errorf("read from line 2: %q", out)
	}
	if out := must("list_files", `{}`); out != "d/\nd/f.txt  (12 bytes)" {
		t.Errorf("list: %q", out)
	}
	for _, args := range []string{`{"path":"d/f.txt","old_text":"zzz","new_text":"y"}`, `{"path":"d","old_text":"a","new_text":"b"}`, `{"path":"no","old_text":"a","new_text":"b"}`} {
		if _, err := call("edit_file", args); err == nil {
			t.Errorf("edit %s: want an error", args)
		}
	}
	outside := filepath.Join(base, "secret")
	os.WriteFile(outside, []byte("secret"), 0o600)
	if err := os.Symlink(outside, filepath.Join(s.opts.workspace, "out")); err != nil {
		t.Log("no symlinks here:", err)
	} else {
		for name, args := range map[string]string{"read_file": `{"path":"out"}`, "write_file": `{"path":"out","content":"x"}`, "edit_file": `{"path":"out","old_text":"secret","new_text":"x"}`} {
			if _, err := call(name, args); err == nil {
				t.Errorf("%s followed a link out of the workspace", name)
			}
		}
		must("delete_file", `{"path":"out"}`)
	}
	if b, _ := os.ReadFile(outside); string(b) != "secret" {
		t.Errorf("a file outside the workspace changed: %q", b)
	}
	must("delete_file", `{"path":"d"}`)
	if out := must("list_files", `{}`); out != "The folder is empty." {
		t.Errorf("after delete: %q", out)
	}
	if len(f.calls) != 0 {
		t.Errorf("file tools need no container: %v", f.calls)
	}
}
