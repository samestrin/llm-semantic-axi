package commands

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/samestrin/llm-semantic-axi/v2/internal/semantic"
	"github.com/samestrin/llm-semantic-axi/v2/internal/semantic/config"
	"github.com/spf13/cobra"
)

func searchCmd() *cobra.Command {
	var (
		topK             int
		threshold        float64
		typeFilter       string
		pathFilter       string
		jsonOutput       bool
		minOutput        bool
		full             bool
		hybrid           bool
		fusionK          int
		fusionAlpha      float64
		recencyBoost     bool
		recencyFactor    float64
		recencyDecay     float64
		profiles         []string // Multi-profile search
		rerank           bool     // Enable reranking (default: auto based on config)
		rerankCandidates int      // Number of candidates to fetch for reranking
		rerankThreshold  float64  // Minimum reranker score
		noRerank         bool     // Explicitly disable reranking
		prefilter        bool     // Enable lexical prefiltering
		prefilterTopK    int      // Number of lexical candidates for prefiltering
	)

	cmd := &cobra.Command{
		Use:   "search <query>",
		Short: "Search the semantic index",
		Long: `Search the semantic code index using natural language queries.
Returns ranked results based on semantic similarity.

With --hybrid, performs combined dense (vector) and lexical (FTS5) search
using Reciprocal Rank Fusion (RRF) for improved recall.

With --prefilter, uses lexical search (FTS5) to narrow down candidates before
vector search. This improves performance on large indexes by reducing the
vector search space. Unlike --hybrid which fuses results, --prefilter uses
lexical search purely as a filter.

With --profiles, searches across multiple collections (e.g., code,docs) and
merges results sorted by score. Each result includes its source profile.

RERANKING: When ` + rerankerAPIURLEnvVar + ` is set, reranking is enabled by
default. This uses a cross-encoder model to re-score results for improved
precision. Use --no-rerank to disable. Use --rerank-candidates to control
how many candidates are fetched before reranking (default: max(topK*5, 50)).`,
		Example: `  llm-semantic search "parse the config file"
  llm-semantic search "retry with backoff" --top 5 --path internal/
  llm-semantic search "session token expiry" --hybrid --profiles code,docs`,
		Args: cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			query := strings.Join(args, " ")

			// --fusion-k, --fusion-alpha, --recency-factor and --recency-decay
			// are range-checked in flagValueChecks, before this runs (exit 2).

			// Validate profile names
			for _, p := range profiles {
				if !config.IsValidProfile(p) {
					return fmt.Errorf("invalid profile: %s (valid: %s)", p, strings.Join(config.ValidProfiles(), ", "))
				}
			}

			// Validate rerank parameters
			if rerankThreshold < 0 || rerankThreshold > 1 {
				return fmt.Errorf("rerank-threshold must be between 0.0 and 1.0, got: %f", rerankThreshold)
			}
			if rerankCandidates < 0 {
				return fmt.Errorf("rerank-candidates must be non-negative, got: %d", rerankCandidates)
			}

			return runSearch(cmd.Context(), query, searchOpts{
				topK:             topK,
				threshold:        float32(threshold),
				typeFilter:       typeFilter,
				pathFilter:       pathFilter,
				jsonOutput:       jsonOutput,
				minOutput:        minOutput,
				full:             full,
				hybrid:           hybrid,
				fusionK:          fusionK,
				fusionAlpha:      fusionAlpha,
				recencyBoost:     recencyBoost,
				recencyFactor:    recencyFactor,
				recencyDecay:     recencyDecay,
				profiles:         profiles,
				rerank:           rerank,
				rerankCandidates: rerankCandidates,
				rerankThreshold:  float32(rerankThreshold),
				noRerank:         noRerank,
				prefilter:        prefilter,
				prefilterTopK:    prefilterTopK,
			})
		},
	}

	cmd.Flags().IntVarP(&topK, "top", "n", 10, "Number of results to return")
	cmd.Flags().Float64VarP(&threshold, "threshold", "t", 0.0, "Minimum similarity score (0.0-1.0)")
	cmd.Flags().StringVar(&typeFilter, "type", "", "Filter by chunk type (function, method, struct, interface)")
	cmd.Flags().StringVarP(&pathFilter, "path", "p", "", "Filter by path prefix")
	cmd.Flags().BoolVar(&jsonOutput, "json", false, "Output results as JSON")
	cmd.Flags().BoolVar(&minOutput, "min", false, "Minimal/token-optimized TOON or JSON payload")
	cmd.Flags().BoolVar(&full, "full", false, "Return every field and the whole content of each result")
	cmd.Flags().BoolVar(&hybrid, "hybrid", false, "Enable hybrid search (dense + lexical with RRF fusion)")
	cmd.Flags().IntVar(&fusionK, "fusion-k", 60, "RRF fusion k parameter (higher = smoother ranking)")
	cmd.Flags().Float64Var(&fusionAlpha, "fusion-alpha", 0.7, "Fusion weight: 1.0 = dense only, 0.0 = lexical only")
	cmd.Flags().BoolVar(&recencyBoost, "recency-boost", false, "Enable recency boost (recently modified files ranked higher)")
	cmd.Flags().Float64Var(&recencyFactor, "recency-factor", 0.5, "Recency boost factor (max boost = 1+factor)")
	cmd.Flags().Float64Var(&recencyDecay, "recency-decay", 7, "Recency half-life in days (higher = slower decay)")
	cmd.Flags().StringSliceVar(&profiles, "profiles", nil, "Profiles to search across (comma-separated, e.g., code,docs)")
	cmd.Flags().BoolVar(&rerank, "rerank", false, fmt.Sprintf("Enable reranking (auto-enabled when %s is set)", rerankerAPIURLEnvVar))
	cmd.Flags().IntVar(&rerankCandidates, "rerank-candidates", 0, "Number of candidates to fetch for reranking (default: max(topK*5, 50))")
	cmd.Flags().Float64Var(&rerankThreshold, "rerank-threshold", 0.0, "Minimum reranker score (0.0-1.0)")
	cmd.Flags().BoolVar(&noRerank, "no-rerank", false, "Disable reranking even when reranker is configured")
	cmd.Flags().BoolVar(&prefilter, "prefilter", false, "Enable lexical prefiltering (narrow candidates with FTS5 before vector search)")
	cmd.Flags().IntVar(&prefilterTopK, "prefilter-top", 0, "Number of lexical candidates for prefiltering (default: topK*10 or 100)")

	return cmd
}

