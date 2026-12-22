package main

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/base32"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"strings"
)

// A few requests make the server itself fetch a URL (a SearXNG instance, a
// speech-to-text server). Letting the request name it would turn Guanaco into a
// proxy into the host's network (SSRF), so these URLs always come from the saved
// settings, which are validated when saved. In -lan mode saving settings from
// the network can't change them either.

var lanPinnedURLSettings = []string{"searxUrl", "whisperUrl", "ttsUrl", "imageGenUrl", "musicGenUrl", "comfyuiUrl"}
var lanPinnedSettings = []string{"searxUrl", "whisperUrl", "ttsUrl", "imageGenUrl", "musicGenUrl", "comfyuiUrl", "comfyuiCommand", "comfyuiImageWorkflow", "comfyuiMusicWorkflow"}

// validateSettingURLs rejects a saved URL setting that is not a plain http(s)
// base URL, and rejects malformed custom ComfyUI workflow JSON overrides.
func validateSettingURLs(raw []byte) error {
	var m map[string]json.RawMessage
	if json.Unmarshal(raw, &m) != nil {
		return nil // PutSettings reports non-JSON; other shapes are the UI's business
	}
	for _, k := range lanPinnedURLSettings {
		var s string
		if json.Unmarshal(m[k], &s) != nil {
			continue
		}
		if err := validBaseURL(strings.TrimSpace(s)); err != nil {
			return errors.New(k + ": " + err.Error())
		}
	}
	for _, k := range []string{"comfyuiImageWorkflow", "comfyuiMusicWorkflow"} {
		var s string
		if json.Unmarshal(m[k], &s) != nil {
			continue
		}
		if trimmed := strings.TrimSpace(s); trimmed != "" {
			if _, err := parseWorkflowJSON([]byte(trimmed)); err != nil {
				return errors.New(k + ": " + err.Error())
			}
		}
	}
	return nil
}

// savedSetting returns a string value from settings.json, or "".
func (a *App) savedSetting(key string) string {
	var s string
	if json.Unmarshal(a.store.Setting(key), &s) != nil {
		return ""
	}
	return strings.TrimSpace(s)
}

// savedBoolSetting returns a boolean value from settings.json, or false.
func (a *App) savedBoolSetting(key string) bool {
	if a.store == nil {
		return false
	}
	var v bool
	if json.Unmarshal(a.store.Setting(key), &v) != nil {
		return false
	}
	return v
}

// pinLANSettings keeps the pinned keys of the stored settings when a client
// saves new settings in -lan mode.
func (a *App) pinLANSettings(raw []byte) ([]byte, error) {
	var in map[string]json.RawMessage
	if err := json.Unmarshal(raw, &in); err != nil || in == nil {
		return nil, errSettingsShape
	}
	b, err := a.store.GetSettings()
	if err != nil {
		return nil, err // unknown pins must not be dropped
	}
	var cur map[string]json.RawMessage
	_ = json.Unmarshal(b, &cur)
	for _, k := range lanPinnedSettings {
		if v, ok := cur[k]; ok {
			in[k] = v
		} else {
			delete(in, k)
		}
	}
	return json.Marshal(in)
}

// In -lan mode every other device needs the access key made at startup. It
// opens http://<address>/lan?key=… once (or types the key on the page it gets
// instead of the app) and is then recognized by a cookie. The machine Guanaco
// runs on needs no key.
//
// The cookie also stops DNS rebinding: a page that points its own host name at
// this server has no cookie for that name.

const lanCookie = "guanaco_lan"

// newLANKey returns 80 random bits as 16 letters and digits, short enough to
// type on a phone.
func newLANKey() (string, error) {
	b := make([]byte, 10)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return strings.ToLower(base32.StdEncoding.EncodeToString(b)), nil
}

// showLANKey groups the key for reading aloud or typing; cleanLANKey undoes it.
func showLANKey(k string) string {
	var parts []string
	for ; len(k) > 4; k = k[4:] {
		parts = append(parts, k[:4])
	}
	return strings.Join(append(parts, k), "-")
}

func cleanLANKey(k string) string {
	return strings.ToLower(strings.NewReplacer("-", "", " ", "").Replace(k))
}

