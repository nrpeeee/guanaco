package main

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"
)

// defaultDataDir picks where chats, settings and documents live when -data is
// not given:
//
//  1. a "data" folder next to the executable, if one already exists (portable
//     installs, and anyone upgrading from an older version);
//  2. otherwise a per-user folder, so the data is not buried in the install
//     location (e.g. ~/.local/bin) or lost when the program is rebuilt/moved:
//     Windows  %LocalAppData%\Guanaco
//     macOS    ~/Library/Application Support/Guanaco/data
//     Linux    $XDG_DATA_HOME/guanaco  (default ~/.local/share/guanaco)
//
// If no per-user location can be determined it falls back to ./data next to
// the executable.
func defaultDataDir(exeDir, goos string, getenv func(string) string, home func() (string, error)) string {
	portable := filepath.Join(exeDir, "data")
	if st, err := os.Stat(portable); err == nil && st.IsDir() {
		return portable
	}
	switch goos {
	case "windows":
		if d := getenv("LocalAppData"); d != "" {
			return filepath.Join(d, "Guanaco")
		}
		if d := getenv("AppData"); d != "" {
			return filepath.Join(d, "Guanaco")
		}
	case "darwin":
		if h, err := home(); err == nil && h != "" {
			return filepath.Join(h, "Library", "Application Support", "Guanaco", "data")
		}
	default:
		if d := getenv("XDG_DATA_HOME"); d != "" && filepath.IsAbs(d) {
			return filepath.Join(d, "guanaco")
		}
		if h, err := home(); err == nil && h != "" {
			return filepath.Join(h, ".local", "share", "guanaco")
		}
	}
	return portable
}

// Store keeps each chat as a plain JSON file: <data>/chats/<id>.json, and
// global settings in <data>/settings.json. Easy to back up, grep, or delete.
type Store struct {
	dir string
	wmu sync.Mutex // serializes writers only: writes are rename-based, so reads are lock-free

	sanitizeSettings func([]byte) ([]byte, error)

	// Chat metadata already parsed, keyed by id and valid while the file's size
	// and modification time are unchanged. A listing then costs one directory
	// read instead of reading every chat in full (images are stored inline).
	metaMu sync.Mutex
	meta   map[string]cachedMeta

	// Full-text search index over chat titles, messages, and code blocks,
	// cached per file on the same size + mod-time terms as meta.
	searchMu  sync.Mutex
	searchIdx map[string]cachedSearch
	searchGen uint64

	// settings.json already parsed, on the same terms.
	setMu    sync.Mutex
	settings cachedSettings
}

type cachedSettings struct {
	size int64
	mod  time.Time
	m    map[string]json.RawMessage // nil: nothing cached; never changed once stored
}

type cachedMeta struct {
	size int64
	mod  time.Time
	m    ChatMeta
	ok   bool // false: the file is not a valid chat
}

type ChatMeta struct {
	ID       string `json:"id"`
	Title    string `json:"title"`
	Model    string `json:"model"`
	Created  int64  `json:"created"`
	Updated  int64  `json:"updated"`
	Pinned   bool   `json:"pinned"`
	Provider string `json:"provider,omitempty"`
}

var idRe = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)

// Errors caused by the caller's input. Anything else a Store method returns
// (apart from os.ErrNotExist) is a storage failure. See writeStoreErr.
var (
	errBadID         = errors.New("bad id")
	errInvalidChat   = errors.New("invalid chat body")
	errInvalidJSON   = errors.New("invalid json")
	errSettingsShape = errors.New("settings must be a JSON object")
)

// writeStoreErr answers a failed Store call with the matching status.
func writeStoreErr(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, os.ErrNotExist):
		jsonErr(w, http.StatusNotFound, "not found")
	case errors.Is(err, errChanged):
		jsonErr(w, http.StatusPreconditionFailed, err.Error())
	case errors.Is(err, errBadID), errors.Is(err, errInvalidChat),
		errors.Is(err, errInvalidJSON), errors.Is(err, errSettingsShape):
		jsonErr(w, http.StatusBadRequest, err.Error())
	default:
		log.Printf("store: %v", err)
		jsonErr(w, http.StatusInternalServerError, err.Error())
	}
}

