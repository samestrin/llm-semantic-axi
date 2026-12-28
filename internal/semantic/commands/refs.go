package commands

import (
	"context"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/samestrin/llm-semantic-axi/v2/internal/semantic"
	"github.com/spf13/cobra"
)

const (
	defaultCallersDepth = 1
	maxCallersDepth     = 5
	defaultCallersLimit = 100
)

func callersCmd() *cobra.Command {
	var (
		jsonOutput   bool
		minOutput    bool
		full         bool
		resolvedOnly bool
		depth        int
		limit        int
	)

	cmd := &cobra.Command{
		Use:   "callers <symbol>",
		Short: "Show what calls a symbol",
		Long: `List the functions and methods that call a symbol.

Answers come from the call graph recorded while indexing, so the index has to be
current. A call is attributed only when its name and syntactic scope identify
exactly one indexed symbol, because a confidently wrong answer is worse than none.

Calls through another object, such as obj.Save(), follow in a separate by_name
list with the receiver as written. Without type information they are name
matches, not proof of a call; --resolved-only leaves them out.

--depth walks resolved callers breadth-first, from 1 (the default) to 5 levels.
--limit caps unique caller rows across the whole walk and defaults to 100.
Name matches are listed only for the requested symbol and are never walked.

Examples:
  llm-semantic callers ResolveRefs
  llm-semantic callers ResolveRefs --depth 3 --limit 50`,
		Args: cobra.ExactArgs(1),
		PreRunE: func(cmd *cobra.Command, args []string) error {
			if err := validateCallersWalk(depth, limit); err != nil {
				return usageError(cmd, err.Error(), exampleHelp(cmd, "--depth")...)
			}
			return nil
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			return runCallersWalk(cmd.Context(), args[0], jsonOutput, minOutput, full, resolvedOnly, depth, limit)
		},
	}

	cmd.Flags().BoolVar(&jsonOutput, "json", false, "Output as JSON")
	cmd.Flags().BoolVar(&minOutput, "min", false, "Minimal output format")
	cmd.Flags().BoolVar(&full, "full", false, "Return every field of each result")
	cmd.Flags().BoolVar(&resolvedOnly, "resolved-only", false, "List resolved callers only, without the by_name name matches")
	cmd.Flags().IntVar(&depth, "depth", defaultCallersDepth, "Walk callers up to this many levels (1-5)")
	cmd.Flags().IntVar(&limit, "limit", defaultCallersLimit, "Maximum unique callers to emit across the walk")

	return cmd
}

func refsCmd() *cobra.Command {
	var (
		jsonOutput bool
		minOutput  bool
		full       bool
	)

	cmd := &cobra.Command{
		Use:   "refs <symbol>",
		Short: "Show what a symbol references",
		Long: `List the calls, imports and type references made by a symbol.

References to something outside the index, such as a standard library call, are
listed and marked external rather than dropped.

Example:
  llm-semantic refs ResolveRefs`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runRefs(cmd.Context(), args[0], jsonOutput, minOutput, full)
		},
	}

	cmd.Flags().BoolVar(&jsonOutput, "json", false, "Output as JSON")
	cmd.Flags().BoolVar(&minOutput, "min", false, "Minimal output format")
	cmd.Flags().BoolVar(&full, "full", false, "Return every field of each result")

	return cmd
}

// runCallers answers callers with the by_name name matches included.
func runCallers(ctx context.Context, symbol string, jsonOutput, minOutput, full bool) error {
	return runCallersWith(ctx, symbol, jsonOutput, minOutput, full, false)
}

// runCallersWith is runCallers with --resolved-only, which leaves out the
// by_name name matches.
func runCallersWith(ctx context.Context, symbol string, jsonOutput, minOutput, full, resolvedOnly bool) error {
	return runCallersWalk(ctx, symbol, jsonOutput, minOutput, full, resolvedOnly, defaultCallersDepth, defaultCallersLimit)
}

func runCallersWalk(ctx context.Context, symbol string, jsonOutput, minOutput, full, resolvedOnly bool, depth, limit int) error {
	if err := validateCallersWalk(depth, limit); err != nil {
		return err
	}
	rs, cleanup, err := openRefStorage(ctx)
	if err != nil {
		return err
	}
	defer cleanup()

	return writeCallersWalk(ctx, os.Stdout, os.Stderr, rs, symbol, jsonOutput, minOutput, full, resolvedOnly, depth, limit)
}

