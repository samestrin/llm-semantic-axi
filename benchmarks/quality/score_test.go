package quality

import (
	"encoding/json"
	"math"
	"strings"
	"testing"

	"github.com/samestrin/llm-semantic-axi/v2/internal/semantic"
)

const eps = 1e-6

func near(t *testing.T, what string, got, want float64) {
	t.Helper()
	if math.Abs(got-want) > eps {
		t.Errorf("%s = %.6f, want %.6f", what, got, want)
	}
}

func hit(name string, line int) Hit { return Hit{File: "x.go", Symbol: name, Line: line} }

func lbl(name string, line, grade int) Label {
	return Label{File: "x.go", Symbol: name, Line: line, Grade: grade}
}

// scoreFixture is four rows, one of each shape the scorer must get right:
//
//	a (concept) answer at rank 4, relevant at ranks 2 and 7, four unlabelled
//	b (name)    the one label at rank 1
//	c (doc)     a multi-query row whose ranking came back empty
//	d (name)    the one label at rank 11, past every cutoff
func scoreFixture() (*QuerySet, map[string][]Hit) {
	set := &QuerySet{Queries: []Row{
		{ID: "a", Kind: KindConcept, Queries: []string{"a"}, Labels: []Label{lbl("A1", 1, 2), lbl("A2", 2, 1), lbl("A3", 3, 1)}},
		{ID: "b", Kind: KindName, Queries: []string{"b"}, Labels: []Label{lbl("B1", 1, 2)}},
		{ID: "c", Kind: KindDoc, Queries: []string{"c1", "c2"}, Labels: []Label{lbl("C1", 1, 2), lbl("C2", 2, 2)}},
		{ID: "d", Kind: KindName, Queries: []string{"d"}, Labels: []Label{lbl("D1", 1, 2)}},
	}}
	var d []Hit
	for i := 1; i <= 10; i++ {
		d = append(d, hit("U", 100+i))
	}
	d = append(d, hit("D1", 1))
	return set, map[string][]Hit{
		"a": {hit("X", 1), hit("A2", 2), hit("Y", 1), hit("A1", 1), hit("Z", 1), hit("W", 1), hit("A3", 3)},
		"b": {hit("B1", 1)},
		"c": {},
		"d": d,
	}
}

// Defends each metric against a hand computation. Row a, by hand:
//
//	recall@5  = 2 of 3 labels in the top 5 (A2, A1)       = 0.666667
//	recall@10 = 3 of 3                                      = 1
//	MRR       = first labelled hit at rank 2               = 0.5
//	DCG@10    = 1/log2(3) + 2/log2(5) + 1/log2(8)           = 1.825616
//	IDCG@10   = 2/log2(2) + 1/log2(3) + 1/log2(4)           = 3.130930
//	nDCG@10   = 1.825616 / 3.130930                         = 0.583091
//
// Row d's only label sits at rank 11, so every metric is 0: the cutoffs hold.
func TestScoreRowHandComputed(t *testing.T) {
	set, rankings := scoreFixture()
	want := map[string]Metrics{
		"a": {Recall5: 2.0 / 3, Recall10: 1, MRR: 0.5, NDCG10: 0.5830907579},
		"b": {Recall5: 1, Recall10: 1, MRR: 1, NDCG10: 1},
		"c": {},
		"d": {},
	}
	for _, r := range set.Queries {
		got := ScoreRow(r, rankings[r.ID])
		w := want[r.ID]
		near(t, r.ID+" recall@5", got.Recall5, w.Recall5)
		near(t, r.ID+" recall@10", got.Recall10, w.Recall10)
		near(t, r.ID+" MRR", got.MRR, w.MRR)
		near(t, r.ID+" nDCG@10", got.NDCG10, w.NDCG10)
	}
}

