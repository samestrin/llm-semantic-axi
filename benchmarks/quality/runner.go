package quality

import (
	"context"
	"fmt"
	"net/http/httptest"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/samestrin/llm-semantic-axi/v2/benchmarks"
	"github.com/samestrin/llm-semantic-axi/v2/internal/semantic"
)

// Mode is one search path measured by the quality benchmark.
type Mode string

const (
	ModeDense        Mode = "dense"
	ModeLexical      Mode = "lexical"
	ModeHybrid       Mode = "hybrid"
	ModeHybridRerank Mode = "hybrid_rerank"
)

// RunConfig identifies the pinned checkout and its offline inputs. A reranker
// URL enables ModeHybridRerank; the other three modes always run.
type RunConfig struct {
	CorpusRoot     string
	DBPath         string
	CachePath      string
	QueriesPath    string
	RerankerAPIURL string
}

// RunModes indexes the corpus through a loopback cache replay server, then
// scores every requested search mode over the same stored chunks.
func RunModes(ctx context.Context, cfg RunConfig) (_ map[Mode]*Report, err error) {
	cache, err := LoadCache(cfg.CachePath)
	if err != nil {
		return nil, fmt.Errorf("load embedding cache: %w", err)
	}
	queriesPath := cfg.QueriesPath
	if queriesPath == "" {
		queriesPath = QueriesFile
	}
	set, err := LoadQueries(queriesPath)
	if err != nil {
		return nil, err
	}
	server := httptest.NewServer(cache)
	defer server.Close()
	embedder, err := semantic.NewEmbedder(semantic.EmbedderConfig{
		APIURL:  server.URL,
		Model:   cache.Model,
		Timeout: 30 * time.Second,
	})
	if err != nil {
		return nil, err
	}
	if _, err := IndexWithEmbedder(ctx, cfg.CorpusRoot, cfg.DBPath, embedder); err != nil {
		// The cache records no root, but the indexer embeds each chunk's
		// absolute path, so a run anywhere but the generation root misses.
		if strings.Contains(err.Error(), "missing embedding for SHA-256") {
			return nil, fmt.Errorf("index quality corpus: %w (likely cause: corpus root %s is not the root the cache was generated from, %s by default; a stale cache gives the same error)", err, cfg.CorpusRoot, benchmarks.CheckoutDir)
		}
		return nil, fmt.Errorf("index quality corpus: %w", err)
	}
	storage, err := semantic.NewSQLiteStorage(cfg.DBPath, cache.Dimensions)
	if err != nil {
		return nil, err
	}
	defer func() {
		if closeErr := storage.Close(); err == nil && closeErr != nil {
			err = closeErr
		}
	}()
	lexical, ok := any(storage).(semantic.LexicalSearcher)
	if !ok {
		return nil, fmt.Errorf("quality storage does not implement LexicalSearcher")
	}
	searcher := semantic.NewSearcher(storage, embedder)

	var reranker semantic.RerankerInterface
	modes := []Mode{ModeDense, ModeLexical, ModeHybrid}
	if cfg.RerankerAPIURL == "" {
		cfg.RerankerAPIURL = EnvironmentRerankerURL()
	}
	if cfg.RerankerAPIURL != "" {
		rerankerCfg := semantic.DefaultRerankerConfig()
		rerankerCfg.APIURL = cfg.RerankerAPIURL
		rerankerCfg.MaxRetries = 0
		reranker, err = semantic.NewReranker(rerankerCfg)
		if err != nil {
			return nil, err
		}
		modes = append(modes, ModeHybridRerank)
	}
	reports := make(map[Mode]*Report, len(modes))
	for _, mode := range modes {
		rankings := make(map[string][]Hit, len(set.Queries))
		for _, row := range set.Queries {
			ranking, err := runRow(ctx, cfg.CorpusRoot, row, mode, searcher, lexical, reranker)
			if err != nil {
				return nil, fmt.Errorf("%s row %s: %w", mode, row.ID, err)
			}
			rankings[row.ID] = ranking
		}
		report, err := Score(set, rankings)
		if err != nil {
			return nil, err
		}
		reports[mode] = report
	}
	return reports, nil
}

