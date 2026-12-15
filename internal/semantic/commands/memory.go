package commands

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/samestrin/llm-semantic-axi/v2/internal/semantic"
	"github.com/spf13/cobra"
	"gopkg.in/yaml.v3"
)

func memoryCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "memory",
		Short: "Manage learned decisions and clarifications",
		Long: `Memory commands for storing, searching, and managing
learned decisions and clarifications in the semantic database.

Commands:
  store   - Store a question/answer memory
  search  - Semantic search of stored memories
  promote - Append a memory entry to CLAUDE.md
  import  - Migrate from clarification-tracking.yaml`,
	}

	cmd.AddCommand(memoryStoreCmd())
	cmd.AddCommand(memorySearchCmd())
	cmd.AddCommand(memoryPromoteCmd())
	cmd.AddCommand(memoryImportCmd())
	cmd.AddCommand(memoryListCmd())
	cmd.AddCommand(memoryDeleteCmd())
	cmd.AddCommand(memoryStatsCmd())

	return cmd
}

// ===== MEMORY STORE COMMAND =====

func memoryStoreCmd() *cobra.Command {
	var (
		question   string
		answer     string
		tags       string
		source     string
		filePath   string
		force      bool
		sprints    string
		files      string
		jsonOutput bool
		minOutput  bool
		full       bool
	)

	cmd := &cobra.Command{
		Use:   "store",
		Short: "Store a question/answer memory",
		Long: `Store a learned decision or clarification in the semantic database.
The question and answer text is embedded for later semantic search.

Example:
  llm-semantic memory store -q "How should auth tokens be handled?" -a "Use JWT with 24h expiry"`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			return runMemoryStore(cmd.Context(), memoryStoreOpts{
				question:   question,
				answer:     answer,
				tags:       tags,
				source:     source,
				filePath:   filePath,
				force:      force,
				sprints:    sprints,
				files:      files,
				jsonOutput: jsonOutput,
				minOutput:  minOutput,
				full:       full,
			})
		},
	}

	cmd.Flags().StringVarP(&question, "question", "q", "", "Question or decision (required)")
	cmd.Flags().StringVarP(&answer, "answer", "a", "", "Answer or decision made (required)")
	cmd.Flags().StringVarP(&tags, "tags", "t", "", "Comma-separated context tags")
	cmd.Flags().StringVarP(&source, "source", "s", "manual", "Origin source")
	cmd.Flags().StringVarP(&filePath, "file-path", "f", "", "Write memory as markdown file at this path")
	cmd.Flags().BoolVar(&force, "force", false, "Replace an existing --file-path file")
	cmd.Flags().StringVar(&sprints, "sprints", "", "Comma-separated sprint references (e.g., 'sprint-42,sprint-43')")
	cmd.Flags().StringVar(&files, "files", "", "Comma-separated file references (e.g., 'src/auth.ts,src/db.go')")
	cmd.Flags().BoolVar(&jsonOutput, "json", false, "Output as JSON")
	cmd.Flags().BoolVar(&minOutput, "min", false, "Minimal output format")
	cmd.Flags().BoolVar(&full, "full", false, "Print the whole stored answer instead of cutting it at 200 characters")

	_ = cmd.MarkFlagRequired("question") // The flag is registered immediately above.
	_ = cmd.MarkFlagRequired("answer")   // The flag is registered immediately above.

	return cmd
}

type memoryStoreOpts struct {
	question   string
	answer     string
	tags       string
	source     string
	filePath   string
	force      bool
	sprints    string
	files      string
	jsonOutput bool
	minOutput  bool
	full       bool
}

// checkMemoryFilePath refuses a --file-path that is a symlink (even with
// --force) or an existing file without --force. `memory store -f` overwrote
// an existing file and wrote through a symlink without asking.
func checkMemoryFilePath(path string, force bool) error {
	info, err := os.Lstat(path)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("cannot check --file-path %s: %w", path, err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		target, _ := os.Readlink(path)
		return fmt.Errorf("--file-path %s is a symlink to %s, refusing to write through it", path, target)
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("--file-path %s exists and is not a regular file, refusing to write it", path)
	}
	if !force {
		return withHelp(fmt.Errorf("--file-path %s already exists, refusing to overwrite it", path),
			"Pass --force to replace it, or choose another --file-path")
	}
	return nil
}

func runMemoryStore(ctx context.Context, opts memoryStoreOpts) (retErr error) {
	if opts.filePath != "" {
		if err := checkMemoryFilePath(opts.filePath, opts.force); err != nil {
			return err
		}
	}

	// Find index path (only needed for sqlite)
	indexPath := ""
	if storageType == "" || storageType == "sqlite" {
		indexPath = findIndexPath()
		if indexPath == "" {
			// Create default index path
			indexPath = ".index/semantic.db"
		}
	}

	// Create embedder
	embedder, err := createEmbedder()
	if err != nil {
		return fmt.Errorf("failed to create embedder: %w", err)
	}

	// Get embedding dimension
	embeddingDim, err := probeEmbeddingDim(ctx, embedder)
	if err != nil {
		return err
	}

	// Open storage
	storage, err := createStorage(indexPath, embeddingDim)
	if err != nil {
		return fmt.Errorf("failed to open storage: %w", err)
	}
	cleanup := &mutationCleanup{storage: storage}
	defer deferMutationCleanup(cleanup, &retErr)

	// Create memory entry
	entry := semantic.NewMemoryEntry(opts.question, opts.answer)
	if opts.tags != "" {
		entry.Tags = strings.Split(opts.tags, ",")
		for i := range entry.Tags {
			entry.Tags[i] = strings.TrimSpace(entry.Tags[i])
		}
	}
	entry.Source = opts.source
	if opts.sprints != "" {
		entry.Sprints = strings.Split(opts.sprints, ",")
		for i := range entry.Sprints {
			entry.Sprints[i] = strings.TrimSpace(entry.Sprints[i])
		}
	}
	if opts.files != "" {
		entry.Files = strings.Split(opts.files, ",")
		for i := range entry.Files {
			entry.Files[i] = strings.TrimSpace(entry.Files[i])
		}
	}

	// Generate embedding
	embedding, err := embedder.Embed(ctx, entry.EmbeddingText())
	if err != nil {
		return fmt.Errorf("failed to generate embedding: %w", err)
	}

	// Write markdown file if file_path is provided (before DB store for fail-fast)
	if opts.filePath != "" {
		entry.FilePath = opts.filePath
		if dir := filepath.Dir(opts.filePath); dir != "." {
			if err := os.MkdirAll(dir, 0755); err != nil {
				return fmt.Errorf("failed to create directory for memory file: %w", err)
			}
		}
		// Checked again here, after the embedding call, so a symlink swapped in
		// meanwhile is not followed.
		if err := checkMemoryFilePath(opts.filePath, opts.force); err != nil {
			return err
		}
		if err := os.WriteFile(opts.filePath, []byte(entry.MemoryFileContent()), 0644); err != nil {
			return fmt.Errorf("failed to write memory file: %w", err)
		}
	}

	// Store the entry
	if err := storage.StoreMemory(ctx, *entry, embedding); err != nil {
		return fmt.Errorf("failed to store memory: %w", err)
	}

	if err := cleanup.finish(); err != nil {
		return err
	}

	// Output result
	if opts.jsonOutput || opts.minOutput || GlobalAXIOutput {
		result := map[string]interface{}{
			"status": "stored",
			"id":     entry.ID,
		}
		if !opts.minOutput {
			result["question"] = entry.Question
			// The default TOON confirmation cuts the echoed answer like any
			// other content; the database holds it whole either way.
			if GlobalAXIOutput && !opts.full {
				result["answer"] = axiCut(entry.Answer)
			} else {
				result["answer"] = entry.Answer
			}
		}
		if opts.filePath != "" {
			result["file_path"] = opts.filePath
		}
		return emitStdout(result)
	}

	fmt.Printf("Memory stored: %s\n", entry.ID)
	return nil
}