func NewStore(dir string) (*Store, error) {
	if err := os.MkdirAll(filepath.Join(dir, "chats"), 0o700); err != nil {
		return nil, err
	}
	// Temp files left by a crash in the middle of a write.
	if es, err := os.ReadDir(filepath.Join(dir, "chats")); err == nil {
		for _, e := range es {
			if strings.HasSuffix(e.Name(), ".tmp") {
				os.Remove(filepath.Join(dir, "chats", e.Name()))
			}
		}
	}
	return &Store{dir: dir, meta: map[string]cachedMeta{}, searchIdx: map[string]cachedSearch{}}, nil
}

// SetSettingsSanitizer registers a transform (such as -lan setting pinning)
// that runs atomically under the store's write lock on every PutSettings call.
func (s *Store) SetSettingsSanitizer(fn func([]byte) ([]byte, error)) {
	s.wmu.Lock()
	defer s.wmu.Unlock()
	s.sanitizeSettings = fn
}

func (s *Store) chatPath(id string) (string, error) {
	if !idRe.MatchString(id) {
		return "", errBadID
	}
	return filepath.Join(s.dir, "chats", id+".json"), nil
}

// List returns every chat's metadata, newest first. It reads the directory
// (not a glob pattern, so a data path containing [ ] * ? works) and parses only
// files that are new or have changed since the last listing.
func (s *Store) List() ([]ChatMeta, error) {
	entries, err := os.ReadDir(filepath.Join(s.dir, "chats"))
	if err != nil {
		return nil, err
	}
	s.metaMu.Lock()
	defer s.metaMu.Unlock()
	if s.meta == nil {
		s.meta = map[string]cachedMeta{}
	}
	out := make([]ChatMeta, 0, len(entries))
	present := make(map[string]bool, len(entries))
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || !strings.HasSuffix(name, ".json") {
			continue
		}
		id := strings.TrimSuffix(name, ".json")
		info, err := e.Info()
		if err != nil {
			continue
		}
		present[id] = true
		c, hit := s.meta[id]
		if !hit || c.size != info.Size() || !c.mod.Equal(info.ModTime()) {
			c = cachedMeta{size: info.Size(), mod: info.ModTime()}
			if b, err := os.ReadFile(filepath.Join(s.dir, "chats", name)); err == nil {
				c.ok = json.Unmarshal(b, &c.m) == nil && c.m.ID != ""
			} else {
				continue // unreadable right now: skip it and look again next time
			}
			s.meta[id] = c
		}
		if c.ok {
			out = append(out, c.m)
		}
	}
	for id := range s.meta { // forget chats that are gone
		if !present[id] {
			delete(s.meta, id)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Updated > out[j].Updated })
	return out, nil
}

func (s *Store) forget(id string) {
	s.metaMu.Lock()
	delete(s.meta, id)
	s.metaMu.Unlock()
	s.forgetSearch(id)
}

func (s *Store) forgetSearch(id string) {
	s.searchMu.Lock()
	delete(s.searchIdx, id)
	s.searchGen++
	s.searchMu.Unlock()
}

// Reads never take the lock: writeAtomic replaces files by rename, so a reader
// always sees either the old or the new complete file. Holding the write lock
// here used to block List/Get behind a slow 100 MB chat save.
func (s *Store) Get(id string) ([]byte, error) {
	p, err := s.chatPath(id)
	if err != nil {
		return nil, err
	}
	return os.ReadFile(p)
}

