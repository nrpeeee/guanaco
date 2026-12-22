package main

import (
	"encoding/json"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"unicode/utf8"
)

// headTail keeps the start and the end of what is written to it. The cause of
// a failure (the compiler's error, pytest's summary, pip's message) is usually
// at the end, so that is never thrown away.
type headTail struct {
	head    []byte
	tail    []byte // a ring once it is full
	tailPos int    // where the ring's oldest byte is
	headMax int
	tailMax int
	dropped int // bytes between head and tail that were left out
}

func newHeadTail(headMax, tailMax int) *headTail {
	return &headTail{headMax: headMax, tailMax: tailMax}
}

func (w *headTail) Write(p []byte) (int, error) {
	n := len(p)
	if room := w.headMax - len(w.head); room > 0 {
		k := min(room, len(p))
		w.head = append(w.head, p[:k]...)
		p = p[k:]
	}
	if len(p) == 0 {
		return n, nil
	}
	if w.tailMax <= 0 {
		w.dropped += len(p)
		return n, nil
	}
	if len(p) >= w.tailMax { // replaces the whole ring
		w.dropped += len(w.tail) + len(p) - w.tailMax
		w.tail = append(w.tail[:0], p[len(p)-w.tailMax:]...)
		w.tailPos = 0
		return n, nil
	}
	if room := w.tailMax - len(w.tail); room > 0 {
		k := min(room, len(p))
		w.tail = append(w.tail, p[:k]...)
		p = p[k:]
	}
	w.dropped += len(p)
	for len(p) > 0 { // over the oldest bytes
		k := copy(w.tail[w.tailPos:], p)
		p = p[k:]
		w.tailPos = (w.tailPos + k) % w.tailMax
	}
	return n, nil
}

func (w *headTail) cut() bool { return w.dropped > 0 }

// String joins head and tail, marking any gap. Neither side ends or starts in
// the middle of a character.
func (w *headTail) String() string {
	if w.dropped == 0 {
		return string(w.head) + string(w.tail)
	}
	head := trimPartialRune(string(w.head))
	t := append(append([]byte(nil), w.tail[w.tailPos:]...), w.tail[:w.tailPos]...)
	n := len(t)
	for len(t) > 0 && !utf8.RuneStart(t[0]) { // the rest of a character that was left out
		t = t[1:]
	}
	return joinCut(head, string(t), w.dropped+len(w.head)-len(head)+n-len(t))
}

func joinCut(head, tail string, dropped int) string {
	return fmt.Sprintf("%s\n[… %d bytes left out …]\n%s", strings.TrimRight(head, "\n"), dropped, strings.TrimLeft(tail, "\n"))
}

// headTailOf shortens s to about headN+tailN bytes the same way.
func headTailOf(s string, headN, tailN int) (string, bool) {
	if len(s) <= headN+tailN {
		return s, false
	}
	h, t := cutUTF8(s, headN), cutUTF8Suffix(s, tailN)
	return joinCut(h, t, len(s)-len(h)-len(t)), true
}

// The sandbox process's id goes into its containers' names, so a sandbox only
// removes containers whose own process is gone, never those of another
// Guanaco that is still open.
var reOwnerPID = regexp.MustCompile(`-p(\d+)$`)

func ownerAlive(name string) bool {
	m := reOwnerPID.FindStringSubmatch(name)
	if m == nil {
		return false // from a version that didn't record it
	}
	pid, err := strconv.Atoi(m[1])
	if err != nil || pid <= 0 {
		return false
	}
	return pidAlive(pid)
}

func pidAlive(pid int) bool {
	p, err := os.FindProcess(pid)
	if err != nil {
		return false // Windows opens the process here, and fails if it is gone
	}
	defer p.Release()
	if runtime.GOOS == "windows" {
		return true
	}
	err = p.Signal(signalZero)
	return err == nil || os.IsPermission(err)
}

// signalZero checks that a process exists without touching it (not on Windows).
var signalZero = syscall.Signal(0)

// wslc is the container tool that comes with WSL 3 (Windows). It takes most of
// Docker's options and needs no daemon or app of its own. What it lacks:
//
//	--pids-limit        a ulimit on the number of processes instead
//	--memory-swap       its memory limit leaves swap open, so each program also
//	                    gets a ulimit on the memory it can allocate
//	--security-opt      setpriv sets no-new-privileges for every command
//	--read-only         the image stays writable for root only; the code is
//	                    never root, and the container is thrown away
const wslcMissing = "WSL containers aren't available. Run \"wsl --update\" in a terminal and try again"