// ===== MEMORY SEARCH COMMAND =====

func memorySearchCmd() *cobra.Command {
	var (
		topK          int
		threshold     float64
		tags          string
		status        string
		jsonOutput    bool
		minOutput     bool
		full          bool
		decay         bool
		decayHalfLife float64
		hybrid        bool
	)

	cmd := &cobra.Command{
		Use:   "search <query>",
		Short: "Semantic search of stored memories",
		Long: `Search stored memories using natural language queries.
Returns ranked results based on semantic similarity.

Example:
  llm-semantic memory search "authentication" --top 5`,
		Args: cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			query := strings.Join(args, " ")
			return runMemorySearch(cmd.Context(), memorySearchOpts{
				query:         query,
				topK:          topK,
				threshold:     float32(threshold),
				tags:          tags,
				status:        status,
				jsonOutput:    jsonOutput,
				minOutput:     minOutput,
				full:          full,
				decay:         decay,
				decayHalfLife: decayHalfLife,
				hybrid:        hybrid,
			})
		},
	}

	cmd.Flags().IntVarP(&topK, "top", "n", 10, "Number of results to return")
	cmd.Flags().Float64VarP(&threshold, "threshold", "t", 0.0, "Minimum similarity score (0.0-1.0)")
	cmd.Flags().StringVar(&tags, "tags", "", "Filter by tags (comma-separated)")
	cmd.Flags().StringVar(&status, "status", "", "Filter by status (pending, promoted)")
	cmd.Flags().BoolVar(&jsonOutput, "json", false, "Output results as JSON")
	cmd.Flags().BoolVar(&minOutput, "min", false, "Minimal/token-optimized TOON or JSON payload")
	cmd.Flags().BoolVar(&full, "full", false, "Return every field and the whole text of each memory")
	cmd.Flags().BoolVar(&decay, "decay", false, "Apply temporal decay (recent memories score higher)")
	cmd.Flags().Float64Var(&decayHalfLife, "decay-half-life", 90.0, "Decay half-life in days (default: 90)")
	cmd.Flags().BoolVar(&hybrid, "hybrid", false, "Enable hybrid search (dense + lexical BM25 with RRF fusion)")

	return cmd
}

type memorySearchOpts struct {
	query         string
	topK          int
	threshold     float32
	tags          string
	status        string
	jsonOutput    bool
	minOutput     bool
	full          bool
	decay         bool
	decayHalfLife float64
	hybrid        bool
}

func runMemorySearch(ctx context.Context, opts memorySearchOpts) (retErr error) {
	// Find index path (only needed for sqlite)
	indexPath := ""
	if storageType == "" || storageType == "sqlite" {
		indexPath = findIndexPath()
		if indexPath == "" {
			return withHelp(fmt.Errorf("semantic index not found. Run 'llm-semantic memory store' first"), memoryMissingHelp...)
		}
	}

	// Create embedder
	embedder, err := createEmbedder()
	if err != nil {
		return fmt.Errorf("failed to create embedder: %w", err)
	}

	// Get embedding dimension
	embeddingDim, err := probeEmbeddingDim(ctx, embedder)
	if err != nil {
		return err
	}

	// Open storage
	storage, err := createStorage(indexPath, embeddingDim)
	if err != nil {
		return fmt.Errorf("failed to open storage: %w", err)
	}
	cleanup := &mutationCleanup{storage: storage}
	defer deferMutationCleanup(cleanup, &retErr)

	// Parse tags filter
	var tagsList []string
	if opts.tags != "" {
		tagsList = strings.Split(opts.tags, ",")
		for i := range tagsList {
			tagsList[i] = strings.TrimSpace(tagsList[i])
		}
	}

	searchOpts := semantic.MemorySearchOptions{
		TopK:      opts.topK,
		Threshold: opts.threshold,
		Tags:      tagsList,
		Status:    semantic.MemoryStatus(opts.status),
	}

	var results []semantic.MemorySearchResult

	if opts.hybrid {
		// Hybrid search: dense + lexical with RRF fusion
		var decay *semantic.TemporalDecayConfig
		if opts.decay {
			decayCfg := semantic.TemporalDecayConfig{
				HalfLifeDays: opts.decayHalfLife,
				Enabled:      true,
			}
			if err := semantic.ValidateTemporalDecayConfig(decayCfg); err != nil {
				return fmt.Errorf("invalid decay config: %w", err)
			}
			decay = &decayCfg
		}
		results, err = semantic.HybridSearchMemory(ctx, storage, embedder, opts.query, semantic.HybridMemorySearchOptions{
			MemorySearchOptions: searchOpts,
			Decay:               decay,
		})
		if err != nil {
			return fmt.Errorf("hybrid search failed: %w", err)
		}
	} else {
		// Dense-only search
		queryEmbedding, embedErr := embedder.Embed(ctx, opts.query)
		if embedErr != nil {
			return fmt.Errorf("failed to generate query embedding: %w", embedErr)
		}
		results, err = storage.SearchMemory(ctx, queryEmbedding, searchOpts)
		if err != nil {
			return fmt.Errorf("search failed: %w", err)
		}

		// Apply temporal decay if enabled (for non-hybrid mode)
		if opts.decay && len(results) > 0 {
			decayCfg := semantic.TemporalDecayConfig{
				HalfLifeDays: opts.decayHalfLife,
				Enabled:      true,
			}
			if validateErr := semantic.ValidateTemporalDecayConfig(decayCfg); validateErr != nil {
				return fmt.Errorf("invalid decay config: %w", validateErr)
			}
			semantic.ApplyTemporalDecay(results, decayCfg, time.Now())
			sort.Slice(results, func(i, j int) bool {
				return results[i].Score > results[j].Score
			})
		}
	}

	// Track retrieval stats (automatic for memory profile)
	if len(results) > 0 {
		if tracker, ok := storage.(semantic.MemoryStatsTracker); ok {
			// Build retrieval batch
			retrievals := make([]semantic.MemoryRetrieval, len(results))
			for i, r := range results {
				retrievals[i] = semantic.MemoryRetrieval{
					MemoryID: r.Entry.ID,
					Score:    r.Score,
				}
			}
			// Track in background - don't fail search if tracking fails
			if err := tracker.TrackMemoryRetrievalBatch(ctx, retrievals, opts.query); err != nil {
				// Log error but don't fail the search
				fmt.Fprintf(os.Stderr, "Warning: failed to track retrieval stats: %v\n", err)
			}
		}
	}

	storeEmpty, err := zeroResultsMemoryStoreEmpty(ctx, storage, len(results))
	if err != nil {
		return err
	}

	if err := cleanup.finish(); err != nil {
		return err
	}

	// Output results
	if opts.jsonOutput || opts.minOutput || GlobalAXIOutput {
		if GlobalAXIOutput {
			var rows any
			switch {
			case opts.full:
				rows = results
			case opts.minOutput:
				rows = memoryRows(results, true)
			default:
				rows = axiMemoryRows(results)
			}
			payload := axiResultList(opts.query, rows, len(results), memoryResultHelp(len(results)))
			if len(results) == 0 {
				markMemoryZeroResults(payload, storeEmpty)
			}
			payload["stale"] = axiStalenessNotApplicable()
			return emitStdout(payload)
		}
		return outputMemoryJSON(results, opts.minOutput)
	}
	if storeEmpty {
		fmt.Println(emptyMemoryStoreMessage)
		return nil
	}
	return outputMemoryText(opts.query, results)
}