// GetWithVersion reads a chat and derives its ETag from the same open file
// descriptor so a concurrent save cannot pair a new body with an old version.
func (s *Store) GetWithVersion(id string) ([]byte, string, error) {
	p, err := s.chatPath(id)
	if err != nil {
		return nil, "", err
	}
	f, err := os.Open(p)
	if err != nil {
		return nil, "", err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return nil, "", err
	}
	b, err := io.ReadAll(f)
	if err != nil {
		return nil, "", err
	}
	return b, contentVersion(st, b), nil
}

func (s *Store) Put(id string, raw []byte) error {
	_, err := s.PutIf(id, raw, "")
	return err
}

// errChanged refuses a save that was based on an older copy of the chat.
var errChanged = errors.New("this chat was changed somewhere else")

// Version names the stored copy of a chat, "" if there is none. Every save
// changes it.
func (s *Store) Version(id string) string {
	p, err := s.chatPath(id)
	if err != nil {
		return ""
	}
	return fileVersion(p)
}

func contentVersion(st os.FileInfo, data []byte) string {
	sum := sha256.Sum256(data)
	return fmt.Sprintf(`"%x-%x-%x"`, st.ModTime().UnixNano(), st.Size(), sum[:8])
}

func fileVersion(path string) string {
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return ""
	}
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return ""
	}
	var sum [sha256.Size]byte
	h.Sum(sum[:0])
	return fmt.Sprintf(`"%x-%x-%x"`, st.ModTime().UnixNano(), st.Size(), sum[:8])
}

// PutIf stores a chat and returns its new version. With a base version it
// fails with errChanged unless that is still the stored one, so two browser
// tabs can't overwrite each other's messages.
func (s *Store) PutIf(id string, raw []byte, base string) (string, error) {
	p, err := s.chatPath(id)
	if err != nil {
		return "", err
	}
	var m ChatMeta
	if err := json.Unmarshal(raw, &m); err != nil || m.ID != id {
		return "", errInvalidChat
	}
	s.wmu.Lock()
	defer s.wmu.Unlock()
	if base != "" && fileVersion(p) != base {
		return "", errChanged
	}
	if err := writeAtomic(p, raw); err != nil {
		return "", err
	}
	st, err := os.Stat(p)
	if err != nil {
		s.forget(id)
		return "", nil
	}
	s.metaMu.Lock()
	if s.meta == nil {
		s.meta = map[string]cachedMeta{}
	}
	s.meta[id] = cachedMeta{size: st.Size(), mod: st.ModTime(), m: m, ok: true}
	s.metaMu.Unlock()
	s.forgetSearch(id)
	return contentVersion(st, raw), nil
}

