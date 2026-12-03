package quality

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
)

// Defends regeneration against caching raw chunk text but not the enriched text
// the indexer actually sends, or forgetting queries that are not corpus chunks.
func TestGenerateCacheRecordsCorpusAndQueryInputs(t *testing.T) {
	root := writeRunnerCorpus(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request struct {
			Input any `json:"input"`
		}
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Error(err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		n := 1
		if inputs, ok := request.Input.([]any); ok {
			n = len(inputs)
		}
		items := make([]map[string]any, n)
		for i := range items {
			items[i] = map[string]any{"object": "embedding", "index": i, "embedding": []float32{0.5, 0.5}}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"object": "list", "data": items, "model": "real-model"})
	}))
	defer server.Close()
	path := filepath.Join(t.TempDir(), "generated.cache")
	if err := GenerateCache(context.Background(), root, path, writeRunnerQueries(t), server.URL, "real-model"); err != nil {
		t.Fatal(err)
	}
	cache, err := LoadCache(path)
	if err != nil {
		t.Fatal(err)
	}
	if cache.Model != "real-model" || cache.Dimensions != 2 || len(cache.vectors) < 3 {
		t.Fatalf("generated cache = %s/%d with %d vectors", cache.Model, cache.Dimensions, len(cache.vectors))
	}
	for _, query := range []string{"How is a bearer token authenticated?", "RenderInvoice"} {
		if _, err := cache.vector(query); err != nil {
			t.Errorf("query %q: %v", query, err)
		}
	}
}