// Defends the averages: overall is the mean over all four rows, and each kind
// the mean over its own rows, by hand:
//
//	overall recall@5  = (0.666667 + 1 + 0 + 0) / 4 = 0.416667
//	overall recall@10 = (1 + 1 + 0 + 0) / 4        = 0.5
//	overall MRR       = (0.5 + 1 + 0 + 0) / 4      = 0.375
//	overall nDCG@10   = (0.583091 + 1 + 0 + 0) / 4 = 0.395773
//	name (b, d)       = (1 + 0) / 2                = 0.5 on every metric
//
// The multi-query row c counts once, not once per query.
func TestScoreOverallAndPerKind(t *testing.T) {
	set, rankings := scoreFixture()
	rep, err := Score(set, rankings)
	if err != nil {
		t.Fatal(err)
	}
	if rep.Overall.Queries != 4 {
		t.Errorf("overall counts %d queries, want 4 (a multi-query row is one)", rep.Overall.Queries)
	}
	near(t, "overall recall@5", rep.Overall.Recall5, 0.4166666667)
	near(t, "overall recall@10", rep.Overall.Recall10, 0.5)
	near(t, "overall MRR", rep.Overall.MRR, 0.375)
	near(t, "overall nDCG@10", rep.Overall.NDCG10, 0.3957726895)

	name := rep.ByKind[KindName]
	if name.Queries != 2 {
		t.Errorf("name counts %d queries, want 2", name.Queries)
	}
	for what, v := range map[string]float64{"recall@5": name.Recall5, "recall@10": name.Recall10, "MRR": name.MRR, "nDCG@10": name.NDCG10} {
		near(t, "name "+what, v, 0.5)
	}
	concept := rep.ByKind[KindConcept]
	near(t, "concept nDCG@10", concept.NDCG10, 0.5830907579)
	near(t, "concept recall@5", concept.Recall5, 2.0/3)
	doc := rep.ByKind[KindDoc]
	if doc.Queries != 1 || doc.Recall10 != 0 {
		t.Errorf("doc = %+v, want one query scoring 0", doc)
	}
	if len(rep.Rows) != 4 {
		t.Errorf("report has %d rows, want 4", len(rep.Rows))
	}
}

// Defends "unlabelled results are reported, not scored": the hits in the top
// 10 that match no label are listed per row and counted, and they lower no
// metric (row a scores the same with or without them, above).
func TestScoreReportsUnlabelled(t *testing.T) {
	set, rankings := scoreFixture()
	rep, err := Score(set, rankings)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]int{}
	for _, r := range rep.Rows {
		got[r.ID] = len(r.Unlabelled)
	}
	want := map[string]int{"a": 4, "b": 0, "c": 0, "d": 10}
	for id, n := range want {
		if got[id] != n {
			t.Errorf("row %s reports %d unlabelled, want %d", id, got[id], n)
		}
	}
	if rep.Unlabelled != 14 {
		t.Errorf("report counts %d unlabelled, want 14", rep.Unlabelled)
	}

	// The same labelled hits with no unlabelled ones between them rank higher,
	// so compare at the same ranks: replacing X, Y, Z, W by other unlabelled
	// hits changes nothing.
	alt := []Hit{hit("P", 9), hit("A2", 2), hit("Q", 9), hit("A1", 1), hit("R", 9), hit("S", 9), hit("A3", 3)}
	if a, b := ScoreRow(set.Queries[0], rankings["a"]), ScoreRow(set.Queries[0], alt); a.Metrics != b.Metrics {
		t.Errorf("unlabelled hits changed the score: %+v vs %+v", a.Metrics, b.Metrics)
	}
}

// Defends the match rule: a hit matches a label only on file, symbol and
// start line together. A hit one field off is unlabelled, not a match.
func TestScoreRowMatchesAllThreeFields(t *testing.T) {
	r := Row{ID: "m", Kind: KindName, Queries: []string{"m"}, Labels: []Label{lbl("M", 5, 2)}}
	for _, h := range []Hit{
		{File: "y.go", Symbol: "M", Line: 5},
		{File: "x.go", Symbol: "N", Line: 5},
		{File: "x.go", Symbol: "M", Line: 6},
	} {
		got := ScoreRow(r, []Hit{h})
		if got.Recall10 != 0 || len(got.Unlabelled) != 1 {
			t.Errorf("hit %+v: recall@10 %v, %d unlabelled; want a miss", h, got.Recall10, len(got.Unlabelled))
		}
	}
}