func (s *Store) Delete(id string) error {
	p, err := s.chatPath(id)
	if err != nil {
		return err
	}
	s.wmu.Lock()
	defer s.wmu.Unlock()
	defer s.forget(id)
	err = os.Remove(p)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

// errSettingsDamaged means settings.json exists but is not JSON (a bad manual
// edit, usually).
var errSettingsDamaged = errors.New("settings.json is damaged (not valid JSON). Fix or delete the file in Guanaco's data folder, then reload")

// GetSettings returns the saved settings, or "{}" when none were saved yet. A
// file that can't be read or parsed is an error, not "{}": the page would take
// that for a first start and save the defaults over it.
func (s *Store) GetSettings() ([]byte, error) {
	b, err := os.ReadFile(filepath.Join(s.dir, "settings.json"))
	switch {
	case errors.Is(err, os.ErrNotExist):
		return []byte("{}"), nil
	case err != nil:
		return nil, fmt.Errorf("settings.json: %w", err)
	case !json.Valid(b):
		return nil, errSettingsDamaged
	}
	return b, nil
}

// Setting returns one value from the saved settings, or nil. The file is read
// again only once it has changed, by PutSettings or by hand.
func (s *Store) Setting(key string) json.RawMessage {
	s.setMu.Lock()
	defer s.setMu.Unlock()
	info, err := os.Stat(filepath.Join(s.dir, "settings.json"))
	if err != nil {
		return nil
	}
	c := &s.settings
	if c.m == nil || c.size != info.Size() || !c.mod.Equal(info.ModTime()) {
		*c = cachedSettings{}
		b, err := s.GetSettings()
		var m map[string]json.RawMessage
		if err != nil || json.Unmarshal(b, &m) != nil || m == nil {
			return nil
		}
		*c = cachedSettings{size: info.Size(), mod: info.ModTime(), m: m}
	}
	return c.m[key]
}

func (s *Store) forgetSettings() {
	s.setMu.Lock()
	s.settings = cachedSettings{}
	s.setMu.Unlock()
}

func isJSONObject(raw []byte) bool {
	var m map[string]json.RawMessage
	return json.Unmarshal(raw, &m) == nil && m != nil // null decodes to a nil map
}

func (s *Store) PutSettings(raw []byte) error {
	if !json.Valid(raw) {
		return errInvalidJSON
	}
	if !isJSONObject(raw) {
		return errSettingsShape
	}
	s.wmu.Lock()
	defer s.wmu.Unlock()
	if s.sanitizeSettings != nil {
		var err error
		raw, err = s.sanitizeSettings(raw)
		if err != nil {
			return err
		}
	}
	// Restoring a backup may replace a damaged file: keep a copy of it.
	path := filepath.Join(s.dir, "settings.json")
	switch old, err := os.ReadFile(path); {
	case err == nil && !json.Valid(old):
		if err := writeAtomic(path+".bak", old); err != nil {
			return fmt.Errorf("keeping a copy of the damaged settings.json: %w", err)
		}
	case err != nil && !errors.Is(err, os.ErrNotExist):
		return fmt.Errorf("settings.json: %w", err)
	}
	defer s.forgetSettings() // an edit of the same size within the clock's resolution
	return writeAtomic(path, raw)
}

// writeAtomic replaces path with data so that readers see either the old or
// the new complete file, never a partial one. The data is flushed to disk
// before the rename, so a crash or power cut can't leave an empty file behind.
func writeAtomic(path string, data []byte) error {
	// A unique temp file in the same directory: writers can't collide on a
	// shared name, and a stale or read-only leftover can't block a write.
	f, err := os.CreateTemp(filepath.Dir(path), filepath.Base(path)+".*.tmp")
	if err != nil {
		return err
	}
	tmp := f.Name()
	_, err = f.Write(data)
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = replaceFileHook(tmp, path)
	}
	if err != nil {
		os.Remove(tmp)
	}
	return err
}

// replaceFileHook is replaceFile; tests swap it to simulate a failing rename.
var replaceFileHook = replaceFile

// ChatSearchMatch describes one matched message within a chat.
type ChatSearchMatch struct {
	MessageID string `json:"message_id"`
	Role      string `json:"role"`
	Snippet   string `json:"snippet"`
	InCode    bool   `json:"in_code,omitempty"`
}

// ChatSearchResult is a chat matching a full-text search query.
type ChatSearchResult struct {
	ChatMeta
	TitleMatch bool              `json:"title_match,omitempty"`
	MessageID  string            `json:"message_id,omitempty"`
	Snippet    string            `json:"snippet,omitempty"`
	InCode     bool              `json:"in_code,omitempty"`
	Matches    []ChatSearchMatch `json:"matches,omitempty"`
	MatchCount int               `json:"match_count"`
}

type indexedMsg struct {
	id      string
	role    string
	content string
	lower   string
}

type indexedChat struct {
	meta       ChatMeta
	titleLower string
	msgs       []indexedMsg
}

type cachedSearch struct {
	size int64
	mod  time.Time
	c    indexedChat
	ok   bool
}