func validateCallersWalk(depth, limit int) error {
	if depth < 1 || depth > maxCallersDepth {
		return fmt.Errorf("--depth must be between 1 and %d", maxCallersDepth)
	}
	if limit < 1 {
		return fmt.Errorf("--limit must be a positive integer")
	}
	return nil
}

// writeCallers answers runCallers from an opened call graph view.
func writeCallers(ctx context.Context, w, errW io.Writer, rs semantic.RefStorage, symbol string, jsonOutput, minOutput, full bool) error {
	return writeCallersWith(ctx, w, errW, rs, symbol, jsonOutput, minOutput, full, false)
}

// chunksForSym resolves the stable-ID form. Other arguments stay name queries;
// a well-formed but unknown ID is an error rather than an empty name result.
func chunksForSym(ctx context.Context, rs semantic.RefStorage, symbol string) ([]semantic.Chunk, error) {
	if len(symbol) != 64 {
		return nil, nil
	}
	if _, err := hex.DecodeString(symbol); err != nil {
		return nil, nil
	}
	chunks, err := rs.GetChunksBySym(ctx, symbol)
	if err != nil {
		return nil, fmt.Errorf("failed to look up symbol ID %q: %w", symbol, err)
	}
	if len(chunks) == 0 {
		return nil, notFoundWithHelp(ctx, rs, fmt.Errorf("symbol ID %q not found", symbol),
			"Run `llm-semantic search <query> --full` and copy `sym` from the intended result",
			"Or pass a symbol name; a name matching several symbols returns every match")
	}
	return chunks, nil
}

// writeCallersWith answers runCallersWith from an opened call graph view.
func writeCallersWith(ctx context.Context, w, errW io.Writer, rs semantic.RefStorage, symbol string, jsonOutput, minOutput, full, resolvedOnly bool) error {
	return writeCallersWalk(ctx, w, errW, rs, symbol, jsonOutput, minOutput, full, resolvedOnly, defaultCallersDepth, defaultCallersLimit)
}

// callerEdge is one unique caller in the breadth-first walk. Depth is one for a
// direct caller of the requested symbol.
type callerEdge struct {
	semantic.RefEdge
	depth int
}

