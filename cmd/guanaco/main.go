package main

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"mime"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"guanaco/web"
)

// version is set at build time from the git tag:
//
//	go build -ldflags "-X main.version=0.1.0" ./cmd/guanaco
//
// Release builds (.github/workflows/release.yml) and the installers do this;
// a plain `go build` reports "dev".
var version = "dev"

// desktopRun, when set (the -tags desktop build, desktop.go), shows the UI in a
// native window instead of a browser and blocks until that window closes. It
// must run on the main goroutine. ctx and quit end it from outside.
var desktopRun func(ctx context.Context, url string, quit <-chan struct{}) error

type App struct {
	oll          *OllamaRef
	store        *Store
	rag          *ragStore
	mcp          *mcpHub
	dataDir      string
	noLlama      bool
	llamaMu      sync.Mutex
	llama        *llamaManager
	llamaBase    string
	startLlamaFn func(dataDir, baseURL string) *llamaManager // nil uses startLlama; replaceable in tests
	comfy        *comfyManager
	comfyOnce    sync.Once
	comfyLazy    *comfyManager
	reg          *Registry
	creds        *CredStore
	keyDir       string
	port         int
	allowLAN     bool
	lanKey       string // what other devices need in -lan mode (lan.go)
	allowMCPEdit bool
	confirmMCP   func(mcpCfg, bool) error // nil when -allow-mcp-edit is set; replaced in tests

	shutdownToken string       // required by /shutdown (see api.go)
	pageLoads     atomic.Int64 // counts page loads, to cancel reload-triggered exits
	exitGen       atomic.Int64 // bumped per shutdown beacon; an older exit watcher gives way to a newer one
	tabs          tabSet       // open browser tabs, so closing one doesn't stop the others (tabs.go)

	quit     chan struct{} // closed to ask main for a graceful shutdown
	quitOnce sync.Once
}

// requestExit asks main to shut the server down cleanly. Safe to call more
// than once and from any goroutine.
func (a *App) requestExit() {
	a.quitOnce.Do(func() {
		if a.quit != nil {
			close(a.quit)
		}
	})
}

func main() {
	// `guanaco mcp-sandbox` is the built-in code-sandbox tool server (sandbox.go).
	// Guanaco runs it as a child process and reads its stderr, so it reports
	// errors there instead of in a message box.
	if len(os.Args) > 1 && os.Args[1] == "mcp-sandbox" {
		if err := runSandboxMCP(os.Args[2:]); err != nil {
			fmt.Fprintln(os.Stderr, "guanaco sandbox:", err)
			os.Exit(1)
		}
		return
	}
	if err := run(); err != nil {
		fatal("%v", err)
	}
}

