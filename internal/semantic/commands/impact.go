package commands

import (
	"context"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"

	"github.com/samestrin/llm-semantic-axi/v2/internal/semantic"
	"github.com/samestrin/llm-semantic-axi/v2/pkg/output"
	"github.com/spf13/cobra"
)

func impactCmd() *cobra.Command {
	var (
		history bool
		full    bool
		depth   int
		limit   int
	)

	cmd := &cobra.Command{
		Use:   "impact <symbol|sym>",
		Short: "Show the callers affected by changing a symbol",
		Long: `Walk the resolved callers that a change to a symbol can affect.

Roots identify every chunk selected by a symbol name, or the one chunk selected
by a stable sym. The breadth-first walk follows resolved call edges only, with
cycle detection, and summarizes the emitted callers by depth and affected files.

Examples:
  llm-semantic impact ResolveRefs
  llm-semantic impact ResolveRefs --depth 3 --limit 50`,
		Args: cobra.ExactArgs(1),
		PreRunE: func(cmd *cobra.Command, args []string) error {
			if err := validateCallersWalk(depth, limit); err != nil {
				return usageError(cmd, err.Error(), exampleHelp(cmd, "--depth")...)
			}
			return nil
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			return runImpact(cmd.Context(), args[0], depth, limit, history, full)
		},
	}
	cmd.Flags().IntVar(&depth, "depth", defaultCallersDepth, "Walk callers up to this many levels (1-5)")
	cmd.Flags().IntVar(&limit, "limit", defaultCallersLimit, "Maximum unique callers to emit across the walk")
	cmd.Flags().BoolVar(&history, "history", false, "Include per-symbol git history")
	cmd.Flags().BoolVar(&full, "full", false, "Return every field of each result")
	return cmd
}

func runImpact(ctx context.Context, symbol string, depth, limit int, history, full bool) error {
	if err := validateCallersWalk(depth, limit); err != nil {
		return err
	}
	rs, cleanup, err := openRefStorage(ctx)
	if err != nil {
		return err
	}
	defer cleanup()
	return writeImpact(ctx, os.Stdout, os.Stderr, rs, symbol, depth, limit, history, GlobalJSONOutput, full)
}

// writeImpact answers an impact query from the same resolved caller walk used
// by callers. Its roots and file summary describe only the selected and emitted
// chunks, so rows omitted by depth or limit never inflate the counts.
func writeImpact(ctx context.Context, w, errW io.Writer, rs semantic.RefStorage, symbol string, depth, limit int, history, jsonOutput, full bool) error {
	if err := validateCallersWalk(depth, limit); err != nil {
		return err
	}
	chunks, err := chunksForSym(ctx, rs, symbol)
	if err != nil {
		return err
	}
	bySym := len(chunks) > 0
	if !bySym {
		chunks, err = rs.GetChunksByName(ctx, symbol)
		if err != nil {
			return fmt.Errorf("failed to look up roots named %q: %w", symbol, err)
		}
	}

	roots := make([]string, 0, len(chunks))
	for _, chunk := range chunks {
		roots = append(roots, chunk.ID)
	}
	var direct []semantic.RefEdge
	if bySym {
		for _, id := range roots {
			matches, err := rs.GetCallerEdges(ctx, id)
			if err != nil {
				return fmt.Errorf("failed to look up callers of symbol ID %q: %w", symbol, err)
			}
			direct = append(direct, matches...)
		}
	} else {
		direct, err = rs.GetCallersByName(ctx, symbol)
		if err != nil {
			return fmt.Errorf("failed to look up callers of %q: %w", symbol, err)
		}
	}
	edges, truncated, err := walkCallerEdges(ctx, rs, roots, direct, depth, limit)
	if err != nil {
		return err
	}
	zero, err := diagnoseZeroEdgesForChunks(ctx, rs, symbol, chunks, "callers of", true, len(edges))
	if err != nil {
		return err
	}
	stale := impactRefStaleness(ctx, rs)
	var historyResult *semantic.GitHistory
	if history {
		result := impactHistory(ctx, impactHistoryDir(ctx, rs), stale, chunks, edges)
		historyResult = &result
	}
	return formatImpact(w, errW, symbol, chunks, edges, zero, &stale, historyResult, jsonOutput, full, truncated)
}