// writeCallersWalk answers callers from an opened call graph view. A failed
// name-match lookup fails the answer: printing it without by_name would read as
// "no name matches". Name matches belong only to the requested symbol; the walk
// follows resolved call edges by chunk ID.
func writeCallersWalk(ctx context.Context, w, errW io.Writer, rs semantic.RefStorage, symbol string, jsonOutput, minOutput, full, resolvedOnly bool, depth, limit int) error {
	if err := validateCallersWalk(depth, limit); err != nil {
		return err
	}
	chunks, err := chunksForSym(ctx, rs, symbol)
	if err != nil {
		return err
	}
	lookupName := symbol
	var direct []semantic.RefEdge
	var roots []string
	if len(chunks) > 0 {
		lookupName = chunks[0].Name
		for _, chunk := range chunks {
			roots = append(roots, chunk.ID)
			matches, err := rs.GetCallerEdges(ctx, chunk.ID)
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
		seenRoots := make(map[string]bool)
		for _, edge := range direct {
			if edge.RefTargetID != "" && !seenRoots[edge.RefTargetID] {
				seenRoots[edge.RefTargetID] = true
				roots = append(roots, edge.RefTargetID)
			}
		}
	}

	edges, truncated, err := walkCallerEdges(ctx, rs, roots, direct, depth, limit)
	if err != nil {
		return err
	}

	var byName []semantic.RefEdge
	if !resolvedOnly {
		byName, err = rs.GetNameMatchesByName(ctx, lookupName)
		if err != nil {
			return fmt.Errorf("failed to look up name matches for %q: %w", lookupName, err)
		}
		byName = dedupeCallerEdges(byName)
	}

	zero, err := diagnoseWhenUsed(ctx, rs, symbol, chunks, "callers of", true, len(edges), jsonOutput, minOutput)
	if err != nil {
		return err
	}

	stale := refStaleness(ctx, rs)
	return formatCallersWalk(w, errW, symbol, edges, byName, zero, &stale, jsonOutput, minOutput, full, depth, truncated)
}

// walkCallerEdges walks each chunk once in breadth-first order. Depth-1 rows
// retain the legacy visible-row dedupe, while distinct chunk IDs still expand.
// Roots join the visited set after depth 1 so a root that calls its same-named
// sibling remains a direct caller. At the depth cap, one final lookup
// distinguishes omitted callers from a frontier whose only incoming edges close
// an already-seen cycle.
func walkCallerEdges(ctx context.Context, rs semantic.RefStorage, roots []string, direct []semantic.RefEdge, maxDepth, limit int) ([]callerEdge, bool, error) {
	visited := make(map[string]bool, len(roots))
	frontier := roots
	current := direct
	rows := make([]callerEdge, 0)

	for depth := 1; depth <= maxDepth; depth++ {
		if depth > 1 {
			current = nil
			for _, targetID := range frontier {
				matches, err := rs.GetCallerEdges(ctx, targetID)
				if err != nil {
					return nil, false, fmt.Errorf("failed to look up callers of chunk %q: %w", targetID, err)
				}
				current = append(current, matches...)
			}
		}

		next := make([]string, 0)
		visible := make(map[callerRowKey]bool)
		for _, edge := range current {
			callerID := edge.ChunkID
			if callerID == "" || visited[callerID] {
				continue
			}
			visited[callerID] = true
			next = append(next, callerID)
			if depth == 1 {
				key := visibleCallerKey(edge)
				if visible[key] {
					continue
				}
				visible[key] = true
			}
			if len(rows) == limit {
				return rows, true, nil
			}
			rows = append(rows, callerEdge{RefEdge: edge, depth: depth})
		}
		if depth == 1 {
			for _, id := range roots {
				visited[id] = true
			}
		}

		if depth == maxDepth {
			for _, targetID := range next {
				matches, err := rs.GetCallerEdges(ctx, targetID)
				if err != nil {
					return nil, false, fmt.Errorf("failed to look up callers of chunk %q: %w", targetID, err)
				}
				for _, edge := range matches {
					if edge.ChunkID != "" && !visited[edge.ChunkID] {
						return rows, true, nil
					}
				}
			}
			return rows, false, nil
		}
		if len(next) == 0 {
			return rows, false, nil
		}
		frontier = next
	}
	return rows, false, nil
}

func runRefs(ctx context.Context, symbol string, jsonOutput, minOutput, full bool) error {
	rs, cleanup, err := openRefStorage(ctx)
	if err != nil {
		return err
	}
	defer cleanup()

	return writeRefs(ctx, os.Stdout, os.Stderr, rs, symbol, jsonOutput, minOutput, full)
}

// writeRefs answers runRefs from an opened call graph view.
func writeRefs(ctx context.Context, w, errW io.Writer, rs semantic.RefStorage, symbol string, jsonOutput, minOutput, full bool) error {
	chunks, err := chunksForSym(ctx, rs, symbol)
	if err != nil {
		return err
	}
	lookupName := symbol
	if len(chunks) > 0 {
		lookupName = chunks[0].Name
	}
	edges, err := rs.GetRefsByName(ctx, lookupName)
	if err != nil {
		return fmt.Errorf("failed to look up references from %q: %w", lookupName, err)
	}
	if len(chunks) > 0 {
		ids := make(map[string]bool, len(chunks))
		for _, chunk := range chunks {
			ids[chunk.ID] = true
		}
		exact := make([]semantic.RefEdge, 0, len(edges))
		for _, edge := range edges {
			if ids[edge.ChunkID] {
				exact = append(exact, edge)
			}
		}
		edges = exact
	}

	zero, err := diagnoseWhenUsed(ctx, rs, symbol, chunks, "references from", false, len(edges), jsonOutput, minOutput)
	if err != nil {
		return err
	}

	stale := refStaleness(ctx, rs)
	return formatRefs(w, errW, symbol, edges, zero, &stale, jsonOutput, minOutput, full)
}

// zeroEdges says what an empty callers or refs answer means. Without it the
// three cases read the same: the symbol is not indexed, it is indexed in a
// language the index records no edges for, or it genuinely has none recorded.
// Only the last one means "none exist".
type zeroEdges struct {
	Status  string
	Message string
}

const (
	zeroSymbolNotIndexed   = "symbol_not_indexed"
	zeroNotIndexedForEdges = "not_indexed_for_edges"
	zeroNoneRecorded       = "none_recorded"
)

// diagnoseWhenUsed runs diagnoseZeroEdges only when the output carries its
// result. Under --json or --min without --axi the diagnosis is discarded, so a
// failed lookup must not fail an answer that never prints it.
func diagnoseWhenUsed(ctx context.Context, rs semantic.RefStorage, symbol string, chunks []semantic.Chunk, noun string, calls bool, count int, jsonOutput, minOutput bool) (*zeroEdges, error) {
	if (jsonOutput || minOutput) && !GlobalAXIOutput {
		return nil, nil
	}
	return diagnoseZeroEdgesForChunks(ctx, rs, symbol, chunks, noun, calls, count)
}

// diagnoseZeroEdges looks up the chunks named symbol when an answer came back
// empty, and returns nil when it did not. noun reads "callers of" or
// "references from". calls counts only call edges as edge support, because
// callers answers from call edges alone; an import edge says nothing about
// whether a language's calls were indexed.
func diagnoseZeroEdges(ctx context.Context, rs semantic.RefStorage, symbol, noun string, calls bool, count int) (*zeroEdges, error) {
	return diagnoseZeroEdgesForChunks(ctx, rs, symbol, nil, noun, calls, count)
}

// diagnoseZeroEdgesForChunks scopes a stable-ID answer to its resolved chunks.
// SymbolLanguages also supplies language-wide edge support, but only those
// languages and the selected chunks' file-only status belong in this answer.
func diagnoseZeroEdgesForChunks(ctx context.Context, rs semantic.RefStorage, symbol string, chunks []semantic.Chunk, noun string, calls bool, count int) (*zeroEdges, error) {
	if count > 0 {
		return nil, nil
	}

	lookupName := symbol
	selected := map[string]bool{}
	fileOnlyByLanguage := map[string]bool{}
	if len(chunks) > 0 {
		lookupName = chunks[0].Name
		for _, chunk := range chunks {
			if !selected[chunk.Language] {
				selected[chunk.Language] = true
				fileOnlyByLanguage[chunk.Language] = true
			}
			fileOnlyByLanguage[chunk.Language] = fileOnlyByLanguage[chunk.Language] && chunk.Type == semantic.ChunkFile
		}
	}
	langs, err := rs.SymbolLanguages(ctx, lookupName)
	if err != nil {
		return nil, fmt.Errorf("failed to look up %s: %w", symbol, err)
	}
	if len(chunks) > 0 {
		found := map[string]bool{}
		scoped := make([]semantic.SymbolLanguage, 0, len(selected))
		for _, lang := range langs {
			if !selected[lang.Language] {
				continue
			}
			lang.FileChunksOnly = fileOnlyByLanguage[lang.Language]
			scoped = append(scoped, lang)
			found[lang.Language] = true
		}
		for _, chunk := range chunks {
			if found[chunk.Language] {
				continue
			}
			scoped = append(scoped, semantic.SymbolLanguage{Language: chunk.Language, FileChunksOnly: fileOnlyByLanguage[chunk.Language]})
			found[chunk.Language] = true
		}
		langs = scoped
	}
	if len(langs) == 0 {
		return &zeroEdges{
			Status:  zeroSymbolNotIndexed,
			Message: fmt.Sprintf("No %s %s: symbol not indexed, no chunk is named %s", noun, symbol, symbol),
		}, nil
	}

	// noCalls holds the languages with import or type edges but no call edges:
	// for callers they are not covered, but "records no edges" would be false.
	// fileOnly holds the languages that record the edges this answer needs but
	// where every chunk with the name is a file chunk, such as a Go var: no edge
	// leaves or reaches one, so those edges cannot cover this symbol. A language
	// with no such edges at all stays in without or noCalls, which says more.
	var withEdges, without, noCalls, fileOnly []string
	for _, l := range langs {
		name := l.Language
		if name == "" {
			name = "unknown language"
		}
		switch {
		case l.FileChunksOnly && l.HasEdges && (!calls || l.HasCallEdges):
			fileOnly = append(fileOnly, name)
		case l.HasEdges && (!calls || l.HasCallEdges):
			withEdges = append(withEdges, name)
		case l.HasEdges:
			noCalls = append(noCalls, name)
		default:
			without = append(without, name)
		}
	}

	fileOnlyNote := ""
	if len(fileOnly) > 0 {
		fileOnlyNote = fmt.Sprintf("; its %s chunks are only declarations or text windows, which no edge leaves or points at", strings.Join(fileOnly, ", "))
	}

	if len(withEdges) == 0 {
		if len(without) == 0 && len(noCalls) == 0 {
			return &zeroEdges{
				Status: zeroNotIndexedForEdges,
				Message: fmt.Sprintf("No %s %s: not indexed for edges (%s is indexed in %s only as a declaration or text window, which no edge leaves or points at), so this does not mean none exist",
					noun, symbol, symbol, strings.Join(fileOnly, ", ")),
			}, nil
		}
		kind := "edges"
		if len(noCalls) > 0 {
			kind = "call edges"
		}
		return &zeroEdges{
			Status: zeroNotIndexedForEdges,
			Message: fmt.Sprintf("No %s %s: not indexed for edges (%s is indexed as %s, and the index records no %s for it%s), so this does not mean none exist",
				noun, symbol, symbol, strings.Join(append(without, noCalls...), ", "), kind, fileOnlyNote),
		}, nil
	}

	msg := fmt.Sprintf("No %s %s recorded in the call graph", noun, symbol)
	if len(without) > 0 {
		msg += fmt.Sprintf("; its %s chunks are not indexed for edges", strings.Join(without, ", "))
	}
	if len(noCalls) > 0 {
		msg += fmt.Sprintf("; its %s chunks record no call edges", strings.Join(noCalls, ", "))
	}
	msg += fileOnlyNote
	return &zeroEdges{Status: zeroNoneRecorded, Message: msg}, nil
}

// openRefStorage opens the configured backend and returns its call graph view,
// along with a cleanup function the caller must invoke.
func openRefStorage(ctx context.Context) (semantic.RefStorage, func(), error) {
	indexPath := ""
	if storageType == "" || storageType == "sqlite" {
		indexPath = findIndexPath()
		if indexPath == "" {
			return nil, nil, withHelp(fmt.Errorf("semantic index not found. Run 'llm-semantic index' first"), indexMissingHelp...)
		}
	}

	embedder, err := createEmbedder()
	if err != nil {
		return nil, nil, fmt.Errorf("failed to create embedder: %w", err)
	}

	embeddingDim, err := probeEmbeddingDim(ctx, embedder)
	if err != nil {
		return nil, nil, err
	}

	storage, err := createStorage(indexPath, embeddingDim)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to open index: %w", err)
	}

	rs, ok := storage.(semantic.RefStorage)
	if !ok {
		// No call graph was opened and no writes are pending.
		_ = storage.Close()
		return nil, nil, fmt.Errorf("storage backend %q does not record a call graph", storageType)
	}

	return rs, func() {
		// Callers and refs only read; close has no pending writes to flush.
		_ = storage.Close()
	}, nil
}