func runRow(ctx context.Context, root string, row Row, mode Mode, searcher *semantic.Searcher, lexical semantic.LexicalSearcher, reranker semantic.RerankerInterface) ([]Hit, error) {
	if len(row.Queries) > 1 && mode == ModeDense {
		result, err := searcher.Multisearch(ctx, semantic.MultisearchOptions{Queries: row.Queries, TopK: Depth})
		if err != nil {
			return nil, err
		}
		results := make([]semantic.SearchResult, len(result.Results))
		for i, hit := range result.Results {
			results[i] = hit.SearchResult
		}
		return hits(results, root)
	}

	perQuery := make([][]semantic.SearchResult, len(row.Queries))
	for i, query := range row.Queries {
		var results []semantic.SearchResult
		var err error
		switch mode {
		case ModeDense:
			results, err = searcher.Search(ctx, query, semantic.SearchOptions{TopK: Depth})
		case ModeLexical:
			phrase := `"` + strings.ReplaceAll(query, `"`, `""`) + `"`
			results, err = lexical.LexicalSearch(ctx, phrase, semantic.LexicalSearchOptions{TopK: Depth})
		case ModeHybrid, ModeHybridRerank:
			topK := Depth
			if mode == ModeHybridRerank && reranker != nil {
				topK = 50
			}
			results, err = searcher.HybridSearch(ctx, query, semantic.HybridSearchOptions{SearchOptions: semantic.SearchOptions{TopK: topK}})
		default:
			return nil, fmt.Errorf("unknown quality mode %q", mode)
		}
		if err != nil {
			return nil, err
		}
		perQuery[i] = results
	}
	results := blendRankings(perQuery)
	if mode == ModeHybridRerank && reranker != nil && len(results) > 0 {
		documents := make([]string, len(results))
		for i := range results {
			documents[i] = results[i].Chunk.Content
		}
		scores, err := reranker.Rerank(ctx, strings.Join(row.Queries, "\n"), documents)
		if err != nil {
			return nil, fmt.Errorf("rerank: %w", err)
		}
		if len(scores) != len(results) {
			return nil, fmt.Errorf("reranker returned %d scores for %d documents", len(scores), len(results))
		}
		for i := range results {
			results[i].Score = scores[i]
		}
		sort.SliceStable(results, func(i, j int) bool { return results[i].Score > results[j].Score })
	}
	if len(results) > Depth {
		results = results[:Depth]
	}
	return hits(results, root)
}

// blendRankings applies multisearch's deduplication and multi-match boost to
// lexical and hybrid rankings, which the CLI's multisearch command cannot run.
func blendRankings(rankings [][]semantic.SearchResult) []semantic.SearchResult {
	type entry struct {
		result  semantic.SearchResult
		matches int
	}
	byID := map[string]*entry{}
	for _, ranking := range rankings {
		for _, result := range ranking {
			found, ok := byID[result.Chunk.ID]
			if !ok {
				copy := result
				byID[result.Chunk.ID] = &entry{result: copy, matches: 1}
				continue
			}
			found.matches++
			if result.Score > found.result.Score {
				found.result = result
			}
		}
	}
	results := make([]semantic.SearchResult, 0, len(byID))
	for _, found := range byID {
		found.result.Score = semantic.CalculateBoostedScore(found.result.Score, found.matches)
		results = append(results, found.result)
	}
	sort.Slice(results, func(i, j int) bool {
		if results[i].Score == results[j].Score {
			return results[i].Chunk.ID < results[j].Chunk.ID
		}
		return results[i].Score > results[j].Score
	})
	return results
}

// CacheModel is the real model whose vectors are committed for offline replay.
const CacheModel = "sentence-transformers/static-retrieval-mrl-en-v1"

// CacheDimensions is the fixed vector width CacheModel produces.
const CacheDimensions = 768

// EnvironmentRerankerURL reads the same opt-in variable as the CLI.
func EnvironmentRerankerURL() string { return os.Getenv("LLM_SEMANTIC_RERANKER_API_URL") }
