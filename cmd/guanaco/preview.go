package main

import (
	"net"
	"net/http"
	"strconv"
	"strings"
)

// Code written by a model is previewed in an iframe showing /sandbox/frame.html
// (web/sandbox). Two things keep it away from the app and from the network:
//
//   - The page has a policy of its own. "sandbox" gives it an opaque origin, so
//     it can't read the app's storage, cookies or DOM and can't call the API,
//     and the rest lets it run inline scripts but contact nobody.
//   - The app shows it under this machine's other loopback name (127.0.0.1 for
//     a page on localhost), which browsers treat as another site and run in a
//     process of its own: an endless loop there can't freeze the app.
//
// The app's policy stays strict, and only lets it embed this one page.

const (
	previewPrefix = "/sandbox/"
	previewPage   = "/sandbox/frame.html"
)

// allow-forms is needed for submit events to fire at all; form-action keeps the
// form from being sent anywhere.
const previewCSP = "sandbox allow-scripts allow-forms; default-src 'none'; " +
	"script-src 'self' 'unsafe-inline' 'unsafe-eval'; style-src 'unsafe-inline'; " +
	"img-src data: blob:; media-src data: blob:; font-src data:; worker-src blob:; " +
	"connect-src 'none'; frame-src 'none'; form-action 'none'; base-uri 'none'; frame-ancestors "

const appCSP = "default-src 'self'; script-src 'self'; style-src 'self' 'unsafe-inline'; " +
	"img-src 'self' data: blob:; media-src 'self' data: blob:; font-src 'self'; connect-src 'self'; object-src 'none'; " +
	"base-uri 'none'; frame-ancestors 'none'; form-action 'self'; frame-src "

// The built-in voice loads its library and model from the internet and runs
// WebAssembly. A worker follows the policy sent with its own script, so only
// that script gets these permissions and the page stays strict.
const (
	ttsWorker    = "/js/tts-worker.js"
	ttsWorkerCSP = "default-src 'self'; script-src 'self' 'wasm-unsafe-eval' blob: https://cdn.jsdelivr.net; " +
		"worker-src 'self' blob:; " +
		"connect-src 'self' data: blob: https://cdn.jsdelivr.net https://huggingface.co https://*.hf.co; " +
		"object-src 'none'; base-uri 'none'"
)

// loopbackOrigins are this server's origins under both loopback names, or nil
// when the request's port is not plain.
func loopbackOrigins(host string) []string {
	_, p, err := net.SplitHostPort(host)
	if err != nil {
		return []string{"http://localhost", "http://127.0.0.1"} // port 80
	}
	if n, err := strconv.Atoi(p); err != nil || n < 1 || n > 65535 {
		return nil
	}
	return []string{"http://localhost:" + p, "http://127.0.0.1:" + p}
}

// contentPolicy is the Content-Security-Policy for a request.
func (a *App) contentPolicy(r *http.Request) string {
	if r.URL.Path == ttsWorker {
		return ttsWorkerCSP
	}
	var origins []string
	if !a.allowLAN { // other devices know this server by one address only
		origins = loopbackOrigins(r.Host)
	}
	if strings.HasPrefix(r.URL.Path, previewPrefix) {
		return previewCSP + strings.Join(append([]string{"'self'"}, origins...), " ")
	}
	if len(origins) == 0 {
		return appCSP + "'self'"
	}
	for i := range origins {
		origins[i] += previewPage
	}
	return appCSP + strings.Join(origins, " ")
}

// isPreviewAsset reports whether a request is for the preview page or the
// open-source libraries it loads. They hold nothing private, and the page's
// opaque origin sends no cookies, so in -lan mode they need no access key.
func isPreviewAsset(r *http.Request) bool {
	return r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, previewPrefix)
}