// byNameNote says what a by_name row is wherever by_name is printed.
const byNameNote = "name matches: calls to a method with this name through a receiver whose type is not known, not proof of a call"

// formatCallers prints the callers of symbol, then byName, the name matches,
// in their own list. zero is the diagnosis of an empty answer; with none, the
// empty text can only say the symbol may not be indexed. With no name matches
// the output is exactly the resolved answer.
func formatCallers(w, errW io.Writer, symbol string, edges, byName []semantic.RefEdge, zero *zeroEdges, stale *semantic.Staleness, jsonOutput, minOutput, full bool) error {
	walk := make([]callerEdge, 0, len(edges))
	for _, edge := range edges {
		walk = append(walk, callerEdge{RefEdge: edge, depth: 1})
	}
	return formatCallersWalk(w, errW, symbol, walk, byName, zero, stale, jsonOutput, minOutput, full, 1, false)
}

func formatCallersWalk(w, errW io.Writer, symbol string, edges []callerEdge, byName []semantic.RefEdge, zero *zeroEdges, stale *semantic.Staleness, jsonOutput, minOutput, full bool, maxDepth int, truncated bool) (retErr error) {
	if jsonOutput || minOutput || GlobalAXIOutput {
		return writeCallersJSON(w, errW, symbol, edges, byName, zero, stale, minOutput, full, maxDepth, truncated)
	}
	defer func() {
		if err := writeStalenessLine(w, stale); retErr == nil {
			retErr = err
		}
	}()
	defer func() {
		if err := writeNameMatches(w, symbol, byName); retErr == nil {
			retErr = err
		}
	}()

	if len(edges) == 0 {
		if zero != nil {
			_, retErr = fmt.Fprintf(w, "%s (0 callers).\n", zero.Message)
			return retErr
		}
		_, retErr = fmt.Fprintf(w, "No callers of %s (the symbol may not be indexed)\n", symbol)
		return retErr
	}

	if _, err := fmt.Fprintf(w, "%d caller(s) of %s", len(edges), symbol); err != nil {
		return err
	}
	if truncated {
		if _, err := fmt.Fprint(w, " (truncated)"); err != nil {
			return err
		}
	}
	if _, err := fmt.Fprint(w, "\n\n"); err != nil {
		return err
	}
	showDepth := full || maxDepth > 1
	for _, e := range edges {
		if _, err := fmt.Fprintf(w, "  %s:%d  %s", e.FilePath, e.StartLine, e.Name); err != nil {
			return err
		}
		if showDepth {
			if _, err := fmt.Fprintf(w, "  depth %d", e.depth); err != nil {
				return err
			}
		}
		if _, err := fmt.Fprintln(w); err != nil {
			return err
		}
	}
	return nil
}