type searchOpts struct {
	topK             int
	threshold        float32
	typeFilter       string
	pathFilter       string
	jsonOutput       bool
	minOutput        bool
	full             bool
	hybrid           bool
	fusionK          int
	fusionAlpha      float64
	recencyBoost     bool
	recencyFactor    float64
	recencyDecay     float64
	profiles         []string
	rerank           bool
	rerankCandidates int
	rerankThreshold  float32
	noRerank         bool
	prefilter        bool
	prefilterTopK    int
}

func runSearch(ctx context.Context, query string, opts searchOpts) error {
	// Initialize common search components
	components, cleanup, err := initSearchComponents(ctx, createStorage)
	if err != nil {
		return err
	}
	defer cleanup()

	// Create reranker if configured
	var reranker semantic.RerankerInterface
	if !opts.noRerank {
		reranker, err = createReranker()
		if err != nil {
			return fmt.Errorf("failed to create reranker: %w", err)
		}
	}

	// Create searcher (with or without reranker)
	var searcher *semantic.Searcher
	if reranker != nil {
		searcher = semantic.NewSearcherWithReranker(components.Storage, components.Embedder, reranker)
	} else {
		searcher = semantic.NewSearcher(components.Storage, components.Embedder)
	}

	// Determine if reranking should be enabled
	// Rerank is ON by default when reranker is available, unless --no-rerank is set
	enableRerank := reranker != nil && !opts.noRerank
	// Explicit --rerank flag can also enable it (though reranker must still be configured)
	if opts.rerank && reranker == nil {
		return fmt.Errorf("--rerank specified but no reranker configured (set %s)", rerankerAPIURLEnvVar)
	}

	// Perform search (hybrid or dense-only). rerankErr is a reranker that
	// failed: the results are its embedding-score fallback, and the answer
	// says so in every output mode.
	var results []semantic.SearchResult
	var rerankErr error
	searchOpts := semantic.SearchOptions{
		TopK:             opts.topK,
		Threshold:        opts.threshold,
		Type:             opts.typeFilter,
		PathFilter:       opts.pathFilter,
		Profiles:         opts.profiles,
		Rerank:           enableRerank,
		RerankCandidates: opts.rerankCandidates,
		RerankThreshold:  opts.rerankThreshold,
	}

	if opts.hybrid {
		results, err = searcher.HybridSearch(ctx, query, semantic.HybridSearchOptions{
			SearchOptions: searchOpts,
			FusionK:       opts.fusionK,
			FusionAlpha:   opts.fusionAlpha,
		})
	} else if opts.prefilter {
		results, rerankErr, err = searcher.PrefilterSearchWithStatus(ctx, query, semantic.PrefilterSearchOptions{
			SearchOptions: searchOpts,
			PrefilterTopK: opts.prefilterTopK,
		})
	} else {
		results, rerankErr, err = searcher.SearchWithStatus(ctx, query, searchOpts)
	}
	if err != nil {
		return fmt.Errorf("search failed: %w", err)
	}
	indexEmpty, err := zeroResultsIndexEmpty(ctx, components.Storage, len(results))
	if err != nil {
		return err
	}
	stale := indexStaleness(ctx, components.Storage)

	// Output results
	query = strings.TrimSpace(query)
	if opts.jsonOutput || opts.minOutput || GlobalAXIOutput {
		if GlobalAXIOutput {
			// --full restores the whole chunk. --min keeps its locator row but
			// drops relevance and preview, so it is never wider than the
			// default (EST-8171), matching refs --min.
			var rows any
			switch {
			case opts.full:
				rows = results
			case opts.minOutput:
				rows = axiSearchMinRows(results)
			default:
				rows = axiSearchRows(results)
			}
			payload := axiResultList(query, rows, len(results), resultHelp(len(results)))
			if len(results) == 0 {
				markZeroResults(payload, indexEmpty)
			}
			if rerankErr != nil {
				markRerankFailed(payload, rerankErr)
			}
			setAXIStaleness(payload, stale)
			return emitStdout(payload)
		}
		printRerankFailedLine(rerankErr, true)
		if err := printStalenessLine(stale, true); err != nil {
			return err
		}
		return outputJSON(results, opts.minOutput)
	}
	if indexEmpty {
		fmt.Println(emptyIndexMessage)
	} else if err := outputText(query, results); err != nil {
		return err
	}
	printRerankFailedLine(rerankErr, false)
	return printStalenessLine(stale, false)
}

