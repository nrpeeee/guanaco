package main

import (
	"encoding/base64"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"unicode/utf8"
)

type FileFilter struct {
	DisplayName string `json:"name"`    // e.g. "GGUF Models"
	Pattern     string `json:"pattern"` // e.g. "*.gguf;*.bin"
}

type NativeBridge interface {
	PickFiles(title string, filters []FileFilter, multiple bool) ([]string, error)
	PickDirectory(title, defaultDir string) (string, error)
	SaveFile(title, defaultName string, filters []FileFilter) (string, error)
	Notify(id, title, body string) error
	OpenPathInFileManager(path string, selectFile bool) error
	OpenExternalURL(rawURL string) error
	IsDarkMode() bool
}

// Populated by desktop.go when built with `-tags desktop`.
var desktopBridge NativeBridge

// Set by main.go in run() before desktopRun starts.
var (
	desktopDataDir string
	desktopLogPath string
)

var pickedFiles = struct {
	sync.Mutex
	byToken map[string]string
	order   []string
}{
	byToken: make(map[string]string),
}

const (
	maxPickedTokens  = 4096
	maxWalkFiles     = 500
	maxWalkTextSize  = 5 << 20
	maxWalkImageSize = 20 << 20
	maxWalkPDFSize   = 50 << 20
)

var (
	nativeFolderSkipRE    = regexp.MustCompile(`(?i)(^|/)(\.git|\.hg|\.svn|node_modules|bower_components|vendor|dist|build|out|target|bin|obj|__pycache__|\.venv|venv|\.idea|\.vscode|coverage|\.next|\.nuxt|\.cache|Pods|DerivedData)(/|$)`)
	nativeFolderSecretRE  = regexp.MustCompile(`(?i)(^|/)(\.env[^/]*|\.npmrc|\.netrc|id_(rsa|dsa|ecdsa|ed25519)[^/]*|[^/]*\.(pem|key|p12|pfx|jks|keystore|secret|kdbx))$`)
	nativeFolderKeepDotRE = regexp.MustCompile(`(?i)(^|/)(\.gitignore|\.dockerignore|\.editorconfig|\.gitattributes)$`)
	nativeImageExtRE      = regexp.MustCompile(`(?i)\.(png|jpe?g|gif|webp|bmp|svg)$`)
	nativeAudioExtRE      = regexp.MustCompile(`(?i)\.(mp3|wav)$`)
	nativeTextExtRE       = regexp.MustCompile(`(?i)\.(txt|md|markdown|c|h|cc|cpp|hpp|go|rs|py|js|mjs|ts|tsx|jsx|json|ya?ml|toml|ini|cfg|conf|sh|bash|zsh|ps1|bat|html?|css|scss|xml|csv|tsv|log|sql|java|kt|rb|php|lua|pl|asm|s|mk|cmake|dockerfile|env|diff|patch|gitignore|service|rules)$`)
	nativeTextNameRE      = regexp.MustCompile(`(?i)^(Dockerfile|Makefile|LICENSE|README)$`)
	nativeBinaryExtRE     = regexp.MustCompile(`(?i)\.(zip|tar|gz|tgz|bz2|xz|7z|rar|exe|dll|so|dylib|bin|o|a|obj|class|jar|pyc|pyo|wasm|mp3|mp4|wav|flac|ogg|avi|mkv|mov|webm|ttf|otf|woff2?|ico|icns|sqlite|db|gguf|safetensors|pt|pth|onnx|iso|dmg|msi|deb|rpm)$`)
)

func fileLooksText(path string) bool {
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	var buf [4096]byte
	n, err := f.Read(buf[:])
	if err != nil && err != io.EOF {
		return false
	}
	sample := buf[:n]
	if len(sample) == 0 {
		return true
	}
	bad := 0
	for i := 0; i < len(sample); {
		if sample[i] == 0 {
			return false
		}
		r, sz := utf8.DecodeRune(sample[i:])
		if r == utf8.RuneError && sz == 1 {
			bad++
		}
		i += sz
	}
	return float64(bad)/float64(len(sample)) <= 0.02
}