// writeNameMatches prints the plain by_name block, and nothing when there are
// no name matches.
func writeNameMatches(w io.Writer, symbol string, byName []semantic.RefEdge) error {
	if len(byName) == 0 {
		return nil
	}
	if _, err := fmt.Fprintf(w, "\n%d name match(es) for %s (%s)\n\n", len(byName), symbol, byNameNote); err != nil {
		return err
	}
	for _, e := range byName {
		if _, err := fmt.Fprintf(w, "  %s:%d  %s  receiver %s\n", e.FilePath, e.StartLine, e.Name, e.Receiver); err != nil {
			return err
		}
	}
	return nil
}

func writeCallersJSON(w, errW io.Writer, symbol string, edges []callerEdge, byName []semantic.RefEdge, zero *zeroEdges, stale *semantic.Staleness, minimal, full bool, maxDepth int, truncated bool) error {
	// The default TOON row is the AXI shape (EST-6829): location as path:line,
	// the caller's name and the written reference — three fields. The edge type
	// is always "calls" here, so it is what --full restores, not what the
	// default spends tokens on. --json keeps its pre-AXI fields and adds the
	// caller's sym and depth; TOON --full adds them too. --min keeps its compact
	// rows, with depth under --json or a deeper walk.
	shaped := GlobalAXIOutput && !minimal && !full
	showDepth := full || !GlobalAXIOutput || maxDepth > 1
	callers := make([]map[string]interface{}, 0, len(edges))
	for _, e := range edges {
		var entry map[string]interface{}
		if shaped {
			entry = map[string]interface{}{
				"file": fmt.Sprintf("%s:%d", e.FilePath, e.StartLine),
				"name": e.Name,
				"ref":  e.RefName,
			}
		} else {
			entry = map[string]interface{}{
				"file": e.FilePath,
				"line": e.StartLine,
				"name": e.Name,
			}
			if !minimal {
				entry["type"] = string(e.RefType)
				entry["ref"] = e.RefName
			}
		}
		if showDepth {
			entry["depth"] = e.depth
		}
		if e.Sym != "" && !minimal && (!GlobalAXIOutput || full) {
			entry["sym"] = e.Sym
		}
		callers = append(callers, entry)
	}

	payload := map[string]interface{}{
		"symbol":  symbol,
		"callers": callers,
	}
	// TOON always states a total (principle 4); --json keeps `count`.
	if GlobalAXIOutput {
		payload["total"] = len(callers)
	} else {
		payload["count"] = len(callers)
	}
	if truncated {
		payload["truncated"] = true
	}
	addNameMatches(payload, byName, shaped, minimal, full)
	addZeroEdges(payload, zero)
	if err := addStaleness(errW, payload, stale); err != nil {
		return err
	}
	return emitJSON(w, payload, true)
}