// run is the whole program; every startup failure is returned here so that
// there is a single place that exits (main) and cleanup is never skipped.
func run() error {
	port := flag.Int("port", 3000, "port to listen on (tries the next few if busy)")
	ollama := flag.String("ollama", defaultOllama(), "Ollama base URL")
	dataDir := flag.String("data", "", "data directory (default: a \"data\" folder next to the executable if it exists, else a per-user folder; see README)")
    noBrowser := flag.Bool("no-browser", false, "don't open the browser on start")
	browserMode := flag.String("browser", defaultBrowserMode(), "how to open the UI: app (frameless Chromium window) or tab (default browser)")
	allowLAN := flag.Bool("lan", false, "let other devices on the network use Guanaco with the access key shown at startup (plain http, so only on trusted networks; cloud providers are blocked)")
	lanCloud := flag.Bool("lan-cloud", false, "with -lan, also allow cloud providers and Ollama's cloud models (anyone with the access key can spend your API credits)")
	allowMCPEdit := flag.Bool("allow-mcp-edit", false, "allow adding or editing MCP server commands without an OS confirmation dialog")
	noLlama := flag.Bool("no-llama", false, "don't auto-start llama-server when the llama.cpp provider is enabled")
	showVersion := flag.Bool("version", false, "print the version and exit")
	flag.Parse()
	if *showVersion {
		fmt.Println("Guanaco", version)
		return nil
	}
	// An explicit -ollama flag or OLLAMA_HOST pins the URL: no auto-switching.
	pinned := os.Getenv("OLLAMA_HOST") != ""
	flag.Visit(func(f *flag.Flag) {
		if f.Name == "ollama" {
			pinned = true
		}
	})

	if *dataDir == "" {
		exe, err := os.Executable()
		if err != nil {
			exe = "."
		}
		*dataDir = defaultDataDir(filepath.Dir(exe), runtime.GOOS, os.Getenv, os.UserHomeDir)
	}
    logPath := setupLog(*dataDir)
	desktopDataDir = *dataDir
	desktopLogPath = logPath

	rootCtx, cancelRoot := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancelRoot()

	store, err := NewStore(*dataDir)
	if err != nil {
		return fmt.Errorf("data dir %s: %w", *dataDir, err)
	}

	keyDir := filepath.Join(*dataDir, ".keys")
	if cfg, err := os.UserConfigDir(); err == nil {
		keyDir = filepath.Join(cfg, "Guanaco")
	}
	creds, err := NewCredStore(*dataDir, keyDir)
	if err != nil {
		return fmt.Errorf("credentials: %w", err)
	}
	oll := NewOllamaRef(*ollama)
	reg, err := NewRegistry(*dataDir, oll, creds, *allowLAN, *lanCloud)
	if err != nil {
		return fmt.Errorf("providers: %w", err)
	}
	token, err := randToken()
	if err != nil {
		return fmt.Errorf("shutdown token: %w", err)
	}
	rag, err := newRagStore(filepath.Join(*dataDir, "rag"))
	if err != nil {
		return fmt.Errorf("documents: %w", err)
	}
	hub, err := newMCPHub(*dataDir)
	if err != nil {
		return fmt.Errorf("tools: %w", err)
	}
	hub.BindContext(rootCtx)
	if !*allowMCPEdit {
		hub.confirm = confirmMCPNative
	}

	app := &App{
		oll:           oll,
		store:         store,
		rag:           rag,
		mcp:           hub,
		dataDir:       *dataDir,
		noLlama:       *noLlama,
		comfy:         newComfyManager(*dataDir),
		reg:           reg,
		creds:         creds,
		keyDir:        keyDir,
		allowLAN:      *allowLAN,
		allowMCPEdit:  *allowMCPEdit,
		shutdownToken: token,
		quit:          make(chan struct{}),
	}
	if !*allowMCPEdit {
		app.confirmMCP = confirmMCPNative
	}
	if *allowLAN {
		store.SetSettingsSanitizer(app.pinLANSettings)
		if app.lanKey, err = newLANKey(); err != nil {
			return fmt.Errorf("access key: %w", err)
		}
	}

	lns, boundPort, err := listenApp(*port, *allowLAN)
	if err != nil {
		return fmt.Errorf("could not bind a port starting at %d: %w", *port, err)
	}
	app.port = boundPort

	srv := &http.Server{
		Handler:           app.handler(),
		BaseContext:       func(net.Listener) context.Context { return rootCtx },
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       2 * time.Minute,
	}
	url := fmt.Sprintf("http://localhost:%d", app.port)

	fmt.Printf("\n  Guanaco %s\n  ─────────────────────────────\n  UI      %s\n  Ollama  %s\n  Data    %s\n", version, url, app.oll.Get(), *dataDir)
	if logPath != "" {
		fmt.Printf("  Log     %s\n", logPath)
	}
	// Also goes to the log file, so a windowless start leaves a trace of the
	// port it picked.
	log.Printf("Guanaco %s on %s (data %s, lan %v)", version, url, *dataDir, *allowLAN)
	if *allowLAN {
		// Not logged: the key belongs on the screen, not in a file.
		fmt.Println("  LAN     other devices on this network can open:")
		for _, u := range app.lanURLs() {
			fmt.Println("          " + u)
		}
		fmt.Println("  WARNING the link holds the access key and traffic is not encrypted: use it only on a network you trust")
		if !*lanCloud {
			fmt.Println("          cloud providers are blocked in this mode")
		}
	}
	fmt.Println("\n  Press Ctrl+C to quit.")

	if !pinned {
		go app.autodetect()
	}
	if !*noLlama {
		if cfg, ok := reg.Config("llamacpp"); ok && cfg.Enabled && cfg.isLocal() {
			app.startManagedLlama(cfg.base())
		}
	}
    if !*noBrowser && desktopRun == nil {
		go func() { time.Sleep(300 * time.Millisecond); openBrowser(rootCtx, url, *browserMode) }()
	}
	serveErr := make(chan error, len(lns))
	for _, ln := range lns {
		go func() { serveErr <- srv.Serve(ln) }()
	}
	var desktopErr error
	if desktopRun != nil {
		go func() {
			if err := <-serveErr; !errors.Is(err, http.ErrServerClosed) {
				log.Printf("server: %v", err)
				app.requestExit()
			}
		}()
		desktopErr = desktopRun(rootCtx, url, app.quit)
	} else {
		select {
		case err := <-serveErr:
			if !errors.Is(err, http.ErrServerClosed) {
				cancelRoot()
				app.mcp.StopAll()
				app.stopManagedLlama()
				app.comfy.Stop()
				return fmt.Errorf("server: %w", err)
			}
		case <-rootCtx.Done():
		case <-app.quit: // last browser tab closed (see shutdownHandler)
		}
	}
	cancelRoot()
	// Let in-flight requests finish (briefly), then stop tool servers.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := srv.Shutdown(ctx); err != nil {
		srv.Close()
	}

	app.mcp.StopAll()
	app.stopManagedLlama()
	app.comfy.Stop()
	return desktopErr
}

