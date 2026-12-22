package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// A small MCP (Model Context Protocol) client over stdio. Servers are programs
// the user configures and approves; they are started on demand and stopped when
// Guanaco exits. Tool CALLS only ever happen after the user approves them in the
// browser (see /api/mcp/call) — the model can request, never execute.

type mcpCfg struct {
	ID      string            `json:"id"`
	Name    string            `json:"name"`
	Command string            `json:"command"`
	Args    []string          `json:"args"`
	Env     map[string]string `json:"env,omitempty"`
	Enabled bool              `json:"enabled"`
}

type mcpTool struct {
	Server      string          `json:"server"`
	Name        string          `json:"name"`
	Description string          `json:"description"`
	Schema      json.RawMessage `json:"schema"`
	ReadOnly    bool            `json:"read_only"`
}

type rpcMsg struct {
	ID     json.RawMessage `json:"id,omitempty"`
	Method string          `json:"method,omitempty"`
	Params json.RawMessage `json:"params,omitempty"`
	Result json.RawMessage `json:"result,omitempty"`
	Error  *struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	} `json:"error,omitempty"`
}

type mcpConn struct {
	cfg     mcpCfg
	cmd     *exec.Cmd
	stdin   io.WriteCloser
	wmu     sync.Mutex
	mu      sync.Mutex
	next    int64
	pending map[int64]chan rpcMsg
	tools   []mcpTool
	dead    chan struct{}
	stderr  bytes.Buffer
	info    string
}

func (c *mcpConn) isDead() bool {
	select {
	case <-c.dead:
		return true
	default:
		return false
	}
}

func (c *mcpConn) tail() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	s := strings.TrimSpace(c.stderr.String())
	if len(s) > 600 {
		s = "…" + cutUTF8Suffix(s, 600)
	}
	return s
}

func (c *mcpConn) send(v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	c.wmu.Lock()
	defer c.wmu.Unlock()
	_, err = c.stdin.Write(append(b, '\n'))
	return err
}

// mcpMaxLine caps one JSON-RPC message from a server. A server that streams
// more than this without a newline is misbehaving; we kill it rather than
// buffer without limit.
const mcpMaxLine = 16 << 20

var errMCPLineTooLong = errors.New("message from the tool server exceeded the size limit")

// readLine returns the next newline-terminated line, or errMCPLineTooLong once
// it has seen more than max bytes without reaching a newline.
func readLine(br *bufio.Reader, max int) ([]byte, error) {
	var buf []byte
	for {
		chunk, err := br.ReadSlice('\n')
		if len(buf)+len(chunk) > max {
			return nil, errMCPLineTooLong
		}
		buf = append(buf, chunk...)
		if err == bufio.ErrBufferFull {
			continue
		}
		return buf, err
	}
}

func (c *mcpConn) readLoop(r io.Reader) {
	br := bufio.NewReaderSize(r, 64<<10)
	for {
		line, err := readLine(br, mcpMaxLine)
		if len(bytes.TrimSpace(line)) > 0 {
			var m rpcMsg
			if json.Unmarshal(line, &m) == nil {
				c.dispatch(m)
			}
		}
		if err != nil {
			if errors.Is(err, errMCPLineTooLong) {
				c.mu.Lock()
				c.stderr.WriteString(err.Error())
				c.mu.Unlock()
				if c.cmd != nil && c.cmd.Process != nil {
					c.cmd.Process.Kill()
				}
			}
			return
		}
	}
}

// parseRPCID reads the id of a response. We send numbers, but some servers and
// wrappers echo them back as strings ("1").
func parseRPCID(raw json.RawMessage) (int64, bool) {
	if bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		return 0, false
	}
	var n int64
	if json.Unmarshal(raw, &n) == nil {
		return n, true
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		if n, err := strconv.ParseInt(strings.TrimSpace(s), 10, 64); err == nil {
			return n, true
		}
	}
	return 0, false
}