func (a *App) lanKeyOK(k string) bool {
	// Fail closed: an unset key must never match an empty one.
	return a.lanKey != "" && subtle.ConstantTimeCompare([]byte(k), []byte(a.lanKey)) == 1
}

// localHostName reports whether a Host header names this machine's loopback.
func localHostName(h string) bool {
	if hh, _, err := net.SplitHostPort(h); err == nil {
		h = hh
	}
	// Host names are case-insensitive and may carry a trailing dot.
	h = strings.ToLower(strings.TrimSuffix(strings.Trim(h, "[]"), "."))
	return h == "localhost" || h == "127.0.0.1" || h == "::1"
}

// fromThisMachine reports whether the request was made on this machine, to one
// of its loopback names. Both are needed: a rebound host name also connects
// from loopback. A proxy on this machine passes on other people's requests.
func fromThisMachine(r *http.Request) bool {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return false
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback() && localHostName(r.Host) &&
		r.Header.Get("X-Forwarded-For") == "" && r.Header.Get("Forwarded") == ""
}

// lanAllowed lets a request through, or answers it (login, or a refusal).
func (a *App) lanAllowed(w http.ResponseWriter, r *http.Request) bool {
	if fromThisMachine(r) {
		return true
	}
	if r.URL.Path == "/lan" && (r.Method == http.MethodGet || r.Method == http.MethodPost) {
		w.Header().Set("Cache-Control", "no-store")
		r.Body = http.MaxBytesReader(w, r.Body, 4<<10)
		k := cleanLANKey(r.FormValue("key"))
		if !a.lanKeyOK(k) {
			lanLoginPage(w, "That key is not right. It changes each time Guanaco starts.")
			return false
		}
		http.SetCookie(w, &http.Cookie{Name: lanCookie, Value: k, Path: "/", HttpOnly: true, SameSite: http.SameSiteLaxMode})
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return false
	}
	// Cookies are shared between ports, so there may be one from another
	// Guanaco on the same machine: any match will do.
	for _, c := range r.CookiesNamed(lanCookie) {
		if a.lanKeyOK(c.Value) {
			return true
		}
	}
	if strings.HasPrefix(r.URL.Path, "/api/") {
		jsonErr(w, http.StatusUnauthorized, "this device needs the access key: reload the page")
	} else {
		lanLoginPage(w, "")
	}
	return false
}

func lanLoginPage(w http.ResponseWriter, problem string) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(http.StatusUnauthorized)
	fmt.Fprintf(w, `<!doctype html><html lang="en"><meta charset="utf-8"><meta name="viewport" content="width=device-width, initial-scale=1"><title>Guanaco</title>
<style>:root{color-scheme:light dark}body{font:16px system-ui,sans-serif;max-width:22rem;margin:18vh auto;padding:0 1rem}input,button{font:inherit;padding:.6rem;width:100%%;box-sizing:border-box;margin-top:.6rem}</style>
<h1>Guanaco</h1><p>Enter the access key. On the computer running Guanaco it is shown in the console and under Providers.</p><p role="alert">%s</p>
<form method="post" action="/lan"><input name="key" aria-label="Access key" autocomplete="off" autocapitalize="none" spellcheck="false" required autofocus><button>Open</button></form></html>`, problem)
}

// hostOnly refuses other devices in -lan mode, even with the key. It is for
// actions that replace or hand over everything at once.
func (a *App) hostOnly(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if a.allowLAN && !fromThisMachine(r) {
			jsonErr(w, http.StatusForbidden, "in -lan mode this only works on the computer running Guanaco")
			return
		}
		h(w, r)
	}
}

// lanURLs lists the addresses other devices can open, with the key.
func (a *App) lanURLs() []string {
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return nil
	}
	var out []string
	for _, ad := range addrs {
		n, ok := ad.(*net.IPNet)
		if !ok || n.IP.To4() == nil || n.IP.IsLoopback() || n.IP.IsLinkLocalUnicast() {
			continue // -lan listens on IPv4 only
		}
		out = append(out, fmt.Sprintf("http://%s:%d/lan?key=%s", n.IP, a.port, showLANKey(a.lanKey)))
	}
	return out
}
