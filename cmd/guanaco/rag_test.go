package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestBM25ScoringAndRanking(t *testing.T) {
	corpus := []ragCorpusItem{
		{docID: "d1", doc: "a.txt", idx: 0, chunk: ragChunk{Text: "the quick brown fox jumps over the lazy dog"}},
		{docID: "d1", doc: "a.txt", idx: 1, chunk: ragChunk{Text: "error code ERR_42_TIMEOUT occurred during socket reset and ERR_42_TIMEOUT retry"}},
		{docID: "d2", doc: "b.txt", idx: 0, chunk: ragChunk{Text: "the error message describes a normal timeout in the system"}},
	}

	got := scoreBM25(corpus, "ERR_42_TIMEOUT")
	if len(got) == 0 {
		t.Fatal("expected BM25 hits for ERR_42_TIMEOUT")
	}
	if got[0].idx != 1 {
		t.Fatalf("top BM25 hit idx = %d, want 1 (exact rare identifier)", got[0].idx)
	}
	if len(got) > 1 && got[0].score <= got[1].score {
		t.Fatalf("expected top score (%v) > second score (%v)", got[0].score, got[1].score)
	}

	// Non-matching query returns nil.
	if none := scoreBM25(corpus, "quantum entanglement"); len(none) != 0 {
		t.Fatalf("expected 0 hits for unrelated query, got %d", len(none))
	}
}

func TestHybridRRFCombinesBM25AndVector(t *testing.T) {
	// Local OpenAI-compatible mock embedder returning deterministic vectors.
	embSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/embeddings" {
			http.NotFound(w, r)
			return
		}
		var req struct {
			Input []string `json:"input"`
		}
		json.NewDecoder(r.Body).Decode(&req)
		type item struct {
			Embedding []float32 `json:"embedding"`
			Index     int       `json:"index"`
		}
		var data []item
		for i := range req.Input {
			// Query vector points along [1, 0, 0]
			data = append(data, item{Index: i, Embedding: []float32{1, 0, 0}})
		}
		json.NewEncoder(w).Encode(map[string]any{"data": data})
	}))
	defer embSrv.Close()

	dir := t.TempDir()
	creds, err := NewCredStore(dir, dir)
	if err != nil {
		t.Fatal(err)
	}
	reg, err := NewRegistry(dir, &OllamaRef{}, creds, false, false)
	if err != nil {
		t.Fatal(err)
	}
	provCfg, err := reg.Add(ProviderConfig{
		Name:    "LocalEmb",
		Kind:    "openai-compatible",
		BaseURL: embSrv.URL + "/v1",
		Enabled: true,
	})
	if err != nil {
		t.Fatal(err)
	}

	rag, err := newRagStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	app := &App{reg: reg, rag: rag}

	// Chunk 0: highest vector similarity (0.99), zero keyword overlap.
	// Chunk 1: strong vector similarity (0.85) AND exact BM25 keyword match -> should win via RRF!
	// Chunk 2: orthogonal vector (0.0), unrelated text -> should not appear.
	v0 := []float32{0.99, 0.14, 0}
	normalize(v0)
	v1 := []float32{0.85, 0.52, 0}
	normalize(v1)
	v2 := []float32{0, 0, 1}
	normalize(v2)

	doc := ragDoc{ID: "doc12345", Name: "guide.md", Provider: provCfg.ID, Model: "test-embed", Dim: 3, Chunks: 3, Enabled: true}
	if err := rag.Add(doc, []ragChunk{
		{Text: "general background prose without technical terms", Vec: v0},
		{Text: "configure reciprocal rank fusion for hybrid retrieval", Vec: v1},
		{Text: "recipes for sourdough bread and olive oil", Vec: v2},
	}); err != nil {
		t.Fatal(err)
	}

	hits, notes := app.ragSearch(context.Background(), "reciprocal rank fusion", 3, nil)
	if len(notes) != 0 {
		t.Fatalf("unexpected notes: %v", notes)
	}
	if len(hits) != 2 {
		t.Fatalf("got %d hits, want 2: %+v", len(hits), hits)
	}
	if hits[0].Idx != 1 {
		t.Fatalf("top hybrid hit idx = %d, want 1 (matches both BM25 and vector); hits=%+v", hits[0].Idx, hits)
	}
	if hits[0].Score <= hits[1].Score || hits[0].Score > 1.0 || hits[1].Score <= 0 {
		t.Fatalf("expected normalized RRF scores in (0, 1] descending, got %v then %v", hits[0].Score, hits[1].Score)
	}
}

