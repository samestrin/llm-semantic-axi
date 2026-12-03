package quality

import (
	"encoding/json"
	"fmt"
	"math"
	"path/filepath"
	"sort"
	"strings"

	"github.com/samestrin/llm-semantic-axi/v2/internal/semantic"
)

// Depth is how far down a ranking the scorer reads: every metric is cut at
// rank 10, the `--top 10` the runner searches with.
const Depth = 10

// Hit is one ranked search result, named the way a Label names a chunk.
type Hit struct {
	File   string `json:"file"`
	Symbol string `json:"symbol"`
	Line   int    `json:"line"`
}

// Metrics are the four scores, each 0 to 1. A label of either grade counts as
// relevant for recall and MRR; nDCG weighs it by its grade. Queries is how
// many rows the scores are the mean of.
type Metrics struct {
	Recall5  float64 `json:"recall_at_5"`
	Recall10 float64 `json:"recall_at_10"`
	MRR      float64 `json:"mrr"`
	NDCG10   float64 `json:"ndcg_at_10"`
	Queries  int     `json:"queries"`
}

// RowScore is one row's scores. Unlabelled lists the hits in the top Depth
// that match no label: reported for a person to read, not scored.
type RowScore struct {
	ID   string `json:"id"`
	Kind string `json:"kind"`
	Metrics
	Unlabelled []Hit `json:"unlabelled"`
}

// Report is a scored query set: the mean over every row, the mean over each
// kind's rows, each row, and how many unlabelled hits there were in all.
type Report struct {
	Overall    Metrics            `json:"overall"`
	ByKind     map[string]Metrics `json:"by_kind"`
	Rows       []RowScore         `json:"rows"`
	Unlabelled int                `json:"unlabelled"`
}

// ScoreRow scores one row on its ranking. A multi-query row is scored as one
// query, on the single blended ranking multisearch returns for it. A chunk the
// ranking lists twice counts at its first rank only.
func ScoreRow(r Row, ranking []Hit) RowScore {
	grade := map[Hit]int{}
	for _, l := range r.Labels {
		grade[Hit{File: l.File, Symbol: l.Symbol, Line: l.Line}] = l.Grade
	}
	out := RowScore{ID: r.ID, Kind: r.Kind, Metrics: Metrics{Queries: 1}, Unlabelled: []Hit{}}
	if len(ranking) > Depth {
		ranking = ranking[:Depth]
	}
	seen := map[Hit]bool{}
	found5, found10 := 0, 0
	dcg := 0.0
	for i, h := range ranking {
		rank := i + 1
		g, labelled := grade[h]
		if !labelled {
			out.Unlabelled = append(out.Unlabelled, h)
			continue
		}
		if seen[h] {
			continue
		}
		seen[h] = true
		found10++
		if rank <= 5 {
			found5++
		}
		if out.MRR == 0 {
			out.MRR = 1 / float64(rank)
		}
		dcg += float64(g) / math.Log2(float64(rank+1))
	}
	n := float64(len(r.Labels))
	out.Recall5 = float64(found5) / n
	out.Recall10 = float64(found10) / n
	if idcg := idealDCG(r.Labels); idcg > 0 {
		out.NDCG10 = dcg / idcg
	}
	return out
}

// idealDCG is the DCG of the best possible ranking: the labels by grade,
// highest first, cut at Depth.
func idealDCG(labels []Label) float64 {
	grades := make([]int, len(labels))
	for i, l := range labels {
		grades[i] = l.Grade
	}
	sort.Sort(sort.Reverse(sort.IntSlice(grades)))
	if len(grades) > Depth {
		grades = grades[:Depth]
	}
	sum := 0.0
	for i, g := range grades {
		sum += float64(g) / math.Log2(float64(i+2))
	}
	return sum
}