// rerankFailedLine is the one line plain text and stderr print for a reranker
// that failed, with its error flattened onto that line.
func rerankFailedLine(rerankErr error) string {
	return fmt.Sprintf("reranker failed: %s; results are ranked by embedding score only.",
		strings.Join(strings.Fields(rerankErr.Error()), " "))
}

// printRerankFailedLine states a failed reranker beside the results: on stderr
// for --json, which stays a bare array (board decision 2026-10-31), on stdout
// for plain text. A reranker that succeeded, or never ran, prints nothing.
func printRerankFailedLine(rerankErr error, toStderr bool) {
	if rerankErr == nil {
		return
	}
	if toStderr {
		fmt.Fprintln(os.Stderr, rerankFailedLine(rerankErr))
		return
	}
	fmt.Println(rerankFailedLine(rerankErr))
}

// markRerankFailed gives a --axi answer whose reranker failed the
// reranker_failed status, over no_match, and puts the cause first in help[].
// The results are still returned: they are the embedding-score fallback.
func markRerankFailed(payload map[string]any, rerankErr error) {
	payload["status"] = "reranker_failed"
	help, _ := payload["help"].([]string)
	payload["help"] = append([]string{
		fmt.Sprintf("The reranker failed (%s), so results are ranked by embedding score only; check %s or pass `--no-rerank`",
			strings.Join(strings.Fields(rerankErr.Error()), " "), rerankerAPIURLEnvVar),
	}, help...)
}