func (c *mcpConn) dispatch(m rpcMsg) {
	if m.Method != "" {
		if len(m.ID) == 0 {
			return // notification
		}
		// A request from the server: answer the few that are harmless, refuse the rest.
		reply := map[string]any{"jsonrpc": "2.0", "id": m.ID}
		switch m.Method {
		case "ping":
			reply["result"] = map[string]any{}
		case "roots/list":
			reply["result"] = map[string]any{"roots": []any{}}
		default:
			reply["error"] = map[string]any{"code": -32601, "message": "not supported by this client"}
		}
		c.send(reply)
		return
	}
	id, ok := parseRPCID(m.ID)
	if !ok {
		return
	}
	c.mu.Lock()
	ch := c.pending[id]
	delete(c.pending, id)
	c.mu.Unlock()
	if ch != nil {
		ch <- m
	}
}

func (c *mcpConn) call(ctx context.Context, method string, params any) (json.RawMessage, error) {
	c.mu.Lock()
	c.next++
	id := c.next
	ch := make(chan rpcMsg, 1)
	c.pending[id] = ch
	c.mu.Unlock()
	if err := c.send(map[string]any{"jsonrpc": "2.0", "id": id, "method": method, "params": params}); err != nil {
		c.mu.Lock()
		delete(c.pending, id)
		c.mu.Unlock()
		return nil, err
	}
	select {
	case m := <-ch:
		if m.Error != nil {
			return nil, errors.New(m.Error.Message)
		}
		return m.Result, nil
	case <-ctx.Done():
		c.mu.Lock()
		delete(c.pending, id)
		c.mu.Unlock()
		if method == "tools/call" {
			// Nobody waits for the result any more: tell the server to stop working on it.
			go c.send(map[string]any{"jsonrpc": "2.0", "method": "notifications/cancelled", "params": map[string]any{"requestId": id, "reason": "stopped by the user"}})
		}
		return nil, ctx.Err()
	case <-c.dead:
		msg := "server exited"
		if t := c.tail(); t != "" {
			msg += ": " + t
		}
		return nil, errors.New(msg)
	}
}

func (c *mcpConn) stop() {
	c.stdin.Close()
	select {
	case <-c.dead:
	case <-time.After(1500 * time.Millisecond):
		if c.cmd.Process != nil {
			c.cmd.Process.Kill()
		}
		select {
		case <-c.dead:
		case <-time.After(2 * time.Second):
		}
	}
}

func startMCP(ctx context.Context, cfg mcpCfg) (*mcpConn, error) {
	cmd := exec.Command(cfg.Command, cfg.Args...)
	cmd.Env = os.Environ()
	for k, v := range cfg.Env {
		cmd.Env = append(cmd.Env, k+"="+v)
	}
	hideWindow(cmd)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		return nil, err
	}
	c := &mcpConn{cfg: cfg, cmd: cmd, stdin: stdin, pending: map[int64]chan rpcMsg{}, dead: make(chan struct{})}
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("can't run %q: %v", cfg.Command, err)
	}
	go c.readLoop(stdout)
	go func() {
		buf := make([]byte, 2048)
		for {
			n, err := stderr.Read(buf)
			if n > 0 {
				c.mu.Lock()
				c.stderr.Write(buf[:n])
				if c.stderr.Len() > 8000 { // keep a rolling tail, never wipe the latest output
					keep := append([]byte(nil), c.stderr.Bytes()[c.stderr.Len()-4096:]...)
					c.stderr.Reset()
					c.stderr.Write(keep)
				}
				c.mu.Unlock()
			}
			if err != nil {
				return
			}
		}
	}()
	go func() { cmd.Wait(); close(c.dead) }()

	fail := func(err error) (*mcpConn, error) {
		c.stop()
		if t := c.tail(); t != "" {
			err = fmt.Errorf("%v — %s", err, t)
		}
		return nil, err
	}
	res, err := c.call(ctx, "initialize", map[string]any{
		"protocolVersion": "2024-11-05", "capabilities": map[string]any{},
		"clientInfo": map[string]any{"name": "Guanaco", "version": "1"},
	})
	if err != nil {
		return fail(fmt.Errorf("handshake failed: %v", err))
	}
	var init struct {
		ServerInfo struct{ Name, Version string } `json:"serverInfo"`
	}
	json.Unmarshal(res, &init)
	c.info = strings.TrimSpace(init.ServerInfo.Name + " " + init.ServerInfo.Version)
	c.send(map[string]any{"jsonrpc": "2.0", "method": "notifications/initialized"})

	cursor := ""
	for page := 0; page < 20; page++ {
		p := map[string]any{}
		if cursor != "" {
			p["cursor"] = cursor
		}
		res, err := c.call(ctx, "tools/list", p)
		if err != nil {
			return fail(fmt.Errorf("listing tools failed: %v", err))
		}
		var l struct {
			Tools []struct {
				Name        string          `json:"name"`
				Description string          `json:"description"`
				InputSchema json.RawMessage `json:"inputSchema"`
				Annotations struct {
					ReadOnlyHint bool `json:"readOnlyHint"`
				} `json:"annotations"`
			} `json:"tools"`
			NextCursor string `json:"nextCursor"`
		}
		if err := json.Unmarshal(res, &l); err != nil {
			return fail(fmt.Errorf("invalid tools/list response: %w", err))
		}
		for _, t := range l.Tools {
			schema := t.InputSchema
			if len(schema) == 0 {
				schema = json.RawMessage(`{"type":"object","properties":{}}`)
			}
			c.tools = append(c.tools, mcpTool{Server: cfg.ID, Name: t.Name, Description: t.Description, Schema: schema, ReadOnly: t.Annotations.ReadOnlyHint})
		}
		if l.NextCursor == "" {
			break
		}
		cursor = l.NextCursor
	}
	return c, nil
}