type rawSearchChat struct {
	ChatMeta
	Messages []struct {
		ID       string `json:"id"`
		Role     string `json:"role"`
		Content  string `json:"content"`
		ImageGen *struct {
			Prompt string `json:"prompt"`
		} `json:"imageGen"`
		MusicGen *struct {
			Prompt string `json:"prompt"`
			Lyrics string `json:"lyrics"`
		} `json:"musicGen"`
		Attachments []struct {
			Kind string `json:"kind"`
			Name string `json:"name"`
		} `json:"attachments"`
		Cols []struct {
			Content string `json:"content"`
		} `json:"cols"`
	} `json:"messages"`
}

func parseIndexedChat(b []byte) (indexedChat, bool) {
	var rc rawSearchChat
	if json.Unmarshal(b, &rc) != nil || rc.ID == "" {
		return indexedChat{}, false
	}
	msgs := make([]indexedMsg, 0, len(rc.Messages))
	for _, m := range rc.Messages {
		content := m.Content
		if m.ImageGen != nil && strings.TrimSpace(m.ImageGen.Prompt) != "" && !strings.Contains(content, m.ImageGen.Prompt) {
			if content != "" {
				content += "\n" + m.ImageGen.Prompt
			} else {
				content = m.ImageGen.Prompt
			}
		}
		if m.MusicGen != nil {
			for _, extra := range []string{m.MusicGen.Prompt, m.MusicGen.Lyrics} {
				if strings.TrimSpace(extra) != "" && !strings.Contains(content, extra) {
					if content != "" {
						content += "\n" + extra
					} else {
						content = extra
					}
				}
			}
		}
		if content == "" && len(m.Attachments) > 0 {
			var names []string
			for _, at := range m.Attachments {
				if (at.Kind == "image" || at.Kind == "audio") && strings.TrimSpace(at.Name) != "" {
					names = append(names, at.Name)
				}
			}
			if len(names) > 0 {
				content = strings.Join(names, " ")
			}
		}
		for _, col := range m.Cols {
			if col.Content != "" && col.Content != m.Content {
				if content != "" {
					content += "\n" + col.Content
				} else {
					content = col.Content
				}
			}
		}
		if content == "" {
			continue
		}
		msgs = append(msgs, indexedMsg{
			id:      m.ID,
			role:    m.Role,
			content: content,
			lower:   strings.ToLower(content),
		})
	}
	return indexedChat{
		meta:       rc.ChatMeta,
		titleLower: strings.ToLower(rc.Title),
		msgs:       msgs,
	}, true
}

func (s *Store) refreshSearchIndex() ([]indexedChat, error) {
	chatsDir := filepath.Join(s.dir, "chats")
	entries, err := os.ReadDir(chatsDir)
	if err != nil {
		return nil, err
	}

	type miss struct {
		id   string
		name string
		size int64
		mod  time.Time
	}

	var misses []miss
	present := make(map[string]bool, len(entries))
	out := make([]indexedChat, 0, len(entries))

	s.searchMu.Lock()
	if s.searchIdx == nil {
		s.searchIdx = map[string]cachedSearch{}
	}
	gen := s.searchGen
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || !strings.HasSuffix(name, ".json") {
			continue
		}
		id := strings.TrimSuffix(name, ".json")
		info, err := e.Info()
		if err != nil {
			continue
		}
		present[id] = true
		c, hit := s.searchIdx[id]
		if hit && c.size == info.Size() && c.mod.Equal(info.ModTime()) {
			if c.ok {
				out = append(out, c.c)
			}
			continue
		}
		misses = append(misses, miss{id: id, name: name, size: info.Size(), mod: info.ModTime()})
	}
	for id := range s.searchIdx {
		if !present[id] {
			delete(s.searchIdx, id)
		}
	}
	s.searchMu.Unlock()

	if len(misses) == 0 {
		return out, nil
	}

	type parsedMiss struct {
		id    string
		entry cachedSearch
	}
	parsed := make([]parsedMiss, 0, len(misses))
	for _, m := range misses {
		b, err := os.ReadFile(filepath.Join(chatsDir, m.name))
		if err != nil {
			continue
		}
		ic, ok := parseIndexedChat(b)
		entry := cachedSearch{size: m.size, mod: m.mod, c: ic, ok: ok}
		parsed = append(parsed, parsedMiss{id: m.id, entry: entry})
		if ok {
			out = append(out, ic)
		}
	}

	s.searchMu.Lock()
	if s.searchGen == gen {
		for _, p := range parsed {
			s.searchIdx[p.id] = p.entry
		}
	}
	s.searchMu.Unlock()
	return out, nil
}

