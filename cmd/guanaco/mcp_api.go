package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"sort"
	"strings"
	"unicode/utf8"
)

// ───────────────────────── HTTP ─────────────────────────

func (a *App) mcpLocked(w http.ResponseWriter) bool {
	if a.allowLAN {
		jsonErr(w, http.StatusForbidden, "tools are disabled in -lan mode")
		return true
	}
	return false
}

// mcpOnly wraps the handlers that change or run tool servers, at registration.
func (a *App) mcpOnly(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if a.mcpLocked(w) {
			return
		}
		h(w, r)
	}
}

func (a *App) mcpList(w http.ResponseWriter, r *http.Request) {
	servers := a.mcp.List()
	if a.allowLAN {
		// Anyone on the network can read this. Environment variables and
		// arguments are where MCP servers take their tokens, so hide them;
		// tools are disabled in -lan mode anyway.
		for i := range servers {
			servers[i].mcpCfg = redactMCP(servers[i].mcpCfg)
		}
	}
	out := map[string]any{"servers": servers, "locked": a.allowLAN}
	// This program's own path, so the UI can offer the built-in code sandbox
	// (`<exe> mcp-sandbox`) as a ready-made tool server. Not shown on the LAN.
	if !a.allowLAN {
		if exe, err := os.Executable(); err == nil {
			out["self"] = exe
		}
	}
	jsonOut(w, out)
}

func redactMCP(c mcpCfg) mcpCfg {
	if len(c.Env) > 0 {
		env := make(map[string]string, len(c.Env))
		for k := range c.Env {
			env[k] = "••••"
		}
		c.Env = env
	}
	if len(c.Args) > 0 {
		c.Args = []string{"…"}
	}
	return c
}

func (a *App) mcpUpsert(w http.ResponseWriter, r *http.Request) {
	var c mcpCfg
	if !decodeJSON(w, r, 1<<16, &c) {
		return
	}
	c, err := a.mcp.Upsert(c)
	if err != nil {
		jsonErr(w, errStatus(err), err.Error())
		return
	}
	jsonOut(w, c)
}

