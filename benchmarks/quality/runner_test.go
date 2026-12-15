package quality

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/samestrin/llm-semantic-axi/v2/benchmarks"
	"github.com/samestrin/llm-semantic-axi/v2/internal/semantic"
)

// recordingEmbedder captures the exact enriched strings the indexer sends.
type recordingEmbedder struct {
	embedder
	texts map[string]bool
}

func (e *recordingEmbedder) EmbedBatch(ctx context.Context, texts []string) ([][]float32, error) {
	for _, text := range texts {
		e.texts[text] = true
	}
	return e.embedder.EmbedBatch(ctx, texts)
}

func writeTestCache(t *testing.T, root string) string {
	t.Helper()
	recorder := &recordingEmbedder{
		embedder: embedder{benchmarks.HashEmbedder{Dims: 64}},
		texts:    map[string]bool{},
	}
	_, err := IndexWithEmbedder(context.Background(), root, filepath.Join(t.TempDir(), "record.db"), recorder)
	if err != nil {
		t.Fatal(err)
	}
	vectors := make(map[string][]float32, len(recorder.texts))
	for _, query := range []string{"How is a bearer token authenticated?", "RenderInvoice", "Authenticate"} {
		recorder.texts[query] = true
	}
	for text := range recorder.texts {
		v := recorder.h.Vector(text)
		vectors[text] = make([]float32, len(v))
		for i, x := range v {
			vectors[text][i] = float32(x)
		}
	}
	path := filepath.Join(t.TempDir(), "embeddings.cache")
	if err := SaveCache(path, "test-real-model", vectors); err != nil {
		t.Fatal(err)
	}
	return path
}

func writeRunnerCorpus(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	source := `package sample

// Authenticate validates a bearer token.
func Authenticate(token string) error { return nil }

// RenderInvoice formats an invoice for a customer.
func RenderInvoice(customer string) string { return customer }
`
	if err := os.WriteFile(filepath.Join(root, "sample.go"), []byte(source), 0o644); err != nil {
		t.Fatal(err)
	}
	return root
}

