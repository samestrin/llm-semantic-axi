package commands

import (
	"context"
	"fmt"
	"io"
	"os"

	"github.com/samestrin/llm-semantic-axi/v2/internal/semantic"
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
	if history {
		return fmt.Errorf("impact --history is not implemented yet")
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
	if history {
		return fmt.Errorf("impact --history is not implemented yet")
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
	stale := refStaleness(ctx, rs)
	return formatImpact(w, errW, symbol, chunks, edges, zero, &stale, jsonOutput, full, truncated)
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

func formatImpact(w, errW io.Writer, symbol string, chunks []semantic.Chunk, edges []callerEdge, zero *zeroEdges, stale *semantic.Staleness, jsonOutput, full, truncated bool) (retErr error) {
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
		return emitJSON(w, payload, true)
	}

	defer func() {
		if err := writeStalenessLine(w, stale); retErr == nil {
			retErr = err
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
	return nil
}