// addNameMatches adds by_name and its note, additive keys in every structured
// format (owner decision, EST-12104: --json keeps symbol, count and callers as
// they were). The rows take the callers row shapes plus the receiver. With no
// name matches nothing is added, so the payload is the resolved answer alone;
// total and count never include a name match.
func addNameMatches(payload map[string]interface{}, byName []semantic.RefEdge, shaped, minimal, full bool) {
	if len(byName) == 0 {
		return
	}
	rows := make([]map[string]interface{}, 0, len(byName))
	for _, e := range byName {
		var entry map[string]interface{}
		if shaped {
			entry = map[string]interface{}{
				"file": fmt.Sprintf("%s:%d", e.FilePath, e.StartLine),
				"name": e.Name,
			}
		} else {
			entry = map[string]interface{}{
				"file": e.FilePath,
				"line": e.StartLine,
				"name": e.Name,
			}
			if !minimal {
				entry["type"] = string(e.RefType)
				entry["ref"] = e.RefName
			}
		}
		entry["receiver"] = e.Receiver
		if e.Sym != "" && !minimal && (!GlobalAXIOutput || full) {
			entry["sym"] = e.Sym
		}
		rows = append(rows, entry)
	}
	payload["by_name"] = rows
	payload["note"] = byNameNote
}