// resultCount reads "1 result" or "N results".
func resultCount(n int) string {
	if n == 1 {
		return "1 result"
	}
	return fmt.Sprintf("%d results", n)
}

// noResultsFor is the zero-result sentence the search family shares, so that
// plain and --axi say the same thing.
func noResultsFor(query string) string {
	return fmt.Sprintf("No results found for %q", query)
}

// axiResultList wraps a result list for --axi with its total, and with a
// message when it is empty: a bare empty list reads as nothing at all, not as
// a search that ran and matched nothing. --json keeps its bare array (board
// decision, 2026-10-31), so this is --axi only.
func axiResultList(query string, rows any, total int, help []string) map[string]any {
	payload := map[string]any{
		"query":   query,
		"total":   total,
		"results": rows,
		"help":    help,
	}
	if total == 0 {
		// An empty list, not the null --json prints for a nil slice.
		payload["results"] = []any{}
		payload["message"] = noResultsFor(query) + "."
	}
	return payload
}

// resultHelp is the --axi next-step list for a search: where to go from a hit,
// or how to widen a search that matched nothing.
func resultHelp(total int) []string {
	if total == 0 {
		return []string{
			"Lower the cutoff with `--threshold 0` and drop `--type` or `--path` filters",
			"Try `--hybrid` to add lexical matching to the vector search",
			"Run `llm-semantic index-status` to confirm the index holds the files you expect",
		}
	}
	return []string{
		"Run `llm-semantic callers <name>` or `llm-semantic refs <name>` on a result to see its call sites (Go, JavaScript, TypeScript, Python, Rust, Java, C#, Kotlin, C, C++, PHP and Ruby)",
		"Narrow with `--path <prefix>` or `--type <kind>`, or raise `--top` for more results",
	}
}

// axiContentLimit is how many characters of a chunk's content --axi shows
// before cutting it with a size hint.
const axiContentLimit = 200

// axiCut cuts s at axiContentLimit characters and says how much was left out.
func axiCut(s string) string {
	runes := []rune(s)
	if len(runes) <= axiContentLimit {
		return s
	}
	return fmt.Sprintf("%s… (%d more chars, use --full for all)", string(runes[:axiContentLimit]), len(runes)-axiContentLimit)
}

// axiSearchRows is the default --axi row: location, name, score and a content
// excerpt. The rest of the chunk (id, hash, language, line range) is what
// --full is for. Content that is cut says how much was left out.
func axiSearchRows(results []semantic.SearchResult) []map[string]any {
	rows := make([]map[string]any, len(results))
	for i, r := range results {
		content := axiCut(r.Chunk.Content)
		rows[i] = map[string]any{
			"file":    fmt.Sprintf("%s:%d", r.Chunk.FilePath, r.Chunk.StartLine),
			"name":    r.Chunk.Name,
			"score":   r.Score,
			"content": content,
		}
	}
	return rows
}

// axiSearchMinRows is the TOON --min row: file, line, name and score. --json
// --min keeps searchRows' compact row with relevance and preview.
func axiSearchMinRows(results []semantic.SearchResult) []map[string]any {
	rows := make([]map[string]any, len(results))
	for i, r := range results {
		rows[i] = map[string]any{
			"file":  r.Chunk.FilePath,
			"line":  r.Chunk.StartLine,
			"name":  r.Chunk.Name,
			"score": r.Score,
		}
	}
	return rows
}

func outputJSON(results []semantic.SearchResult, minimal bool) error {
	return emitStdout(searchRows(results, minimal))
}

// searchRows is the result list --json, --min and --axi print.
func searchRows(results []semantic.SearchResult, minimal bool) any {
	if minimal {
		minResults := make([]map[string]interface{}, len(results))
		for i, r := range results {
			minResults[i] = map[string]interface{}{
				"file":  r.Chunk.FilePath,
				"name":  r.Chunk.Name,
				"line":  r.Chunk.StartLine,
				"score": r.Score,
			}
			// Include relevance if set
			if r.Relevance != "" {
				minResults[i]["r"] = r.Relevance
			}
			// Include preview if set
			if r.Preview != "" {
				minResults[i]["pr"] = r.Preview
			}
		}
		return minResults
	}

	return results
}