// zeroResultsMemoryStoreEmpty checks an empty answer: true when the memory
// store holds no entry at all. It asks without the search's filters, because a
// filter that excludes every entry matched nothing; it did not search nothing.
func zeroResultsMemoryStoreEmpty(ctx context.Context, storage semantic.Storage, total int) (bool, error) {
	if total > 0 {
		return false, nil
	}
	entries, err := storage.ListMemory(ctx, semantic.MemoryListOptions{Limit: 1})
	if err != nil {
		return false, fmt.Errorf("failed to check the memory store: %w", err)
	}
	return len(entries) == 0, nil
}

// emptyMemoryStoreMessage is the sentence memory search prints over a store
// with no entries, in plain and --axi alike.
const emptyMemoryStoreMessage = "The memory store is empty, so nothing was searched. Run `llm-semantic memory store` to add an entry."

// markMemoryZeroResults gives an empty --axi memory answer a status an agent
// can branch on: store_empty when there was nothing to search, no_match
// otherwise.
func markMemoryZeroResults(payload map[string]any, storeEmpty bool) {
	if storeEmpty {
		payload["status"] = "store_empty"
		payload["message"] = emptyMemoryStoreMessage
		payload["help"] = []string{"Run `llm-semantic memory store --question <q> --answer <a>` to add an entry"}
		return
	}
	payload["status"] = "no_match"
}

// axiMemoryRows is the default --axi memory row: id, question, score and the
// answer cut with a size hint. --full restores the whole entry.
func axiMemoryRows(results []semantic.MemorySearchResult) []map[string]any {
	rows := make([]map[string]any, len(results))
	for i, r := range results {
		rows[i] = map[string]any{
			"id":       r.Entry.ID,
			"question": axiCut(r.Entry.Question),
			"score":    r.Score,
			"answer":   axiCut(r.Entry.Answer),
		}
	}
	return rows
}

func outputMemoryJSON(results []semantic.MemorySearchResult, minimal bool) error {
	return emitStdout(memoryRows(results, minimal))
}

// memoryRows is the result list --json, --min and --axi print.
func memoryRows(results []semantic.MemorySearchResult, minimal bool) any {
	if minimal {
		minResults := make([]map[string]interface{}, len(results))
		for i, r := range results {
			minResults[i] = map[string]interface{}{
				"id": r.Entry.ID,
				"q":  truncate(r.Entry.Question, 50),
				"s":  r.Score,
			}
		}
		return minResults
	}

	return results
}

func outputMemoryText(query string, results []semantic.MemorySearchResult) error {
	if len(results) == 0 {
		fmt.Printf("%s (0 results).\n", noResultsFor(query))
		return nil
	}

	fmt.Printf("%s for %q\n\n", resultCount(len(results)), query)

	for i, r := range results {
		fmt.Printf("%d. [%s] Score: %.4f\n", i+1, r.Entry.ID, r.Score)
		fmt.Printf("   Q: %s\n", r.Entry.Question)
		fmt.Printf("   A: %s\n", r.Entry.Answer)
		if len(r.Entry.Tags) > 0 {
			fmt.Printf("   Tags: %s\n", strings.Join(r.Entry.Tags, ", "))
		}
		fmt.Println()
	}

	return nil
}

func truncate(s string, maxLen int) string {
	if len(s) <= maxLen {
		return s
	}
	return s[:maxLen] + "..."
}

// ===== MEMORY PROMOTE COMMAND =====

func memoryPromoteCmd() *cobra.Command {
	var (
		target     string
		section    string
		force      bool
		jsonOutput bool
		minOutput  bool
	)

	cmd := &cobra.Command{
		Use:   "promote <id>",
		Short: "Append a memory entry to CLAUDE.md",
		Long: `Promote a memory entry by appending it to a CLAUDE.md file.
Updates the entry's status to 'promoted'.

Example:
  llm-semantic memory promote mem-abc123 --target ./CLAUDE.md`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runMemoryPromote(cmd.Context(), memoryPromoteOpts{
				id:         args[0],
				target:     target,
				section:    section,
				force:      force,
				jsonOutput: jsonOutput,
				minOutput:  minOutput,
			})
		},
	}

	cmd.Flags().StringVar(&target, "target", "", "Target CLAUDE.md file path (required)")
	cmd.Flags().StringVar(&section, "section", "Learned Clarifications", "Section header to append under")
	cmd.Flags().BoolVar(&force, "force", false, "Re-promote even if already promoted")
	cmd.Flags().BoolVar(&jsonOutput, "json", false, "Output as JSON")
	cmd.Flags().BoolVar(&minOutput, "min", false, "Minimal output format")

	_ = cmd.MarkFlagRequired("target") // The flag is registered immediately above.

	return cmd
}

type memoryPromoteOpts struct {
	id         string
	target     string
	section    string
	force      bool
	jsonOutput bool
	minOutput  bool
}

func runMemoryPromote(ctx context.Context, opts memoryPromoteOpts) (retErr error) {
	// Find index path (only needed for sqlite)
	indexPath := ""
	if storageType == "" || storageType == "sqlite" {
		indexPath = findIndexPath()
		if indexPath == "" {
			return withHelp(fmt.Errorf("semantic index not found. Run 'llm-semantic memory store' first"), memoryMissingHelp...)
		}
	}

	// Create embedder for storage dimension
	embedder, err := createEmbedder()
	if err != nil {
		return fmt.Errorf("failed to create embedder: %w", err)
	}

	embeddingDim, err := probeEmbeddingDim(ctx, embedder)
	if err != nil {
		return err
	}

	// Open storage
	storage, err := createStorage(indexPath, embeddingDim)
	if err != nil {
		return fmt.Errorf("failed to open storage: %w", err)
	}
	cleanup := &mutationCleanup{storage: storage}
	defer deferMutationCleanup(cleanup, &retErr)

	// Get the memory entry
	entry, err := storage.GetMemory(ctx, opts.id)
	if err != nil {
		return fmt.Errorf("failed to get memory: %w", err)
	}

	// Check if already promoted
	if entry.Status == semantic.MemoryStatusPromoted && !opts.force {
		return fmt.Errorf("memory %s is already promoted. Use --force to re-promote", opts.id)
	}

	// Format as markdown
	markdown := fmt.Sprintf("\n- **Q:** %s **A:** %s", entry.Question, entry.Answer)
	if len(entry.Tags) > 0 {
		markdown += fmt.Sprintf(" _(Tags: %s)_", strings.Join(entry.Tags, ", "))
	}
	markdown += "\n"

	// Read existing file or create new
	content, err := os.ReadFile(opts.target)
	if err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("failed to read target file: %w", err)
	}

	// Find or create section
	sectionHeader := fmt.Sprintf("## %s", opts.section)
	fileContent := string(content)
	if !strings.Contains(fileContent, sectionHeader) {
		// Append section at the end
		fileContent += fmt.Sprintf("\n%s\n", sectionHeader)
	}

	// Insert entry under section
	sectionIdx := strings.Index(fileContent, sectionHeader)
	insertIdx := sectionIdx + len(sectionHeader)
	// Find end of line
	for insertIdx < len(fileContent) && fileContent[insertIdx] != '\n' {
		insertIdx++
	}
	if insertIdx < len(fileContent) {
		insertIdx++ // Move past newline
	}

	// Insert markdown
	fileContent = fileContent[:insertIdx] + markdown + fileContent[insertIdx:]

	// Write back
	if err := os.WriteFile(opts.target, []byte(fileContent), 0644); err != nil {
		return fmt.Errorf("failed to write target file: %w", err)
	}

	// Update entry status
	entry.Status = semantic.MemoryStatusPromoted
	embedding, _ := embedder.Embed(ctx, entry.EmbeddingText())
	if err := storage.StoreMemory(ctx, *entry, embedding); err != nil {
		// Log but don't fail - the promotion succeeded
		fmt.Fprintf(os.Stderr, "Warning: failed to update memory status: %v\n", err)
	}

	if err := cleanup.finish(); err != nil {
		return err
	}

	// Output result
	if opts.jsonOutput || opts.minOutput || GlobalAXIOutput {
		result := map[string]interface{}{
			"status":   "promoted",
			"id":       entry.ID,
			"target":   opts.target,
			"promoted": true,
		}
		return emitStdout(result)
	}

	fmt.Printf("Promoted memory %s to %s\n", opts.id, opts.target)
	return nil
}