// Defends against a ranking that lists one chunk twice scoring it twice:
// nDCG would pass 1 and recall would count a label twice.
func TestScoreRowCountsARepeatedHitOnce(t *testing.T) {
	r := Row{ID: "r", Kind: KindName, Queries: []string{"r"}, Labels: []Label{lbl("R1", 1, 2), lbl("R2", 2, 1)}}
	got := ScoreRow(r, []Hit{hit("R1", 1), hit("R1", 1)})
	near(t, "recall@10", got.Recall10, 0.5)
	// DCG = 2/log2(2) = 2; IDCG = 2 + 1/log2(3) = 2.630930; nDCG = 0.760190
	near(t, "nDCG@10", got.NDCG10, 2/(2+1/math.Log2(3)))
}

// Defends against a scored run that silently left a row out, or scored a
// ranking under an id the set does not have: either would report numbers for
// a set that was not the one searched.
func TestScoreRejectsMissingAndUnknownRankings(t *testing.T) {
	set, rankings := scoreFixture()
	delete(rankings, "b")
	if _, err := Score(set, rankings); err == nil || !strings.Contains(err.Error(), "b") {
		t.Errorf("missing ranking: err = %v, want one naming row b", err)
	}
	set, rankings = scoreFixture()
	rankings["nope"] = nil
	if _, err := Score(set, rankings); err == nil || !strings.Contains(err.Error(), "nope") {
		t.Errorf("unknown ranking: err = %v, want one naming nope", err)
	}
	if _, err := Score(&QuerySet{}, map[string][]Hit{}); err == nil {
		t.Error("empty set scored without error")
	}
}

// Defends parsing the real `search --json` shape: a bare array of results
// whose chunk paths are absolute under the corpus root. Built by marshalling
// semantic.SearchResult, so a renamed JSON key breaks this test.
func TestParseSearchJSON(t *testing.T) {
	data, err := json.Marshal([]semantic.SearchResult{
		{Chunk: semantic.Chunk{FilePath: "/corpus/internal/a.go", Name: "A", StartLine: 3}, Score: 0.9},
		{Chunk: semantic.Chunk{FilePath: "/corpus/README.md", Name: "Intro", StartLine: 1}, Score: 0.5},
	})
	if err != nil {
		t.Fatal(err)
	}
	got, err := ParseSearchJSON(data, "/corpus")
	if err != nil {
		t.Fatal(err)
	}
	want := []Hit{{File: "internal/a.go", Symbol: "A", Line: 3}, {File: "README.md", Symbol: "Intro", Line: 1}}
	if len(got) != 2 || got[0] != want[0] || got[1] != want[1] {
		t.Errorf("got %+v, want %+v", got, want)
	}

	// A search that matched nothing prints null or []: an empty ranking.
	for _, empty := range []string{"null", "[]"} {
		if got, err := ParseSearchJSON([]byte(empty), "/corpus"); err != nil || len(got) != 0 {
			t.Errorf("%s: got %v, %v; want an empty ranking", empty, got, err)
		}
	}
	if _, err := ParseSearchJSON([]byte("{"), "/corpus"); err == nil {
		t.Error("broken JSON parsed without error")
	}
	outside, _ := json.Marshal([]semantic.SearchResult{{Chunk: semantic.Chunk{FilePath: "/elsewhere/a.go", Name: "A", StartLine: 1}}})
	if _, err := ParseSearchJSON(outside, "/corpus"); err == nil {
		t.Error("a hit outside the corpus parsed without error")
	}
}