func (a *App) mcpDelete(w http.ResponseWriter, r *http.Request) {
	if err := a.mcp.Delete(r.PathValue("id")); err != nil {
		jsonErr(w, errStatus(err), err.Error())
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (a *App) mcpStart(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if _, err := a.mcp.Ensure(r.Context(), id); err != nil {
		jsonErr(w, http.StatusBadGateway, err.Error())
		return
	}
	for _, s := range a.mcp.List() {
		if s.ID == id {
			jsonOut(w, s)
			return
		}
	}
	w.WriteHeader(http.StatusNoContent)
}

func (a *App) mcpStop(w http.ResponseWriter, r *http.Request) {
	a.mcp.Stop(r.PathValue("id"))
	w.WriteHeader(http.StatusNoContent)
}

func (a *App) mcpTools(w http.ResponseWriter, r *http.Request) {
	if a.allowLAN {
		jsonOut(w, map[string]any{"tools": []mcpTool{}})
		return
	}
	t := a.mcp.Tools(r.Context())
	if t == nil {
		t = []mcpTool{}
	}
	jsonOut(w, map[string]any{"tools": t})
}

func (a *App) mcpCall(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Server string          `json:"server"`
		Tool   string          `json:"tool"`
		Args   json.RawMessage `json:"args"`
	}
	if !decodeJSON(w, r, 4<<20, &req) {
		return
	}
	text, isErr, err := a.mcp.Call(r.Context(), req.Server, req.Tool, req.Args)
	if err != nil {
		jsonErr(w, http.StatusBadGateway, err.Error())
		return
	}
	jsonOut(w, map[string]any{"text": text, "is_error": isErr})
}

// The OS confirmation for a new or changed MCP server exists to stop a
// compromised page from quietly registering a program to run. So the dialog
// must show everything that decides what runs: every argument as its own
// quoted item (a newline in an argument cannot forge dialog text, and
// "a b" as one argument is told apart from two), every environment variable
// by name, and the full value of variables that can make a program load other
// code. Anything shortened is said to be shortened.

const (
	mcpPromptMaxArgs  = 24  // arguments listed one by one
	mcpPromptMaxValue = 300 // characters shown of one command, argument or value
)

// riskyEnvVar reports whether setting name can make a program load or run
// code other than what the command line names.
func riskyEnvVar(name string) bool {
	n := strings.ToUpper(name) // Windows names are case-insensitive
	switch n {
	case "PATH", "PATHEXT", "COMSPEC", "SHELL", "BASH_ENV", "ENV", "ZDOTDIR",
		"NODE_PATH", "ELECTRON_RUN_AS_NODE", "PERL5LIB", "PERLLIB", "RUBYLIB", "CLASSPATH",
		"GIT_SSH", "GIT_SSH_COMMAND", "GIT_EXEC_PATH", "EDITOR", "VISUAL", "PAGER":
		return true
	}
	for _, p := range []string{"LD_", "DYLD_", "PYTHON", "NPM_CONFIG_", "UV_", "PIP_"} {
		if strings.HasPrefix(n, p) {
			return true
		}
	}
	return strings.HasSuffix(n, "_OPTIONS") || strings.HasSuffix(n, "_OPTS") || strings.HasSuffix(n, "OPT")
}

// quoteClip quotes s Go-style (control characters and newlines are escaped)
// after cutting it to max characters; cut reports whether it was cut.
func quoteClip(s string, max int) (q string, cut bool) {
	if n := utf8.RuneCountInString(s); n > max {
		r := []rune(s)
		return fmt.Sprintf("%q … (+%d more characters not shown)", string(r[:max]), n-max), true
	}
	return fmt.Sprintf("%q", s), false
}

func formatMCPConfirmPrompt(c mcpCfg, isNew bool) string {
	var sb strings.Builder
	partial := false
	note := func(cut bool) { partial = partial || cut }

	action := "Modify existing"
	if isNew {
		action = "Register new"
	}
	name, cut := quoteClip(c.Name, 80)
	note(cut)
	fmt.Fprintf(&sb, "%s MCP tool server %s?\n\nProgram:\n  ", action, name)
	cmd, cut := quoteClip(c.Command, mcpPromptMaxValue)
	note(cut)
	sb.WriteString(cmd)

	fmt.Fprintf(&sb, "\n\nArguments (%d):", len(c.Args))
	if len(c.Args) == 0 {
		sb.WriteString(" none")
	}
	for i, a := range c.Args {
		if i == mcpPromptMaxArgs {
			fmt.Fprintf(&sb, "\n  … and %d more arguments not shown", len(c.Args)-i)
			partial = true
			break
		}
		q, cut := quoteClip(a, mcpPromptMaxValue)
		note(cut)
		fmt.Fprintf(&sb, "\n  %d. %s", i+1, q)
	}

	keys := make([]string, 0, len(c.Env))
	for k := range c.Env {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	fmt.Fprintf(&sb, "\n\nEnvironment variables (%d):", len(keys))
	if len(keys) == 0 {
		sb.WriteString(" none")
	}
	risky := false
	for _, k := range keys {
		kq, cut := quoteClip(k, 80)
		note(cut)
		if riskyEnvVar(k) {
			risky = true
			v, cut := quoteClip(c.Env[k], mcpPromptMaxValue)
			note(cut)
			fmt.Fprintf(&sb, "\n  ⚠ %s = %s", kq, v)
		} else {
			fmt.Fprintf(&sb, "\n  %s (value hidden, %d characters)", kq, utf8.RuneCountInString(c.Env[k]))
		}
	}
	if risky {
		sb.WriteString("\n\n⚠ Variables marked ⚠ can make the program load or run other code.")
	}
	if partial {
		sb.WriteString("\n\nPart of this configuration is not shown in full. If you did not just enter it yourself, choose No / Cancel.")
	}
	sb.WriteString("\n\nOnly allow commands you trust.")
	return sb.String()
}