func isAllowedWalkFile(path, base string, size int64) bool {
	if size < 0 {
		return false
	}
	if nativeImageExtRE.MatchString(base) {
		return size <= maxWalkImageSize
	}
	if strings.EqualFold(filepath.Ext(base), ".pdf") {
		return size <= maxWalkPDFSize
	}
	if nativeTextExtRE.MatchString(base) || nativeTextNameRE.MatchString(base) {
		return size <= maxWalkTextSize
	}
	if nativeBinaryExtRE.MatchString(base) || size > maxWalkTextSize {
		return false
	}
	return fileLooksText(path)
}

type pickedFileInfo struct {
	Token string `json:"token"`
	Name  string `json:"name"`
	Rel   string `json:"rel"`
	Path  string `json:"path"`
	Size  int64  `json:"size"`
}

func mintPickedToken(path, rel string, size int64) (pickedFileInfo, bool) {
	tok, err := randToken()
	if err != nil {
		return pickedFileInfo{}, false
	}
	pickedFiles.Lock()
	pickedFiles.byToken[tok] = path
	pickedFiles.order = append(pickedFiles.order, tok)
	for len(pickedFiles.order) > maxPickedTokens {
		evict := pickedFiles.order[0]
		pickedFiles.order = pickedFiles.order[1:]
		delete(pickedFiles.byToken, evict)
	}
	pickedFiles.Unlock()
	if rel == "" {
		rel = filepath.Base(path)
	}
	return pickedFileInfo{
		Token: tok,
		Name:  filepath.Base(path),
		Rel:   rel,
		Path:  path,
		Size:  size,
	}, true
}

func walkDirForPicked(root string) []pickedFileInfo {
	rootName := filepath.Base(root)
	out := []pickedFileInfo{}
	_ = filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if len(out) >= maxWalkFiles {
			return fs.SkipAll
		}
		if p == root {
			return nil
		}
		sub, err := filepath.Rel(root, p)
		if err != nil {
			return nil
		}
		rel := filepath.ToSlash(filepath.Join(rootName, sub))
		base := d.Name()
		if d.IsDir() {
			if nativeFolderSkipRE.MatchString(rel+"/") || (strings.HasPrefix(base, ".") && !nativeFolderKeepDotRE.MatchString(rel)) {
				return filepath.SkipDir
			}
			return nil
		}
		if nativeFolderSecretRE.MatchString(rel) || nativeFolderSkipRE.MatchString(rel) {
			return nil
		}
		if strings.HasPrefix(base, ".") && !nativeFolderKeepDotRE.MatchString(rel) {
			return nil
		}
		st, err := d.Info()
		if err != nil || !st.Mode().IsRegular() || !isAllowedWalkFile(p, base, st.Size()) {
			return nil
		}
		if info, ok := mintPickedToken(p, rel, st.Size()); ok {
			out = append(out, info)
		}
		return nil
	})
	return out
}

func registerPickedEntries(paths []string) []pickedFileInfo {
	out := make([]pickedFileInfo, 0, len(paths))
	for _, p := range paths {
		st, err := os.Stat(p)
		if err != nil {
			continue
		}
		if st.IsDir() {
			out = append(out, walkDirForPicked(p)...)
			continue
		}
		if info, ok := mintPickedToken(p, filepath.Base(p), st.Size()); ok {
			out = append(out, info)
		}
	}
	return out
}

func lookupPickedFile(tok string) (string, bool) {
	pickedFiles.Lock()
	defer pickedFiles.Unlock()
	p, ok := pickedFiles.byToken[tok]
	return p, ok
}

func (a *App) nativeCapabilities(w http.ResponseWriter, r *http.Request) {
	native := desktopBridge != nil && fromThisMachine(r)
	dark := false
	if native {
		dark = desktopBridge.IsDarkMode()
	}
	jsonOut(w, map[string]any{
		"native":   native,
		"darkMode": dark,
	})
}

func requireDesktop(w http.ResponseWriter) bool {
	if desktopBridge == nil {
		jsonErr(w, http.StatusNotImplemented, "desktop mode only")
		return false
	}
	return true
}