var (
	impactRefStaleness   = refStaleness
	impactCollectHistory = semantic.CollectGitHistory
)

func impactHistoryDir(ctx context.Context, rs semantic.RefStorage) string {
	dir := "."
	storage, ok := rs.(semantic.Storage)
	if !ok {
		return dir
	}
	last, err := storage.GetLastIndex(ctx)
	if err != nil || last == nil || last.Root == "" {
		return dir
	}
	if info, err := os.Stat(last.Root); err == nil && info.IsDir() {
		return last.Root
	}
	return dir
}

func impactHistory(ctx context.Context, dir string, stale semantic.Staleness, chunks []semantic.Chunk, edges []callerEdge) semantic.GitHistory {
	if stale.State == semantic.StalenessStale {
		return semantic.GitHistory{Status: "stale_index"}
	}
	if stale.State == semantic.StalenessUnknown {
		switch stale.Reason {
		case semantic.StalenessReasonNotGit:
			return semantic.GitHistory{Status: "not_a_git_repo"}
		case semantic.StalenessReasonGitFailed:
			return semantic.GitHistory{Status: "git_failed", Detail: stale.Detail}
		}
		return semantic.GitHistory{Status: "staleness_unknown"}
	}
	selected, truncated, omitted := impactHistorySymbols(chunks, edges)
	result := impactCollectHistory(ctx, dir, selected)
	result.Truncated = truncated || result.Truncated
	result.Omitted += omitted
	return result
}

func impactHistorySymbols(chunks []semantic.Chunk, edges []callerEdge) ([]semantic.HistorySymbol, bool, int) {
	roots := append([]semantic.Chunk(nil), chunks...)
	sort.SliceStable(roots, func(i, j int) bool {
		if roots[i].FilePath != roots[j].FilePath {
			return roots[i].FilePath < roots[j].FilePath
		}
		if roots[i].StartLine != roots[j].StartLine {
			return roots[i].StartLine < roots[j].StartLine
		}
		return roots[i].Sym < roots[j].Sym
	})
	callers := append([]callerEdge(nil), edges...)
	sort.SliceStable(callers, func(i, j int) bool {
		if callers[i].depth != callers[j].depth {
			return callers[i].depth < callers[j].depth
		}
		if callers[i].FilePath != callers[j].FilePath {
			return callers[i].FilePath < callers[j].FilePath
		}
		if callers[i].StartLine != callers[j].StartLine {
			return callers[i].StartLine < callers[j].StartLine
		}
		return callers[i].Sym < callers[j].Sym
	})
	unique := make([]semantic.HistorySymbol, 0, len(roots)+len(callers))
	seen := map[string]bool{}
	add := func(symbol semantic.HistorySymbol) {
		if seen[symbol.Sym] {
			return
		}
		seen[symbol.Sym] = true
		unique = append(unique, symbol)
	}
	for _, chunk := range roots {
		add(semantic.HistorySymbol{Sym: chunk.Sym, Name: chunk.Name, FilePath: chunk.FilePath, StartLine: chunk.StartLine, EndLine: chunk.EndLine})
	}
	for _, edge := range callers {
		add(semantic.HistorySymbol{Sym: edge.Sym, Name: edge.Name, FilePath: edge.FilePath, StartLine: edge.StartLine, EndLine: edge.EndLine})
	}
	if len(unique) <= 20 {
		return unique, false, 0
	}
	return unique[:20], true, len(unique) - 20
}

type impactDepthSummary struct {
	callers   int
	files     map[string]bool
	testFiles map[string]bool
}