func outputText(query string, results []semantic.SearchResult) error {
	if len(results) == 0 {
		fmt.Printf("%s (0 results).\n", noResultsFor(query))
		return nil
	}

	fmt.Printf("%s for %q\n\n", resultCount(len(results)), query)

	for i, r := range results {
		// Format relevance label
		relevanceLabel := ""
		if r.Relevance != "" {
			relevanceLabel = fmt.Sprintf(" [%s]", strings.ToUpper(r.Relevance))
		}

		fmt.Printf("%d. %s:%d - %s (%s)%s\n", i+1, r.Chunk.FilePath, r.Chunk.StartLine, r.Chunk.Name, r.Chunk.Type, relevanceLabel)
		fmt.Printf("   Score: %.4f\n", r.Score)

		// Show preview if available, otherwise fall back to signature
		if r.Preview != "" {
			fmt.Printf("   %s\n", r.Preview)
		} else if r.Chunk.Signature != "" {
			fmt.Printf("   %s\n", r.Chunk.Signature)
		}
		fmt.Println()
	}

	return nil
}

func findIndexPath() string {
	// Try specified index directory
	if indexDir != "" {
		path := filepath.Join(indexDir, "semantic.db")
		if _, err := os.Stat(path); err == nil {
			return path
		}
		// A profile's own index is missing: falling back would answer from
		// the code index.
		if indexDirFromProfile {
			return ""
		}
	}

	// Try .index in current directory
	path := filepath.Join(".index", "semantic.db")
	if _, err := os.Stat(path); err == nil {
		return path
	}

	// Try to find git root and check there
	if gitRoot, err := findGitRoot(); err == nil {
		path := filepath.Join(gitRoot, ".index", "semantic.db")
		if _, err := os.Stat(path); err == nil {
			return path
		}
	}

	return ""
}

func findGitRoot() (string, error) {
	dir, err := os.Getwd()
	if err != nil {
		return "", err
	}

	for {
		if _, err := os.Stat(filepath.Join(dir, ".git")); err == nil {
			return dir, nil
		}

		parent := filepath.Dir(dir)
		if parent == dir {
			return "", fmt.Errorf("not in a git repository")
		}
		dir = parent
	}
}