func writeRunnerQueries(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "queries.yaml")
	data := `queries:
  - id: auth
    kind: concept
    queries: [How is a bearer token authenticated?]
    labels: [{file: sample.go, symbol: Authenticate, line: 4, grade: 2}]
  - id: invoice
    kind: name
    queries: [RenderInvoice]
    labels: [{file: sample.go, symbol: RenderInvoice, line: 7, grade: 2}]
  - id: combined
    kind: name
    queries: [Authenticate, RenderInvoice]
    labels:
      - {file: sample.go, symbol: Authenticate, line: 4, grade: 2}
      - {file: sample.go, symbol: RenderInvoice, line: 7, grade: 1}
`
	if err := os.WriteFile(path, []byte(data), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

// Defends every quality mode against a cache miss becoming a synthesized vector
// or a silently empty report. The reranker call count also prevents the rerank
// mode from being just another hybrid run.
func TestRunModesUsesOnlyCachedEmbeddings(t *testing.T) {
	t.Setenv("LLM_SEMANTIC_RERANKER_API_URL", "")
	root := writeRunnerCorpus(t)
	cachePath := writeTestCache(t, root)
	var reranks atomic.Int32
	reranker := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reranks.Add(1)
		var req struct {
			Documents []string `json:"documents"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Error(err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		body := []byte(`{"results":[`)
		for i := range req.Documents {
			if i > 0 {
				body = append(body, ',')
			}
			body = fmt.Appendf(body, `{"index":%d,"relevance_score":%f}`, i, float64(i+1)/float64(len(req.Documents)))
		}
		body = append(body, `]}`...)
		if _, err := w.Write(body); err != nil {
			t.Error(err)
		}
	}))
	defer reranker.Close()

	reports, err := RunModes(context.Background(), RunConfig{
		CorpusRoot:     root,
		DBPath:         filepath.Join(t.TempDir(), "quality.db"),
		CachePath:      cachePath,
		QueriesPath:    writeRunnerQueries(t),
		RerankerAPIURL: reranker.URL,
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, mode := range []Mode{ModeDense, ModeLexical, ModeHybrid, ModeHybridRerank} {
		report := reports[mode]
		if report == nil || report.Overall.Queries != 3 || len(report.Rows) != 3 {
			t.Errorf("%s report = %+v, want three scored rows", mode, report)
		}
	}
	if reranks.Load() == 0 {
		t.Error("hybrid + reranker made no reranker request")
	}
	if reflect.DeepEqual(reports[ModeHybrid], reports[ModeHybridRerank]) {
		t.Error("reranker requests succeeded but left the scored ranking unchanged")
	}
}

// Defends the cache contract: an absent exact-input hash fails the run and
// names the missing key instead of substituting a hash or zero vector.
func TestRunModesFailsOnMissingCacheEntry(t *testing.T) {
	t.Setenv("LLM_SEMANTIC_RERANKER_API_URL", "")
	root := writeRunnerCorpus(t)
	cachePath := writeTestCache(t, root)
	cache, err := LoadCache(cachePath)
	if err != nil {
		t.Fatal(err)
	}
	for key := range cache.vectors {
		delete(cache.vectors, key)
		break
	}
	if err := cache.Save(cachePath); err != nil {
		t.Fatal(err)
	}
	_, err = RunModes(context.Background(), RunConfig{
		CorpusRoot:  root,
		DBPath:      filepath.Join(t.TempDir(), "quality.db"),
		CachePath:   cachePath,
		QueriesPath: writeRunnerQueries(t),
	})
	if err == nil || !strings.Contains(err.Error(), "missing embedding") {
		t.Fatalf("err = %v, want a missing embedding failure", err)
	}
}

// Defends against a wrong-root run reading as a bare cache miss: the indexer
// embeds each chunk's absolute path, so a corpus checked out anywhere but the
// generation root misses every key. The failure must name both roots.
func TestRunModesAtADifferentRootNamesBothRoots(t *testing.T) {
	t.Setenv("LLM_SEMANTIC_RERANKER_API_URL", "")
	cachePath := writeTestCache(t, writeRunnerCorpus(t))
	otherRoot := writeRunnerCorpus(t)
	_, err := RunModes(context.Background(), RunConfig{
		CorpusRoot:  otherRoot,
		DBPath:      filepath.Join(t.TempDir(), "quality.db"),
		CachePath:   cachePath,
		QueriesPath: writeRunnerQueries(t),
	})
	if err == nil {
		t.Fatal("RunModes at a different root succeeded, want a missing embedding failure")
	}
	for _, want := range []string{"missing embedding", otherRoot, benchmarks.CheckoutDir} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("err = %v, want it to contain %q", err, want)
		}
	}
}

// loopbackOnlyTransport makes any non-loopback HTTP request fail the offline
// test rather than letting an accidentally configured hosted endpoint answer.
type loopbackOnlyTransport struct{ base http.RoundTripper }

func (t loopbackOnlyTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	host := r.URL.Hostname()
	if host != "127.0.0.1" && host != "localhost" && host != "::1" {
		return nil, fmt.Errorf("offline quality test attempted non-loopback request to %s", r.URL.Redacted())
	}
	return t.base.RoundTrip(r)
}

// Defends the committed real-model cache against drift from the corpus or query
// set. Every mode must score every labelled row without any non-loopback HTTP.
func TestCommittedCacheRunsEveryModeOffline(t *testing.T) {
	cache, err := LoadCache(CacheFile)
	if err != nil {
		t.Fatal(err)
	}
	if cache.Model != CacheModel || cache.Dimensions != CacheDimensions {
		t.Fatalf("cache model/dimensions = %s/%d, want %s/%d", cache.Model, cache.Dimensions, CacheModel, CacheDimensions)
	}
	if len(cache.vectors) < 3000 {
		t.Fatalf("cache holds %d vectors, want the complete corpus and queries", len(cache.vectors))
	}
	reports := committedRun(t).Modes
	set, err := LoadQueries(QueriesFile)
	if err != nil {
		t.Fatal(err)
	}
	for _, mode := range []Mode{ModeDense, ModeLexical, ModeHybrid, ModeHybridRerank} {
		if got := reports[mode].Overall.Queries; got != len(set.Queries) {
			t.Errorf("%s scored %d rows, want %d", mode, got, len(set.Queries))
		}
	}
}

var _ semantic.EmbedderInterface = (*recordingEmbedder)(nil)

// failingLexicalStorage is real sqlite storage whose FTS5 leg always errors.
type failingLexicalStorage struct{ *semantic.SQLiteStorage }

func (failingLexicalStorage) LexicalSearch(context.Context, string, semantic.LexicalSearchOptions) ([]semantic.SearchResult, error) {
	return nil, fmt.Errorf("fts5: syntax error near \",\"")
}

// TestHybridRowFailsWhenLexicalLegFails defends Epic 29 F1: a hybrid row whose
// lexical leg errored was scored on dense-only results, so the committed hybrid
// baseline was partly dense. A lexical failure must stop the run instead.
func TestHybridRowFailsWhenLexicalLegFails(t *testing.T) {
	root := t.TempDir()
	storage, err := semantic.NewSQLiteStorage(filepath.Join(t.TempDir(), "q.db"), 8)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := storage.Close(); err != nil {
			t.Error(err)
		}
	})
	emb := embedder{benchmarks.HashEmbedder{Dims: 8}}
	vec, _ := emb.Embed(context.Background(), "tree-sitter")
	if err := storage.Create(context.Background(), semantic.Chunk{ID: "a", FilePath: filepath.Join(root, "a.go"), Name: "A", Type: semantic.ChunkFunction, Content: "tree-sitter"}, vec); err != nil {
		t.Fatal(err)
	}
	broken := failingLexicalStorage{storage}
	searcher := semantic.NewSearcher(broken, emb)

	row := Row{ID: "q1", Queries: []string{"tree-sitter, high"}}
	hits, err := runRow(context.Background(), root, row, ModeHybrid, searcher, broken, nil)
	if err == nil || !strings.Contains(err.Error(), "fts5: syntax error") {
		t.Fatalf("runRow(hybrid) = %v, %v; want the lexical leg's error", hits, err)
	}
}