// Search performs a zero-dependency full-text search across chat titles,
// message text, and code blocks using the Store's cached index.
func (s *Store) Search(query string, limit int) ([]ChatSearchResult, error) {
	q := strings.TrimSpace(query)
	if q == "" {
		return []ChatSearchResult{}, nil
	}
	if limit <= 0 {
		limit = 50
	} else if limit > 200 {
		limit = 200
	}
	qLower := strings.ToLower(q)
	terms := uniqueTerms(qLower)
	if len(terms) == 0 {
		return []ChatSearchResult{}, nil
	}

	chats, err := s.refreshSearchIndex()
	if err != nil {
		return nil, err
	}

	const maxMatchesPerChat = 5
	type scoredResult struct {
		res   ChatSearchResult
		score int
	}
	var hits []scoredResult

	for _, ic := range chats {
		titleExact := strings.Contains(ic.titleLower, qLower)
		seen := make([]bool, len(terms))
		seenCount := 0
		titleHitCount := 0
		for ti, term := range terms {
			if strings.Contains(ic.titleLower, term) {
				seen[ti] = true
				seenCount++
				titleHitCount++
			}
		}
		titleAll := titleExact || titleHitCount == len(terms)

		type msgCandidate struct {
			msg      indexedMsg
			tier     int // 3 = exact phrase, 2 = all terms, 1 = partial terms
			termHits int
			posLower int
			matchLen int
		}
		var cands []msgCandidate
		bestMsgTier := 0

		for _, m := range ic.msgs {
			if idx := strings.Index(m.lower, qLower); idx >= 0 {
				for ti := range seen {
					if !seen[ti] {
						seen[ti] = true
						seenCount++
					}
				}
				cands = append(cands, msgCandidate{msg: m, tier: 3, termHits: len(terms), posLower: idx, matchLen: len(qLower)})
				if bestMsgTier < 3 {
					bestMsgTier = 3
				}
				continue
			}

			firstPos := -1
			firstLen := 0
			mHits := 0
			for ti, term := range terms {
				if p := strings.Index(m.lower, term); p >= 0 {
					mHits++
					if !seen[ti] {
						seen[ti] = true
						seenCount++
					}
					if firstPos < 0 || p < firstPos {
						firstPos = p
						firstLen = len(term)
					}
				}
			}
			if mHits == 0 {
				continue
			}
			tier := 1
			if mHits == len(terms) {
				tier = 2
			}
			if tier > bestMsgTier {
				bestMsgTier = tier
			}
			cands = append(cands, msgCandidate{msg: m, tier: tier, termHits: mHits, posLower: firstPos, matchLen: firstLen})
		}

		if seenCount < len(terms) {
			continue
		}

		// When full-match messages exist, only surface those; otherwise surface
		// partial-match messages (e.g. terms split across title and messages).
		minTier := 1
		if bestMsgTier >= 2 {
			minTier = 2
		}

		var filtered []msgCandidate
		for _, c := range cands {
			if c.tier >= minTier {
				filtered = append(filtered, c)
			}
		}
		sort.SliceStable(filtered, func(i, j int) bool {
			if filtered[i].tier != filtered[j].tier {
				return filtered[i].tier > filtered[j].tier
			}
			return filtered[i].termHits > filtered[j].termHits
		})

		matchCount := len(filtered)
		if len(filtered) > maxMatchesPerChat {
			filtered = filtered[:maxMatchesPerChat]
		}

		matches := make([]ChatSearchMatch, 0, len(filtered))
		for _, c := range filtered {
			pos := mapLowerPos(c.msg.content, c.msg.lower, c.posLower)
			inCode := isInCodeBlock(c.msg.content, pos)
			snippet := makeSnippet(c.msg.content, pos, c.matchLen, 128)
			matches = append(matches, ChatSearchMatch{
				MessageID: c.msg.id,
				Role:      c.msg.role,
				Snippet:   snippet,
				InCode:    inCode,
			})
		}

		score := 0
		if titleExact {
			score += 100
		} else if titleAll {
			score += 60
		} else if titleHitCount > 0 {
			score += 20
		}
		switch bestMsgTier {
		case 3:
			score += 50
		case 2:
			score += 30
		case 1:
			score += 10
		}

		res := ChatSearchResult{
			ChatMeta:   ic.meta,
			TitleMatch: titleHitCount > 0,
			Matches:    matches,
			MatchCount: matchCount,
		}
		if len(matches) > 0 {
			res.MessageID = matches[0].MessageID
			res.Snippet = matches[0].Snippet
			res.InCode = matches[0].InCode
		}
		hits = append(hits, scoredResult{res: res, score: score})
	}

	sort.Slice(hits, func(i, j int) bool {
		if hits[i].score != hits[j].score {
			return hits[i].score > hits[j].score
		}
		if hits[i].res.Updated != hits[j].res.Updated {
			return hits[i].res.Updated > hits[j].res.Updated
		}
		return hits[i].res.ID < hits[j].res.ID
	})

	if len(hits) > limit {
		hits = hits[:limit]
	}
	out := make([]ChatSearchResult, len(hits))
	for i, h := range hits {
		out[i] = h.res
	}
	return out, nil
}