// ===== MEMORY IMPORT COMMAND =====

func memoryImportCmd() *cobra.Command {
	var (
		source     string
		dryRun     bool
		force      bool
		jsonOutput bool
		minOutput  bool
	)

	cmd := &cobra.Command{
		Use:   "import",
		Short: "Migrate from clarification-tracking.yaml",
		Long: `Import clarifications from an existing YAML file into the semantic memory.
Generates embeddings for each entry and stores them for semantic search.

Example:
  llm-semantic memory import --source ./clarification-tracking.yaml`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			return runMemoryImport(cmd.Context(), memoryImportOpts{
				source:     source,
				dryRun:     dryRun,
				force:      force,
				jsonOutput: jsonOutput,
				minOutput:  minOutput,
			})
		},
	}

	cmd.Flags().StringVar(&source, "source", "", "Path to clarification YAML file (required)")
	cmd.Flags().BoolVar(&dryRun, "dry-run", false, "Preview without writing")
	cmd.Flags().BoolVar(&force, "force", false, "Overwrite existing entries with same ID")
	cmd.Flags().BoolVar(&jsonOutput, "json", false, "Output as JSON")
	cmd.Flags().BoolVar(&minOutput, "min", false, "Minimal output format")

	_ = cmd.MarkFlagRequired("source") // The flag is registered immediately above.

	return cmd
}

type memoryImportOpts struct {
	source     string
	dryRun     bool
	force      bool
	jsonOutput bool
	minOutput  bool
}

// ClarificationEntry represents an entry in clarification-tracking.yaml
type ClarificationEntry struct {
	ID                string   `yaml:"id"`
	CanonicalQuestion string   `yaml:"canonical_question"`
	CurrentAnswer     string   `yaml:"current_answer"`
	ContextTags       []string `yaml:"context_tags"`
	SprintID          string   `yaml:"sprint_id"`
	Occurrences       int      `yaml:"occurrences"`
	Status            string   `yaml:"status"`
	CreatedAt         string   `yaml:"created_at"`
	UpdatedAt         string   `yaml:"updated_at"`
}

// ClarificationFile represents the structure of clarification-tracking.yaml
type ClarificationFile struct {
	Entries []ClarificationEntry `yaml:"entries"`
}

// maxImportSourceSize caps the clarification YAML memory import reads.
const maxImportSourceSize = 16 << 20

// readImportSource reads a memory import source that is a regular file no
// larger than maxImportSourceSize.
func readImportSource(path string) ([]byte, error) {
	// Checked before opening: opening a FIFO blocks until a writer appears.
	// os.Stat follows a symlink, so a link to a FIFO is refused too.
	if info, err := os.Stat(path); err == nil && !info.Mode().IsRegular() {
		return nil, fmt.Errorf("--source %s is not a regular file", path)
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("failed to read source file: %w", err)
	}
	// The source is read-only; closing it cannot flush imported data.
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil {
		return nil, fmt.Errorf("failed to read source file: %w", err)
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("--source %s is not a regular file", path)
	}
	if info.Size() > maxImportSourceSize {
		return nil, fmt.Errorf("--source %s is larger than %d bytes", path, maxImportSourceSize)
	}
	data, err := io.ReadAll(io.LimitReader(f, maxImportSourceSize+1))
	if err != nil {
		return nil, fmt.Errorf("failed to read source file: %w", err)
	}
	if len(data) > maxImportSourceSize {
		return nil, fmt.Errorf("--source %s is larger than %d bytes", path, maxImportSourceSize)
	}
	return data, nil
}

func runMemoryImport(ctx context.Context, opts memoryImportOpts) (retErr error) {
	// Read and parse YAML. Only a regular file up to the cap is read:
	// --source /dev/zero hung reading forever.
	data, err := readImportSource(opts.source)
	if err != nil {
		return err
	}

	var clarFile ClarificationFile
	if err := yaml.Unmarshal(data, &clarFile); err != nil {
		return fmt.Errorf("failed to parse YAML: %w", err)
	}

	if len(clarFile.Entries) == 0 {
		fmt.Println("No entries found in source file.")
		return nil
	}

	if opts.dryRun {
		fmt.Printf("Dry run: would import %d entries\n", len(clarFile.Entries))
		for i, e := range clarFile.Entries {
			fmt.Printf("  %d. [%s] %s\n", i+1, e.ID, truncate(e.CanonicalQuestion, 60))
		}
		return nil
	}

	// Find index path (only needed for sqlite)
	indexPath := ""
	if storageType == "" || storageType == "sqlite" {
		indexPath = findIndexPath()
		if indexPath == "" {
			// Create default index path
			indexPath = ".index/semantic.db"
		}
	}

	// Create embedder
	embedder, err := createEmbedder()
	if err != nil {
		return fmt.Errorf("failed to create embedder: %w", err)
	}

	// Get embedding dimension
	embeddingDim, err := probeEmbeddingDim(ctx, embedder)
	if err != nil {
		return err
	}

	// Open storage
	storage, err := createStorage(indexPath, embeddingDim)
	if err != nil {
		return fmt.Errorf("failed to open storage: %w", err)
	}
	cleanup := &mutationCleanup{storage: storage}
	defer deferMutationCleanup(cleanup, &retErr)

	// Import entries
	var imported, skipped, errors int
	for i, clar := range clarFile.Entries {
		// Convert to MemoryEntry
		entry := &semantic.MemoryEntry{
			ID:          clar.ID,
			Question:    clar.CanonicalQuestion,
			Answer:      clar.CurrentAnswer,
			Tags:        clar.ContextTags,
			Source:      clar.SprintID,
			Occurrences: clar.Occurrences,
			CreatedAt:   clar.CreatedAt,
			UpdatedAt:   clar.UpdatedAt,
		}
		if entry.ID == "" {
			entry.ID = entry.GenerateID()
		}
		if clar.Status == "promoted" {
			entry.Status = semantic.MemoryStatusPromoted
		} else {
			entry.Status = semantic.MemoryStatusPending
		}

		// Check if exists
		if !opts.force {
			_, err := storage.GetMemory(ctx, entry.ID)
			if err == nil {
				skipped++
				continue
			}
		}

		// Generate embedding
		embedding, err := embedder.Embed(ctx, entry.EmbeddingText())
		if err != nil {
			fmt.Fprintf(os.Stderr, "Warning: failed to embed entry %d: %v\n", i+1, err)
			errors++
			continue
		}

		// Store
		if err := storage.StoreMemory(ctx, *entry, embedding); err != nil {
			fmt.Fprintf(os.Stderr, "Warning: failed to store entry %d: %v\n", i+1, err)
			errors++
			continue
		}

		imported++
	}

	if err := cleanup.finish(); err != nil {
		return err
	}

	// Output result
	if opts.jsonOutput || opts.minOutput || GlobalAXIOutput {
		result := map[string]interface{}{
			"imported": imported,
			"skipped":  skipped,
			"errors":   errors,
			"total":    len(clarFile.Entries),
		}
		return emitStdout(result)
	}

	fmt.Printf("Import complete: %d imported, %d skipped, %d errors (total: %d)\n",
		imported, skipped, errors, len(clarFile.Entries))
	return nil
}