type callerRowKey struct {
	file     string
	line     int
	name     string
	ref      string
	refType  semantic.RefType
	receiver string
}

func visibleCallerKey(e semantic.RefEdge) callerRowKey {
	return callerRowKey{e.FilePath, e.StartLine, e.Name, e.RefName, e.RefType, e.Receiver}
}

// dedupeCallerEdges collapses call sites that share a visible caller row.
// Each edge carries the caller's definition line, not the call site or target
// identity, so two calls from one function arrive as identical rows even when
// they reach same-named targets; listing both would say "2 callers" for one.
// Reporting call-site lines themselves is a separate change (plan 28's scope).
func dedupeCallerEdges(edges []semantic.RefEdge) []semantic.RefEdge {
	seen := make(map[callerRowKey]bool, len(edges))
	out := make([]semantic.RefEdge, 0, len(edges))
	for _, e := range edges {
		k := visibleCallerKey(e)
		if seen[k] {
			continue
		}
		seen[k] = true
		out = append(out, e)
	}
	return out
}

// collapseRefEdges reports each referenced name once per referring chunk. A
// method call records both a call edge and a uses_type edge under the same name,
// so listing every edge shows most references twice. The call edge wins where
// both exist; distinct names and same-named referring chunks stay distinct.
func collapseRefEdges(edges []semantic.RefEdge) []semantic.RefEdge {
	type refKey struct {
		chunkID string
		name    string
	}
	position := make(map[refKey]int, len(edges))
	out := make([]semantic.RefEdge, 0, len(edges))

	for _, e := range edges {
		key := refKey{chunkID: e.ChunkID, name: e.RefName}
		i, seen := position[key]
		if !seen {
			position[key] = len(out)
			out = append(out, e)
			continue
		}
		if out[i].RefType != semantic.RefCalls && e.RefType == semantic.RefCalls {
			out[i] = e
		}
	}

	return out
}