// listenApp binds the UI port. Locally it listens on both 127.0.0.1 and [::1]
// (the browser is sent to "localhost", which may resolve to either), and a port
// is skipped if something else already answers on [::1] there, so the browser
// can't end up talking to an unrelated service. In -lan mode it listens on all
// interfaces.
func listenApp(first int, lan bool) (lns []net.Listener, port int, err error) {
	for p := first; p < first+10; p++ {
		sp := strconv.Itoa(p)
		if lan {
			ln, e := net.Listen("tcp", net.JoinHostPort("0.0.0.0", sp))
			if e != nil {
				err = e
				continue
			}
			return []net.Listener{ln}, p, nil
		}
		ln4, e := net.Listen("tcp", net.JoinHostPort("127.0.0.1", sp))
		if e != nil {
			err = e
			continue
		}
		ln6, e := net.Listen("tcp", net.JoinHostPort("::1", sp))
		if e != nil {
			// No IPv6 loopback is fine; another service on it is not.
			if c, derr := net.DialTimeout("tcp", net.JoinHostPort("::1", sp), 300*time.Millisecond); derr == nil {
				c.Close()
				ln4.Close()
				err = fmt.Errorf("port %d is in use on [::1]", p)
				continue
			}
			return []net.Listener{ln4}, p, nil
		}
		return []net.Listener{ln4, ln6}, p, nil
	}
	return nil, 0, err
}

// parseOllamaHost turns an OLLAMA_HOST value into a base URL the way the
// Ollama CLI reads it: "host", "host:port", ":port", "0.0.0.0", an IPv6
// address, or a full http(s) URL. An empty host means this machine, and a
// missing port means 11434 (443 for https). 0.0.0.0 is a bind address, not a
// place to dial, so it becomes 127.0.0.1.
func parseOllamaHost(h string) string {
	h = strings.TrimSpace(h)
	scheme := "http"
	switch {
	case strings.HasPrefix(h, "https://"):
		scheme, h = "https", h[len("https://"):]
	case strings.HasPrefix(h, "http://"):
		h = h[len("http://"):]
	}
	if i := strings.IndexByte(h, '/'); i >= 0 {
		h = h[:i]
	}
	host, port := h, ""
	if hh, pp, err := net.SplitHostPort(h); err == nil {
		host, port = hh, pp
	} else if strings.Count(h, ":") == 1 { // "host:" or ":" with an empty port
		host, port, _ = strings.Cut(h, ":")
	}
	host = strings.Trim(host, "[]")
	if host == "" || host == "0.0.0.0" || host == "::" {
		host = "127.0.0.1"
	}
	if port == "" && scheme == "http" {
		port = "11434"
	}
	if port == "" { // https with no port: the scheme's default
		if strings.Contains(host, ":") {
			host = "[" + host + "]"
		}
		return scheme + "://" + host
	}
	return scheme + "://" + net.JoinHostPort(host, port)
}

