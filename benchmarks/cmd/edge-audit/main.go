// Command edge-audit compares the raw reference edges in two SQLite indexes.
// Logical identity deliberately excludes chunk IDs, signatures and line ranges:
// those change when a parser moves a declaration, while the directed edge does
// not. The excluded fields remain attached as diagnostics.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"

	"github.com/samestrin/llm-semantic-axi/v2/internal/semantic"
)

const (
	querySetVersion     = 1
	corpusFileVersion   = 1
	resolvedCalleeLimit = 20
	evenNameLimit       = 20
	notIndexedForEdges  = "not indexed for edges"
)

var noEdgeChunker = map[string]bool{
	"php": true, "ruby": true, "c": true, "cpp": true,
}

type Corpus struct {
	Language string `json:"language"`
	RepoURL  string `json:"repo_url"`
	Commit   string `json:"commit"`
	Root     string `json:"root"`
}

type CorpusFile struct {
	Version int      `json:"version"`
	Corpora []Corpus `json:"corpora"`
}

type SelectionMetadata struct {
	Source          string   `json:"source"`
	ResolvedCallees int      `json:"resolved_callees"`
	EvenNames       int      `json:"even_names"`
	CallerIdentity  string   `json:"caller_identity"`
	EvenPositions   string   `json:"even_positions"`
	Deduplication   string   `json:"deduplication"`
	Limitations     []string `json:"limitations,omitempty"`
}

type QuerySet struct {
	Version   int               `json:"version"`
	Corpus    Corpus            `json:"corpus"`
	Selection SelectionMetadata `json:"selection"`
	Languages []LanguageQueries `json:"languages"`
}

type LanguageQueries struct {
	Language string   `json:"language"`
	Queries  []string `json:"queries"`
}

type Symbol struct {
	Path string `json:"path"`
	Name string `json:"name"`
}

type Endpoint struct {
	Symbol
	ChunkID   string             `json:"chunk_id,omitempty"`
	Type      semantic.ChunkType `json:"type,omitempty"`
	Signature string             `json:"signature,omitempty"`
	StartLine int                `json:"start_line,omitempty"`
	EndLine   int                `json:"end_line,omitempty"`
}

type EdgeDiagnostic struct {
	Source Endpoint `json:"source"`
	Target Endpoint `json:"target"`
}

type edgeKey struct {
	Source  Symbol
	Target  Symbol
	RefType semantic.RefType
	RefName string
}

type LogicalEdge struct {
	Source      Endpoint         `json:"source"`
	Target      Endpoint         `json:"target"`
	RefType     semantic.RefType `json:"ref_type"`
	RefName     string           `json:"ref_name"`
	Occurrences int              `json:"occurrences"`
	Diagnostics []EdgeDiagnostic `json:"diagnostics"`
}

type EdgeCounts struct {
	Callers      int `json:"callers"`
	RefsTotal    int `json:"refs_total"`
	RefsResolved int `json:"refs_resolved"`
}

type Capture struct {
	RawCallers []semantic.RefEdge `json:"raw_callers"`
	RawRefs    []semantic.RefEdge `json:"raw_refs"`
	Callers    []LogicalEdge      `json:"callers"`
	Refs       []LogicalEdge      `json:"refs"`
	Counts     EdgeCounts         `json:"counts"`
}

type QueryReport struct {
	Name             string        `json:"name"`
	Old              Capture       `json:"old"`
	New              Capture       `json:"new"`
	LostCallers      []LogicalEdge `json:"lost_callers"`
	GainedCallers    []LogicalEdge `json:"gained_callers"`
	Lost             []LogicalEdge `json:"lost_refs"`
	Gained           []LogicalEdge `json:"gained_refs"`
	BecameUnresolved []LogicalEdge `json:"became_unresolved"`
}

type LanguageReport struct {
	Language string        `json:"language"`
	Status   string        `json:"status"`
	Queries  []QueryReport `json:"queries,omitempty"`
}

type Report struct {
	Version   int               `json:"version"`
	Corpus    Corpus            `json:"corpus"`
	Selection SelectionMetadata `json:"selection"`
	Languages []LanguageReport  `json:"languages"`
}

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

