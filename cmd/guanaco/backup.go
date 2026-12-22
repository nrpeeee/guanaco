package main

import (
	"archive/zip"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"strings"
	"time"
)

// Backup zip layout (flat, fixed names so restore never trusts paths):
//
//	manifest.json        app/version/created/counts
//	settings.json        UI settings
//	providers.json       provider configuration — NO API keys, ever
//	chats/<id>.json      one file per chat
const (
	maxRestoreZip   = 512 << 20 // compressed upload
	maxRestoreEntry = 128 << 20 // one decompressed entry
	maxRestoreTotal = 1 << 30   // all decompressed entries
)

func (a *App) backup(w http.ResponseWriter, r *http.Request) {
	list, err := a.store.List()
	if err != nil {
		jsonErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	providers, perr := a.reg.ExportConfigs()
	w.Header().Set("Content-Type", "application/zip")
	w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="Guanaco-backup-%s.zip"`, time.Now().Format("2006-01-02")))
	zw := zip.NewWriter(w)
	add := func(name string, b []byte) error {
		f, err := zw.Create(name)
		if err != nil {
			return err
		}
		_, err = f.Write(b)
		return err
	}
	// The status line is already sent, so a failure here can only be logged;
	// the zip is left unfinished, which unzip tools and restore both reject.
	fail := func(name string, err error) { log.Printf("backup: writing %s: %v", name, err) }
	n := 0
	for _, m := range list {
		b, err := a.store.Get(m.ID)
		if err != nil {
			continue
		}
		name := "chats/" + m.ID + ".json"
		if err := add(name, b); err != nil {
			fail(name, err)
			return
		}
		n++
	}
	settings, err := a.store.GetSettings()
	if err == nil {
		err = add("settings.json", settings)
	}
	if err != nil {
		fail("settings.json", err)
		return
	}
	if perr != nil {
		log.Printf("backup: reading provider config: %v", perr)
	} else if err := add("providers.json", providers); err != nil {
		fail("providers.json", err)
		return
	}
	man, _ := json.MarshalIndent(map[string]any{"app": "Guanaco", "version": version, "created": time.Now().UTC().Format(time.RFC3339), "chats": n, "keys_included": false}, "", "  ")
	if err := add("manifest.json", man); err != nil {
		fail("manifest.json", err)
		return
	}
	if err := zw.Close(); err != nil {
		fail("zip footer", err)
	}
}

type restoreReport struct {
	Imported  int  `json:"imported"`
	Skipped   int  `json:"skipped"`
	Removed   int  `json:"removed"`
	Failed    int  `json:"failed"` // chats that could not be saved or removed
	Settings  bool `json:"settings"`
	Providers bool `json:"providers"`

	SettingsFailed bool `json:"settings_failed"`
}

// bodyReader remembers a failed read, to tell a bad upload from a failed write
// of the staged copy.
type bodyReader struct {
	r   io.Reader
	err error
}

func (b *bodyReader) Read(p []byte) (int, error) {
	n, err := b.r.Read(p)
	if err != nil && err != io.EOF {
		b.err = err
	}
	return n, err
}

// restore accepts a backup zip. mode=merge (default) adds missing chats and
// replaces older copies only; mode=replace first deletes every current chat.
// settings=1 / providers=1 opt in to overwriting those files.
//
// Everything is validated before anything is changed, so a bad backup fails
// without having deleted or overwritten any of the user's data. Memory use is
// bounded by one chat: the upload is spooled to a temp file, chat entries are
// checked one at a time in a first pass and streamed into the store in a second.
func (a *App) restore(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	mode := q.Get("mode")
	if mode != "" && mode != "merge" && mode != "replace" {
		jsonErr(w, http.StatusBadRequest, "mode must be merge or replace")
		return
	}
	wantProviders := q.Get("providers") == "1"
	if wantProviders && a.configLocked(w) {
		return
	}
	tmp, err := os.CreateTemp("", "guanaco-restore-*.zip")
	if err != nil {
		jsonErr(w, http.StatusInternalServerError, "could not stage the upload: "+err.Error())
		return
	}
	defer os.Remove(tmp.Name())
	defer tmp.Close()
	body := &bodyReader{r: http.MaxBytesReader(w, r.Body, maxRestoreZip)}
	size, err := io.Copy(tmp, body)
	if body.err != nil {
		bodyReadError(w, body.err)
		return
	}
	if err != nil {
		jsonErr(w, http.StatusInternalServerError, "could not stage the upload: "+err.Error())
		return
	}
	zr, err := zip.NewReader(tmp, size)
	if err != nil {
		jsonErr(w, http.StatusBadRequest, "not a valid backup zip")
		return
	}

	readEntry := func(f *zip.File) ([]byte, error) {
		rc, err := f.Open()
		if err != nil {
			return nil, err
		}
		defer rc.Close()
		b, err := io.ReadAll(io.LimitReader(rc, maxRestoreEntry+1))
		if err == nil && int64(len(b)) > maxRestoreEntry {
			err = errors.New("entry too large")
		}
		return b, err
	}

	type chatEntry struct {
		f   *zip.File
		id  string
		upd int64
	}
	var chats []chatEntry
	seen := map[string]int{} // chat ID -> index in chats
	var settings, providers []byte
	var total int64
	for _, f := range zr.File {
		if f.FileInfo().IsDir() {
			continue
		}
		name := f.Name
		isChat := strings.HasPrefix(name, "chats/") && strings.HasSuffix(name, ".json")
		if !isChat && name != "settings.json" && name != "providers.json" {
			continue // manifest and anything unknown is ignored
		}
		if f.UncompressedSize64 > maxRestoreEntry {
			jsonErr(w, http.StatusBadRequest, "backup contains an oversized file: "+name)
			return
		}
		b, err := readEntry(f)
		if err != nil {
			jsonErr(w, http.StatusBadRequest, "unreadable or oversized entry: "+name)
			return
		}
		if total += int64(len(b)); total > maxRestoreTotal {
			jsonErr(w, http.StatusBadRequest, "backup is too large when unpacked")
			return
		}
		switch {
		case name == "settings.json":
			settings = b
		case name == "providers.json":
			providers = b
		default: // the chat itself is not kept: only what is needed to decide
			id := strings.TrimSuffix(strings.TrimPrefix(name, "chats/"), ".json")
			var m ChatMeta
			if !idRe.MatchString(id) || json.Unmarshal(b, &m) != nil || m.ID != id {
				continue
			}
			if i, dup := seen[id]; !dup {
				seen[id] = len(chats)
				chats = append(chats, chatEntry{f, id, m.Updated})
			} else if m.Updated > chats[i].upd { // keep the newest copy
				chats[i] = chatEntry{f, id, m.Updated}
			}
		}
	}
	if len(chats) == 0 && settings == nil && providers == nil {
		jsonErr(w, http.StatusBadRequest, "this zip contains nothing restorable (is it a Guanaco backup?)")
		return
	}
	// "Replace" deletes every chat that isn't in the backup. A zip with no
	// usable chats (only settings, or chats that all failed validation) would
	// wipe everything, which is never what anyone means.
	if mode == "replace" && len(chats) == 0 {
		jsonErr(w, http.StatusBadRequest, "this backup contains no chats, so replace would delete all of yours; use merge instead")
		return
	}
	// Validate settings and providers now, before any destructive step.
	var newSettings []byte
	if q.Get("settings") == "1" && settings != nil {
		if !json.Valid(settings) {
			jsonErr(w, http.StatusBadRequest, "settings not restored: settings.json is not valid JSON")
			return
		}
		if !isJSONObject(settings) {
			jsonErr(w, http.StatusBadRequest, "settings not restored: "+errSettingsShape.Error())
			return
		}
		if err := validateSettingURLs(settings); err != nil {
			jsonErr(w, http.StatusBadRequest, "settings not restored: "+err.Error())
			return
		}
		newSettings = settings
		if a.allowLAN { // the network must not change the pinned URLs this way either
			if newSettings, err = a.pinLANSettings(settings); err != nil {
				writeStoreErr(w, err)
				return
			}
		}
	}
	var newProviders []ProviderConfig
	if wantProviders && providers != nil {
		if newProviders, err = parseConfigs(providers); err != nil {
			jsonErr(w, http.StatusBadRequest, "providers not restored: "+err.Error())
			return
		}
	}
	current, err := a.currentChats()
	if err != nil {
		jsonErr(w, http.StatusInternalServerError, "could not list current chats: "+err.Error())
		return
	}

	var rep restoreReport
	if mode == "replace" {
		for id := range current {
			if _, keep := seen[id]; keep {
				continue
			}
			if err := a.store.Delete(id); err != nil {
				log.Printf("restore: chat %q not removed: %v", id, err)
				rep.Failed++
			} else {
				rep.Removed++
			}
		}
	}
	for _, c := range chats {
		switch a.mergeChat(current, c.id, c.upd, mode == "replace", func() ([]byte, error) { return readEntry(c.f) }) {
		case mergeImported:
			rep.Imported++
		case mergeSkipped:
			rep.Skipped++
		case mergeFailed:
			rep.Failed++
		}
	}
	if newSettings != nil {
		if err := a.store.PutSettings(newSettings); err != nil {
			log.Printf("restore: settings not saved: %v", err)
			rep.SettingsFailed = true
		} else {
			rep.Settings = true
		}
	}
	if newProviders != nil {
		if err := a.reg.applyConfigs(newProviders); err != nil {
			jsonErr(w, http.StatusInternalServerError, "providers not restored: "+err.Error())
			return
		}
		rep.Providers = true
	}
	jsonOut(w, rep)
}

// ExportConfigs returns providers.json as stored, read under the registry lock
// so it can't race a concurrent provider update.
func (r *Registry) ExportConfigs() ([]byte, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	b, err := os.ReadFile(r.path)
	if errors.Is(err, os.ErrNotExist) {
		return json.MarshalIndent(r.cfgs, "", "  ")
	}
	return b, err
}

// RestoreConfigs merges provider settings from a backup. Built-ins are matched
// by ID; custom OpenAI-compatible endpoints are added or updated. Anything that
// is not local comes back DISABLED, because keys are never in a backup and a
// restore must not quietly turn on a paid cloud provider.
func (r *Registry) RestoreConfigs(raw []byte) error {
	in, err := parseConfigs(raw)
	if err != nil {
		return err
	}
	return r.applyConfigs(in)
}

// parseConfigs validates and normalizes a providers.json from a backup without
// touching the registry, so callers can fail before changing anything.
func parseConfigs(raw []byte) ([]ProviderConfig, error) {
	var in []ProviderConfig
	if err := json.Unmarshal(raw, &in); err != nil {
		return nil, errors.New("providers.json is not valid")
	}
	out := in[:0]
	for _, c := range in {
		if !idRe.MatchString(c.ID) {
			continue
		}
		spec, ok := kinds[c.Kind]
		if !ok || (c.Kind != c.ID && c.Kind != "openai-compatible") {
			continue
		}
		// A custom endpoint must not take over a built-in provider's ID.
		if _, builtin := kinds[c.ID]; builtin && c.Kind == "openai-compatible" {
			continue
		}
		if c.BaseURL != "" && validProviderBase(c.Kind, c.BaseURL) != nil {
			c.BaseURL = ""
		}
		if c.Kind == "openai-compatible" && c.BaseURL == "" {
			continue
		}
		if c.Kind != "ollama" && !c.isLocal() {
			c.Enabled = false
		}
		if c.Kind == "ollama" {
			c.BaseURL, c.Enabled = "", true
		}
		c.Name = truncateRunes(strings.TrimSpace(c.Name), 40)
		if c.Name == "" {
			c.Name = spec.Name
		}
		out = append(out, c)
	}
	return out, nil
}

// applyConfigs merges already-validated configs into the registry and saves
// them; if saving fails the in-memory registry is left as it was.
func (r *Registry) applyConfigs(in []ProviderConfig) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	old := append([]ProviderConfig(nil), r.cfgs...)
	for _, c := range in {
		if i := r.find(c.ID); i >= 0 {
			r.cfgs[i] = c
		} else {
			r.cfgs = append(r.cfgs, c)
		}
	}
	if err := r.saveLocked(); err != nil {
		r.cfgs = old
		return err
	}
	r.cacheMu.Lock()
	r.cache = map[string]cachedModels{}
	r.cacheMu.Unlock()
	return nil
}