func uniqueTerms(lower string) []string {
	fields := strings.Fields(lower)
	if len(fields) <= 1 {
		return fields
	}
	seen := make(map[string]struct{}, len(fields))
	out := make([]string, 0, len(fields))
	for _, f := range fields {
		if _, ok := seen[f]; !ok {
			seen[f] = struct{}{}
			out = append(out, f)
		}
	}
	return out
}

// mapLowerPos maps a byte offset in strings.ToLower(orig) back to a valid UTF-8
// byte offset in orig. Fast-paths the common case where lengths match.
func mapLowerPos(orig, lower string, posLower int) int {
	if posLower <= 0 {
		return 0
	}
	if len(orig) == len(lower) && posLower <= len(orig) && (posLower == len(orig) || utf8.RuneStart(orig[posLower])) {
		return posLower
	}
	wantRunes := utf8.RuneCountInString(lower[:min(posLower, len(lower))])
	n := 0
	for i := range orig {
		if n == wantRunes {
			return i
		}
		n++
	}
	return len(orig)
}

func fencePrefix(line string) (byte, int) {
	if len(line) < 3 {
		return 0, 0
	}
	ch := line[0]
	if ch != '`' && ch != '~' {
		return 0, 0
	}
	n := 0
	for n < len(line) && line[n] == ch {
		n++
	}
	if n < 3 {
		return 0, 0
	}
	return ch, n
}

func inInlineCode(line string, col int) bool {
	i := 0
	for i < len(line) {
		if line[i] != '`' {
			i++
			continue
		}
		ticks := 0
		for i+ticks < len(line) && line[i+ticks] == '`' {
			ticks++
		}
		openEnd := i + ticks
		// Find matching closing backtick run of exact length.
		closeStart := -1
		for j := openEnd; j < len(line); {
			if line[j] != '`' {
				j++
				continue
			}
			k := 0
			for j+k < len(line) && line[j+k] == '`' {
				k++
			}
			if k == ticks {
				closeStart = j
				break
			}
			j += k
		}
		if closeStart < 0 {
			i = openEnd
			continue
		}
		if col >= openEnd && col < closeStart {
			return true
		}
		i = closeStart + ticks
	}
	return false
}