// ───────────────────────── hub ─────────────────────────

type mcpHub struct {
	path    string
	ctx     context.Context
	cancel  context.CancelFunc
	mu      sync.Mutex
	cfgs    []mcpCfg
	conns   map[string]*mcpConn
	errs    map[string]string
	failed  map[string]mcpFailure    // last failed start per server, for the automatic-start cool-off
	confirm func(mcpCfg, bool) error // nil when -allow-mcp-edit is set

	starting map[string]*mcpStart                            // in-flight startups by server id
	start    func(context.Context, mcpCfg) (*mcpConn, error) // startMCP; replaced in tests
}

func (h *mcpHub) BindContext(parent context.Context) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.cancel != nil {
		h.cancel()
	}
	if parent == nil {
		parent = context.Background()
	}
	h.ctx, h.cancel = context.WithCancel(parent)
}

func (h *mcpHub) baseCtx() context.Context {
	h.mu.Lock()
	ctx := h.ctx
	h.mu.Unlock()
	if ctx != nil {
		return ctx
	}
	return context.Background()
}

// NeedsConfirmation reports whether saving c adds a new server or changes the
// executable command, arguments, or environment of an existing one.
func (h *mcpHub) NeedsConfirmation(c mcpCfg) (isNew bool, changed bool) {
	c.Name = strings.TrimSpace(c.Name)
	c.Command = strings.TrimSpace(c.Command)
	h.mu.Lock()
	defer h.mu.Unlock()
	if c.ID == "" {
		return true, true
	}
	i := h.find(c.ID)
	if i < 0 {
		return true, true
	}
	return false, cfgFingerprint(h.cfgs[i]) != cfgFingerprint(c)
}

// mcpFailure remembers when a server last failed to start, and for which
// configuration, so chats don't wait on a broken server again and again.
type mcpFailure struct {
	at time.Time
	fp string
}

const (
	// mcpRetryAfter is how long a server that failed to start is skipped when
	// a chat asks for tools. Starting it from the Tools panel always retries.
	mcpRetryAfter = 30 * time.Second
	// mcpToolsWait caps how long a chat waits for tool servers to start. A
	// slow start (a first npx download) carries on in the background and its
	// tools are offered from the next message on.
	mcpToolsWait = 60 * time.Second
	// mcpStartTimeout is how long one startup may take before it is abandoned.
	mcpStartTimeout = 120 * time.Second
)

// mcpStart is one in-progress server startup that concurrent callers share.
type mcpStart struct {
	done chan struct{}
	conn *mcpConn
	err  error
}

var (
	reSlug      = regexp.MustCompile(`[^a-z0-9_-]+`)
	reServerID  = regexp.MustCompile(`^[a-z0-9_-]{1,40}$`)
	reToolIdent = regexp.MustCompile(`[^A-Za-z0-9_-]+`)
)

func slug(s string) string {
	s = strings.Trim(reSlug.ReplaceAllString(strings.ToLower(strings.TrimSpace(s)), "-"), "-")
	if len(s) > 32 {
		s = s[:32]
	}
	if s == "" {
		s = "server"
	}
	return s
}