// findWSLC returns the path of wslc, or "". An app that was already open when
// WSL was updated doesn't have it on its PATH yet.
func findWSLC() string {
	if runtime.GOOS != "windows" {
		return ""
	}
	if p, err := exec.LookPath("wslc"); err == nil {
		return p
	}
	for _, env := range []string{"ProgramW6432", "ProgramFiles"} {
		if dir := os.Getenv(env); dir != "" {
			p := filepath.Join(dir, "WSL", "wslc.exe")
			if st, err := os.Stat(p); err == nil && !st.IsDir() {
				return p
			}
		}
	}
	return ""
}

// wslcIdle keeps a container open. Its first process has to collect the ended
// children of programs that are gone: "sleep" doesn't, and as they count
// towards the process limit, nothing could be started any more.
const wslcIdle = `trap 'exit 0' TERM INT; while :; do sleep 2147483647 & wait $!; done`

// wslcNoNewPrivs runs the script in $0 so that setuid programs gain nothing.
const wslcNoNewPrivs = `if command -v setpriv >/dev/null 2>&1; then exec setpriv --no-new-privs sh -c "$0" sh "$@"; fi; exec sh -c "$0" sh "$@"`

// wslcLimits are the options that stand in for --pids-limit and --memory-swap.
// The process limit is shared by all containers, which run as the same user.
// The data ulimit bounds the heap but not every anonymous mmap (NumPy, V8, Go
// and large mallocs use those): --memory remains the real limit.
func wslcLimits(memory string, pidsLimit int) []string {
	if pidsLimit <= 0 {
		pidsLimit = sandboxDefPidsLimit
	}
	p := strconv.Itoa(pidsLimit)
	args := []string{"--ulimit", "nproc=" + p + ":" + p}
	if n := memoryBytes(memory); n > 0 {
		v := strconv.FormatInt(n, 10)
		args = append(args, "--ulimit", "data="+v+":"+v)
	}
	return args
}

// memoryBytes reads a size as Docker writes it ("2g", "512m"); 0 if it can't.
func memoryBytes(s string) int64 {
	s = strings.TrimSuffix(strings.ToLower(strings.TrimSpace(s)), "b")
	mul := int64(1)
	if s != "" {
		if i := strings.IndexByte("kmgt", s[len(s)-1]); i >= 0 {
			mul, s = 1<<(10*(i+1)), s[:len(s)-1]
		}
	}
	n, err := strconv.ParseFloat(s, 64)
	if err != nil || math.IsNaN(n) || math.IsInf(n, 0) || n <= 0 || n*float64(mul) > 1<<50 {
		return 0
	}
	return int64(n * float64(mul))
}

// wslcNames reads container names from "ps --format json": one object per line.
func wslcNames(out string) []string {
	var names []string
	for _, line := range strings.Split(out, "\n") {
		var c struct{ Names string }
		if json.Unmarshal([]byte(line), &c) == nil && c.Names != "" {
			names = append(names, c.Names)
		}
	}
	return names
}

// containerGone tells whether an exec failed because its container is no longer
// there, or can't start anything any more. The command itself has not run then.
func containerGone(engine string, r execResult) bool {
	if r.code == 0 || r.stdout != "" {
		return false
	}
	if engine == "wslc" {
		return r.code == 1 && strings.HasPrefix(r.stderr, "Container '") &&
			(strings.Contains(r.stderr, "WSLC_E_CONTAINER_NOT_FOUND") || strings.Contains(r.stderr, "WSLC_E_CONTAINER_NOT_RUNNING")) ||
			r.code == 255 && strings.HasPrefix(r.stderr, "exec ") && strings.Contains(r.stderr, ": resource temporarily unavailable")
	}
	if engine == "podman" {
		e := strings.ToLower(r.stderr)
		return strings.HasPrefix(e, "error:") && (strings.Contains(e, "no container with name or id") ||
			strings.Contains(e, "no such container") || strings.Contains(e, "can only create exec sessions on running containers") ||
			strings.Contains(e, "resource temporarily unavailable"))
	}
	return strings.HasPrefix(r.stderr, "Error response from daemon:") &&
		(strings.Contains(r.stderr, "No such container") || strings.Contains(r.stderr, "is not running")) ||
		strings.HasPrefix(r.stderr, "OCI runtime exec failed:") && strings.Contains(strings.ToLower(r.stderr), "resource temporarily unavailable")
}

// When the built-in sandbox is switched on, code runs there and nowhere else.
// Other tool servers work on the user's own computer, so while the sandbox is
// offered:
//
//   - their tools that run programs or commands are not offered at all, so a
//     model can't pick one by mistake
//   - the model is told to write, run and test code with the sandbox only
//
// Their other tools (fetching pages, reading notes) stay available.