// isInCodeBlock reports whether byte offset pos in s falls inside a Markdown
// fenced code block (``` or ~~~) or an inline code span (`...`).
func isInCodeBlock(s string, pos int) bool {
	if pos < 0 || pos > len(s) {
		return false
	}
	inFence := false
	var fenceChar byte
	fenceLen := 0
	lineStart := 0
	for i := 0; i < pos; i++ {
		if s[i] == '\n' {
			line := strings.TrimLeft(s[lineStart:i], " \t")
			if ch, n := fencePrefix(line); n >= 3 {
				if !inFence {
					inFence, fenceChar, fenceLen = true, ch, n
				} else if ch == fenceChar && n >= fenceLen && strings.TrimSpace(line[n:]) == "" {
					inFence = false
				}
			}
			lineStart = i + 1
		}
	}
	if inFence {
		return true
	}
	lineEnd := strings.IndexByte(s[pos:], '\n')
	if lineEnd < 0 {
		lineEnd = len(s)
	} else {
		lineEnd += pos
	}
	return inInlineCode(s[lineStart:lineEnd], pos-lineStart)
}

// makeSnippet returns a compact single-line excerpt around bytePos in content,
// collapsing whitespace and trimming cleanly on rune/word boundaries.
func makeSnippet(content string, bytePos, matchLen, maxRunes int) string {
	if bytePos < 0 {
		bytePos = 0
	}
	if bytePos > len(content) {
		bytePos = len(content)
	}
	// Slice a local byte window first so huge messages don't allocate a giant rune slice.
	const padBytes = 400
	winStart := max(0, bytePos-padBytes)
	for winStart > 0 && !utf8.RuneStart(content[winStart]) {
		winStart--
	}
	winEnd := min(len(content), bytePos+max(matchLen, 1)+padBytes)
	for winEnd < len(content) && !utf8.RuneStart(content[winEnd]) {
		winEnd++
	}

	raw := content[winStart:winEnd]
	relMatch := bytePos - winStart

	// Collapse whitespace runs to single spaces while tracking the match rune index.
	var runes []rune
	matchRune := -1
	inSpace := false
	for i, r := range raw {
		if matchRune < 0 && i >= relMatch {
			matchRune = len(runes)
		}
		if unicode.IsSpace(r) {
			if len(runes) > 0 && !inSpace {
				runes = append(runes, ' ')
				inSpace = true
			}
			continue
		}
		inSpace = false
		runes = append(runes, r)
	}
	for len(runes) > 0 && runes[len(runes)-1] == ' ' {
		runes = runes[:len(runes)-1]
	}
	if len(runes) == 0 {
		return ""
	}
	if matchRune < 0 || matchRune >= len(runes) {
		matchRune = 0
	}

	prefixCut := winStart > 0
	suffixCut := winEnd < len(content)

	if len(runes) > maxRunes {
		before := maxRunes / 3
		start := matchRune - before
		if start < 0 {
			start = 0
		}
		end := start + maxRunes
		if end > len(runes) {
			end = len(runes)
			start = max(0, end-maxRunes)
		}
		// Snap start forward to a space boundary if nearby and before the match.
		if start > 0 {
			for k := start; k < min(start+12, matchRune); k++ {
				if runes[k] == ' ' && k+1 <= matchRune {
					start = k + 1
					break
				}
			}
			prefixCut = true
		}
		// Snap end backward to a space boundary if nearby and after the match.
		if end < len(runes) {
			for k := end; k > max(end-12, matchRune+1); k-- {
				if runes[k-1] == ' ' {
					end = k - 1
					break
				}
			}
			suffixCut = true
		}
		runes = runes[start:end]
	}

	out := strings.TrimSpace(string(runes))
	if prefixCut {
		out = "…" + out
	}
	if suffixCut {
		out = out + "…"
	}
	return out
}