// searchAliasCmd creates a convenience alias command for searching a specific profile.
// For example: "code-search" is an alias for "search --profile code"
func searchAliasCmd(name, profileName string) *cobra.Command {
	var (
		topK             int
		threshold        float64
		typeFilter       string
		pathFilter       string
		jsonOutput       bool
		minOutput        bool
		full             bool
		hybrid           bool
		fusionK          int
		fusionAlpha      float64
		recencyBoost     bool
		recencyFactor    float64
		recencyDecay     float64
		rerank           bool
		rerankCandidates int
		rerankThreshold  float64
		noRerank         bool
		prefilter        bool
		prefilterTopK    int
	)

	cmd := &cobra.Command{
		Use:   name + " <query>",
		Short: fmt.Sprintf("Search the %s semantic index", profileName),
		Long: fmt.Sprintf(`Search the %s semantic index using natural language queries.
This is a convenience alias for: search --profile %s <query>

Returns ranked results based on semantic similarity.`, profileName, profileName),
		Example: fmt.Sprintf(`  llm-semantic %[1]s "parse the config file"
  llm-semantic %[1]s "retry with backoff" --top 5 --hybrid`, name),
		Args: cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			// Set the profile, and the index it reads.
			profile = profileName
			resolveProfileIndexDir(cmd)

			query := args[0]
			if len(args) > 1 {
				query = strings.Join(args, " ")
			}

			// --fusion-k, --fusion-alpha, --recency-factor and --recency-decay
			// are range-checked in flagValueChecks, before this runs (exit 2).

			return runSearch(cmd.Context(), query, searchOpts{
				topK:             topK,
				threshold:        float32(threshold),
				typeFilter:       typeFilter,
				pathFilter:       pathFilter,
				jsonOutput:       jsonOutput,
				minOutput:        minOutput,
				full:             full,
				hybrid:           hybrid,
				fusionK:          fusionK,
				fusionAlpha:      fusionAlpha,
				recencyBoost:     recencyBoost,
				recencyFactor:    recencyFactor,
				recencyDecay:     recencyDecay,
				rerank:           rerank,
				rerankCandidates: rerankCandidates,
				rerankThreshold:  float32(rerankThreshold),
				noRerank:         noRerank,
				prefilter:        prefilter,
				prefilterTopK:    prefilterTopK,
			})
		},
	}

	// Add flags (same as search command)
	cmd.Flags().IntVarP(&topK, "top", "k", 10, "Number of results to return")
	cmd.Flags().Float64VarP(&threshold, "threshold", "t", 0.0, "Minimum similarity score (0.0-1.0)")
	cmd.Flags().StringVar(&typeFilter, "type", "", "Filter by chunk type (func, method, class, etc.)")
	cmd.Flags().StringVar(&pathFilter, "path", "", "Filter by file path prefix")
	cmd.Flags().BoolVar(&jsonOutput, "json", false, "Output as JSON")
	cmd.Flags().BoolVar(&minOutput, "min", false, "Minimal output format")
	cmd.Flags().BoolVar(&full, "full", false, "Return every field and the whole content of each result")
	cmd.Flags().BoolVar(&hybrid, "hybrid", false, "Enable hybrid search (dense + lexical with RRF)")
	cmd.Flags().IntVar(&fusionK, "fusion-k", 60, "RRF smoothing constant (higher = less weight to top ranks)")
	cmd.Flags().Float64Var(&fusionAlpha, "fusion-alpha", 0.7, "Dense vs lexical weight (0.0=lexical only, 1.0=dense only)")
	cmd.Flags().BoolVar(&recencyBoost, "recency-boost", false, "Boost recently modified files")
	cmd.Flags().Float64Var(&recencyFactor, "recency-factor", 0.5, "Recency boost strength (0.0-1.0)")
	cmd.Flags().Float64Var(&recencyDecay, "recency-decay", 7.0, "Recency half-life in days")
	cmd.Flags().BoolVar(&rerank, "rerank", false, fmt.Sprintf("Enable reranking (auto-enabled when %s is set)", rerankerAPIURLEnvVar))
	cmd.Flags().IntVar(&rerankCandidates, "rerank-candidates", 0, "Candidates to fetch for reranking (default: max(topK*5, 50))")
	cmd.Flags().Float64Var(&rerankThreshold, "rerank-threshold", 0.0, "Minimum reranker score threshold")
	cmd.Flags().BoolVar(&noRerank, "no-rerank", false, "Disable reranking even if configured")
	cmd.Flags().BoolVar(&prefilter, "prefilter", false, "Enable lexical prefiltering (narrow candidates with FTS5 before vector search)")
	cmd.Flags().IntVar(&prefilterTopK, "prefilter-top", 0, "Number of lexical candidates for prefiltering (default: topK*10 or 100)")

	return cmd
}

// indexIsEmpty reports whether the index holds no chunks. A search over such an
// index searched nothing, which is not the same answer as matching nothing.
func indexIsEmpty(ctx context.Context, storage semantic.Storage) (bool, error) {
	stats, err := storage.Stats(ctx)
	if err != nil {
		return false, fmt.Errorf("failed to read index stats: %w", err)
	}
	return stats.ChunksTotal == 0, nil
}

// zeroResultsIndexEmpty checks an empty answer: true when the index itself is
// empty. A non-empty answer is not checked.
func zeroResultsIndexEmpty(ctx context.Context, storage semantic.Storage, total int) (bool, error) {
	if total > 0 {
		return false, nil
	}
	return indexIsEmpty(ctx, storage)
}

// emptyIndexMessage is the sentence the search family prints over an index
// that holds no chunks, in plain and --axi alike.
const emptyIndexMessage = "The index is empty (0 chunks), so nothing was searched. Run `llm-semantic index <path>` to build it."

// markZeroResults gives an empty --axi answer a status an agent can branch on:
// index_empty when there was nothing to search, no_match otherwise.
func markZeroResults(payload map[string]any, indexEmpty bool) {
	if indexEmpty {
		payload["status"] = "index_empty"
		payload["message"] = emptyIndexMessage
		payload["help"] = indexMissingHelp
		return
	}
	payload["status"] = "no_match"
}