// runsPrograms tells whether a tool's name says it runs programs, commands or
// code: start_process, execute-command, runCommand, bash, code_interpreter…
// The name is read as words, whatever separates them.
func runsPrograms(name string) bool {
	words := toolWords(name)
	if len(words) == 0 {
		return false
	}
	has := func(m map[string]bool) bool { return slices.ContainsFunc(words, func(w string) bool { return m[w] }) }
	if has(alwaysRun) { // code_interpreter
		return true
	}
	first, last := words[0], words[len(words)-1]
	if len(words) == 1 && (runners[first] || runVerbs[first] || runObjects[first] || first == "eval") {
		return true
	}
	// A run verb anywhere (local_exec_command, host_run_script), but not for
	// what isn't code: run_query, execute_sql, run_test_suite.
	for i, w := range words {
		if runVerbs[w] {
			if i+1 < len(words) && notCode[words[i+1]] {
				return false
			}
			return !(i+2 < len(words) && words[i+1] == "test" && words[i+2] == "suite")
		}
	}
	// Named after a shell or interpreter (bash_tool), but not python_docs or node_info.
	return (runners[first] || runners[last]) && !has(infoWords) ||
		has(runObjects) && has(maybeRun) || // interact_with_process
		has(evalWords) && has(codeWords) // eval_js, not eval_metrics
}

var (
	runVerbs   = set("run", "exec", "execute", "spawn")
	maybeRun   = set("start", "launch", "invoke", "call", "interact", "send") // only with a command, process…
	notCode    = set("query", "queries", "report", "reports", "search", "analysis", "workflow", "job", "jobs", "pipeline", "sql")
	runners    = set("bash", "sh", "zsh", "shell", "powershell", "pwsh", "cmd", "terminal", "console", "repl", "python", "python3", "node", "nodejs", "deno", "bun", "ruby", "perl", "php")
	alwaysRun  = set("interpreter", "subprocess")
	runObjects = set("command", "commands", "process", "processes", "program", "script", "scripts", "code", "shell", "terminal")
	codeWords  = set("code", "js", "javascript", "python", "py", "script", "expression", "expr")
	evalWords  = set("eval")
	infoWords  = set("doc", "docs", "help", "info", "version", "status", "list", "search", "get", "read", "show", "describe", "check", "lint", "format")
)

func set(ws ...string) map[string]bool {
	m := make(map[string]bool, len(ws))
	for _, w := range ws {
		m[w] = true
	}
	return m
}

var reWordEdge = regexp.MustCompile(`([a-z0-9])([A-Z])`)

// toolWords splits "runCommand", "run-command" and "run_command" alike.
func toolWords(name string) []string {
	name = strings.ToLower(reWordEdge.ReplaceAllString(name, "${1}_${2}"))
	return strings.FieldsFunc(name, func(r rune) bool { return !(r >= 'a' && r <= 'z' || r >= '0' && r <= '9') })
}

// isSandboxServer tells whether a server is the built-in sandbox.
func (h *mcpHub) isSandboxServer(id string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if i := h.find(id); i >= 0 {
		return isSandboxCfg(h.cfgs[i])
	}
	return false
}

func isSandboxCfg(c mcpCfg) bool { return len(c.Args) > 0 && c.Args[0] == "mcp-sandbox" }

// sandboxFirst applies the rule above. note is "" when no sandbox is offered.
func sandboxFirst(tools []mcpTool, isSandbox func(server string) bool) (kept []mcpTool, note string) {
	prefix := ""
	for _, t := range tools {
		if isSandbox(t.Server) {
			prefix = nsName(t.Server, "")
			break
		}
	}
	if prefix == "" {
		return tools, ""
	}
	for _, t := range tools {
		if isSandbox(t.Server) || !runsPrograms(t.Name) {
			kept = append(kept, t)
		}
	}
	return kept, "You have a code sandbox: an isolated Linux machine with its own /work folder, separate from the user's computer. " +
		"Write, run and test all code only with its tools, whose names start with " + prefix + ". " +
		"Create code files and test files with " + prefix + "write_file, and run them with " + prefix + "run_command or " + prefix + "run_code. " +
		"Never use any other tool to write code files or to run programs, scripts, tests or commands: other tools act on the user's real computer."
}

// withSystemNote adds note to the conversation's first system message, or
// starts the conversation with one: some chat templates allow only one, first.
func withSystemNote(msgs []Message, note string) []Message {
	if note == "" {
		return msgs
	}
	out := make([]Message, len(msgs), len(msgs)+1)
	copy(out, msgs)
	if len(out) > 0 && out[0].Role == "system" {
		out[0].Content = strings.TrimRight(out[0].Content, "\n") + "\n\n" + note
		return out
	}
	return append([]Message{{Role: "system", Content: note}}, out...)
}