func newMCPHub(dir string) (*mcpHub, error) {
	h := &mcpHub{path: filepath.Join(dir, "mcp.json"), conns: map[string]*mcpConn{}, errs: map[string]string{}, failed: map[string]mcpFailure{}, starting: map[string]*mcpStart{}, start: startMCP}
	b, err := os.ReadFile(h.path)
	switch {
	case err == nil:
		if err := json.Unmarshal(b, &h.cfgs); err != nil {
			return nil, fmt.Errorf("mcp.json is corrupt: %w", err)
		}
	case !errors.Is(err, os.ErrNotExist):
		// Starting empty would overwrite the user's tool servers on the next save.
		return nil, fmt.Errorf("mcp.json: %w", err)
	}
	return h, nil
}

func (h *mcpHub) saveLocked() error {
	b, _ := json.MarshalIndent(h.cfgs, "", "  ")
	if err := writeAtomic(h.path, b); err != nil {
		return fmt.Errorf("%w: %w", errStorage, err)
	}
	return nil
}

type mcpStatus struct {
	mcpCfg
	Fp     string    `json:"fp"`     // hash of command+args+env: changes whenever the server is reconfigured
	Status string    `json:"status"` // running | stopped | error
	Error  string    `json:"error,omitempty"`
	Info   string    `json:"info,omitempty"`
	Tools  []mcpTool `json:"tools"`
}

func (h *mcpHub) List() []mcpStatus {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := []mcpStatus{}
	for _, c := range h.cfgs {
		s := mcpStatus{mcpCfg: c, Fp: cfgFingerprint(c), Status: "stopped", Tools: []mcpTool{}}
		if conn := h.conns[c.ID]; conn != nil && !conn.isDead() {
			s.Status, s.Tools, s.Info = "running", conn.tools, conn.info
		} else if e := h.errs[c.ID]; e != "" {
			s.Status, s.Error = "error", e
		}
		if s.Args == nil {
			s.Args = []string{}
		}
		out = append(out, s)
	}
	return out
}

func (h *mcpHub) Upsert(c mcpCfg) (mcpCfg, error) {
	c.Name, c.Command = strings.TrimSpace(c.Name), strings.TrimSpace(c.Command)
	if c.Name == "" || c.Command == "" {
		return c, errors.New("a name and a command are required")
	}
	if len(c.Command) > 500 || strings.ContainsRune(c.Command, 0) || len(c.Args) > 60 || len(c.Env) > 60 {
		return c, errors.New("command, arguments or environment too large")
	}
	for _, a := range c.Args {
		if len(a) > 4000 || strings.ContainsRune(a, 0) {
			return c, errors.New("argument too long")
		}
	}
	for k, v := range c.Env {
		if k == "" || len(k) > 200 || strings.ContainsAny(k, "=\x00") {
			return c, fmt.Errorf("invalid environment variable name %q", k)
		}
		if len(v) > 8000 || strings.ContainsRune(v, 0) {
			return c, fmt.Errorf("environment variable %s: value too long or contains a NUL byte", k)
		}
	}
	if c.ID != "" && !reServerID.MatchString(c.ID) {
		return c, errors.New("bad server id")
	}

	// Out-of-band confirmation before acquiring h.mu.Lock(): prompts only when
	// adding a server or changing its command, args, or env (toggling Enabled
	// keeps the same cfgFingerprint and skips the dialog).
	if h.confirm != nil {
		h.mu.Lock()
		i := -1
		if c.ID != "" {
			i = h.find(c.ID)
		}
		isNew := i < 0
		changed := isNew || cfgFingerprint(h.cfgs[i]) != cfgFingerprint(c)
		h.mu.Unlock()
		if changed {
			if err := h.confirm(c, isNew); err != nil {
				return c, err
			}
		}
	}

	h.mu.Lock()
	defer h.mu.Unlock()
	if c.ID == "" {
		base := slug(c.Name)
		c.ID = base
		for n := 2; h.find(c.ID) >= 0; n++ {
			c.ID = fmt.Sprintf("%s-%d", base, n)
		}
	}
	old := append([]mcpCfg(nil), h.cfgs...)
	if i := h.find(c.ID); i >= 0 {
		h.cfgs[i] = c
	} else {
		h.cfgs = append(h.cfgs, c)
	}
	if err := h.saveLocked(); err != nil { // not saved: leave everything as it was
		h.cfgs = old
		return mcpCfg{}, err
	}
	if conn := h.conns[c.ID]; conn != nil { // config changed: restart on next use
		go conn.stop()
		delete(h.conns, c.ID)
	}
	delete(h.errs, c.ID)
	return c, nil
}