func TestRagSearchKeywordOnlyFallback(t *testing.T) {
	t.Run("indexed without embedding model", func(t *testing.T) {
		rag, err := newRagStore(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		app := &App{rag: rag}

		// POST /api/rag/docs with empty model should succeed as keyword-only.
		w := serveRoutes(app, "POST", "/api/rag/docs", `{"name":"notes.txt","text":"Guanaco supports BM25 keyword fallback.\n\nUnrelated gardening paragraph."}`)
		if w.Code != http.StatusOK {
			t.Fatalf("POST /api/rag/docs keyword-only: status %d body %s", w.Code, w.Body.String())
		}
		var doc ragDoc
		if err := json.Unmarshal(w.Body.Bytes(), &doc); err != nil {
			t.Fatal(err)
		}
		if doc.Model != "" || doc.Dim != 0 {
			t.Fatalf("expected empty model and dim=0, got model=%q dim=%d", doc.Model, doc.Dim)
		}

		hits, notes := app.ragSearch(context.Background(), "BM25 keyword fallback", 5, nil)
		if len(notes) != 0 {
			t.Fatalf("unexpected notes: %v", notes)
		}
		if len(hits) != 1 || !strings.Contains(hits[0].Text, "BM25") {
			t.Fatalf("expected BM25 hit, got %+v", hits)
		}
	})

	t.Run("embedder unavailable falls back to BM25", func(t *testing.T) {
		// Point a local provider at a server that always fails embeddings.
		failSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Error(w, "model not loaded", http.StatusServiceUnavailable)
		}))
		defer failSrv.Close()

		dir := t.TempDir()
		creds, _ := NewCredStore(dir, dir)
		reg, _ := NewRegistry(dir, &OllamaRef{}, creds, false, false)
		provCfg, err := reg.Add(ProviderConfig{
			Name:    "DownLocal",
			Kind:    "openai-compatible",
			BaseURL: failSrv.URL + "/v1",
			Enabled: true,
		})
		if err != nil {
			t.Fatal(err)
		}
		rag, _ := newRagStore(t.TempDir())
		app := &App{reg: reg, rag: rag}

		doc := ragDoc{ID: "doc99999", Name: "ops.md", Provider: provCfg.ID, Model: "nomic-embed-text", Dim: 2, Chunks: 2, Enabled: true}
		if err := rag.Add(doc, []ragChunk{
			{Text: "restart the database failover controller safely", Vec: []float32{1, 0}},
			{Text: "weekly lunch menu for the office", Vec: []float32{0, 1}},
		}); err != nil {
			t.Fatal(err)
		}

		hits, _ := app.ragSearch(context.Background(), "database failover", 3, nil)
		if len(hits) != 1 || hits[0].Idx != 0 {
			t.Fatalf("expected keyword-only fallback hit idx 0, got %+v", hits)
		}
	})
}

func TestRagSearchDocIDsScoping(t *testing.T) {
	rag, err := newRagStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	app := &App{rag: rag}

	mustAdd := func(id, name, text string, enabled bool) {
		t.Helper()
		if err := rag.Add(ragDoc{ID: id, Name: name, Chunks: 1, Enabled: enabled}, []ragChunk{{Text: text}}); err != nil {
			t.Fatal(err)
		}
	}
	mustAdd("docAAAA1", "alpha.txt", "alpha protocol specification details", true)
	mustAdd("docBBBB2", "beta.txt", "beta protocol specification details", true)
	mustAdd("docCCCC3", "gamma.txt", "gamma protocol specification details", false)

	// 1. No doc_ids: uses globally enabled docs only (alpha + beta, not gamma).
	hits, _ := app.ragSearch(context.Background(), "protocol specification", 5, nil)
	if len(hits) != 2 {
		t.Fatalf("global search got %d hits, want 2: %+v", len(hits), hits)
	}
	for _, h := range hits {
		if h.DocID == "docCCCC3" {
			t.Fatalf("disabled doc should not appear in global search: %+v", hits)
		}
	}

	// 2. Scoped to alpha only: excludes globally enabled beta.
	hits, _ = app.ragSearch(context.Background(), "protocol specification", 5, []string{"docAAAA1"})
	if len(hits) != 1 || hits[0].DocID != "docAAAA1" {
		t.Fatalf("scoped alpha got %+v, want only docAAAA1", hits)
	}

	// 3. Scoped to globally disabled gamma: explicitly includes gamma.
	hits, _ = app.ragSearch(context.Background(), "protocol specification", 5, []string{"docCCCC3"})
	if len(hits) != 1 || hits[0].DocID != "docCCCC3" {
		t.Fatalf("scoped gamma got %+v, want only docCCCC3", hits)
	}

	// 4. Scoped to nonexistent ID: returns nothing.
	hits, _ = app.ragSearch(context.Background(), "protocol specification", 5, []string{"docZZZZ9"})
	if len(hits) != 0 {
		t.Fatalf("unknown doc_ids got %+v, want empty", hits)
	}
}

func TestEnrichWithRAGDocIDs(t *testing.T) {
	rag, err := newRagStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	app := &App{rag: rag}
	_ = rag.Add(ragDoc{ID: "doc11111", Name: "secret-a.txt", Chunks: 1, Enabled: true}, []ragChunk{{Text: "widget calibration factor is 42"}})
	_ = rag.Add(ragDoc{ID: "doc22222", Name: "secret-b.txt", Chunks: 1, Enabled: true}, []ragChunk{{Text: "widget calibration factor is 99"}})

	var events []map[string]any
	emit := func(v any) {
		if m, ok := v.(map[string]any); ok {
			events = append(events, m)
		}
	}

	localCfg := ProviderConfig{ID: "ollama", Name: "Ollama", Kind: "ollama", BaseURL: "http://127.0.0.1:11434"}
	msgs := []Message{{Role: "user", Content: "what is the widget calibration factor?"}}
	out := app.enrichWithRAG(context.Background(), emit, localCfg, &ragOpts{
		Enabled: true,
		K:       5,
		DocIDs:  []string{"doc22222"},
	}, msgs)

	if len(out) != 2 || out[0].Role != "system" {
		t.Fatalf("expected system RAG context inserted before user message, got %+v", out)
	}
	if !strings.Contains(out[0].Content, "factor is 99") || strings.Contains(out[0].Content, "factor is 42") {
		t.Fatalf("expected only scoped doc22222 in RAG context, got:\n%s", out[0].Content)
	}
}