func defaultOllama() string {
	if h := os.Getenv("OLLAMA_HOST"); h != "" {
		return parseOllamaHost(h)
	}
	return "http://127.0.0.1:11434"
}

func init() {
	// Module scripts are refused unless served with a JavaScript MIME type, and
	// on Windows the registry can map .js to text/plain. Don't depend on it.
	mime.AddExtensionType(".js", "text/javascript; charset=utf-8")
	mime.AddExtensionType(".mjs", "text/javascript; charset=utf-8")
	mime.AddExtensionType(".css", "text/css; charset=utf-8")
}

func (a *App) handler() http.Handler {
	mux := http.NewServeMux()
	a.routes(mux)
	static := http.FileServer(http.FS(web.FS))
	mux.Handle("/", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		static.ServeHTTP(w, r)
	}))
	return a.guard(a.countPageLoads(mux))
}

// countPageLoads lets /shutdown tell a reload (a fresh page load follows the
// close beacon) from a real tab close, so F5 doesn't kill the server.
func (a *App) countPageLoads(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && (r.URL.Path == "/" || r.URL.Path == "/index.html") {
			a.pageLoads.Add(1)
		}
		next.ServeHTTP(w, r)
	})
}

// guard blocks DNS-rebinding (Host check), cross-site requests to the API
// (custom header forces a CORS preflight we never answer) and, in -lan mode,
// devices without the access key.
func (a *App) guard(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Referrer-Policy", "no-referrer")
		w.Header().Set("Content-Security-Policy", a.contentPolicy(r))
		if a.allowLAN {
			if !isPreviewAsset(r) && !a.lanAllowed(w, r) {
				return
			}
		} else if !localHostName(r.Host) {
			http.Error(w, "forbidden host", http.StatusForbidden)
			return
		}
		if strings.HasPrefix(r.URL.Path, "/api/") && r.Header.Get("X-Guanaco") != "1" {
			http.Error(w, "missing X-Guanaco header", http.StatusForbidden)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// setupLog tees output to <data>/guanaco.log so a -H=windowsgui build (which has
// no console) still records why it failed. Returns the path, or "" on failure.
func setupLog(dataDir string) string {
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		return ""
	}
	path := filepath.Join(dataDir, "guanaco.log")
	trimLog(path, logMaxBytes, logKeepBytes)
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return ""
	}
	// File first: under windowsgui stderr is an invalid handle and a failed
	// write there must not stop the file from being written.
	log.SetOutput(io.MultiWriter(f, ignoreErr{os.Stderr}))
	return path
}

// The log is trimmed at startup once it passes logMaxBytes, keeping the most
// recent logKeepBytes, so a long-lived install doesn't grow it forever.
const (
	logMaxBytes  = 4 << 20
	logKeepBytes = 1 << 20
)

// trimLog cuts the log at path down to its last keep bytes (starting at a
// line boundary) when it is larger than max. Failures leave the log as it is.
func trimLog(path string, max, keep int64) {
	st, err := os.Stat(path)
	if err != nil || st.Size() <= max {
		return
	}
	f, err := os.Open(path)
	if err != nil {
		return
	}
	buf := make([]byte, keep)
	n, err := f.ReadAt(buf, st.Size()-keep)
	f.Close()
	if err != nil && err != io.EOF {
		return
	}
	buf = buf[:n]
	if i := bytes.IndexByte(buf, '\n'); i >= 0 {
		buf = buf[i+1:] // drop the partial first line
	}
	_ = writeAtomic(path, append([]byte("[earlier log lines removed]\n"), buf...))
}

type ignoreErr struct{ w io.Writer }

func (w ignoreErr) Write(p []byte) (int, error) {
	w.w.Write(p) // best effort: a broken stderr must not break the log
	return len(p), nil
}

// fatal reports a startup failure somewhere a windowless build can see it:
// the log file and, on Windows, a message box.
func fatal(format string, args ...any) {
	msg := fmt.Sprintf(format, args...)
	log.Print(msg)
	notifyFatal(msg)
	os.Exit(1)
}

func defaultBrowserMode() string {
	switch strings.ToLower(strings.TrimSpace(os.Getenv("GUANACO_BROWSER"))) {
	case "app":
		return "app"
	case "tab":
		return "tab"
	}
	if runtime.GOOS == "windows" {
		return "app"
	}
	return "tab"
}