// ===== MEMORY LIST COMMAND =====

func memoryListCmd() *cobra.Command {
	var (
		limit      int
		status     string
		jsonOutput bool
		minOutput  bool
		full       bool
	)

	cmd := &cobra.Command{
		Use:   "list",
		Short: "List stored memories",
		Long: `List all stored memories with optional filtering.

Example:
  llm-semantic memory list --limit 20 --status pending`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			return runMemoryList(cmd.Context(), memoryListOpts{
				limit:      limit,
				status:     status,
				jsonOutput: jsonOutput,
				minOutput:  minOutput,
				full:       full,
			})
		},
	}

	cmd.Flags().IntVarP(&limit, "limit", "l", 50, "Maximum number of entries to return")
	cmd.Flags().StringVar(&status, "status", "", "Filter by status (pending, promoted)")
	cmd.Flags().BoolVar(&jsonOutput, "json", false, "Output as JSON")
	cmd.Flags().BoolVar(&minOutput, "min", false, "Minimal output format")
	cmd.Flags().BoolVar(&full, "full", false, "Return every field and the whole text of each memory")

	return cmd
}

type memoryListOpts struct {
	limit      int
	status     string
	jsonOutput bool
	minOutput  bool
	full       bool
}

func runMemoryList(ctx context.Context, opts memoryListOpts) error {
	// Find index path (only needed for sqlite)
	indexPath := ""
	if storageType == "" || storageType == "sqlite" {
		indexPath = findIndexPath()
		if indexPath == "" {
			return withHelp(fmt.Errorf("semantic index not found. Run 'llm-semantic memory store' first"), memoryMissingHelp...)
		}
	}

	// Create embedder for storage dimension
	embedder, err := createEmbedder()
	if err != nil {
		return fmt.Errorf("failed to create embedder: %w", err)
	}

	embeddingDim, err := probeEmbeddingDim(ctx, embedder)
	if err != nil {
		return err
	}

	// Open storage
	storage, err := createStorage(indexPath, embeddingDim)
	if err != nil {
		return fmt.Errorf("failed to open storage: %w", err)
	}
	// This read-only command has no pending writes to flush on close.
	defer func() { _ = storage.Close() }()

	// List memories
	entries, err := storage.ListMemory(ctx, semantic.MemoryListOptions{
		Limit:  opts.limit,
		Status: semantic.MemoryStatus(opts.status),
	})
	if err != nil {
		return fmt.Errorf("failed to list memories: %w", err)
	}

	// Output results
	if opts.jsonOutput || opts.minOutput || GlobalAXIOutput {
		if GlobalAXIOutput {
			var rows any
			switch {
			case opts.full:
				rows = entries
			case opts.minOutput:
				rows = memoryListMinRows(entries)
			default:
				rows = axiMemoryListRows(entries)
			}
			payload := map[string]any{
				"total":   len(entries),
				"results": rows,
				"help":    memoryListHelp(len(entries)),
				"stale":   axiStalenessNotApplicable(),
			}
			if len(entries) == 0 {
				storeEmpty, err := zeroResultsMemoryStoreEmpty(ctx, storage, 0)
				if err != nil {
					return err
				}
				markMemoryListZeroResults(payload, storeEmpty)
			}
			return emitStdout(payload)
		}
		if opts.minOutput {
			return emitStdout(memoryListMinRows(entries))
		}
		return emitStdout(entries)
	}

	if len(entries) == 0 {
		fmt.Println("No memories found.")
		return nil
	}

	for i, e := range entries {
		fmt.Printf("%d. [%s] (%s)\n", i+1, e.ID, e.Status)
		fmt.Printf("   Q: %s\n", e.Question)
		fmt.Printf("   A: %s\n", e.Answer)
		if len(e.Tags) > 0 {
			fmt.Printf("   Tags: %s\n", strings.Join(e.Tags, ", "))
		}
		fmt.Println()
	}

	return nil
}

// emptyMemoryListMessage is the sentence memory list prints over a store
// with no entries.
const emptyMemoryListMessage = "The memory store is empty, so nothing was listed. Run `llm-semantic memory store` to add an entry."

// markMemoryListZeroResults gives an empty TOON memory list a status an agent
// can branch on: store_empty when there is nothing stored, no_match when a
// filter excluded every entry. The result list is always a list, never null.
func markMemoryListZeroResults(payload map[string]any, storeEmpty bool) {
	payload["results"] = []any{}
	if storeEmpty {
		payload["status"] = "store_empty"
		payload["message"] = emptyMemoryListMessage
		payload["help"] = []string{"Run `llm-semantic memory store --question <q> --answer <a>` to add an entry"}
		return
	}
	payload["status"] = "no_match"
	payload["message"] = "No memories match the filters."
	payload["help"] = []string{"Drop `--status` or raise `--limit` to see more entries"}
}

// axiMemoryListRows is the default TOON memory list row: id, question, status
// and the answer cut with a size hint. --full restores the whole entry.
func axiMemoryListRows(entries []semantic.MemoryEntry) []map[string]any {
	rows := make([]map[string]any, len(entries))
	for i, e := range entries {
		rows[i] = map[string]any{
			"id":       e.ID,
			"question": axiCut(e.Question),
			"status":   e.Status,
			"answer":   axiCut(e.Answer),
		}
	}
	return rows
}

// memoryListMinRows is the compact row --min prints, in TOON and JSON alike.
func memoryListMinRows(entries []semantic.MemoryEntry) []map[string]any {
	rows := make([]map[string]any, len(entries))
	for i, e := range entries {
		rows[i] = map[string]any{
			"id":     e.ID,
			"q":      truncate(e.Question, 50),
			"status": e.Status,
		}
	}
	return rows
}

// memoryListHelp is the TOON next-step list for memory list.
func memoryListHelp(total int) []string {
	if total == 0 {
		return []string{"Run `llm-semantic memory store --question <q> --answer <a>` to add an entry"}
	}
	return []string{
		"Run `llm-semantic memory search <query>` to search the stored entries",
		"Run `llm-semantic memory stats` to see retrieval statistics",
	}
}

// ===== MEMORY DELETE COMMAND =====