// formatRefs prints the references from symbol; zero is as for formatCallers.
func formatRefs(w, errW io.Writer, symbol string, edges []semantic.RefEdge, zero *zeroEdges, stale *semantic.Staleness, jsonOutput, minOutput, full bool) (retErr error) {
	edges = collapseRefEdges(edges)

	if jsonOutput || minOutput || GlobalAXIOutput {
		return writeRefsJSON(w, errW, symbol, edges, zero, stale, minOutput, full)
	}
	defer func() {
		if err := writeStalenessLine(w, stale); retErr == nil {
			retErr = err
		}
	}()

	if len(edges) == 0 {
		if zero != nil {
			_, retErr = fmt.Fprintf(w, "%s (0 references).\n", zero.Message)
			return retErr
		}
		_, retErr = fmt.Fprintf(w, "No references from %s (the symbol may not be indexed)\n", symbol)
		return retErr
	}

	if _, err := fmt.Fprintf(w, "%d reference(s) from %s\n\n", len(edges), symbol); err != nil {
		return err
	}
	for _, e := range edges {
		if e.Resolved() {
			if _, err := fmt.Fprintf(w, "  %-10s %-24s %s:%d\n", e.RefType, e.RefName, e.FilePath, e.StartLine); err != nil {
				return err
			}
			continue
		}
		if _, err := fmt.Fprintf(w, "  %-10s %-24s (external)\n", e.RefType, e.RefName); err != nil {
			return err
		}
	}
	return nil
}

func writeRefsJSON(w, errW io.Writer, symbol string, edges []semantic.RefEdge, zero *zeroEdges, stale *semantic.Staleness, minimal, full bool) error {
	// The default TOON row is the AXI shape (EST-6829): a resolved reference
	// carries file as path:line, ref, resolved and type — four fields; an
	// external one carries ref, resolved and type, because it has no location.
	// `resolved` stays in the default so an external reference never reads as
	// an indexed one with a missing file. The target chunk's name and stable sym
	// live in --full and JSON. --min under TOON goes one field narrower still (it
	// drops type), never wider than the default (EST-6878). --json keeps its
	// pre-AXI fields and --min its own compact rows.
	shaped := GlobalAXIOutput && !minimal && !full
	refs := make([]map[string]interface{}, 0, len(edges))
	for _, e := range edges {
		var entry map[string]interface{}
		if shaped {
			entry = map[string]interface{}{
				"ref":      e.RefName,
				"type":     string(e.RefType),
				"resolved": e.Resolved(),
			}
			if e.Resolved() {
				entry["file"] = fmt.Sprintf("%s:%d", e.FilePath, e.StartLine)
			}
		} else if GlobalAXIOutput && minimal {
			entry = map[string]interface{}{
				"ref":      e.RefName,
				"resolved": e.Resolved(),
			}
			if e.Resolved() {
				entry["file"] = fmt.Sprintf("%s:%d", e.FilePath, e.StartLine)
			}
		} else {
			entry = map[string]interface{}{
				"ref":      e.RefName,
				"type":     string(e.RefType),
				"resolved": e.Resolved(),
			}
			if e.Resolved() {
				entry["file"] = e.FilePath
				entry["line"] = e.StartLine
				if !minimal {
					entry["name"] = e.Name
				}
			}
		}
		if e.Sym != "" && !minimal && (!GlobalAXIOutput || full) {
			entry["sym"] = e.Sym
		}
		refs = append(refs, entry)
	}

	payload := map[string]interface{}{
		"symbol":     symbol,
		"references": refs,
	}
	// TOON always states a total (principle 4); --json keeps `count`.
	if GlobalAXIOutput {
		payload["total"] = len(refs)
	} else {
		payload["count"] = len(refs)
	}
	addZeroEdges(payload, zero)
	if err := addStaleness(errW, payload, stale); err != nil {
		return err
	}
	return emitJSON(w, payload, true)
}

// addZeroEdges puts the diagnosis of an empty answer into --axi output, where
// an agent can branch on the status. --json keeps its schema (board decision,
// 2026-10-31), so it gains no key.
func addZeroEdges(payload map[string]interface{}, zero *zeroEdges) {
	if zero == nil || !GlobalAXIOutput {
		return
	}
	payload["status"] = zero.Status
	payload["message"] = zero.Message
}

// addStaleness carries the staleness: a `stale` object under --axi, and one
// line on errW, the caller's stderr, under --json and --min, whose schema stays
// as it was. nil means the caller did not measure it.
func addStaleness(errW io.Writer, payload map[string]interface{}, stale *semantic.Staleness) error {
	if stale == nil {
		return nil
	}
	if GlobalAXIOutput {
		setAXIStaleness(payload, *stale)
		return nil
	}
	if line := stalenessLine(*stale); line != "" {
		_, err := fmt.Fprintln(errW, line)
		return err
	}
	return nil
}