func run(args []string, stdout, stderr io.Writer) int {
	// A failed write to stderr is dropped: each one reports a failure that
	// already gives a nonzero exit, which it cannot change.
	if len(args) == 0 {
		_, _ = fmt.Fprintln(stderr, "edge-audit: expected audit or select")
		return 2
	}
	var err error
	switch args[0] {
	case "audit":
		err = runAuditCommand(args[1:], stdout)
	case "select":
		err = runSelectCommand(args[1:], stdout)
	default:
		_, _ = fmt.Fprintf(stderr, "edge-audit: unknown command %q; expected audit or select\n", args[0])
		return 2
	}
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 2
		}
		_, _ = fmt.Fprintf(stderr, "edge-audit: %v\n", err)
		return 1
	}
	return 0
}

func runAuditCommand(args []string, stdout io.Writer) error {
	fs := flag.NewFlagSet("edge-audit audit", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	oldDir := fs.String("old", "", "old SQLite index directory")
	newDir := fs.String("new", "", "new SQLite index directory")
	queryPath := fs.String("queries", "", "frozen query JSON file")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *oldDir == "" || *newDir == "" || *queryPath == "" || fs.NArg() != 0 {
		return fmt.Errorf("audit requires -old, -new and -queries and takes no positional arguments")
	}
	var queries QuerySet
	if err := readJSON(*queryPath, &queries); err != nil {
		return err
	}
	report, err := runAudit(context.Background(), *oldDir, *newDir, queries)
	if err != nil {
		return err
	}
	return writeJSON(stdout, report)
}

func runSelectCommand(args []string, stdout io.Writer) error {
	fs := flag.NewFlagSet("edge-audit select", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	oldDir := fs.String("old", "", "old SQLite index directory")
	corporaPath := fs.String("corpora", "", "corpus JSON file")
	language := fs.String("language", "", "corpus language to select")
	output := fs.String("output", "", "write the generated query set here, or - for stdout")
	limitation := fs.String("limitation", "", "record a corpus or old-index selection limitation")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *oldDir == "" || *corporaPath == "" || *language == "" || *output == "" || fs.NArg() != 0 {
		return fmt.Errorf("select requires -old, -corpora, -language and -output and takes no positional arguments")
	}
	var corpora CorpusFile
	if err := readJSON(*corporaPath, &corpora); err != nil {
		return err
	}
	corpus, err := findCorpus(corpora, *language)
	if err != nil {
		return err
	}
	queries, err := selectQuerySet(context.Background(), *oldDir, corpus)
	if err != nil {
		return err
	}
	if *limitation != "" {
		queries.Selection.Limitations = []string{*limitation}
	}
	if *output == "-" {
		return writeJSON(stdout, queries)
	}
	data, err := marshalJSON(queries)
	if err != nil {
		return err
	}
	if err := os.WriteFile(*output, data, 0o644); err != nil {
		return fmt.Errorf("write query set: %w", err)
	}
	return nil
}

func readJSON(filename string, dst any) error {
	data, err := os.ReadFile(filename)
	if err != nil {
		return fmt.Errorf("read %s: %w", filename, err)
	}
	if err := json.Unmarshal(data, dst); err != nil {
		return fmt.Errorf("parse %s: %w", filename, err)
	}
	return nil
}

func marshalJSON(v any) ([]byte, error) {
	data, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return nil, err
	}
	return append(data, '\n'), nil
}

func writeJSON(w io.Writer, v any) error {
	data, err := marshalJSON(v)
	if err != nil {
		return err
	}
	_, err = w.Write(data)
	return err
}

func findCorpus(file CorpusFile, language string) (Corpus, error) {
	if file.Version != corpusFileVersion {
		return Corpus{}, fmt.Errorf("unsupported corpus file version %d", file.Version)
	}
	for _, corpus := range file.Corpora {
		if corpus.Language == language {
			if len(corpus.Commit) != 40 || corpus.RepoURL == "" || corpus.Root == "" {
				return Corpus{}, fmt.Errorf("corpus %s needs a repo URL, immutable commit and root", language)
			}
			return corpus, nil
		}
	}
	return Corpus{}, fmt.Errorf("no corpus for language %q", language)
}

func openIndex(dir string) (*semantic.SQLiteStorage, error) {
	dbPath := filepath.Join(dir, "semantic.db")
	info, err := os.Stat(dbPath)
	if err != nil {
		return nil, fmt.Errorf("open index %s: %w", dir, err)
	}
	if !info.Mode().IsRegular() || info.Size() == 0 {
		return nil, fmt.Errorf("open index %s: semantic.db is not a non-empty regular file", dir)
	}
	storage, err := semantic.NewSQLiteStorage(dbPath, 0)
	if err != nil {
		return nil, fmt.Errorf("open index %s: %w", dir, err)
	}
	stats, err := storage.Stats(context.Background())
	// The audit only reads an index, so a failed close loses nothing; the
	// error being returned is the one to report.
	if err != nil {
		_ = storage.Close()
		return nil, fmt.Errorf("read index stats %s: %w", dir, err)
	}
	if stats.ChunksTotal == 0 {
		_ = storage.Close()
		return nil, fmt.Errorf("index %s holds no chunks", dir)
	}
	return storage, nil
}

func runAudit(ctx context.Context, oldDir, newDir string, queries QuerySet) (Report, error) {
	if queries.Version != querySetVersion {
		return Report{}, fmt.Errorf("unsupported query set version %d", queries.Version)
	}
	oldStorage, err := openIndex(oldDir)
	if err != nil {
		return Report{}, fmt.Errorf("old: %w", err)
	}
	// Both indexes are only read, so a failed close loses nothing.
	defer func() { _ = oldStorage.Close() }()
	newStorage, err := openIndex(newDir)
	if err != nil {
		return Report{}, fmt.Errorf("new: %w", err)
	}
	defer func() { _ = newStorage.Close() }()

	// Each catalog is built on the first query that needs it, so an audit with
	// no edge queries loads nothing and a load error names that first query.
	var oldCatalog, newCatalog map[string]semantic.Chunk
	report := Report{Version: querySetVersion, Corpus: queries.Corpus, Selection: queries.Selection}
	for _, language := range queries.Languages {
		languageReport := LanguageReport{Language: language.Language, Status: "ok"}
		if noEdgeChunker[language.Language] {
			languageReport.Status = notIndexedForEdges
			report.Languages = append(report.Languages, languageReport)
			continue
		}
		for _, name := range language.Queries {
			if oldCatalog == nil {
				if oldCatalog, err = loadChunkCatalog(ctx, oldStorage); err != nil {
					return Report{}, fmt.Errorf("old %s query %q: %w", language.Language, name, err)
				}
			}
			oldCapture, err := captureQuery(ctx, oldStorage, oldCatalog, name)
			if err != nil {
				return Report{}, fmt.Errorf("old %s query %q: %w", language.Language, name, err)
			}
			if newCatalog == nil {
				if newCatalog, err = loadChunkCatalog(ctx, newStorage); err != nil {
					return Report{}, fmt.Errorf("new %s query %q: %w", language.Language, name, err)
				}
			}
			newCapture, err := captureQuery(ctx, newStorage, newCatalog, name)
			if err != nil {
				return Report{}, fmt.Errorf("new %s query %q: %w", language.Language, name, err)
			}
			queryReport := QueryReport{Name: name, Old: oldCapture, New: newCapture}
			queryReport.LostCallers, queryReport.GainedCallers = diffLogicalEdges(oldCapture.Callers, newCapture.Callers)
			queryReport.Lost, queryReport.Gained, queryReport.BecameUnresolved = diffReferences(oldCapture.Refs, newCapture.Refs)
			languageReport.Queries = append(languageReport.Queries, queryReport)
		}
		report.Languages = append(report.Languages, languageReport)
	}
	return report, nil
}

func listedChunks(ctx context.Context, storage *semantic.SQLiteStorage) ([]semantic.Chunk, error) {
	chunks, err := storage.List(ctx, semantic.ListOptions{})
	if err != nil {
		return nil, err
	}
	last, err := storage.GetLastIndex(ctx)
	if err != nil {
		return nil, err
	}
	root := ""
	if last != nil {
		root = last.Root
	}
	for i := range chunks {
		chunks[i].FilePath, err = normalizeRepoPath(chunks[i].FilePath, root)
		if err != nil {
			return nil, err
		}
	}
	return chunks, nil
}

func chunkCatalog(ctx context.Context, storage *semantic.SQLiteStorage) (map[string]semantic.Chunk, error) {
	chunks, err := listedChunks(ctx, storage)
	if err != nil {
		return nil, err
	}
	catalog := make(map[string]semantic.Chunk, len(chunks))
	for _, chunk := range chunks {
		catalog[chunk.ID] = chunk
	}
	return catalog, nil
}

// loadChunkCatalog is a variable so tests can count full chunk loads.
var loadChunkCatalog = chunkCatalog

func captureQuery(ctx context.Context, storage *semantic.SQLiteStorage, catalog map[string]semantic.Chunk, name string) (Capture, error) {
	rawCallers, err := storage.GetCallersByName(ctx, name)
	if err != nil {
		return Capture{}, err
	}
	rawRefs, err := storage.GetRefsByName(ctx, name)
	if err != nil {
		return Capture{}, err
	}
	callers, err := reduceEdges(rawCallers, catalog)
	if err != nil {
		return Capture{}, err
	}
	refs, err := reduceEdges(rawRefs, catalog)
	if err != nil {
		return Capture{}, err
	}
	capture := Capture{RawCallers: rawCallers, RawRefs: rawRefs, Callers: callers, Refs: refs}
	capture.Counts.Callers = len(rawCallers)
	capture.Counts.RefsTotal = len(rawRefs)
	for _, edge := range rawRefs {
		if edge.Resolved() {
			capture.Counts.RefsResolved++
		}
	}
	return capture, nil
}

func normalizeRepoPath(filePath, root string) (string, error) {
	if filePath == "" {
		return "", fmt.Errorf("chunk path is empty")
	}
	if filepath.IsAbs(filePath) {
		if root == "" {
			return "", fmt.Errorf("chunk path %q is absolute but the index has no recorded root", filePath)
		}
		relative, err := filepath.Rel(root, filePath)
		if err != nil {
			return "", fmt.Errorf("make chunk path %q relative to %q: %w", filePath, root, err)
		}
		filePath = relative
	}
	clean := path.Clean(filepath.ToSlash(filePath))
	if clean == "." || clean == ".." || strings.HasPrefix(clean, "../") {
		return "", fmt.Errorf("chunk path %q escapes the indexed root %q", filePath, root)
	}
	return clean, nil
}

func endpoint(chunk semantic.Chunk) (Endpoint, error) {
	filePath, err := normalizeRepoPath(chunk.FilePath, "")
	if err != nil {
		return Endpoint{}, err
	}
	return Endpoint{
		Symbol: Symbol{Path: filePath, Name: chunk.Name}, ChunkID: chunk.ID,
		Type: chunk.Type, Signature: chunk.Signature, StartLine: chunk.StartLine, EndLine: chunk.EndLine,
	}, nil
}

func reduceEdges(raw []semantic.RefEdge, catalog map[string]semantic.Chunk) ([]LogicalEdge, error) {
	byKey := make(map[edgeKey]*LogicalEdge)
	for _, row := range raw {
		sourceChunk, ok := catalog[row.ChunkID]
		if !ok {
			return nil, fmt.Errorf("source chunk %q is missing from the index", row.ChunkID)
		}
		source, err := endpoint(sourceChunk)
		if err != nil {
			return nil, err
		}
		var target Endpoint
		if row.RefTargetID != "" {
			targetChunk, ok := catalog[row.RefTargetID]
			if !ok {
				return nil, fmt.Errorf("target chunk %q is missing from the index", row.RefTargetID)
			}
			target, err = endpoint(targetChunk)
			if err != nil {
				return nil, err
			}
		}
		key := edgeKey{Source: source.Symbol, Target: target.Symbol, RefType: row.RefType, RefName: row.RefName}
		logical := byKey[key]
		if logical == nil {
			logical = &LogicalEdge{Source: source, Target: target, RefType: row.RefType, RefName: row.RefName}
			byKey[key] = logical
		}
		logical.Occurrences++
		logical.Diagnostics = append(logical.Diagnostics, EdgeDiagnostic{Source: source, Target: target})
	}
	edges := make([]LogicalEdge, 0, len(byKey))
	for _, logical := range byKey {
		sort.Slice(logical.Diagnostics, func(i, j int) bool {
			a, b := logical.Diagnostics[i], logical.Diagnostics[j]
			if a.Source.ChunkID != b.Source.ChunkID {
				return a.Source.ChunkID < b.Source.ChunkID
			}
			if a.Target.ChunkID != b.Target.ChunkID {
				return a.Target.ChunkID < b.Target.ChunkID
			}
			return a.Source.StartLine < b.Source.StartLine
		})
		edges = append(edges, *logical)
	}
	sort.Slice(edges, func(i, j int) bool { return logicalLess(edges[i], edges[j]) })
	return edges, nil
}

func logicalLess(a, b LogicalEdge) bool {
	fieldsA := []string{a.Source.Path, a.Source.Name, a.Target.Path, a.Target.Name, string(a.RefType), a.RefName}
	fieldsB := []string{b.Source.Path, b.Source.Name, b.Target.Path, b.Target.Name, string(b.RefType), b.RefName}
	for i := range fieldsA {
		if fieldsA[i] != fieldsB[i] {
			return fieldsA[i] < fieldsB[i]
		}
	}
	return false
}

func keyOf(edge LogicalEdge) edgeKey {
	return edgeKey{Source: edge.Source.Symbol, Target: edge.Target.Symbol, RefType: edge.RefType, RefName: edge.RefName}
}

func diffLogicalEdges(oldEdges, newEdges []LogicalEdge) (lost, gained []LogicalEdge) {
	oldSet := make(map[edgeKey]LogicalEdge, len(oldEdges))
	newSet := make(map[edgeKey]LogicalEdge, len(newEdges))
	for _, edge := range oldEdges {
		oldSet[keyOf(edge)] = edge
	}
	for _, edge := range newEdges {
		newSet[keyOf(edge)] = edge
	}
	for key, edge := range oldSet {
		if _, ok := newSet[key]; !ok {
			lost = append(lost, edge)
		}
	}
	for key, edge := range newSet {
		if _, ok := oldSet[key]; !ok {
			gained = append(gained, edge)
		}
	}
	sort.Slice(lost, func(i, j int) bool { return logicalLess(lost[i], lost[j]) })
	sort.Slice(gained, func(i, j int) bool { return logicalLess(gained[i], gained[j]) })
	return lost, gained
}

func diffReferences(oldEdges, newEdges []LogicalEdge) (lost, gained, becameUnresolved []LogicalEdge) {
	newSet := make(map[edgeKey]LogicalEdge, len(newEdges))
	for _, edge := range newEdges {
		newSet[keyOf(edge)] = edge
	}
	lost, gained = diffLogicalEdges(oldEdges, newEdges)
	kept := make([]LogicalEdge, 0, len(lost))
	for _, oldEdge := range lost {
		if oldEdge.Target.ChunkID == "" {
			kept = append(kept, oldEdge)
			continue
		}
		unresolved := false
		for _, newEdge := range newEdges {
			if newEdge.Target.ChunkID == "" && newEdge.Source.Symbol == oldEdge.Source.Symbol &&
				newEdge.RefType == oldEdge.RefType && newEdge.RefName == oldEdge.RefName {
				unresolved = true
				break
			}
		}
		if unresolved {
			becameUnresolved = append(becameUnresolved, oldEdge)
		} else {
			kept = append(kept, oldEdge)
		}
	}
	sort.Slice(becameUnresolved, func(i, j int) bool { return logicalLess(becameUnresolved[i], becameUnresolved[j]) })
	return kept, gained, becameUnresolved
}

func defaultSelection() SelectionMetadata {
	return SelectionMetadata{
		Source: "old index only", ResolvedCallees: resolvedCalleeLimit, EvenNames: evenNameLimit,
		CallerIdentity: "distinct repository-relative source path and name",
		EvenPositions:  "sort every named chunk in the selected corpus language by name, path and chunk ID bytewise; choose floor(i*N/min(20,N)) for i=0..min(20,N)-1",
		Deduplication:  "union resolved-callee and even-position names, then sort and deduplicate bytewise",
	}
}

func selectQuerySet(ctx context.Context, oldDir string, corpus Corpus) (QuerySet, error) {
	storage, err := openIndex(oldDir)
	if err != nil {
		return QuerySet{}, err
	}
	// The index is only read, so a failed close loses nothing.
	defer func() { _ = storage.Close() }()
	queries := QuerySet{Version: querySetVersion, Corpus: corpus, Selection: defaultSelection()}
	if noEdgeChunker[corpus.Language] {
		queries.Languages = []LanguageQueries{{Language: corpus.Language, Queries: []string{}}}
		return queries, nil
	}
	names, err := selectLanguageQueries(ctx, storage, corpus.Language, resolvedCalleeLimit, evenNameLimit)
	if err != nil {
		return QuerySet{}, err
	}
	queries.Languages = []LanguageQueries{{Language: corpus.Language, Queries: names}}
	return queries, nil
}

func orderNamedChunks(named []semantic.Chunk) {
	sort.Slice(named, func(i, j int) bool {
		if named[i].Name != named[j].Name {
			return named[i].Name < named[j].Name
		}
		if named[i].FilePath != named[j].FilePath {
			return named[i].FilePath < named[j].FilePath
		}
		return named[i].ID < named[j].ID
	})
}

func selectLanguageQueries(ctx context.Context, storage *semantic.SQLiteStorage, language string, calleeLimit, evenLimit int) ([]string, error) {
	chunks, err := listedChunks(ctx, storage)
	if err != nil {
		return nil, err
	}
	var named []semantic.Chunk
	byName := make(map[string]bool)
	for _, chunk := range chunks {
		if chunk.Name == "" || !languageMatches(language, chunk.Language) {
			continue
		}
		named = append(named, chunk)
		byName[chunk.Name] = true
	}
	if len(named) == 0 {
		return nil, fmt.Errorf("old index has no named %s chunks", language)
	}

	type rankedName struct {
		name    string
		callers int
	}
	var ranked []rankedName
	if !noEdgeChunker[language] && calleeLimit > 0 {
		catalog := make(map[string]semantic.Chunk, len(chunks))
		for _, chunk := range chunks {
			catalog[chunk.ID] = chunk
		}
		for name := range byName {
			raw, err := storage.GetCallersByName(ctx, name)
			if err != nil {
				return nil, err
			}
			callers := make(map[Symbol]bool)
			for _, row := range raw {
				target, ok := catalog[row.RefTargetID]
				if !ok || !languageMatches(language, target.Language) {
					continue
				}
				source, ok := catalog[row.ChunkID]
				if !ok {
					return nil, fmt.Errorf("source chunk %q is missing from the old index", row.ChunkID)
				}
				filePath, err := normalizeRepoPath(source.FilePath, "")
				if err != nil {
					return nil, err
				}
				callers[Symbol{Path: filePath, Name: source.Name}] = true
			}
			if len(callers) > 0 {
				ranked = append(ranked, rankedName{name: name, callers: len(callers)})
			}
		}
	}
	sort.Slice(ranked, func(i, j int) bool {
		if ranked[i].callers != ranked[j].callers {
			return ranked[i].callers > ranked[j].callers
		}
		return ranked[i].name < ranked[j].name
	})
	if len(ranked) > calleeLimit {
		ranked = ranked[:calleeLimit]
	}

	orderNamedChunks(named)
	selected := make(map[string]bool)
	for _, item := range ranked {
		selected[item.name] = true
	}
	if evenLimit > 0 {
		count := evenLimit
		if len(named) < count {
			count = len(named)
		}
		for i := 0; i < count; i++ {
			selected[named[i*len(named)/count].Name] = true
		}
	}
	names := make([]string, 0, len(selected))
	for name := range selected {
		names = append(names, name)
	}
	sort.Strings(names)
	return names, nil
}

func languageMatches(language, extension string) bool {
	families := map[string][]string{
		"go": {"go"}, "python": {"py", "pyw", "pyi"},
		"javascript": {"js", "jsx", "mjs", "cjs"}, "typescript": {"ts", "tsx", "mts", "cts"},
		"rust": {"rs"}, "java": {"java"}, "csharp": {"cs"}, "kotlin": {"kt", "kts"},
		"php": {"php", "phtml", "php5", "php7"}, "ruby": {"rb"}, "c": {"c"},
		"cpp": {"cpp", "cxx", "cc", "hpp", "hxx", "hh", "h"},
	}
	for _, candidate := range families[language] {
		if extension == candidate {
			return true
		}
	}
	return false
}