func memoryDeleteCmd() *cobra.Command {
	var (
		force      bool
		jsonOutput bool
		minOutput  bool
	)

	cmd := &cobra.Command{
		Use:   "delete <id>",
		Short: "Delete a memory entry",
		Long: `Delete a memory entry by ID.

Example:
  llm-semantic memory delete mem-abc123`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runMemoryDelete(cmd.Context(), memoryDeleteOpts{
				id:         args[0],
				force:      force,
				jsonOutput: jsonOutput,
				minOutput:  minOutput,
			})
		},
	}

	cmd.Flags().BoolVar(&force, "force", false, "Skip confirmation")
	cmd.Flags().BoolVar(&jsonOutput, "json", false, "Output as JSON")
	cmd.Flags().BoolVar(&minOutput, "min", false, "Minimal output format")

	return cmd
}

type memoryDeleteOpts struct {
	id         string
	force      bool
	jsonOutput bool
	minOutput  bool
}

func runMemoryDelete(ctx context.Context, opts memoryDeleteOpts) (retErr error) {
	// Find index path (only needed for sqlite)
	indexPath := ""
	if storageType == "" || storageType == "sqlite" {
		indexPath = findIndexPath()
		if indexPath == "" {
			return withHelp(fmt.Errorf("semantic index not found. Run 'llm-semantic memory store' first"), memoryMissingHelp...)
		}
	}

	// Create embedder for storage dimension
	embedder, err := createEmbedder()
	if err != nil {
		return fmt.Errorf("failed to create embedder: %w", err)
	}

	embeddingDim, err := probeEmbeddingDim(ctx, embedder)
	if err != nil {
		return err
	}

	// Open storage
	storage, err := createStorage(indexPath, embeddingDim)
	if err != nil {
		return fmt.Errorf("failed to open storage: %w", err)
	}
	cleanup := &mutationCleanup{storage: storage}
	defer deferMutationCleanup(cleanup, &retErr)

	// Delete memory
	if err := storage.DeleteMemory(ctx, opts.id); err != nil {
		return fmt.Errorf("failed to delete memory: %w", err)
	}

	if err := cleanup.finish(); err != nil {
		return err
	}

	// Output result
	if opts.jsonOutput || opts.minOutput || GlobalAXIOutput {
		result := map[string]interface{}{
			"status":  "deleted",
			"id":      opts.id,
			"deleted": true,
		}
		return emitStdout(result)
	}

	fmt.Printf("Deleted memory: %s\n", opts.id)
	return nil
}

// ===== MEMORY STATS COMMAND =====

// displayRow represents a single row in the stats table output
type displayRow struct {
	ID           string
	Question     string
	Created      string
	Retrievals   int
	LastAccessed string
	AvgScore     float32
}

func memoryStatsCmd() *cobra.Command {
	var (
		id            string
		minRetrievals int
		status        string
		tagsFilter    string
		limit         int
		showHistory   bool
		pruneMode     bool
		olderThan     int
		skipConfirm   bool
		jsonOutput    bool
		minOutput     bool
		full          bool
	)

	cmd := &cobra.Command{
		Use:   "stats",
		Short: "Display retrieval statistics for memories",
		Long: `Display retrieval statistics and history for stored memories.
Shows retrieval counts, last accessed times, and retrieval patterns.

Use --min-retrievals to find frequently accessed memories (promotion candidates).
Use --status to filter by memory status (pending, promoted).
Use --tags to filter by tag (e.g., --tags auth or --tags "sprint:5.0").
Use --history to see detailed retrieval history for a specific memory.
Use --prune to clean up old retrieval log entries.

Examples:
  llm-semantic memory stats
  llm-semantic memory stats --min-retrievals 5
  llm-semantic memory stats --status pending --limit 20
  llm-semantic memory stats --tags auth
  llm-semantic memory stats --id mem-abc123 --history
  llm-semantic memory stats --prune --older-than 30`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			return runMemoryStats(cmd.Context(), memoryStatsOpts{
				id:            id,
				minRetrievals: minRetrievals,
				status:        status,
				tagsFilter:    tagsFilter,
				limit:         limit,
				showHistory:   showHistory,
				pruneMode:     pruneMode,
				olderThan:     olderThan,
				skipConfirm:   skipConfirm,
				jsonOutput:    jsonOutput,
				minOutput:     minOutput,
				full:          full,
			})
		},
	}

	cmd.Flags().StringVar(&id, "id", "", "Filter to a specific memory ID")
	cmd.Flags().IntVar(&minRetrievals, "min-retrievals", 0, "Show memories with at least N retrievals")
	cmd.Flags().StringVar(&status, "status", "", "Filter by status (pending, promoted)")
	cmd.Flags().StringVar(&tagsFilter, "tags", "", "Filter by tag (e.g., 'auth' or 'sprint:5.0')")
	cmd.Flags().IntVar(&limit, "limit", 0, "Maximum number of results (0 = unlimited)")
	cmd.Flags().BoolVar(&showHistory, "history", false, "Show retrieval history for a memory")
	cmd.Flags().BoolVar(&pruneMode, "prune", false, "Run prune operation")
	cmd.Flags().IntVar(&olderThan, "older-than", 0, "Prune logs older than N days")
	cmd.Flags().BoolVar(&skipConfirm, "yes", false, "Confirm the prune (required with --prune; the command never prompts)")
	cmd.Flags().BoolVar(&jsonOutput, "json", false, "Output as JSON")
	cmd.Flags().BoolVar(&minOutput, "min", false, "Minimal output format")
	cmd.Flags().BoolVar(&full, "full", false, "Return every field of each stats row")

	// Require flags together
	cmd.MarkFlagsRequiredTogether("history", "id")
	cmd.MarkFlagsRequiredTogether("prune", "older-than")

	return cmd
}

type memoryStatsOpts struct {
	id            string
	minRetrievals int
	status        string
	tagsFilter    string
	limit         int
	showHistory   bool
	pruneMode     bool
	olderThan     int
	skipConfirm   bool
	jsonOutput    bool
	minOutput     bool
	full          bool
}

func runMemoryStats(ctx context.Context, opts memoryStatsOpts) (retErr error) {
	// Find index path (only needed for sqlite)
	indexPath := ""
	if storageType == "" || storageType == "sqlite" {
		indexPath = findIndexPath()
		if indexPath == "" {
			return withHelp(fmt.Errorf("semantic index not found. Run 'llm-semantic memory store' first"), memoryMissingHelp...)
		}
	}

	// Create embedder for storage dimension
	embedder, err := createEmbedder()
	if err != nil {
		return fmt.Errorf("failed to create embedder: %w", err)
	}

	embeddingDim, err := probeEmbeddingDim(ctx, embedder)
	if err != nil {
		return err
	}

	// Open storage
	storage, err := createStorage(indexPath, embeddingDim)
	if err != nil {
		return fmt.Errorf("failed to open storage: %w", err)
	}
	// Check if backend supports stats tracking
	tracker, ok := storage.(semantic.MemoryStatsTracker)
	if !ok {
		return fmt.Errorf("memory stats not supported by this storage backend")
	}

	if opts.pruneMode {
		cleanup := &mutationCleanup{storage: storage}
		defer deferMutationCleanup(cleanup, &retErr)
		return runMemoryPrune(ctx, tracker, opts, cleanup.finish)
	}

	// Stats display and history only read; close has no pending writes to flush.
	defer func() { _ = storage.Close() }()
	if opts.showHistory {
		return runMemoryHistory(ctx, storage, tracker, opts)
	}

	// Default: display stats table
	return runMemoryStatsTable(ctx, tracker, storage, opts)
}

