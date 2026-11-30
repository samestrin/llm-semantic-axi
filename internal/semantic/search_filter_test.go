package semantic

import (
	"context"
	"testing"
)

// TestFilterByThreshold defends the shared rerank-threshold filter (debt row
// bee8404ef1b1448e): the block used to be copy-pasted in SearchWithStatus and
// PrefilterSearchWithStatus, where the two copies could drift. The helper must
// keep every result at or above the cutoff, drop the rest, and preserve the
// input order — a fallback that reorders or drops a valid hit misleads the caller.
func TestFilterByThreshold(t *testing.T) {
	cases := []struct {
		name      string
		scores    []float32
		threshold float32
		want      []float32
	}{
		{
			name:      "mixed scores keep only those at or above the cutoff, in order",
			scores:    []float32{0.9, 0.2, 0.7, 0.4},
			threshold: 0.5,
			want:      []float32{0.9, 0.7},
		},
		{
			name:      "score equal to the threshold is kept",
			scores:    []float32{0.5, 0.4999, 0.5001},
			threshold: 0.5,
			want:      []float32{0.5, 0.5001},
		},
		{
			name:      "all below the threshold yields empty",
			scores:    []float32{0.1, 0.2, 0.3},
			threshold: 0.99,
			want:      nil,
		},
		{
			name:      "all above the threshold keeps everything in order",
			scores:    []float32{0.9, 0.8, 0.7},
			threshold: 0.5,
			want:      []float32{0.9, 0.8, 0.7},
		},
		{
			name:      "zero threshold keeps non-negative scores",
			scores:    []float32{0, 0.3, 0.9},
			threshold: 0,
			want:      []float32{0, 0.3, 0.9},
		},
		{
			name:      "empty input yields empty",
			scores:    nil,
			threshold: 0.5,
			want:      nil,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			results := make([]SearchResult, len(tc.scores))
			for i, s := range tc.scores {
				results[i] = SearchResult{Chunk: Chunk{ID: string(rune('a' + i))}, Score: s}
			}

			got := filterByThreshold(results, tc.threshold)

			if len(got) != len(tc.want) {
				t.Fatalf("filterByThreshold kept %d results, want %d (scores %v, threshold %v)",
					len(got), len(tc.want), tc.scores, tc.threshold)
			}
			for i, wantScore := range tc.want {
				if got[i].Score != wantScore {
					t.Errorf("result[%d].Score = %v, want %v — order and scores must survive the filter",
						i, got[i].Score, wantScore)
				}
			}
		})
	}
}

// TestFilterByThreshold_NilInput defends the helper against a nil slice: the
// search paths can hold nil results, and the filter must not panic on them.
func TestFilterByThreshold_NilInput(t *testing.T) {
	got := filterByThreshold(nil, 0.5)
	if len(got) != 0 {
		t.Fatalf("filterByThreshold(nil) = %v, want empty", got)
	}
}

// TestSearch_RerankThresholdDropsLowScoringCandidates defends the rerank-threshold
// step in applyReranking, which now shares filterByThreshold with the fallback
// paths. The existing TestPrefilterSearch_AppliesReranking has a single candidate
// above the cutoff, so it cannot notice the filter being dropped; here two of the
// three reranked candidates score below RerankThreshold and must be removed.
func TestSearch_RerankThresholdDropsLowScoringCandidates(t *testing.T) {
	storage := prefilterFixture(t)
	embedder := &tableEmbedder{fallback: []float32{0.9, 0.5, 0.1, 0}}
	reranker := &stubReranker{scores: map[string]float32{
		"func Widget() { spinner() }": 0.9,
		"func Gadget() { lever() }":   0.2,
		"func Doodad() { crank() }":   0.4,
	}}
	searcher := NewSearcherWithReranker(storage, embedder, reranker)

	results, err := searcher.Search(context.Background(), "anything", SearchOptions{
		TopK: 3, Rerank: true, RerankThreshold: 0.5,
	})
	if err != nil {
		t.Fatalf("Search() error = %v", err)
	}
	if reranker.calls != 1 {
		t.Fatalf("reranker called %d times, want 1", reranker.calls)
	}
	if len(results) != 1 || results[0].Chunk.ID != "a" {
		t.Fatalf("got %d results, want only chunk a (b=0.2 and c=0.4 are below RerankThreshold 0.5)", len(results))
	}
	if results[0].Score != 0.9 {
		t.Errorf("score = %v, want the reranker score 0.9", results[0].Score)
	}
}
