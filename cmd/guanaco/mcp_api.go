package main

import (
	"encoding/json"
	"fmt"
	"html"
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
// "a b" as one argument is told apart from two) and every environment variable
// with its value. No list of dangerous variables can be complete, so a value is
// hidden only when its variable is known to be harmless, or when it looks like a
// secret, which the prompt then says. Anything shortened is said to be shortened.

const (
	mcpPromptMaxArgs  = 24  // arguments listed one by one
	mcpPromptMaxValue = 300 // characters shown of one command, argument or value
)

// riskyEnvVar reports whether setting name is known to make a program load or
// run code other than what the command line names. It only decides what gets a
// ⚠ and is never masked: values of other variables are shown too.
func riskyEnvVar(name string) bool {
	n := strings.ToUpper(name) // Windows names are case-insensitive
	switch n {
	case "PATH", "PATHEXT", "COMSPEC", "SHELL", "BASH_ENV", "ENV", "ZDOTDIR",
		"NODE_PATH", "ELECTRON_RUN_AS_NODE", "PERL5LIB", "PERLLIB", "RUBYLIB", "CLASSPATH",
		"GIT_SSH", "GIT_SSH_COMMAND", "GIT_EXEC_PATH", "GIT_ASKPASS", "SSH_ASKPASS", "EDITOR", "VISUAL", "PAGER", "BROWSER",
		"PHPRC", "PHP_INI_SCAN_DIR", "GCONV_PATH", "BUNDLE_GEMFILE", "BUNDLE_PATH",
		"HOME", "USERPROFILE", "APPDATA", "LOCALAPPDATA":
		return true
	}
	for _, p := range []string{"LD_", "DYLD_", "PYTHON", "NPM_CONFIG_", "UV_", "PIP_", "LUA_", "GIT_CONFIG", "OPENSSL_", "GEM_", "XDG_"} {
		if strings.HasPrefix(n, p) {
			return true
		}
	}
	return strings.HasSuffix(n, "_OPTIONS") || strings.HasSuffix(n, "_OPTS") || strings.HasSuffix(n, "OPT")
}

// harmlessEnvVar reports whether name is known to change only output or locale.
func harmlessEnvVar(name string) bool {
	n := strings.ToUpper(name)
	switch n {
	case "LANG", "LANGUAGE", "TZ", "CI", "NO_COLOR", "FORCE_COLOR", "LOG_LEVEL":
		return true
	}
	return strings.HasPrefix(n, "LC_")
}

// secretEnvVar reports whether a variable looks like it holds a credential, by
// its name and by a value that is one plain token. An absolute path, a command or code
// is never taken for a secret, so naming a variable X_TOKEN does not hide one.
func secretEnvVar(name, value string) bool {
	n := strings.ToUpper(name)
	named := false
	for _, s := range []string{"TOKEN", "SECRET", "PASSWORD", "PASSWD", "API_KEY", "APIKEY", "ACCESS_KEY", "SECRET_KEY"} {
		named = named || strings.HasSuffix(n, s)
	}
	if !named || riskyEnvVar(name) || value == "" || strings.ContainsAny(value[:1], "/.~-") {
		return false
	}
	for _, r := range value {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || strings.ContainsRune("-_.+/=", r)) {
			return false
		}
	}
	return true
}

// zenityText protects text for zenity, which expands backslash escapes even with
// --no-markup: a quoted "\n" would become a real line break.
func zenityText(s string) string { return strings.ReplaceAll(s, `\`, `\\`) }

// kdialogText protects text for kdialog, which renders anything that looks like
// HTML and expands backslash escapes. Whether plain text counts as HTML is a
// guess Qt makes, so the message is always HTML, with everything in it escaped.
func kdialogText(s string) string {
	s = strings.NewReplacer(`\`, "&#92;", "  ", "&nbsp; ", "\n", "<br/>").Replace(html.EscapeString(s))
	return "<qt>" + s + "</qt>"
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
	sort.Slice(keys, func(i, j int) bool { // known risky ones first, where they can't be overlooked
		if ri, rj := riskyEnvVar(keys[i]), riskyEnvVar(keys[j]); ri != rj {
			return ri
		}
		return keys[i] < keys[j]
	})
	fmt.Fprintf(&sb, "\n\nEnvironment variables (%d):", len(keys))
	if len(keys) == 0 {
		sb.WriteString(" none")
	}
	risky, masked := false, false
	for _, k := range keys {
		kq, cut := quoteClip(k, 80)
		note(cut)
		n := utf8.RuneCountInString(c.Env[k])
		switch {
		case harmlessEnvVar(k):
			fmt.Fprintf(&sb, "\n  %s (harmless setting, %d characters)", kq, n)
		case secretEnvVar(k, c.Env[k]):
			masked = true
			fmt.Fprintf(&sb, "\n  🔒 %s (value hidden, %d characters)", kq, n)
		default:
			mark := ""
			if riskyEnvVar(k) {
				risky = true
				mark = "⚠ "
			}
			v, cut := quoteClip(c.Env[k], mcpPromptMaxValue)
			note(cut)
			fmt.Fprintf(&sb, "\n  %s%s = %s", mark, kq, v)
		}
	}
	if risky {
		sb.WriteString("\n\n⚠ Variables marked ⚠ can make the program load or run other code.")
	}
	if masked {
		sb.WriteString("\n\n🔒 Values marked 🔒 look like passwords or keys, so they are hidden. If you did not enter them yourself, choose No / Cancel.")
	}
	if partial {
		sb.WriteString("\n\nPart of this configuration is not shown in full. If you did not just enter it yourself, choose No / Cancel.")
	}
	sb.WriteString("\n\nOnly allow commands you trust.")
	return sb.String()
}