func (a *App) nativePickFiles(w http.ResponseWriter, r *http.Request) {
	if !requireDesktop(w) {
		return
	}
	var req struct {
		Title    string       `json:"title"`
		Filters  []FileFilter `json:"filters"`
		Multiple bool         `json:"multiple"`
	}
	if !decodeJSON(w, r, 64<<10, &req) {
		return
	}
	paths, err := desktopBridge.PickFiles(req.Title, req.Filters, req.Multiple)
	if err != nil {
		jsonErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	files := make([]pickedFileInfo, 0, len(paths))
	for _, p := range paths {
		if st, err := os.Stat(p); err == nil && !st.IsDir() {
			if info, ok := mintPickedToken(p, filepath.Base(p), st.Size()); ok {
				files = append(files, info)
			}
		}
	}
	jsonOut(w, map[string]any{
		"cancelled": len(paths) == 0,
		"files":     files,
	})
}

func (a *App) nativeReadPickedFile(w http.ResponseWriter, r *http.Request) {
	if !requireDesktop(w) {
		return
	}
	path, ok := lookupPickedFile(r.PathValue("tok"))
	if !ok {
		jsonErr(w, http.StatusNotFound, "unknown or expired file token")
		return
	}
	f, err := os.Open(path)
	if err != nil {
		jsonErr(w, http.StatusNotFound, err.Error())
		return
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil || st.IsDir() {
		jsonErr(w, http.StatusBadRequest, "not a regular file")
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	if nativeAudioExtRE.MatchString(st.Name()) {
		if strings.EqualFold(filepath.Ext(st.Name()), ".wav") {
			w.Header().Set("Content-Type", "audio/wav")
		} else {
			w.Header().Set("Content-Type", "audio/mpeg")
		}
	}
	http.ServeContent(w, r, st.Name(), st.ModTime(), f)
}

func (a *App) nativePickDir(w http.ResponseWriter, r *http.Request) {
	if !requireDesktop(w) {
		return
	}
	var req struct {
		Title        string `json:"title"`
		DefaultDir   string `json:"defaultDir"`
		IncludeFiles bool   `json:"includeFiles"`
	}
	if !decodeJSON(w, r, 64<<10, &req) {
		return
	}
	path, err := desktopBridge.PickDirectory(req.Title, req.DefaultDir)
	if err != nil {
		jsonErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	if path == "" {
		jsonOut(w, map[string]any{"cancelled": true})
		return
	}
	out := map[string]any{"cancelled": false, "path": path}
	if req.IncludeFiles {
		out["files"] = walkDirForPicked(path)
	}
	jsonOut(w, out)
}

func (a *App) nativeSaveFile(w http.ResponseWriter, r *http.Request) {
	if !requireDesktop(w) {
		return
	}
	var req struct {
		Title         string       `json:"title"`
		DefaultName   string       `json:"defaultName"`
		Filters       []FileFilter `json:"filters"`
		Content       string       `json:"content"`
		ContentBase64 string       `json:"contentBase64"`
	}
	if !decodeJSON(w, r, 64<<20, &req) {
		return
	}
	path, err := desktopBridge.SaveFile(req.Title, req.DefaultName, req.Filters)
	if err != nil {
		jsonErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	if path == "" {
		jsonOut(w, map[string]any{"cancelled": true})
		return
	}
	var data []byte
	if req.ContentBase64 != "" {
		data, err = base64.StdEncoding.DecodeString(req.ContentBase64)
		if err != nil {
			jsonErr(w, http.StatusBadRequest, "invalid base64 content")
			return
		}
	} else {
		data = []byte(req.Content)
	}
	if err := writeAtomic(path, data); err != nil {
		jsonErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	jsonOut(w, map[string]any{"cancelled": false, "path": path})
}

func (a *App) nativeOpenURL(w http.ResponseWriter, r *http.Request) {
	if !requireDesktop(w) {
		return
	}
	var req struct {
		URL string `json:"url"`
	}
	if !decodeJSON(w, r, 16<<10, &req) {
		return
	}
	u, err := url.Parse(strings.TrimSpace(req.URL))
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		jsonErr(w, http.StatusBadRequest, "only http and https URLs are allowed")
		return
	}
	if err := desktopBridge.OpenExternalURL(u.String()); err != nil {
		jsonErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (a *App) nativeNotify(w http.ResponseWriter, r *http.Request) {
	if desktopBridge == nil {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	var req struct {
		ID    string `json:"id"`
		Title string `json:"title"`
		Body  string `json:"body"`
	}
	if !decodeJSON(w, r, 16<<10, &req) {
		return
	}
	_ = desktopBridge.Notify(req.ID, req.Title, req.Body)
	w.WriteHeader(http.StatusNoContent)
}
