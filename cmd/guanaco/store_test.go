package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"
)

func TestStoreListGlobMetacharactersAndCache(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "data [1] {x}!")
	s, err := NewStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Put("aaaaaaaa", []byte(`{"id":"aaaaaaaa","title":"one","updated":1}`)); err != nil {
		t.Fatal(err)
	}
	if err := s.Put("bbbbbbbb", []byte(`{"id":"bbbbbbbb","title":"two","updated":2}`)); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(filepath.Join(dir, "chats", "cccccccc.json"), []byte("not json"), 0o600)
	list, err := s.List()
	if err != nil || len(list) != 2 || list[0].ID != "bbbbbbbb" {
		t.Fatalf("list = %+v err=%v", list, err)
	}
	// Changes and deletions show up in the next listing.
	s.Put("aaaaaaaa", []byte(`{"id":"aaaaaaaa","title":"renamed","updated":3}`))
	if list, _ = s.List(); list[0].Title != "renamed" {
		t.Fatalf("stale cache: %+v", list)
	}
	s.Delete("bbbbbbbb")
	if list, _ = s.List(); len(list) != 1 {
		t.Fatalf("deleted chat still listed: %+v", list)
	}
}

func TestWriteAtomicIgnoresStaleTempAndLeavesNone(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "f.json")
	blockPath(t, p+".tmp") // the old fixed temp name must no longer matter
	if err := writeAtomic(p, []byte("ok")); err != nil {
		t.Fatal(err)
	}
	old := replaceFileHook
	defer func() { replaceFileHook = old }()
	replaceFileHook = func(string, string) error { return os.ErrPermission }
	if err := writeAtomic(p, []byte("x")); err == nil {
		t.Fatal("expected failure")
	}
	es, _ := os.ReadDir(dir)
	for _, e := range es {
		if strings.HasSuffix(e.Name(), ".tmp") && !e.IsDir() {
			t.Errorf("temp file left behind: %s", e.Name())
		}
	}
}

func TestStoreSearchTitlesMessagesCodeBlocksAndCache(t *testing.T) {
	dir := t.TempDir()
	s, err := NewStore(dir)
	if err != nil {
		t.Fatal(err)
	}

	if err := s.Put("chat1", []byte(`{
		"id":"chat1","title":"Go Concurrency Notes","updated":100,"pinned":true,
		"messages":[
			{"id":"m1","role":"user","content":"How do I synchronize a cache?"},
			{"id":"m2","role":"assistant","content":"Use a mutex:\n`+"```"+`go\nfunc refreshCache(mu *sync.Mutex) {\n\tmu.Lock()\n\tdefer mu.Unlock()\n}\n`+"```"+`\nThat keeps concurrent reads safe."}
		]
	}`)); err != nil {
		t.Fatal(err)
	}

	if err := s.Put("chat2", []byte(`{
		"id":"chat2","title":"Database Tuning","updated":200,
		"messages":[
			{"id":"m10","role":"user","content":"Check index performance for café queries 日本語テスト with `+"`EXPLAIN ANALYZE`"+`."},
			{"id":"m11","role":"assistant","content":"Picked answer","cols":[
				{"id":"c1","content":"Picked answer"},
				{"id":"c2","content":"Unpicked column mentions wal_buffers tuning"}
			]}
		]
	}`)); err != nil {
		t.Fatal(err)
	}

	// Corrupt file must be ignored rather than failing search.
	os.WriteFile(filepath.Join(dir, "chats", "corrupt.json"), []byte("{bad"), 0o600)

	// Empty query returns empty slice.
	empty, err := s.Search("   ", 0)
	if err != nil || len(empty) != 0 {
		t.Fatalf("empty search: %+v err=%v", empty, err)
	}

	// Code block match sets InCode and returns matching message ID + snippet.
	hits, err := s.Search("refreshCache", 10)
	if err != nil || len(hits) != 1 {
		t.Fatalf("code search: %+v err=%v", hits, err)
	}
	if hits[0].ID != "chat1" || hits[0].MessageID != "m2" || !hits[0].InCode {
		t.Fatalf("unexpected code hit: %+v", hits[0])
	}
	if !strings.Contains(hits[0].Snippet, "refreshCache") || len(hits[0].Matches) != 1 {
		t.Fatalf("unexpected snippet/matches: %+v", hits[0])
	}

	// Inline code match + UTF-8 safety.
	hits, err = s.Search("EXPLAIN ANALYZE", 10)
	if err != nil || len(hits) != 1 || hits[0].MessageID != "m10" || !hits[0].InCode {
		t.Fatalf("inline code search: %+v err=%v", hits, err)
	}
	if !utf8.ValidString(hits[0].Snippet) {
		t.Fatalf("invalid UTF-8 snippet: %q", hits[0].Snippet)
	}

	// Multi-term query split across title and message body.
	hits, err = s.Search("concurrency synchronize", 10)
	if err != nil || len(hits) != 1 || hits[0].ID != "chat1" || !hits[0].TitleMatch || hits[0].MessageID != "m1" {
		t.Fatalf("cross title+msg search: %+v err=%v", hits, err)
	}

	// Compare unpicked column is searchable and maps to host message ID.
	hits, err = s.Search("wal_buffers", 10)
	if err != nil || len(hits) != 1 || hits[0].ID != "chat2" || hits[0].MessageID != "m11" {
		t.Fatalf("compare column search: %+v err=%v", hits, err)
	}

	// Index cache should now hold chat1 and chat2.
	s.searchMu.Lock()
	cachedN := len(s.searchIdx)
	s.searchMu.Unlock()
	if cachedN < 2 {
		t.Fatalf("expected searchIdx cached entries, got %d", cachedN)
	}

	// Put invalidates cache: updated content is immediately searchable, old content gone.
	if err := s.Put("chat1", []byte(`{
		"id":"chat1","title":"Go Concurrency Notes","updated":300,
		"messages":[{"id":"m3","role":"assistant","content":"Switched to atomic.Pointer for lock-free reads."}]
	}`)); err != nil {
		t.Fatal(err)
	}
	if hits, _ = s.Search("refreshCache", 10); len(hits) != 0 {
		t.Fatalf("stale cache returned removed text: %+v", hits)
	}
	if hits, _ = s.Search("atomic.Pointer", 10); len(hits) != 1 || hits[0].MessageID != "m3" {
		t.Fatalf("updated chat not found: %+v", hits)
	}

	// Delete removes chat from search results.
	if err := s.Delete("chat1"); err != nil {
		t.Fatal(err)
	}
	if hits, _ = s.Search("atomic.Pointer", 10); len(hits) != 0 {
		t.Fatalf("deleted chat still returned: %+v", hits)
	}
}