// cfgFingerprint identifies what a server actually runs. Per-tool "always
// allow" grants are tied to it, so editing the command (in the app or by hand
// in mcp.json) silently revokes them.
func cfgFingerprint(c mcpCfg) string {
	keys := make([]string, 0, len(c.Env))
	for k := range c.Env {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	h := sha256.New()
	fmt.Fprintf(h, "%q\x00%q\x00", c.ID, c.Command)
	for _, a := range c.Args {
		fmt.Fprintf(h, "%q\x00", a)
	}
	for _, k := range keys {
		fmt.Fprintf(h, "%q=%q\x00", k, c.Env[k])
	}
	return hex.EncodeToString(h.Sum(nil))[:16]
}

func (h *mcpHub) find(id string) int {
	for i, c := range h.cfgs {
		if c.ID == id {
			return i
		}
	}
	return -1
}

var errNoServer = errors.New("tool server not found")

func (h *mcpHub) Delete(id string) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	i := h.find(id)
	if i < 0 {
		return errNoServer
	}
	old := append([]mcpCfg(nil), h.cfgs...)
	h.cfgs = append(h.cfgs[:i], h.cfgs[i+1:]...)
	if err := h.saveLocked(); err != nil {
		h.cfgs = old
		return err
	}
	if conn := h.conns[id]; conn != nil {
		go conn.stop()
		delete(h.conns, id)
	}
	delete(h.errs, id)
	return nil
}

func (h *mcpHub) Stop(id string) {
	h.mu.Lock()
	conn := h.conns[id]
	delete(h.conns, id)
	h.mu.Unlock()
	if conn != nil {
		conn.stop()
	}
}

func (h *mcpHub) StopAll() {
	h.mu.Lock()
	cancel := h.cancel
	h.cancel = nil
	var cs []*mcpConn
	for _, c := range h.conns {
		cs = append(cs, c)
	}
	h.conns = map[string]*mcpConn{}
	h.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	var wg sync.WaitGroup
	for _, c := range cs {
		wg.Add(1)
		go func(c *mcpConn) { defer wg.Done(); c.stop() }(c)
	}
	wg.Wait()
}

// Ensure returns a live connection, starting the server if needed.
func (h *mcpHub) Ensure(ctx context.Context, id string) (*mcpConn, error) {
	return h.ensure(ctx, id, false)
}