// Score scores every row of set on its ranking in rankings, keyed by row id.
// A row with no ranking, or a ranking for an id the set does not have, is an
// error: the numbers would describe a set that was not the one searched. An
// empty ranking is a search that ran and found nothing, and scores 0.
func Score(set *QuerySet, rankings map[string][]Hit) (*Report, error) {
	if len(set.Queries) == 0 {
		return nil, fmt.Errorf("no queries to score")
	}
	ids := map[string]bool{}
	for _, r := range set.Queries {
		ids[r.ID] = true
		if _, ok := rankings[r.ID]; !ok {
			return nil, fmt.Errorf("row %s has no ranking", r.ID)
		}
	}
	for id := range rankings {
		if !ids[id] {
			return nil, fmt.Errorf("ranking %s names no row in the set", id)
		}
	}
	rep := &Report{ByKind: map[string]Metrics{}}
	for _, r := range set.Queries {
		s := ScoreRow(r, rankings[r.ID])
		rep.Rows = append(rep.Rows, s)
		rep.Unlabelled += len(s.Unlabelled)
		rep.Overall = add(rep.Overall, s.Metrics)
		rep.ByKind[r.Kind] = add(rep.ByKind[r.Kind], s.Metrics)
	}
	rep.Overall = mean(rep.Overall)
	for k, m := range rep.ByKind {
		rep.ByKind[k] = mean(m)
	}
	return rep, nil
}

func add(a, b Metrics) Metrics {
	return Metrics{
		Recall5:  a.Recall5 + b.Recall5,
		Recall10: a.Recall10 + b.Recall10,
		MRR:      a.MRR + b.MRR,
		NDCG10:   a.NDCG10 + b.NDCG10,
		Queries:  a.Queries + b.Queries,
	}
}

func mean(sum Metrics) Metrics {
	n := float64(sum.Queries)
	return Metrics{
		Recall5:  sum.Recall5 / n,
		Recall10: sum.Recall10 / n,
		MRR:      sum.MRR / n,
		NDCG10:   sum.NDCG10 / n,
		Queries:  sum.Queries,
	}
}

// ParseSearchJSON reads the ranking `search --json` prints: a bare array of
// results, or null when nothing matched. Chunk paths are made relative to the
// corpus root; a hit outside it is an error.
func ParseSearchJSON(data []byte, root string) ([]Hit, error) {
	var results []semantic.SearchResult
	if err := json.Unmarshal(data, &results); err != nil {
		return nil, fmt.Errorf("search --json: %w", err)
	}
	return hits(results, root)
}

// ParseMultisearchJSON reads the blended ranking `multisearch --json` prints.
// A grouped format, or a total with no blended list, is an error rather than
// an empty ranking: results exist and would score as none found.
func ParseMultisearchJSON(data []byte, root string) ([]Hit, error) {
	var res semantic.MultisearchResult
	if err := json.Unmarshal(data, &res); err != nil {
		return nil, fmt.Errorf("multisearch --json: %w", err)
	}
	if res.Format != "" && res.Format != semantic.OutputBlended {
		return nil, fmt.Errorf("multisearch --json: format %q, want %q", res.Format, semantic.OutputBlended)
	}
	if len(res.Results) != res.TotalResults {
		return nil, fmt.Errorf("multisearch --json: total_results %d but %d blended results", res.TotalResults, len(res.Results))
	}
	results := make([]semantic.SearchResult, len(res.Results))
	for i, r := range res.Results {
		results[i] = r.SearchResult
	}
	return hits(results, root)
}

func hits(results []semantic.SearchResult, root string) ([]Hit, error) {
	out := make([]Hit, 0, len(results))
	for _, r := range results {
		rel, err := filepath.Rel(root, r.Chunk.FilePath)
		if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return nil, fmt.Errorf("hit %s is outside the corpus %s", r.Chunk.FilePath, root)
		}
		out = append(out, Hit{File: filepath.ToSlash(rel), Symbol: r.Chunk.Name, Line: r.Chunk.StartLine})
	}
	return out, nil
}
