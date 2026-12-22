package main

import (
	"container/heap"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestWalkDirForPickedFiltersSizeAndType(t *testing.T) {
	dir := t.TempDir()
	mustWrite := func(rel string, data []byte) {
		t.Helper()
		p := filepath.Join(dir, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, data, 0o600); err != nil {
			t.Fatal(err)
		}
	}

	mustWrite("notes.md", []byte("# hello\n"))
	mustWrite("image.png", []byte{0x89, 'P', 'N', 'G', 0, 1, 2})
	mustWrite("doc.pdf", []byte("%PDF-1.4\n"))
	mustWrite("custom.zig", []byte("const std = @import(\"std\");\n"))
	mustWrite("archive.zip", []byte("PK\x03\x04binary"))
	mustWrite("mystery.dat", []byte{0x01, 0x02, 0x00, 0x03, 0x04})
	mustWrite(".env", []byte("SECRET=1\n"))
	mustWrite("node_modules/pkg/index.js", []byte("module.exports = 1;\n"))
	mustWrite("huge.txt", make([]byte, maxWalkTextSize+1))

	got := walkDirForPicked(dir)
	names := map[string]bool{}
	for _, f := range got {
		names[f.Name] = true
		if f.Token == "" {
			t.Errorf("expected non-empty token for %s", f.Name)
		}
	}

	for _, want := range []string{"notes.md", "image.png", "doc.pdf", "custom.zig"} {
		if !names[want] {
			t.Errorf("expected %s to be included, got %v", want, names)
		}
	}
	for _, skip := range []string{"archive.zip", "mystery.dat", ".env", "index.js", "huge.txt"} {
		if names[skip] {
			t.Errorf("expected %s to be filtered out, got %v", skip, names)
		}
	}
}

func TestStorePutIfUpdatesMetaInPlace(t *testing.T) {
	s, err := NewStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	raw := []byte(`{"id":"chat1","title":"Hello","model":"m1","created":1,"updated":10,"pinned":true}`)
	ver, err := s.PutIf("chat1", raw, "")
	if err != nil || ver == "" {
		t.Fatalf("PutIf failed: ver=%q err=%v", ver, err)
	}

	s.metaMu.Lock()
	c, ok := s.meta["chat1"]
	s.metaMu.Unlock()
	if !ok || !c.ok || c.m.Title != "Hello" || !c.m.Pinned || c.m.Updated != 10 {
		t.Fatalf("expected s.meta[chat1] populated in-place, got ok=%v cached=%+v", ok, c)
	}

	// Subsequent List should hit the cached metadata without needing to re-parse.
	list, err := s.List()
	if err != nil || len(list) != 1 || list[0].Title != "Hello" {
		t.Fatalf("List() = %+v, err=%v", list, err)
	}
}

func TestCacheTTLEviction(t *testing.T) {
	now := time.Now()
	hostLocalCache.Store("expired.example", hostLocalEntry{local: false, until: now.Add(-time.Second)})
	hostLocalCache.Store("fresh.example", hostLocalEntry{local: true, until: now.Add(time.Minute)})
	pruneHostLocalCache(now)
	if _, ok := hostLocalCache.Load("expired.example"); ok {
		t.Error("expected expired.example to be evicted from hostLocalCache")
	}
	if _, ok := hostLocalCache.Load("fresh.example"); !ok {
		t.Error("expected fresh.example to remain in hostLocalCache")
	}
	hostLocalCache.Delete("fresh.example")

	llamaCtxCache.Store("root\x00expired", llamaCtxEntry{n: 4096, until: now.Add(-time.Second)})
	llamaCtxCache.Store("root\x00fresh", llamaCtxEntry{n: 8192, until: now.Add(time.Minute)})
	pruneLlamaCtxCache(now)
	if _, ok := llamaCtxCache.Load("root\x00expired"); ok {
		t.Error("expected expired entry to be evicted from llamaCtxCache")
	}
	if _, ok := llamaCtxCache.Load("root\x00fresh"); !ok {
		t.Error("expected fresh entry to remain in llamaCtxCache")
	}
	llamaCtxCache.Delete("root\x00fresh")
}

func TestRagHitHeapTopK(t *testing.T) {
	scores := []float32{0.1, 0.9, 0.4, 0.95, 0.2, 0.75, 0.85, 0.3}
	const k = 3
	top := make(ragHitHeap, 0, k)
	for i, sc := range scores {
		h := ragHit{DocID: "d", Idx: i, Score: sc}
		if len(top) < k {
			heap.Push(&top, h)
		} else if sc > top[0].Score {
			top[0] = h
			heap.Fix(&top, 0)
		}
	}
	got := make([]ragHit, len(top))
	for i := len(top) - 1; i >= 0; i-- {
		got[i] = heap.Pop(&top).(ragHit)
	}
	want := []float32{0.95, 0.9, 0.85}
	if len(got) != len(want) {
		t.Fatalf("got %d hits, want %d", len(got), len(want))
	}
	for i := range want {
		if got[i].Score != want[i] {
			t.Errorf("got[%d].Score = %v, want %v", i, got[i].Score, want[i])
		}
	}
}