func runMemoryStatsTable(ctx context.Context, tracker semantic.MemoryStatsTracker, storage semantic.Storage, opts memoryStatsOpts) error {
	// Validate min-retrievals is non-negative
	if opts.minRetrievals < 0 {
		return fmt.Errorf("invalid value for --min-retrievals: must be a non-negative integer")
	}

	stats, err := tracker.GetAllMemoryStats(ctx)
	if err != nil {
		return fmt.Errorf("failed to retrieve memory stats: %w", err)
	}

	// The totals describe the store, not the retrieval records: a memory that
	// has never been retrieved has no stats row but is still stored.
	entries, err := storage.ListMemory(ctx, semantic.MemoryListOptions{})
	if err != nil {
		return fmt.Errorf("failed to count memories: %w", err)
	}
	totalMemories := len(entries)
	pendingCount := 0
	promotedCount := 0
	for _, e := range entries {
		if e.Status == semantic.MemoryStatusPromoted {
			promotedCount++
		} else {
			pendingCount++
		}
	}

	// Build filtered results
	var filtered []semantic.RetrievalStats
	for _, stat := range stats {
		// Filter by minimum retrievals
		if stat.RetrievalCount < opts.minRetrievals {
			continue
		}

		// Filter by ID if specified
		if opts.id != "" && stat.MemoryID != opts.id {
			continue
		}

		// Filter by status if specified
		if opts.status != "" && stat.Status != opts.status {
			continue
		}

		// Filter by tags if specified
		if opts.tagsFilter != "" {
			found := false
			for _, tag := range stat.Tags {
				if strings.Contains(strings.ToLower(tag), strings.ToLower(opts.tagsFilter)) {
					found = true
					break
				}
			}
			if !found {
				continue
			}
		}

		filtered = append(filtered, stat)

		// Apply limit if specified
		if opts.limit > 0 && len(filtered) >= opts.limit {
			break
		}
	}

	// Handle JSON output
	if opts.jsonOutput || opts.minOutput || GlobalAXIOutput {
		if GlobalAXIOutput && !opts.minOutput {
			var rows any
			if opts.full {
				rows = axiMemoryStatsFullRows(filtered)
			} else {
				rows = axiMemoryStatsRows(filtered)
			}
			payload := map[string]any{
				"total_memories": totalMemories,
				"pending":        pendingCount,
				"promoted":       promotedCount,
				"total":          len(filtered),
				"results":        rows,
				"help":           memoryStatsHelp(len(filtered)),
				"stale":          axiStalenessNotApplicable(),
			}
			if len(filtered) == 0 {
				markMemoryStatsZeroResults(payload, totalMemories == 0, opts)
			}
			return emitStdout(payload)
		}
		// Indent stays conditional on minOutput, carried per call so
		// --json --min keeps emitting compact output.
		if opts.minOutput {
			// Minimal JSON output with abbreviated keys
			minResults := make([]map[string]interface{}, len(filtered))
			for i, stat := range filtered {
				minResults[i] = map[string]interface{}{
					"id": stat.MemoryID,
					"q":  truncateRuneAware(stat.Question, 50),
					"r":  stat.RetrievalCount,
					"s":  stat.Status,
				}
				if stat.AvgScore > 0 {
					minResults[i]["a"] = stat.AvgScore
				}
			}
			output := map[string]interface{}{
				"t": totalMemories,
				"p": pendingCount,
				"m": promotedCount,
				"r": minResults,
			}
			return emitJSON(os.Stdout, output, false)
		}

		// Full JSON output with summary
		output := map[string]interface{}{
			"total_memories": totalMemories,
			"pending":        pendingCount,
			"promoted":       promotedCount,
			"results":        axiMemoryStatsFullRows(filtered),
		}
		return emitJSON(os.Stdout, output, true)
	}

	// Build display rows for table output
	var rows []displayRow
	for _, stat := range filtered {
		question := "<entry not found>"
		created := "Unknown"
		if stat.Question != "" {
			question = stat.Question
		}
		if stat.CreatedAt != "" {
			created = formatDisplayDate(stat.CreatedAt)
		}

		lastAccessed := "Never"
		if stat.LastRetrieved != "" {
			lastAccessed = formatDisplayDate(stat.LastRetrieved)
		}

		rows = append(rows, displayRow{
			ID:           stat.MemoryID,
			Question:     question,
			Created:      created,
			Retrievals:   stat.RetrievalCount,
			LastAccessed: lastAccessed,
			AvgScore:     stat.AvgScore,
		})
	}

	if len(rows) == 0 {
		if opts.id != "" || opts.minRetrievals > 0 || opts.status != "" || opts.tagsFilter != "" {
			fmt.Println("No memories found matching filters.")
		} else if totalMemories == 0 {
			fmt.Println("No memories found.")
		} else {
			fmt.Printf("Total: %d | Pending: %d | Promoted: %d\n\n", totalMemories, pendingCount, promotedCount)
			fmt.Println(noRetrievalsMessage)
		}
		return nil
	}

	// Print summary
	fmt.Printf("Total: %d | Pending: %d | Promoted: %d\n\n", totalMemories, pendingCount, promotedCount)

	// Display table
	displayStatsTable(rows)
	return nil
}

// noRetrievalsMessage is what memory stats says over a store whose entries
// have never been retrieved.
const noRetrievalsMessage = "No retrievals recorded yet, so there are no stats to show. Run `llm-semantic memory search` to retrieve entries."

// emptyMemoryStatsMessage is the sentence memory stats prints over a store
// with no entries.
const emptyMemoryStatsMessage = "The memory store is empty, so there are no retrieval stats. Run `llm-semantic memory store` to add an entry."

// markMemoryStatsZeroResults gives an empty TOON stats answer a status an
// agent can branch on: store_empty when nothing is stored, no_match when the
// filters excluded every entry or nothing has been retrieved yet. A store
// with entries but no retrievals is not an empty store, and the message says
// what is missing instead of claiming no memories exist.
func markMemoryStatsZeroResults(payload map[string]any, storeEmpty bool, opts memoryStatsOpts) {
	payload["results"] = []any{}
	if storeEmpty {
		payload["status"] = "store_empty"
		payload["message"] = emptyMemoryStatsMessage
		payload["help"] = []string{"Run `llm-semantic memory store --question <q> --answer <a>` to add an entry"}
		return
	}
	payload["status"] = "no_match"
	if opts.id != "" || opts.minRetrievals > 0 || opts.status != "" || opts.tagsFilter != "" {
		payload["message"] = "No memories match the filters."
		payload["help"] = []string{"Drop the filters to see every entry's stats"}
		return
	}
	payload["message"] = noRetrievalsMessage
	payload["help"] = []string{"Run `llm-semantic memory search <query>` to retrieve entries and record stats"}
}

// axiMemoryStatsRows is the default TOON stats row: id, question, the
// retrieval count and the average score — four fields. --full restores the
// rest.
func axiMemoryStatsRows(stats []semantic.RetrievalStats) []map[string]any {
	rows := make([]map[string]any, len(stats))
	for i, s := range stats {
		rows[i] = map[string]any{
			"id":              s.MemoryID,
			"question":        axiCut(s.Question),
			"retrieval_count": s.RetrievalCount,
			"avg_score":       s.AvgScore,
		}
	}
	return rows
}