// Defends parsing the real `multisearch --json` blended shape, and refusing
// the shapes that would score as an empty ranking when results exist: a
// grouped format, or a total with no blended list.
func TestParseMultisearchJSON(t *testing.T) {
	res := semantic.MultisearchResult{
		Format:       semantic.OutputBlended,
		TotalQueries: 2,
		TotalResults: 2,
		Results: []semantic.EnhancedResult{
			{SearchResult: semantic.SearchResult{Chunk: semantic.Chunk{FilePath: "/corpus/b.go", Name: "B", StartLine: 7}}, BoostedScore: 0.95},
			{SearchResult: semantic.SearchResult{Chunk: semantic.Chunk{FilePath: "/corpus/a.go", Name: "A", StartLine: 2}}, BoostedScore: 0.8},
		},
	}
	data, err := json.Marshal(res)
	if err != nil {
		t.Fatal(err)
	}
	got, err := ParseMultisearchJSON(data, "/corpus")
	if err != nil {
		t.Fatal(err)
	}
	want := []Hit{{File: "b.go", Symbol: "B", Line: 7}, {File: "a.go", Symbol: "A", Line: 2}}
	if len(got) != 2 || got[0] != want[0] || got[1] != want[1] {
		t.Errorf("got %+v, want %+v (the blended order)", got, want)
	}

	empty, _ := json.Marshal(semantic.MultisearchResult{Format: semantic.OutputBlended, TotalQueries: 2})
	if got, err := ParseMultisearchJSON(empty, "/corpus"); err != nil || len(got) != 0 {
		t.Errorf("no results: got %v, %v; want an empty ranking", got, err)
	}

	grouped := res
	grouped.Format = semantic.OutputByQuery
	grouped.Results = nil
	grouped.ByQuery = map[string][]semantic.EnhancedResult{"q": res.Results}
	data, _ = json.Marshal(grouped)
	if _, err := ParseMultisearchJSON(data, "/corpus"); err == nil {
		t.Error("a by_query result parsed as a ranking")
	}

	lost := res
	lost.Format = ""
	lost.Results = nil
	data, _ = json.Marshal(lost)
	if _, err := ParseMultisearchJSON(data, "/corpus"); err == nil {
		t.Error("total_results 2 with no results parsed as an empty ranking")
	}
	if _, err := ParseMultisearchJSON([]byte("["), "/corpus"); err == nil {
		t.Error("broken JSON parsed without error")
	}
}

// Defends the ideal ranking's cutoff: with more labels than Depth, a ranking
// of the ten best is perfect on nDCG@10, though recall@10 cannot reach 1.
func TestScoreRowMoreLabelsThanDepth(t *testing.T) {
	r := Row{ID: "w", Kind: KindConcept, Queries: []string{"w"}}
	var ranking []Hit
	for i := 1; i <= 11; i++ {
		r.Labels = append(r.Labels, lbl("L", i, 1))
		if i <= 10 {
			ranking = append(ranking, hit("L", i))
		}
	}
	got := ScoreRow(r, ranking)
	near(t, "nDCG@10", got.NDCG10, 1)
	near(t, "recall@10", got.Recall10, 10.0/11)
}

// Defends the recall@5 cutoff at its edge: a label at rank 5 is in, one at
// rank 6 is out.
func TestScoreRowRecallAt5Edge(t *testing.T) {
	r := Row{ID: "e", Kind: KindName, Queries: []string{"e"}, Labels: []Label{lbl("E", 1, 2)}}
	pad := []Hit{hit("U", 1), hit("U", 2), hit("U", 3), hit("U", 4)}
	at5 := ScoreRow(r, append(append([]Hit{}, pad...), hit("E", 1)))
	at6 := ScoreRow(r, append(append([]Hit{}, pad...), hit("U", 5), hit("E", 1)))
	near(t, "recall@5 at rank 5", at5.Recall5, 1)
	near(t, "recall@5 at rank 6", at6.Recall5, 0)
	near(t, "recall@10 at rank 6", at6.Recall10, 1)
}