// ensure starts the server if needed and waits for it until ctx ends. With
// auto set (a chat asking for tools) a server that failed to start in the last
// mcpRetryAfter is skipped instead of being started again.
func (h *mcpHub) ensure(ctx context.Context, id string, auto bool) (*mcpConn, error) {
	h.mu.Lock()
	i := h.find(id)
	if i < 0 {
		h.mu.Unlock()
		return nil, errors.New("unknown tool server")
	}
	cfg := h.cfgs[i]
	if c := h.conns[id]; c != nil && !c.isDead() {
		h.mu.Unlock()
		return c, nil
	}
	// One startup per server: concurrent callers wait for it instead of each
	// launching (and downloading, for npx) their own copy.
	st := h.starting[id]
	if st == nil {
		if f, ok := h.failed[id]; auto && ok && f.fp == cfgFingerprint(cfg) && time.Since(f.at) < mcpRetryAfter {
			msg := h.errs[id]
			h.mu.Unlock()
			return nil, fmt.Errorf("skipped: it failed to start moments ago (%s)", msg)
		}
		st = &mcpStart{done: make(chan struct{})}
		h.starting[id] = st
		go h.runStart(id, cfg, st)
	}
	h.mu.Unlock()
	select {
	case <-st.done:
		return st.conn, st.err
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// runStart performs one startup. It outlives any single caller's request: it
// is cancelled only by its own timeout or by shutdown, so one impatient client
// can't fail the others.
func (h *mcpHub) runStart(id string, cfg mcpCfg, st *mcpStart) {
	sctx, cancel := context.WithTimeout(h.baseCtx(), mcpStartTimeout) // first run of `npx` may download packages
	defer cancel()
	c, err := h.start(sctx, cfg)
	h.mu.Lock()
	delete(h.starting, id)
	if err != nil {
		h.errs[id] = err.Error()
		h.failed[id] = mcpFailure{at: time.Now(), fp: cfgFingerprint(cfg)}
	} else if i := h.find(id); i < 0 || cfgFingerprint(h.cfgs[i]) != cfgFingerprint(cfg) {
		// Edited or removed while starting: this process is for a stale config.
		go c.stop()
		c, err = nil, errors.New("tool server was changed while starting; try again")
	} else {
		delete(h.errs, id)
		delete(h.failed, id)
		h.conns[id] = c
	}
	h.mu.Unlock()
	st.conn, st.err = c, err
	close(st.done)
}

// Tools returns the tools of every enabled server (starting them as needed).
// It waits at most mcpToolsWait, and skips servers that just failed to start.
func (h *mcpHub) Tools(ctx context.Context) []mcpTool {
	h.mu.Lock()
	var ids []string
	for _, c := range h.cfgs {
		if c.Enabled {
			ids = append(ids, c.ID)
		}
	}
	h.mu.Unlock()
	ctx, cancel := context.WithTimeout(ctx, mcpToolsWait)
	defer cancel()
	res := make([][]mcpTool, len(ids))
	var wg sync.WaitGroup
	for i, id := range ids {
		wg.Add(1)
		go func(i int, id string) {
			defer wg.Done()
			if c, err := h.ensure(ctx, id, true); err == nil {
				res[i] = c.tools
			}
		}(i, id)
	}
	wg.Wait()
	var out []mcpTool
	for _, r := range res {
		out = append(out, r...)
	}
	return out
}

const mcpMaxResult = 20000

func (h *mcpHub) Call(ctx context.Context, server, tool string, args json.RawMessage) (string, bool, error) {
	c, err := h.Ensure(ctx, server)
	if err != nil {
		return "", false, err
	}
	known := false
	for _, t := range c.tools {
		if t.Name == tool {
			known = true
		}
	}
	if !known {
		return "", false, fmt.Errorf("%s has no tool %q", c.cfg.Name, tool)
	}
	var a any = map[string]any{}
	if len(args) > 0 && string(args) != "null" {
		a = args
	}
	// Above the sandbox's own limits: 150 s to start, or 300 s to run.
	ctx, cancel := context.WithTimeout(ctx, 8*time.Minute)
	defer cancel()
	res, err := c.call(ctx, "tools/call", map[string]any{"name": tool, "arguments": a})
	if err != nil {
		return "", false, err
	}
	var out struct {
		Content []struct {
			Type     string `json:"type"`
			Text     string `json:"text"`
			Resource *struct {
				Text string `json:"text"`
				URI  string `json:"uri"`
			} `json:"resource"`
		} `json:"content"`
		IsError bool `json:"isError"`
	}
	if err := json.Unmarshal(res, &out); err != nil {
		return "", false, errors.New("unexpected tool result")
	}
	var sb strings.Builder
	for _, p := range out.Content {
		switch {
		case p.Type == "text":
			sb.WriteString(p.Text)
		case p.Resource != nil && p.Resource.Text != "":
			sb.WriteString(p.Resource.Text)
		default:
			fmt.Fprintf(&sb, "[%s content omitted]", p.Type)
		}
		sb.WriteString("\n")
	}
	text := strings.TrimSpace(sb.String())
	if len(text) > mcpMaxResult {
		text = cutUTF8(text, mcpMaxResult) + "\n…[truncated]"
	}
	return text, out.IsError, nil
}

// nsName is the name the model sees: unique across servers and valid for every API.
//
// Names longer than the 64-byte API limit keep a readable prefix plus a short
// hash of the exact server and tool, so two long names that share a prefix
// can never collapse into one entry (and so one tool's approval can't apply to
// another).
func nsName(server, tool string) string {
	clean := func(s string) string { return reToolIdent.ReplaceAllString(s, "_") }
	n := clean(server) + "__" + clean(tool)
	if len(n) > 64 {
		sum := sha256.Sum256([]byte(server + "\x00" + tool))
		n = n[:55] + "_" + hex.EncodeToString(sum[:])[:8]
	}
	return n
}