func summarizeImpact(edges []callerEdge) ([]map[string]any, int, int) {
	byDepth := map[int]*impactDepthSummary{}
	maxDepth := 0
	allFiles := map[string]bool{}
	allTestFiles := map[string]bool{}
	for _, edge := range edges {
		summary := byDepth[edge.depth]
		if summary == nil {
			summary = &impactDepthSummary{files: map[string]bool{}, testFiles: map[string]bool{}}
			byDepth[edge.depth] = summary
		}
		summary.callers++
		if edge.depth > maxDepth {
			maxDepth = edge.depth
		}
		summary.files[edge.FilePath] = true
		allFiles[edge.FilePath] = true
		if semantic.IsTestFile(edge.FilePath) {
			summary.testFiles[edge.FilePath] = true
			allTestFiles[edge.FilePath] = true
		}
	}
	rows := make([]map[string]any, 0, len(byDepth))
	for depth := 1; depth <= maxDepth; depth++ {
		summary := byDepth[depth]
		if summary == nil {
			continue
		}
		rows = append(rows, map[string]any{
			"depth": depth, "callers": summary.callers,
			"files": len(summary.files), "test_files": len(summary.testFiles),
		})
	}
	return rows, len(allFiles), len(allTestFiles)
}

func impactRoots(chunks []semantic.Chunk, full bool) []map[string]any {
	roots := make([]map[string]any, 0, len(chunks))
	for _, chunk := range chunks {
		root := map[string]any{"name": chunk.Name, "file": chunk.FilePath, "depth": 0}
		if full && chunk.Sym != "" {
			root["sym"] = chunk.Sym
		}
		roots = append(roots, root)
	}
	return roots
}

func impactCallers(edges []callerEdge, shaped bool) []map[string]any {
	callers := make([]map[string]any, 0, len(edges))
	for _, edge := range edges {
		row := map[string]any{"name": edge.Name, "depth": edge.depth, "ref": edge.RefName}
		if shaped {
			row["file"] = fmt.Sprintf("%s:%d", edge.FilePath, edge.StartLine)
		} else {
			row["file"] = edge.FilePath
			row["line"] = edge.StartLine
			row["type"] = string(edge.RefType)
			if edge.Sym != "" {
				row["sym"] = edge.Sym
			}
		}
		callers = append(callers, row)
	}
	return callers
}

func formatImpact(w, errW io.Writer, symbol string, chunks []semantic.Chunk, edges []callerEdge, zero *zeroEdges, stale *semantic.Staleness, history *semantic.GitHistory, jsonOutput, full, truncated bool) (retErr error) {
	if jsonOutput || GlobalAXIOutput {
		shaped := GlobalAXIOutput && !full
		byDepth, files, testFiles := summarizeImpact(edges)
		payload := map[string]any{
			"symbol": symbol, "roots": impactRoots(chunks, full || jsonOutput),
			"callers": impactCallers(edges, shaped),
			"summary": map[string]any{"by_depth": byDepth, "files": files, "test_files": testFiles},
			"total":   len(edges), "truncated": truncated,
		}
		if zero != nil {
			payload["status"] = zero.Status
			payload["message"] = zero.Message
		}
		if stale != nil {
			payload["stale"] = axiStaleness(*stale)
		}
		if history != nil {
			payload["history"] = impactHistoryPayload(history, full || jsonOutput)
			if impactHistoryFailed(history) {
				payload["error"] = true
				payload["message"] = impactHistoryMessage(history)
			}
		}
		if err := emitJSON(w, payload, true); err != nil {
			return err
		}
		return impactHistoryError(history)
	}

	defer func() {
		if retErr == nil {
			retErr = writeStalenessLine(w, stale)
		}
	}()
	if _, err := fmt.Fprintf(w, "Impact of %s\n\nRoots (%d):\n", symbol, len(chunks)); err != nil {
		return err
	}
	for _, chunk := range chunks {
		if _, err := fmt.Fprintf(w, "  %s  %s  depth 0\n", chunk.FilePath, chunk.Name); err != nil {
			return err
		}
	}
	byDepth, files, testFiles := summarizeImpact(edges)
	if _, err := fmt.Fprintln(w, "\nSummary:"); err != nil {
		return err
	}
	for _, row := range byDepth {
		if _, err := fmt.Fprintf(w, "  Depth %d: %d callers, %d files, %d test files\n", row["depth"], row["callers"], row["files"], row["test_files"]); err != nil {
			return err
		}
	}
	if _, err := fmt.Fprintf(w, "  Files: %d unique, %d test\n", files, testFiles); err != nil {
		return err
	}
	if _, err := fmt.Fprintf(w, "\nCallers (%d total", len(edges)); err != nil {
		return err
	}
	if truncated {
		if _, err := fmt.Fprint(w, ", truncated"); err != nil {
			return err
		}
	}
	if _, err := fmt.Fprintln(w, "):"); err != nil {
		return err
	}
	for _, edge := range edges {
		if _, err := fmt.Fprintf(w, "  %s:%d  %s  depth %d\n", edge.FilePath, edge.StartLine, edge.Name, edge.depth); err != nil {
			return err
		}
	}
	if zero != nil {
		if _, err := fmt.Fprintf(w, "\nStatus: %s\n%s\n", zero.Status, zero.Message); err != nil {
			return err
		}
	}
	if history != nil {
		if err := writeImpactHistory(w, history); err != nil {
			return err
		}
	}
	return impactHistoryError(history)
}