// axiMemoryStatsFullRows is every stats field, as --full and the pre-AXI
// --json schema print them.
func axiMemoryStatsFullRows(stats []semantic.RetrievalStats) []map[string]any {
	rows := make([]map[string]any, len(stats))
	for i, s := range stats {
		rows[i] = map[string]any{
			"id":              s.MemoryID,
			"question":        s.Question,
			"retrieval_count": s.RetrievalCount,
			"last_retrieved":  s.LastRetrieved,
			"avg_score":       s.AvgScore,
			"status":          s.Status,
			"created":         s.CreatedAt,
			"tags":            s.Tags,
		}
	}
	return rows
}

// memoryStatsHelp is the TOON next-step list for memory stats.
func memoryStatsHelp(total int) []string {
	if total == 0 {
		return []string{"Run `llm-semantic memory search <query>` to retrieve entries and record stats"}
	}
	return []string{
		"Run `llm-semantic memory stats --min-retrievals 5` to find promotion candidates",
		"Run `llm-semantic memory promote <id> --target CLAUDE.md` to promote a frequently retrieved entry",
	}
}

func displayStatsTable(rows []displayRow) {
	// Truncate questions to 60 chars (rune-aware for UTF-8)
	const maxQuestionLen = 60

	// Print header
	fmt.Printf("%-14s  %-60s  %-12s  %-10s  %-16s  %-8s\n",
		"ID", "Question", "Created", "Retrievals", "Last Accessed", "Avg Score")
	fmt.Println(strings.Repeat("-", 130))

	// Print rows
	for _, row := range rows {
		question := truncateRuneAware(row.Question, maxQuestionLen-3)

		avgScoreStr := ""
		if row.AvgScore > 0 {
			avgScoreStr = fmt.Sprintf("%.4f", row.AvgScore)
		}

		fmt.Printf("%-14s  %-60s  %-12s  %-10d  %-16s  %-8s\n",
			row.ID, question, row.Created, row.Retrievals, row.LastAccessed, avgScoreStr)
	}
}

// truncateRuneAware truncates string to max runes, preserving UTF-8 boundaries
func truncateRuneAware(s string, maxRunes int) string {
	if len(s) == 0 {
		return s
	}
	runes := []rune(s)
	if len(runes) <= maxRunes {
		return s
	}
	return string(runes[:maxRunes]) + "..."
}

func runMemoryHistory(ctx context.Context, storage semantic.Storage, tracker semantic.MemoryStatsTracker, opts memoryStatsOpts) error {
	// Verify memory exists
	mem, err := storage.GetMemory(ctx, opts.id)
	if err != nil {
		return fmt.Errorf("memory not found: %s (use 'llm-semantic memory list' to find IDs): %w", opts.id, err)
	}

	history, err := tracker.GetMemoryRetrievalHistory(ctx, opts.id, 50)
	if err != nil {
		return fmt.Errorf("failed to retrieve history: %w", err)
	}

	// Handle JSON output
	if opts.jsonOutput || opts.minOutput || GlobalAXIOutput {
		// Indent stays conditional on minOutput, carried per call so
		// --json --min keeps emitting compact output.
		if opts.minOutput {
			// Minimal JSON output with abbreviated keys
			minEntries := make([]map[string]interface{}, len(history))
			for i, entry := range history {
				minEntries[i] = map[string]interface{}{
					"t": entry.Timestamp,
					"q": truncateRuneAware(entry.Query, 47),
					"s": entry.Score,
				}
			}
			result := map[string]interface{}{
				"i":  mem.ID,
				"q":  truncateRuneAware(mem.Question, 100),
				"rc": len(history),
				"h":  minEntries,
			}
			return emitJSON(os.Stdout, result, false)
		}

		// Full JSON output
		result := map[string]interface{}{
			"memory_id":     mem.ID,
			"question":      mem.Question,
			"history_count": len(history),
			"history":       history,
		}
		return emitJSON(os.Stdout, result, true)
	}

	fmt.Printf("Memory: %s\n", mem.Question)
	fmt.Printf("Retrieval History (%d entries):\n\n", len(history))

	if len(history) == 0 {
		fmt.Println("No retrieval history found.")
		return nil
	}

	// Print header
	fmt.Printf("%-26s  %-50s  %-10s\n", "Timestamp", "Query", "Score")
	fmt.Println(strings.Repeat("-", 90))

	// Print history entries
	for _, entry := range history {
		// Truncate query (rune-aware) to 50 chars with ellipsis
		query := truncateRuneAware(entry.Query, 47)

		timestamp := entry.Timestamp
		if timestamp == "" {
			timestamp = "Unknown"
		}

		fmt.Printf("%-26s  %-50s  %-10.4f\n", timestamp, query, entry.Score)
	}

	return nil
}

func runMemoryPrune(ctx context.Context, tracker semantic.MemoryStatsTracker, opts memoryStatsOpts, beforeOutput func() error) error {
	// Validate older-than is positive (also cap at 100 years = 36500 days)
	if opts.olderThan <= 0 {
		return fmt.Errorf("invalid value for --older-than: must be a positive integer")
	}
	if opts.olderThan > 36500 {
		return fmt.Errorf("invalid value for --older-than: must be <= 36500 (100 years)")
	}

	// Never prompt (AXI principle 6). A prompt answered "n", or a closed stdin,
	// used to return nil, so a prune that never ran exited 0.
	if !opts.skipConfirm {
		return withHelp(
			fmt.Errorf("refusing to prune retrieval log entries older than %d days without --yes: the prune is never confirmed interactively", opts.olderThan),
			fmt.Sprintf("Run `llm-semantic memory stats --prune --older-than %d --yes` to prune them", opts.olderThan),
		)
	}

	count, err := tracker.PruneMemoryRetrievalLog(ctx, opts.olderThan)
	if err != nil {
		return fmt.Errorf("failed to prune retrieval log: %w", err)
	}
	if err := beforeOutput(); err != nil {
		return err
	}

	// Handle JSON output
	if opts.jsonOutput || opts.minOutput || GlobalAXIOutput {
		// Indent was conditional on minOutput here, unlike the sites that
		// always indent. The choice is carried through per call so --json --min
		// keeps emitting compact output.
		if opts.minOutput {
			result := map[string]interface{}{
				"c": count,
				"o": opts.olderThan,
			}
			return emitJSON(os.Stdout, result, false)
		}

		result := map[string]interface{}{
			"deleted_count":   count,
			"older_than_days": opts.olderThan,
		}
		return emitJSON(os.Stdout, result, true)
	}

	if count > 0 {
		fmt.Printf("Deleted %d log entries older than %d days.\n", count, opts.olderThan)
	} else {
		fmt.Println("No log entries to delete.")
	}

	return nil
}

// Helper function to format display date from ISO format to readable format
func formatDisplayDate(isoDate string) string {
	if isoDate == "" {
		return "Unknown"
	}
	// Parse ISO 8601 format and return first 16 chars (YYYY-MM-DD HH:MM)
	if len(isoDate) >= 16 {
		// Replace T with space for display
		return isoDate[:10] + " " + isoDate[11:16]
	}
	return isoDate
}

// memoryResultHelp is the --axi next-step list for memory-search.
func memoryResultHelp(total int) []string {
	if total == 0 {
		return []string{
			"Lower the cutoff with `--threshold 0` and drop filters",
			"Run `llm-semantic memory list` to see what is stored",
		}
	}
	return []string{"Run `llm-semantic memory list` to browse stored entries"}
}