func writeImpactHistory(w io.Writer, history *semantic.GitHistory) error {
	if _, err := fmt.Fprintln(w, "\nHistory:"); err != nil {
		return err
	}
	for _, symbol := range history.Symbols {
		fixes := make([]string, 0, len(symbol.FixCommits))
		for _, fix := range symbol.FixCommits {
			fixes = append(fixes, strings.TrimSpace(fix.Hash+" "+fix.Subject))
		}
		fixText := "none"
		if len(fixes) > 0 {
			fixText = strings.Join(fixes, "; ")
		}
		if _, err := fmt.Fprintf(w, "%s:%d %s: %d commits, fixes: %s\n", symbol.File, symbol.Line, symbol.Name, symbol.Commits, fixText); err != nil {
			return err
		}
	}
	if history.Status != "ok" {
		if _, err := fmt.Fprintf(w, "History status: %s\n", history.Status); err != nil {
			return err
		}
		if history.Detail != "" {
			if _, err := fmt.Fprintf(w, "History detail: %s\n", history.Detail); err != nil {
				return err
			}
		}
	}
	if history.Truncated {
		if _, err := fmt.Fprintf(w, "History: truncated, omitted %d symbols\n", history.Omitted); err != nil {
			return err
		}
	}
	if impactHistoryFailed(history) {
		_, err := fmt.Fprintf(w, "Error: %s\n", impactHistoryMessage(history))
		return err
	}
	return nil
}

func impactHistoryPayload(history *semantic.GitHistory, includeSym bool) *semantic.GitHistory {
	if includeSym {
		return history
	}
	shaped := *history
	shaped.Symbols = append([]semantic.SymbolHistory(nil), history.Symbols...)
	for i := range shaped.Symbols {
		shaped.Symbols[i].Sym = ""
	}
	return &shaped
}

func impactHistoryFailed(history *semantic.GitHistory) bool {
	return history != nil && (history.Status == "timeout" || history.Status == "git_failed")
}

func impactHistoryMessage(history *semantic.GitHistory) string {
	message := "impact history failed"
	if history.Status == "timeout" {
		message = "impact history timed out"
	}
	if history.Detail != "" {
		message += ": " + history.Detail
	}
	return message
}

func impactHistoryError(history *semantic.GitHistory) error {
	if !impactHistoryFailed(history) {
		return nil
	}
	return &output.ReportedError{Err: fmt.Errorf("%s", impactHistoryMessage(history))}
}
