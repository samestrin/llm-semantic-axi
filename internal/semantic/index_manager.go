package semantic

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/bmatcuk/doublestar/v4"
	"golang.org/x/sync/errgroup"
)

// ProgressEvent represents a progress update during indexing
type ProgressEvent struct {
	Current     int    // Current file number (1-based)
	Total       int    // Total files to process
	FilePath    string // Current file being processed
	ChunksTotal int    // Total chunks created so far
	Skipped     bool   // True if this file was not indexed in this run (unchanged, or unreadable)
}

// ProgressCallback is called during indexing to report progress
type ProgressCallback func(event ProgressEvent)

// UploadProgressEvent represents a progress update during upload to storage
type UploadProgressEvent struct {
	Phase          string  // "embedding", "uploading" or "indexing"
	Current        int     // Current batch number (1-based)
	Total          int     // Total batches (0 if unknown in streaming mode)
	ChunksUploaded int     // Total chunks uploaded so far
	ChunksTotal    int     // Total chunks to upload
	BatchSize      int     // Size of current batch
	ElapsedSeconds float64 // Time elapsed since upload phase started
	ETASeconds     float64 // Estimated seconds remaining (0 if not calculable)
}

// UploadProgressCallback is called during storage upload to report progress
type UploadProgressCallback func(event UploadProgressEvent)

// DefaultBatchSize is the default number of vectors to send per upsert operation
const DefaultBatchSize = 100

// Common test file patterns used by ExcludeTests option
var TestFilePatterns = []string{
	"*_test.go",  // Go
	"*_test.ts",  // TypeScript
	"*_test.js",  // JavaScript
	"*_test.tsx", // React TypeScript
	"*_test.jsx", // React JavaScript
	"*.test.ts",  // TypeScript (Jest style)
	"*.test.js",  // JavaScript (Jest style)
	"*.test.tsx", // React TypeScript (Jest style)
	"*.test.jsx", // React JavaScript (Jest style)
	"*.spec.ts",  // TypeScript (Jasmine/Mocha style)
	"*.spec.js",  // JavaScript (Jasmine/Mocha style)
	"*.spec.tsx", // React TypeScript
	"*.spec.jsx", // React JavaScript
	"test_*.py",  // Python (prefix style)
	"*_test.py",  // Python (suffix style)
	"*_test.rs",  // Rust
	"*_test.php", // PHP
	"*Test.php",  // PHP (PHPUnit style)
	"*_spec.rb",  // Ruby (RSpec)
	"test_*.rb",  // Ruby (prefix style)
}

// Common test directory patterns used by ExcludeTests option
var TestDirPatterns = []string{
	"__tests__",    // Jest
	"__mocks__",    // Jest mocks
	"test",         // Generic
	"tests",        // Generic
	"spec",         // RSpec/Jasmine
	"specs",        // RSpec/Jasmine
	"testdata",     // Go
	"test_data",    // Python
	"fixtures",     // Test fixtures
	"__fixtures__", // Jest fixtures
}

// IsTestFile reports whether ExcludeTests would withhold path based on its
// common test-file basename or an exact test-directory path component.
func IsTestFile(path string) bool {
	for _, pattern := range TestFilePatterns {
		if matched, _ := filepath.Match(pattern, filepath.Base(path)); matched {
			return true
		}
	}
	for _, part := range strings.Split(filepath.Clean(path), string(filepath.Separator)) {
		for _, pattern := range TestDirPatterns {
			if part == pattern {
				return true
			}
		}
	}
	return false
}

// IndexOptions configures indexing behavior
type IndexOptions struct {
	Includes             []string               // Glob patterns to include (e.g., "*.go")
	Excludes             []string               // Patterns to exclude (directories and files, e.g., "vendor", "*_test.go")
	ExcludeTests         bool                   // Exclude common test files and directories
	Force                bool                   // Re-index all files even if unchanged
	Domain               string                 // Domain tag for indexed chunks (e.g., "code", "docs", "memory") - defaults to "code"
	OnProgress           ProgressCallback       // Optional callback for progress updates
	OnUploadProgress     UploadProgressCallback // Optional callback for upload phase progress
	BatchSize            int                    // Number of vectors to send per upsert (0 = unlimited)
	Parallel             int                    // Number of parallel batch uploads (0 or 1 = sequential)
	EmbedBatchSize       int                    // Number of chunks to embed per API call across files (0 = per-file batching)
	OverlapLines         int                    // Lines of overlap between adjacent chunks (default 3, 0 = disabled)
	IncludeParentContext bool                   // Prepend enclosing scope (package/class) to embedding text (default true)
}

// UpdateOptions configures incremental update behavior
type UpdateOptions struct {
	Includes             []string // Glob patterns to include
	Excludes             []string // Patterns to exclude (directories and files)
	ExcludeTests         bool     // Exclude common test files and directories
	Domain               string   // Domain tag for indexed chunks (e.g., "code", "docs", "memory") - defaults to "code"
	OverlapLines         int      // Lines of overlap between adjacent chunks (default 3, 0 = disabled)
	IncludeParentContext bool     // Prepend enclosing scope (package/class) to embedding text (default true)
}

// IndexResult contains statistics from an indexing operation
type IndexResult struct {
	FilesProcessed int      `json:"files_processed"`          // Files that were indexed
	FilesSkipped   int      `json:"files_skipped"`            // Files skipped due to errors
	FilesUnchanged int      `json:"files_unchanged"`          // Files skipped because already indexed and unchanged
	ChunksCreated  int      `json:"chunks_created"`           // Total chunks created
	FilesFallback  int      `json:"files_fallback"`           // Files wholly or partly chunked as text windows
	FallbackFiles  []string `json:"fallback_files,omitempty"` // Paths of those files
	// FallbackParseBudgetFiles names the subset whose parser hit its time budget.
	FallbackParseBudgetFiles []string `json:"fallback_parse_budget_files,omitempty"`
	// FallbackChunkerFailedFiles names the subset of FallbackFiles whose
	// chunker errored or panicked. The rest fell back on a parse-tree error.
	FallbackChunkerFailedFiles []string `json:"fallback_chunker_failed_files,omitempty"`
	// Errors holds one message per failure. Index, Update and UpdateGit start
	// it as an empty slice, so a clean run prints "errors": [] rather than null
	// or no key at all.
	Errors []string `json:"errors"`
	// Unreachable is set when a file failed because the embedding API could
	// not be reached, so the command can say how to fix that rather than leave
	// it in the per-file strings.
	Unreachable error `json:"-"`
	// FilesWithheld counts, by reason, files that passed the include, exclude
	// and language checks but were not read: a likely-secret name, a symlink
	// out of the root, not a regular file, too large, or binary. Omitted when
	// none were.
	FilesWithheld map[string]int `json:"files_withheld,omitempty"`
}

// UpdateResult contains statistics from an update operation
type UpdateResult struct {
	FilesUpdated int `json:"files_updated"`
	FilesRemoved int `json:"files_removed"`
	// FilesWithheld is IndexResult.FilesWithheld for the files this update
	// looked at.
	FilesWithheld map[string]int `json:"files_withheld,omitempty"`
	// FilesSkipped counts files that could not be processed; Errors names each
	// one with its error, and is empty rather than nil on a clean run.
	FilesSkipped  int      `json:"files_skipped"`
	Errors        []string `json:"errors"`
	ChunksCreated int      `json:"chunks_created"`
	ChunksRemoved int      `json:"chunks_removed"`
	// FilesFallback counts files wholly or partly chunked as text windows;
	// FallbackFiles names them, FallbackParseBudgetFiles names the ones whose
	// parser hit its time budget, and FallbackChunkerFailedFiles names the ones
	// whose chunker errored or panicked instead.
	FilesFallback              int      `json:"files_fallback"`
	FallbackFiles              []string `json:"fallback_files,omitempty"`
	FallbackParseBudgetFiles   []string `json:"fallback_parse_budget_files,omitempty"`
	FallbackChunkerFailedFiles []string `json:"fallback_chunker_failed_files,omitempty"`
	Mode                       string   `json:"mode"` // "git" or "full"
	// Unreachable: see IndexResult.Unreachable.
	Unreachable error `json:"-"`
}

// IndexManager handles indexing operations
type IndexManager struct {
	storage       Storage
	embedder      EmbedderInterface
	factory       *ChunkerFactory
	overlapConfig OverlapConfig // set per-operation, not shared across goroutines
	mu            sync.Mutex    // protects overlapConfig
	// chunkingVersion is recorded with each completed index and compared before an
	// incremental write. CurrentChunkingVersion except in tests.
	chunkingVersion int
}

// setOverlapConfig safely sets the overlap configuration.
func (m *IndexManager) setOverlapConfig(cfg OverlapConfig) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.overlapConfig = cfg
}

// getOverlapConfig safely reads the overlap configuration.
func (m *IndexManager) getOverlapConfig() OverlapConfig {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.overlapConfig
}

// NewIndexManager creates a new IndexManager
func NewIndexManager(storage Storage, embedder EmbedderInterface, factory *ChunkerFactory) *IndexManager {
	return &IndexManager{
		storage:         storage,
		embedder:        embedder,
		factory:         factory,
		chunkingVersion: CurrentChunkingVersion,
	}
}

// pendingChunk holds a chunk waiting to be embedded, along with its file metadata
type pendingChunk struct {
	chunk       Chunk
	filePath    string
	contentHash string
}

// Index builds or rebuilds the semantic index for a directory.
//
// On success it records the HEAD commit of the repository containing rootPath. That is
// the repository's HEAD, not the indexed scope: includes, excludes and a subdirectory
// rootPath all narrow what was indexed without narrowing what the record claims. HEAD
// and the time are captured before the walk (see currentLastIndex), so edits made while
// indexing runs are not tracked by the record.
func (m *IndexManager) Index(ctx context.Context, rootPath string, opts IndexOptions) (*IndexResult, error) {
	result := &IndexResult{Errors: []string{}}
	last := currentLastIndex(rootPath)

	// Verify path exists
	info, err := os.Stat(rootPath)
	if err != nil {
		return nil, fmt.Errorf("failed to access path: %w", err)
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("path is not a directory: %s", rootPath)
	}

	// Set overlap configuration (thread-safe)
	m.setOverlapConfig(OverlapConfig{
		OverlapLines:         opts.OverlapLines,
		IncludeParentContext: opts.IncludeParentContext,
	})

	// Clear existing index if Force is set. Without it, unchanged files are skipped,
	// so chunks from another chunking version would stay beside the new ones.
	noRecord := opts.Force
	if opts.Force {
		if err := m.storage.Clear(ctx); err != nil {
			return nil, fmt.Errorf("failed to clear existing index: %w", err)
		}
	} else {
		recorded, err := readCompatibleLastIndex(ctx, m.storage, m.chunkingVersion)
		if err != nil {
			return nil, err
		}
		noRecord = recorded == nil
	}
	// Record the version before any chunk is stored. If this run fails part way, the
	// next one would otherwise find chunks with no version and refuse them as legacy.
	if noRecord {
		partial := last
		partial.Commit = ""
		partial.Incomplete = true
		if err := m.recordLastIndex(ctx, partial); err != nil {
			return nil, err
		}
	}

	// Walk directory and collect files
	files, withheld, err := m.collectFiles(rootPath, opts.Includes, opts.Excludes, opts.ExcludeTests)
	if err != nil {
		return nil, fmt.Errorf("failed to collect files: %w", err)
	}
	result.FilesWithheld = withheld

	fellBack, err := m.storedFallbacks(ctx)
	if err != nil {
		return nil, err
	}

	// Use cross-file batching if EmbedBatchSize is set
	if opts.EmbedBatchSize > 0 {
		result, err = m.indexWithCrossFileBatching(ctx, files, opts, noRecord, fellBack, result)
	} else {
		// Original per-file approach
		result, err = m.indexPerFile(ctx, files, opts, fellBack, result)
	}
	if err != nil {
		return result, err
	}

	m.resolveRefs(ctx)

	// A file that failed is missing from the index, so it does not reflect HEAD.
	if len(result.Errors) > 0 {
		return result, nil
	}
	if err := m.recordLastIndex(ctx, last); err != nil {
		return result, err
	}

	return result, nil
}

// currentLastIndex captures HEAD of the repository containing rootPath, and the time,
// before an index starts. Outside git (or before the first commit) the commit is empty.
// Capturing before the walk means a commit landing mid-index is reported as unindexed.
func currentLastIndex(rootPath string) LastIndex {
	commit, _ := gitResolveCommit(rootPath, "HEAD")
	root, err := filepath.Abs(rootPath)
	if err != nil {
		root = ""
	}
	return LastIndex{Commit: commit, IndexedAt: time.Now().UTC(), Root: root}
}

// recordLastIndex stores last, stamped with the chunking and parser versions the
// index was built with. A backend that cannot record it is not a failure: the
// record stays unreadable, so the staleness check reports "unknown" rather than a value.
func (m *IndexManager) recordLastIndex(ctx context.Context, last LastIndex) error {
	last.ChunkingVersion = m.chunkingVersion
	last.ParserVersion = GotreesitterVersion
	err := m.storage.SetLastIndex(ctx, last)
	if err == nil || errors.Is(err, ErrLastIndexUnsupported) {
		return nil
	}
	return fmt.Errorf("failed to record the last indexed commit: %w", err)
}

// setFileHash records a file's hash, and why it fell back where the backend
// keeps that.
func (m *IndexManager) setFileHash(ctx context.Context, filePath, hash string, reason FallbackReason) error {
	if fs, ok := m.storage.(FallbackStore); ok {
		return fs.SetFileHashWithFallback(ctx, filePath, hash, reason)
	}
	return m.storage.SetFileHash(ctx, filePath, hash)
}

// storedFallbacks returns the files an earlier run recorded as fallen back, so a
// resumed index that skips them can still report them. A backend that keeps no
// record returns none.
func (m *IndexManager) storedFallbacks(ctx context.Context) (map[string]FallbackReason, error) {
	fs, ok := m.storage.(FallbackStore)
	if !ok {
		return nil, nil
	}
	fellBack, err := fs.ListFallbackFiles(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to read the files that fell back: %w", err)
	}
	return fellBack, nil
}

// indexPerFile processes files one at a time (original behavior)
// fellBack holds the files an earlier run recorded as fallen back.
func (m *IndexManager) indexPerFile(ctx context.Context, files []string, opts IndexOptions, fellBack map[string]FallbackReason, result *IndexResult) (*IndexResult, error) {
	totalFiles := len(files)

	for i, file := range files {
		select {
		case <-ctx.Done():
			return result, ctx.Err()
		default:
		}

		// Check if file is already indexed and unchanged (for resume capability)
		if !opts.Force {
			needsIndex, err := m.fileNeedsUpdate(ctx, file)
			if err != nil {
				// An unreadable file is not indexed; counting it unchanged would hide that.
				result.Errors = append(result.Errors, fmt.Sprintf("%s: %v", file, err))
				result.FilesSkipped++
				if opts.OnProgress != nil {
					opts.OnProgress(ProgressEvent{
						Current:     i + 1,
						Total:       totalFiles,
						FilePath:    file,
						ChunksTotal: result.ChunksCreated,
						Skipped:     true,
					})
				}
				continue
			}
			if !needsIndex {
				result.FilesUnchanged++
				if reason, ok := fellBack[file]; ok {
					result.addFallback(file, reason)
				}
				// Report progress for skipped file
				if opts.OnProgress != nil {
					opts.OnProgress(ProgressEvent{
						Current:     i + 1,
						Total:       totalFiles,
						FilePath:    file,
						ChunksTotal: result.ChunksCreated,
						Skipped:     true,
					})
				}
				continue
			}
		}

		// Process the file
		processErr := m.processFile(ctx, file, result, opts.BatchSize, opts.Parallel, opts.Domain)
		if processErr != nil {
			result.Errors = append(result.Errors, fmt.Sprintf("%s: %v", file, processErr))
			result.FilesSkipped++
			result.Unreachable = firstUnreachable(result.Unreachable, processErr)
		} else {
			result.FilesProcessed++
		}

		// Report progress
		if opts.OnProgress != nil {
			opts.OnProgress(ProgressEvent{
				Current:     i + 1,
				Total:       totalFiles,
				FilePath:    file,
				ChunksTotal: result.ChunksCreated,
				Skipped:     false,
			})
		}
	}

	return result, nil
}

// indexWithCrossFileBatching streams files through batches with incremental commits.
// Each full batch is embedded and stored, its refs extracted and hashes committed,
// before another file is chunked; its files are then released so only one batch
// is retained.
// This allows resuming interrupted indexing - files with stored hashes are skipped.
func (m *IndexManager) indexWithCrossFileBatching(ctx context.Context, files []string, opts IndexOptions, startsEmpty bool, fellBack map[string]FallbackReason, result *IndexResult) (*IndexResult, error) {
	totalFiles := len(files)
	embedBatchSize := opts.EmbedBatchSize

	// Filter files that need indexing into batches targeting ~embedBatchSize chunks.
	type fileBatch struct {
		files  []*chunkedFile
		chunks []pendingChunk
	}

	currentBatch := fileBatch{}
	fileIndex := 0
	batchNum := 0
	startTime := time.Now()

	// Streaming discovers batches as it chunks, so Total and ETASeconds cannot be
	// known up front. Zero reports both as unknown; the final event can report the
	// total once known, while Current and ChunksUploaded stay cumulative counts.
	flushBatch := func(final bool) error {
		select {
		case <-ctx.Done():
			return ctx.Err()
		default:
		}

		batch := currentBatch
		currentBatch = fileBatch{}
		batchNum++

		// Step 1: Embed all chunks in this batch
		chunksWithEmbeddings := make([]ChunkWithEmbedding, len(batch.chunks))
		if len(batch.chunks) > 0 {
			texts := make([]string, len(batch.chunks))
			for i, pc := range batch.chunks {
				texts[i] = EnrichForEmbedding(pc.chunk)
			}

			embeddings, err := m.embedder.EmbedBatch(ctx, texts)
			if err != nil {
				return fmt.Errorf("failed to generate embeddings (batch %d): %w", batchNum, err)
			}

			// Pair chunks with embeddings
			for i, pc := range batch.chunks {
				chunksWithEmbeddings[i] = ChunkWithEmbedding{
					Chunk:     pc.chunk,
					Embedding: embeddings[i],
				}
			}
		}

		// Step 2: Remove what is already stored for these files. A file whose hash
		// was never committed, or that was edited since, still has its old chunks,
		// and storing the same IDs again would fail. An index that starts empty, new
		// or just cleared, has none to remove.
		if !startsEmpty {
			for _, file := range batch.files {
				if _, err := m.storage.DeleteByFilePath(ctx, file.path); err != nil {
					return fmt.Errorf("%s: failed to remove old chunks (batch %d): %w", file.path, batchNum, err)
				}
			}
		}

		if len(batch.chunks) > 0 {
			// Step 3: Store chunks to database (with optional parallel sub-batching)
			storeBatchSize := opts.BatchSize
			if storeBatchSize <= 0 || opts.Parallel <= 1 {
				// Sequential: store all chunks in one call (storage layer handles sub-batching)
				if err := m.storage.CreateBatch(ctx, chunksWithEmbeddings); err != nil {
					return fmt.Errorf("failed to store chunks (batch %d): %w", batchNum, err)
				}
			} else {
				// Parallel: split into sub-batches and upload concurrently
				g, gctx := errgroup.WithContext(ctx)
				g.SetLimit(opts.Parallel)

				var uploadedChunks int64
				totalChunksInBatch := len(chunksWithEmbeddings)
				uploadStartTime := time.Now()

				for i := 0; i < len(chunksWithEmbeddings); i += storeBatchSize {
					start := i
					end := i + storeBatchSize
					if end > len(chunksWithEmbeddings) {
						end = len(chunksWithEmbeddings)
					}
					subBatch := chunksWithEmbeddings[start:end]

					g.Go(func() error {
						if err := m.storage.CreateBatch(gctx, subBatch); err != nil {
							return fmt.Errorf("failed to store chunks (batch %d, sub-batch %d-%d): %w", batchNum, start, end, err)
						}
						// Track progress for potential future use
						atomic.AddInt64(&uploadedChunks, int64(len(subBatch)))
						return nil
					})
				}

				if err := g.Wait(); err != nil {
					return err
				}

				// Log parallel upload stats at debug level
				if totalChunksInBatch > storeBatchSize {
					uploadDuration := time.Since(uploadStartTime)
					_ = uploadDuration // Available for debug logging if needed
				}
			}
		}

		// Step 4: Store references before committing the file hashes.
		failedFiles := make(map[string]struct{})
		rolledBackChunks := 0
		for _, file := range batch.files {
			if err := m.extractAndStoreRefs(ctx, file.chunker, file.path, file.content, file.chunks); err != nil {
				if _, rollbackErr := m.storage.DeleteByFilePath(ctx, file.path); rollbackErr != nil {
					err = fmt.Errorf("%w; rolling back the new chunks also failed: %v", err, rollbackErr)
				} else {
					rolledBackChunks += len(file.chunks)
				}
				result.Errors = append(result.Errors, fmt.Sprintf("%s: %v", file.path, err))
				result.FilesSkipped++
				failedFiles[file.path] = struct{}{}
			}
		}

		// Step 5: Commit file hashes (this is the durability checkpoint)
		// After this, these files will be skipped on resume
		for _, file := range batch.files {
			if _, failed := failedFiles[file.path]; failed {
				continue
			}
			if err := m.setFileHash(ctx, file.path, file.contentHash, file.reason); err != nil {
				hashErr := fmt.Errorf("failed to set file hash: %w", err)
				if _, rollbackErr := m.storage.DeleteByFilePath(ctx, file.path); rollbackErr != nil {
					hashErr = fmt.Errorf("%w; rolling back the new chunks also failed: %v", hashErr, rollbackErr)
				} else {
					rolledBackChunks += len(file.chunks)
				}
				result.Errors = append(result.Errors, fmt.Sprintf("%s: %v", file.path, hashErr))
				result.FilesSkipped++
				failedFiles[file.path] = struct{}{}
			}
		}

		// Update results
		result.FilesProcessed += len(batch.files) - len(failedFiles)
		result.ChunksCreated += len(chunksWithEmbeddings) - rolledBackChunks

		if opts.OnUploadProgress != nil {
			total := 0
			if final {
				total = batchNum
			}
			opts.OnUploadProgress(UploadProgressEvent{
				Phase:          "indexing",
				Current:        batchNum,
				Total:          total,
				ChunksUploaded: result.ChunksCreated,
				ChunksTotal:    0,
				BatchSize:      len(chunksWithEmbeddings),
				ElapsedSeconds: time.Since(startTime).Seconds(),
				ETASeconds:     0,
			})
		}
		return nil
	}

	for _, file := range files {
		select {
		case <-ctx.Done():
			return result, ctx.Err()
		default:
		}

		fileIndex++

		// Check if file is already indexed and unchanged
		if !opts.Force {
			needsIndex, err := m.fileNeedsUpdate(ctx, file)
			if err != nil {
				// An unreadable file is not indexed; counting it unchanged would hide that.
				result.Errors = append(result.Errors, fmt.Sprintf("%s: %v", file, err))
				result.FilesSkipped++
				if opts.OnProgress != nil {
					opts.OnProgress(ProgressEvent{
						Current:     fileIndex,
						Total:       totalFiles,
						FilePath:    file,
						ChunksTotal: result.ChunksCreated,
						Skipped:     true,
					})
				}
				continue
			}
			if !needsIndex {
				result.FilesUnchanged++
				if reason, ok := fellBack[file]; ok {
					result.addFallback(file, reason)
				}
				if opts.OnProgress != nil {
					opts.OnProgress(ProgressEvent{
						Current:     fileIndex,
						Total:       totalFiles,
						FilePath:    file,
						ChunksTotal: result.ChunksCreated,
						Skipped:     true,
					})
				}
				continue
			}
		}

		// Chunk the file
		chunked, err := m.chunkFile(file)
		if err != nil {
			result.Errors = append(result.Errors, fmt.Sprintf("%s: %v", file, err))
			result.FilesSkipped++
			continue
		}
		if chunked.reason != FallbackNone {
			result.addFallback(file, chunked.reason)
		}

		// Tag chunks with domain
		if opts.Domain != "" {
			for i := range chunked.chunks {
				chunked.chunks[i].Domain = opts.Domain
			}
		}

		// Apply overlap and parent context enrichment
		overlapCfg := m.getOverlapConfig()
		if overlapCfg.OverlapLines > 0 || overlapCfg.IncludeParentContext {
			chunked.chunks = ApplyOverlap(chunked.chunks, chunked.content, overlapCfg)
		}

		// Add to current batch
		currentBatch.files = append(currentBatch.files, chunked)
		for _, chunk := range chunked.chunks {
			currentBatch.chunks = append(currentBatch.chunks, pendingChunk{
				chunk:       chunk,
				filePath:    file,
				contentHash: chunked.contentHash,
			})
		}

		// Report chunking progress
		if opts.OnProgress != nil {
			opts.OnProgress(ProgressEvent{
				Current:     fileIndex,
				Total:       totalFiles,
				FilePath:    file,
				ChunksTotal: result.ChunksCreated + len(currentBatch.chunks),
				Skipped:     false,
			})
		}

		// Flush a full batch before chunking another file, then release its files.
		if len(currentBatch.chunks) >= embedBatchSize {
			if err := flushBatch(fileIndex == len(files)); err != nil {
				return result, err
			}
		}
	}

	// Flush the last partial batch, including files that yielded no chunks.
	if len(currentBatch.files) > 0 {
		if err := flushBatch(true); err != nil {
			return result, err
		}
	}

	return result, nil
}

// chunkedFile is the content and chunking result read from one file.
type chunkedFile struct {
	path        string
	chunker     Chunker
	content     []byte
	chunks      []Chunk
	contentHash string
	reason      FallbackReason
}

// chunkFile reads and chunks a single file, retaining the inputs needed to
// extract references after its chunks are stored.
func (m *IndexManager) chunkFile(filePath string) (*chunkedFile, error) {
	// Get appropriate chunker
	chunker, ok := m.factory.GetByExtension(filePath)
	if !ok {
		return nil, fmt.Errorf("no chunker for file type")
	}

	// Read file content
	content, err := readIndexFile(filePath)
	if err != nil {
		return nil, fmt.Errorf("failed to read file: %w", err)
	}

	// Calculate hash
	contentHash := sha256.Sum256(content)
	hashStr := hex.EncodeToString(contentHash[:])

	// Parse into chunks
	chunks, reason, err := chunkWithFallback(chunker, filePath, content)
	if err != nil {
		return nil, fmt.Errorf("failed to chunk file: %w", err)
	}

	// Compute content hashes for diff-based re-indexing
	for i := range chunks {
		chunks[i].ContentHash = chunks[i].ComputeContentHash()
	}

	return &chunkedFile{
		path:        filePath,
		chunker:     chunker,
		content:     content,
		chunks:      chunks,
		contentHash: hashStr,
		reason:      reason,
	}, nil
}

// chunkWithFallback chunks content, and reports why the chunker had to fall
// back to text windows, if it did. Only a FallbackChunker can say so.
func chunkWithFallback(chunker Chunker, path string, content []byte) ([]Chunk, FallbackReason, error) {
	var chunks []Chunk
	var reason FallbackReason
	var err error
	if fc, ok := chunker.(FallbackChunker); ok {
		chunks, reason, err = fc.ChunkWithFallback(path, content)
	} else {
		chunks, err = chunker.Chunk(path, content)
	}
	if err == nil {
		assignSymbolIDs(chunks)
	}
	return chunks, reason, err
}

// addFallback records a file that was chunked as text windows, and why.
func (r *IndexResult) addFallback(path string, reason FallbackReason) {
	r.FilesFallback++
	r.FallbackFiles = append(r.FallbackFiles, path)
	if reason == FallbackParseBudget {
		r.FallbackParseBudgetFiles = append(r.FallbackParseBudgetFiles, path)
	}
	if reason == FallbackChunkerFailed {
		r.FallbackChunkerFailedFiles = append(r.FallbackChunkerFailedFiles, path)
	}
}

// addFallback records a file that was chunked as text windows, and why.
func (r *UpdateResult) addFallback(path string, reason FallbackReason) {
	r.FilesFallback++
	r.FallbackFiles = append(r.FallbackFiles, path)
	if reason == FallbackParseBudget {
		r.FallbackParseBudgetFiles = append(r.FallbackParseBudgetFiles, path)
	}
	if reason == FallbackChunkerFailed {
		r.FallbackChunkerFailedFiles = append(r.FallbackChunkerFailedFiles, path)
	}
}

// addSkipped records a file that could not be processed, with its error.
func (r *UpdateResult) addSkipped(path string, err error) {
	r.FilesSkipped++
	r.Errors = append(r.Errors, fmt.Sprintf("%s: %v", path, err))
	r.Unreachable = firstUnreachable(r.Unreachable, err)
}

// firstUnreachable keeps the first embedder-unreachable error seen in a run.
func firstUnreachable(seen, err error) error {
	var u *EmbedderUnreachableError
	if seen == nil && errors.As(err, &u) {
		return u
	}
	return seen
}

// processFileWithDiff re-indexes a file using content-aware diffing.
// Only chunks whose content actually changed are re-embedded. Moved but
// unchanged code has its embedding reused. Returns (chunksCreated,
// chunksRemoved, reason, error), where reason says why the file was chunked as
// text windows, if it was.
func (m *IndexManager) processFileWithDiff(ctx context.Context, filePath string, domain string) (int, int, FallbackReason, error) {
	// Step 1: Re-chunk the file
	chunked, err := m.chunkFile(filePath)
	if err != nil {
		return 0, 0, FallbackNone, err
	}
	chunks := chunked.chunks

	// Tag domain and compute content hashes
	for i := range chunks {
		if domain != "" {
			chunks[i].Domain = domain
		}
		chunks[i].ContentHash = chunks[i].ComputeContentHash()
	}

	// Apply overlap and parent context enrichment
	overlapCfg := m.getOverlapConfig()
	if overlapCfg.OverlapLines > 0 || overlapCfg.IncludeParentContext {
		chunks = ApplyOverlap(chunks, chunked.content, overlapCfg)
	}

	// Step 2: Get old chunk summaries from storage
	oldSummaries, err := m.storage.GetChunksByFilePath(ctx, filePath)
	if err != nil {
		return 0, 0, FallbackNone, fmt.Errorf("failed to get old chunks: %w", err)
	}

	// Keep the complete old state so a failed ref refresh can restore the file,
	// including refs whose chunks disappear in the attempted edit.
	var old *fileSnapshot
	if _, extracts := chunked.chunker.(RefExtractor); extracts {
		if _, stores := m.storage.(RefStorage); stores {
			old, err = m.snapshotFile(ctx, filePath)
			if err != nil {
				return 0, 0, FallbackNone, err
			}
		}
	}

	// Step 3: Diff old vs new
	diff := DiffChunks(oldSummaries, chunks)

	// Step 4: Delete old chunks that are no longer present
	chunksRemoved := 0
	for _, oldID := range diff.Delete {
		if err := m.storage.Delete(ctx, oldID); err != nil {
			return 0, 0, FallbackNone, fmt.Errorf("failed to delete old chunk %s: %w", oldID, err)
		}
		chunksRemoved++
	}

	// Step 5: Fetch reusable embeddings
	reuseOldIDs := make([]string, 0, len(diff.Reuse))
	for _, oldID := range diff.Reuse {
		reuseOldIDs = append(reuseOldIDs, oldID)
	}
	reusedEmbeddings, err := m.storage.ReadEmbeddings(ctx, reuseOldIDs)
	if err != nil {
		return 0, 0, FallbackNone, fmt.Errorf("failed to read old embeddings: %w", err)
	}

	// Step 6: Store reused chunks (always delete old, then create new to avoid unique constraint)
	reuseCount := 0
	for newIdx, oldID := range diff.Reuse {
		newChunk := chunks[newIdx]
		emb, ok := reusedEmbeddings[oldID]
		if !ok {
			// Embedding not found — fall back to re-embed
			diff.NeedEmbed = append(diff.NeedEmbed, newIdx)
			continue
		}
		// Always delete old chunk first (even same ID) to avoid unique constraint violation
		_ = m.storage.Delete(ctx, oldID)
		if newChunk.ID != oldID {
			chunksRemoved++
		}
		if err := m.storage.Create(ctx, newChunk, emb); err != nil {
			return 0, 0, FallbackNone, fmt.Errorf("failed to store reused chunk: %w", err)
		}
		reuseCount++
	}

	// Step 7: Embed and store new/changed chunks
	chunksCreated := reuseCount
	if len(diff.NeedEmbed) > 0 {
		texts := make([]string, len(diff.NeedEmbed))
		embedChunks := make([]Chunk, len(diff.NeedEmbed))
		for i, idx := range diff.NeedEmbed {
			embedChunks[i] = chunks[idx]
			texts[i] = EnrichForEmbedding(chunks[idx])
		}

		embeddings, err := m.embedder.EmbedBatch(ctx, texts)
		if err != nil {
			return 0, 0, FallbackNone, fmt.Errorf("failed to generate embeddings: %w", err)
		}

		cwes := make([]ChunkWithEmbedding, len(embedChunks))
		for i := range embedChunks {
			cwes[i] = ChunkWithEmbedding{
				Chunk:     embedChunks[i],
				Embedding: embeddings[i],
			}
		}

		if err := m.storage.CreateBatch(ctx, cwes); err != nil {
			return 0, 0, FallbackNone, fmt.Errorf("failed to store new chunks: %w", err)
		}
		chunksCreated += len(cwes)
	}

	// Step 8: Refresh this file's references. The chunks it owns have just been
	// rewritten, so edges recorded against the previous ones are stale and any
	// call added by this edit has not been recorded at all.
	if err := m.extractAndStoreRefs(ctx, chunked.chunker, filePath, chunked.content, chunks); err != nil {
		if restoreErr := m.restoreFile(ctx, filePath, old); restoreErr != nil {
			return 0, 0, FallbackNone, fmt.Errorf("%w; restoring the old file state also failed: %v", err, restoreErr)
		}
		return 0, 0, FallbackNone, err
	}

	// Step 9: Update file hash
	if err := m.setFileHash(ctx, filePath, chunked.contentHash, chunked.reason); err != nil {
		return 0, 0, FallbackNone, fmt.Errorf("failed to set file hash: %w", err)
	}

	return chunksCreated, chunksRemoved, chunked.reason, nil
}

// Update performs an incremental update by scanning every file under rootPath.
//
// Like Index, on success it records the HEAD commit of the repository containing
// rootPath, not the scope that was scanned, and captures it before the walk, so edits
// made while the update runs are not tracked by the record.
func (m *IndexManager) Update(ctx context.Context, rootPath string, opts UpdateOptions) (*UpdateResult, error) {
	result := &UpdateResult{Errors: []string{}}
	last := currentLastIndex(rootPath)

	if err := CheckChunkingVersion(ctx, m.storage, m.chunkingVersion); err != nil {
		return nil, err
	}

	// Set overlap configuration (thread-safe)
	m.setOverlapConfig(OverlapConfig{
		OverlapLines:         opts.OverlapLines,
		IncludeParentContext: opts.IncludeParentContext,
	})

	// Get all indexed file paths from storage (lightweight — no chunk content or embeddings)
	indexedFiles, err := m.storage.ListIndexedFiles(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to list indexed files: %w", err)
	}

	// Collect current files
	files, withheld, err := m.collectFiles(rootPath, opts.Includes, opts.Excludes, opts.ExcludeTests)
	if err != nil {
		return nil, fmt.Errorf("failed to collect files: %w", err)
	}
	result.FilesWithheld = withheld

	currentFiles := make(map[string]bool)
	for _, file := range files {
		currentFiles[file] = true
	}

	// Check for modified files. A file that fails is counted and named in the result.
	for _, file := range files {
		select {
		case <-ctx.Done():
			return result, ctx.Err()
		default:
		}

		needsUpdate, err := m.fileNeedsUpdate(ctx, file)
		if err != nil {
			result.addSkipped(file, err)
			continue
		}

		if needsUpdate {
			// Use content-aware diff to only re-embed changed chunks
			created, removed, reason, err := m.processFileWithDiff(ctx, file, opts.Domain)
			if err == nil {
				result.FilesUpdated++
				result.ChunksCreated += created
				result.ChunksRemoved += removed
				if reason != FallbackNone {
					result.addFallback(file, reason)
				}
			} else {
				result.addSkipped(file, err)
			}
		}
	}

	// Check for removed files. A failed delete leaves the file searchable, so it
	// is named rather than counted as removed.
	for indexed := range indexedFiles {
		if !currentFiles[indexed] {
			removed, err := m.storage.DeleteByFilePath(ctx, indexed)
			if err != nil {
				result.addSkipped(indexed, fmt.Errorf("failed to remove deleted file from the index: %w", err))
				continue
			}
			result.ChunksRemoved += removed
			result.FilesRemoved++
		}
	}

	m.resolveRefs(ctx)

	// A full scan covers every file, so the index now reflects HEAD, unless a file failed.
	if result.FilesSkipped > 0 {
		return result, nil
	}
	if err := m.recordLastIndex(ctx, last); err != nil {
		return result, err
	}

	return result, nil
}

// UpdateGit performs a git-aware incremental update. It uses git diff to find
// changed/added/deleted files since the given ref (e.g., "HEAD~1"), filters them
// against include/exclude patterns, and only re-indexes the affected files. An
// incomplete record instead delegates to a full-scan Update and reports full mode.
func (m *IndexManager) UpdateGit(ctx context.Context, rootPath string, gitRef string, opts UpdateOptions) (*UpdateResult, error) {
	// An incomplete record has no commit to diff from, and files missed by the
	// forced run have no stored hash. Only a full scan retries those files and
	// can replace the partial record. Read errors fall through to the version
	// check below, which returns them with the usual context.
	recorded, err := m.storage.GetLastIndex(ctx)
	if err == nil && recorded != nil && recorded.Incomplete {
		result, err := m.Update(ctx, rootPath, opts)
		if result != nil {
			result.Mode = "full"
		}
		return result, err
	}

	result := &UpdateResult{Errors: []string{}}
	last := currentLastIndex(rootPath)
	since, sinceErr := gitResolveCommit(rootPath, gitRef)

	if err := CheckChunkingVersion(ctx, m.storage, m.chunkingVersion); err != nil {
		return nil, err
	}

	// Get changed files from git
	changed, deleted, err := gitChangedFiles(rootPath, gitRef)
	if err != nil {
		return nil, fmt.Errorf("failed to get git changes: %w", err)
	}
	policy, err := newPathPolicy(rootPath)
	if err != nil {
		return nil, fmt.Errorf("failed to resolve %s: %w", rootPath, err)
	}

	// Filter changed files against include/exclude patterns and supported extensions.
	// A changed file that fails is counted and named in the result.
	for _, relPath := range changed {
		absPath := filepath.Join(rootPath, relPath)

		if !m.fileMatchesFilters(rootPath, absPath, opts.Includes, opts.Excludes, opts.ExcludeTests) {
			continue
		}
		if policy.skipPath(absPath) {
			continue
		}
		if reason := policy.withhold(absPath); reason != "" {
			result.FilesWithheld = addWithheld(result.FilesWithheld, reason)
			continue
		}

		select {
		case <-ctx.Done():
			return result, ctx.Err()
		default:
		}

		needsUpdate, err := m.fileNeedsUpdate(ctx, absPath)
		if err != nil {
			result.addSkipped(absPath, err)
			continue
		}
		if !needsUpdate {
			continue
		}

		// Chunk and embed before removing the old chunks, so a file that fails
		// here stays searchable as it was last indexed.
		prepared, err := m.prepareFile(ctx, absPath, opts.Domain)
		if err != nil {
			result.addSkipped(absPath, err)
			continue
		}
		// Keep a copy of the old chunks, so a store that fails after they are
		// deleted can put them back.
		old, err := m.snapshotFile(ctx, absPath)
		if err != nil {
			result.addSkipped(absPath, err)
			continue
		}
		removed, err := m.storage.DeleteByFilePath(ctx, absPath)
		if err != nil {
			result.addSkipped(absPath, fmt.Errorf("failed to remove the old chunks: %w", err))
			continue
		}

		indexResult := &IndexResult{}
		if err := m.storePreparedFile(ctx, prepared, indexResult, 0, 0); err == nil {
			result.ChunksRemoved += removed
			result.FilesUpdated++
			result.ChunksCreated += indexResult.ChunksCreated
			for _, path := range indexResult.FallbackFiles {
				reason := FallbackParseFailed
				for _, budgeted := range indexResult.FallbackParseBudgetFiles {
					if budgeted == path {
						reason = FallbackParseBudget
						break
					}
				}
				for _, failed := range indexResult.FallbackChunkerFailedFiles {
					if failed == path {
						reason = FallbackChunkerFailed
						break
					}
				}
				result.addFallback(path, reason)
			}
		} else if restoreErr := m.restoreFile(ctx, absPath, old); restoreErr != nil {
			result.ChunksRemoved += removed
			result.addSkipped(absPath, fmt.Errorf("%w; restoring the old chunks also failed, so the file is not searchable until it is re-indexed: %v", err, restoreErr))
		} else {
			result.addSkipped(absPath, err)
		}
	}

	// Handle deleted files. A failed delete leaves the file searchable, so it is
	// named rather than counted as removed.
	for _, relPath := range deleted {
		absPath := filepath.Join(rootPath, relPath)
		removed, err := m.storage.DeleteByFilePath(ctx, absPath)
		if err != nil {
			result.addSkipped(absPath, fmt.Errorf("failed to remove deleted file from the index: %w", err))
			continue
		}
		if removed > 0 {
			result.ChunksRemoved += removed
			result.FilesRemoved++
		}
	}

	m.resolveRefs(ctx)

	// An unresolvable ref cannot match the recorded commit, and a failed file means
	// the changes since it were not all applied.
	if sinceErr != nil || result.FilesSkipped > 0 {
		return result, nil
	}
	return result, m.advanceLastIndex(ctx, since, last)
}

// advanceLastIndex records last only when the recorded commit is since. The update
// applied the changes from since to HEAD; if the index was at some other commit, the
// changes between that commit and since were never applied, so the record is left as is.
func (m *IndexManager) advanceLastIndex(ctx context.Context, since string, last LastIndex) error {
	recorded, err := m.storage.GetLastIndex(ctx)
	if errors.Is(err, ErrLastIndexUnsupported) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("index updated, but failed to read the last indexed commit: %w", err)
	}
	if recorded == nil || recorded.Commit != since {
		return nil
	}
	return m.recordLastIndex(ctx, last)
}

// fileMatchesFilters checks if a single file passes the include/exclude/extension filters.
func (m *IndexManager) fileMatchesFilters(rootPath, absPath string, includes, excludes []string, excludeTests bool) bool {
	fileName := filepath.Base(absPath)
	relPath := strings.TrimPrefix(absPath, rootPath)
	relPath = strings.TrimPrefix(relPath, string(filepath.Separator))

	allExcludes := excludes
	if excludeTests {
		allExcludes = append(allExcludes, TestDirPatterns...)
		allExcludes = append(allExcludes, TestFilePatterns...)
	}

	// Check excludes
	for _, pattern := range allExcludes {
		if strings.Contains(pattern, "**") {
			if m, _ := doublestar.Match(pattern, fileName); m {
				return false
			}
			if m, _ := doublestar.Match(pattern, relPath); m {
				return false
			}
		} else {
			if m, _ := filepath.Match(pattern, fileName); m {
				return false
			}
			// Check path components for exact directory matches
			if !strings.ContainsAny(pattern, "*?[") {
				for _, part := range strings.Split(relPath, string(filepath.Separator)) {
					if part == pattern {
						return false
					}
				}
			}
		}
	}

	// Check includes (if specified)
	if len(includes) > 0 {
		matched := false
		for _, pattern := range includes {
			if strings.Contains(pattern, "**") {
				if m, _ := doublestar.Match(pattern, fileName); m {
					matched = true
					break
				}
				if m, _ := doublestar.Match(pattern, relPath); m {
					matched = true
					break
				}
			} else {
				if m, _ := filepath.Match(pattern, fileName); m {
					matched = true
					break
				}
			}
		}
		if !matched {
			return false
		}
	}

	// Check if we have a chunker for this file type
	if _, ok := m.factory.GetByExtension(absPath); !ok {
		return false
	}

	return true
}

// Status returns index statistics
func (m *IndexManager) Status(ctx context.Context) (*IndexStats, error) {
	return m.storage.Stats(ctx)
}

// addWithheld counts one withheld file under reason.
func addWithheld(counts map[string]int, reason string) map[string]int {
	if counts == nil {
		counts = map[string]int{}
	}
	counts[reason]++
	return counts
}

// collectFiles walks the directory and collects files matching criteria. It
// skips hidden and git-ignored directories and files, and counts by reason
// the files it withholds (see pathPolicy).
func (m *IndexManager) collectFiles(rootPath string, includes, excludes []string, excludeTests bool) ([]string, map[string]int, error) {
	var files []string
	var withheld map[string]int
	policy, err := newPathPolicy(rootPath)
	if err != nil {
		return nil, nil, err
	}

	// Build effective exclude list by combining user excludes with test patterns
	allExcludes := excludes
	if excludeTests {
		allExcludes = append(allExcludes, TestDirPatterns...)
		allExcludes = append(allExcludes, TestFilePatterns...)
	}

	// Separate patterns into simple (no **) and doublestar (with **) lists
	// Simple patterns use filepath.Match for backward compatibility
	// Doublestar patterns use doublestar.Match for recursive matching
	var simpleIncludes, simpleExcludes []string
	var doublestarIncludes, doublestarExcludes []string
	for _, inc := range includes {
		if strings.Contains(inc, "**") {
			doublestarIncludes = append(doublestarIncludes, inc)
		} else {
			simpleIncludes = append(simpleIncludes, inc)
		}
	}
	for _, exc := range allExcludes {
		if strings.Contains(exc, "**") {
			doublestarExcludes = append(doublestarExcludes, exc)
		} else {
			simpleExcludes = append(simpleExcludes, exc)
		}
	}

	err = filepath.WalkDir(rootPath, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}

		relPath := strings.TrimPrefix(path, rootPath)
		relPath = strings.TrimPrefix(relPath, string(filepath.Separator))
		if relPath == "" {
			relPath = "."
		}
		absPath := filepath.Join(policy.root, relPath)

		// Skip excluded directories
		if d.IsDir() {
			if policy.skipDir(absPath) {
				return filepath.SkipDir
			}
			// Check simple patterns (against directory name)
			for _, pattern := range simpleExcludes {
				if m, _ := filepath.Match(pattern, d.Name()); m {
					return filepath.SkipDir
				}
				if strings.Contains(relPath, pattern) {
					return filepath.SkipDir
				}
			}
			// Check doublestar patterns (against relative path)
			for _, pattern := range doublestarExcludes {
				if m, _ := doublestar.Match(pattern, d.Name()); m {
					return filepath.SkipDir
				}
				if m, _ := doublestar.Match(pattern, relPath); m {
					return filepath.SkipDir
				}
			}
			return nil
		}

		// Check if file matches excludes
		for _, pattern := range simpleExcludes {
			// Check filename against pattern (handles patterns like *.test.ts)
			if m, _ := filepath.Match(pattern, d.Name()); m {
				return nil
			}
			// Check if any directory component exactly matches the pattern
			// This catches files inside excluded directories (e.g., .stryker-tmp/docs/file.md)
			// We use exact match for directories, not pattern matching
			// because patterns like *.test.ts should not match directory names
			if !strings.ContainsAny(pattern, "*?[") {
				// Only check exact name matches for patterns without wildcards
				pathParts := strings.Split(relPath, string(filepath.Separator))
				for _, part := range pathParts {
					// Use ToSlash for cross-platform consistency
					if part == pattern || part == filepath.ToSlash(pattern) {
						return nil
					}
				}
			}
		}
		for _, pattern := range doublestarExcludes {
			if m, _ := doublestar.Match(pattern, d.Name()); m {
				return nil
			}
			if m, _ := doublestar.Match(pattern, relPath); m {
				return nil
			}
		}

		// Check if file matches includes (if specified)
		if len(includes) > 0 {
			matched := false
			// Check simple patterns (against filename)
			for _, pattern := range simpleIncludes {
				if m, _ := filepath.Match(pattern, d.Name()); m {
					matched = true
					break
				}
			}
			// Check doublestar patterns (against relative path)
			if !matched {
				for _, pattern := range doublestarIncludes {
					if m, _ := doublestar.Match(pattern, d.Name()); m {
						matched = true
						break
					}
					if m, _ := doublestar.Match(pattern, relPath); m {
						matched = true
						break
					}
				}
			}
			if !matched {
				return nil
			}
		}

		// Check if we have a chunker for this file type
		if _, ok := m.factory.GetByExtension(path); !ok {
			return nil
		}

		if policy.ignored(absPath, false) {
			return nil
		}
		if reason := policy.withhold(absPath); reason != "" {
			withheld = addWithheld(withheld, reason)
			return nil
		}

		files = append(files, path)
		return nil
	})

	return files, withheld, err
}

// processFile chunks and embeds a single file
// batchSize controls how many vectors are sent per upsert (0 = unlimited)
// parallel controls how many batch uploads run concurrently (0 or 1 = sequential)
func (m *IndexManager) processFile(ctx context.Context, filePath string, result *IndexResult, batchSize, parallel int, domain string) error {
	prepared, err := m.prepareFile(ctx, filePath, domain)
	if err != nil {
		return err
	}
	return m.storePreparedFile(ctx, prepared, result, batchSize, parallel)
}

// preparedFile is a file chunked and embedded but not yet stored, so a caller
// replacing the file's old chunks can leave them in place until this point.
type preparedFile struct {
	path                 string
	chunker              Chunker
	content              []byte
	chunks               []Chunk
	chunksWithEmbeddings []ChunkWithEmbedding
	reason               FallbackReason
}

// prepareFile reads, chunks and embeds a file without writing to storage.
func (m *IndexManager) prepareFile(ctx context.Context, filePath string, domain string) (*preparedFile, error) {
	// Get appropriate chunker
	chunker, ok := m.factory.GetByExtension(filePath)
	if !ok {
		return nil, fmt.Errorf("no chunker for file type")
	}

	// Read file content
	content, err := readIndexFile(filePath)
	if err != nil {
		return nil, fmt.Errorf("failed to read file: %w", err)
	}

	// Parse into chunks
	chunks, reason, err := chunkWithFallback(chunker, filePath, content)
	if err != nil {
		return nil, fmt.Errorf("failed to chunk file: %w", err)
	}

	// Tag chunks with domain and compute content hashes
	for i := range chunks {
		if domain != "" {
			chunks[i].Domain = domain
		}
		chunks[i].ContentHash = chunks[i].ComputeContentHash()
	}

	// Apply overlap and parent context enrichment
	overlapCfg := m.getOverlapConfig()
	if overlapCfg.OverlapLines > 0 || overlapCfg.IncludeParentContext {
		chunks = ApplyOverlap(chunks, content, overlapCfg)
	}

	// Collect all chunk contents for batch embedding
	texts := make([]string, len(chunks))
	for i, chunk := range chunks {
		texts[i] = EnrichForEmbedding(chunk)
	}

	// Check for cancellation before batch embedding
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	default:
	}

	// Generate embeddings for all chunks in a single batch request
	embeddings, err := m.embedder.EmbedBatch(ctx, texts)
	if err != nil {
		return nil, fmt.Errorf("failed to generate embeddings: %w", err)
	}

	// Pair chunks with their embeddings
	chunksWithEmbeddings := make([]ChunkWithEmbedding, len(chunks))
	for i, chunk := range chunks {
		chunksWithEmbeddings[i] = ChunkWithEmbedding{
			Chunk:     chunk,
			Embedding: embeddings[i],
		}
	}

	return &preparedFile{
		path:                 filePath,
		chunker:              chunker,
		content:              content,
		chunks:               chunks,
		chunksWithEmbeddings: chunksWithEmbeddings,
		reason:               reason,
	}, nil
}

// storePreparedFile writes a prepared file's chunks, references and hash.
func (m *IndexManager) storePreparedFile(ctx context.Context, p *preparedFile, result *IndexResult, batchSize, parallel int) error {
	filePath, chunksWithEmbeddings, reason := p.path, p.chunksWithEmbeddings, p.reason

	// Store chunks in batches
	if batchSize <= 0 {
		// Send all chunks in a single batch operation
		if err := m.storage.CreateBatch(ctx, chunksWithEmbeddings); err != nil {
			return fmt.Errorf("failed to store chunks: %w", err)
		}
	} else if parallel <= 1 {
		// Sequential batch uploads
		for i := 0; i < len(chunksWithEmbeddings); i += batchSize {
			// Check for cancellation between batches
			select {
			case <-ctx.Done():
				return ctx.Err()
			default:
			}

			end := i + batchSize
			if end > len(chunksWithEmbeddings) {
				end = len(chunksWithEmbeddings)
			}
			if err := m.storage.CreateBatch(ctx, chunksWithEmbeddings[i:end]); err != nil {
				return fmt.Errorf("failed to store chunks (batch %d-%d): %w", i, end, err)
			}
		}
	} else {
		// Parallel batch uploads using errgroup
		g, gctx := errgroup.WithContext(ctx)
		g.SetLimit(parallel)

		for i := 0; i < len(chunksWithEmbeddings); i += batchSize {
			start := i
			end := i + batchSize
			if end > len(chunksWithEmbeddings) {
				end = len(chunksWithEmbeddings)
			}
			batch := chunksWithEmbeddings[start:end]

			g.Go(func() error {
				if err := m.storage.CreateBatch(gctx, batch); err != nil {
					return fmt.Errorf("failed to store chunks (batch %d-%d): %w", start, end, err)
				}
				return nil
			})
		}

		if err := g.Wait(); err != nil {
			return err
		}
	}
	result.ChunksCreated += len(chunksWithEmbeddings)
	if reason != FallbackNone {
		result.addFallback(filePath, reason)
	}

	// Extract and store chunk references if chunker supports it
	if err := m.extractAndStoreRefs(ctx, p.chunker, filePath, p.content, p.chunks); err != nil {
		if _, rollbackErr := m.storage.DeleteByFilePath(ctx, filePath); rollbackErr != nil {
			return fmt.Errorf("%w; rolling back the new chunks also failed: %v", err, rollbackErr)
		}
		result.ChunksCreated -= len(chunksWithEmbeddings)
		return err
	}

	// Store file hash after successfully processing all chunks
	// This enables resume capability - files with matching hashes will be skipped
	contentHash := sha256.Sum256(p.content)
	hashStr := hex.EncodeToString(contentHash[:])
	if err := m.setFileHash(ctx, filePath, hashStr, reason); err != nil {
		hashErr := fmt.Errorf("failed to set file hash: %w", err)
		if _, rollbackErr := m.storage.DeleteByFilePath(ctx, filePath); rollbackErr != nil {
			return fmt.Errorf("%w; rolling back the new chunks also failed: %v", hashErr, rollbackErr)
		}
		result.ChunksCreated -= len(chunksWithEmbeddings)
		return hashErr
	}

	return nil
}

// fileSnapshot is a file's indexed state: its chunks with their embeddings and
// refs, and its hash with the reason it fell back.
type fileSnapshot struct {
	chunks []ChunkWithEmbedding
	refs   []ChunkRef
	hash   string
	reason FallbackReason
}

// snapshotFile reads a file's indexed state, so it can be restored if replacing
// it fails part way.
func (m *IndexManager) snapshotFile(ctx context.Context, filePath string) (*fileSnapshot, error) {
	chunks, err := m.storage.List(ctx, ListOptions{FilePath: filePath})
	if err != nil {
		return nil, fmt.Errorf("failed to read the old chunks: %w", err)
	}
	ids := make([]string, len(chunks))
	for i, c := range chunks {
		ids[i] = c.ID
	}
	embeddings, err := m.storage.ReadEmbeddings(ctx, ids)
	if err != nil {
		return nil, fmt.Errorf("failed to read the old embeddings: %w", err)
	}
	snap := &fileSnapshot{chunks: make([]ChunkWithEmbedding, len(chunks))}
	for i, c := range chunks {
		emb, ok := embeddings[c.ID]
		if !ok {
			return nil, fmt.Errorf("old chunk %s has no stored embedding to restore", c.ID)
		}
		// List does not return the content hash; it is derived from the content.
		c.ContentHash = c.ComputeContentHash()
		snap.chunks[i] = ChunkWithEmbedding{Chunk: c, Embedding: emb}
	}
	if snap.hash, err = m.storage.GetFileHash(ctx, filePath); err != nil {
		return nil, fmt.Errorf("failed to read stored hash: %w", err)
	}
	// Read this file's reason alone: listing every fallen-back file per changed
	// file made an update O(changed x indexed).
	if fs, ok := m.storage.(FallbackStore); ok {
		if snap.reason, err = fs.GetFallbackReason(ctx, filePath); err != nil {
			return nil, fmt.Errorf("failed to read the fallback reason: %w", err)
		}
	}
	if rs, ok := m.storage.(RefStorage); ok {
		if snap.refs, err = snapshotRefs(ctx, rs, ids); err != nil {
			return nil, err
		}
	}
	return snap, nil
}

// restoreFile replaces whatever is stored for a file with snap. The restored
// hash is the old content's, so the next update still re-indexes the file.
func (m *IndexManager) restoreFile(ctx context.Context, filePath string, snap *fileSnapshot) error {
	if _, err := m.storage.DeleteByFilePath(ctx, filePath); err != nil {
		return err
	}
	if err := m.storage.CreateBatch(ctx, snap.chunks); err != nil {
		return err
	}
	if rs, ok := m.storage.(RefStorage); ok {
		ids := make([]string, len(snap.chunks))
		for i, chunk := range snap.chunks {
			ids[i] = chunk.Chunk.ID
		}
		if err := restoreRefs(ctx, rs, ids, snap.refs); err != nil {
			if snap.hash != "" {
				if hashErr := m.setFileHash(ctx, filePath, snap.hash, snap.reason); hashErr != nil {
					return fmt.Errorf("%v; restoring the old hash also failed: %v", err, hashErr)
				}
			}
			return err
		}
	}
	if snap.hash == "" {
		return nil
	}
	return m.setFileHash(ctx, filePath, snap.hash, snap.reason)
}

func snapshotRefs(ctx context.Context, rs RefStorage, chunkIDs []string) ([]ChunkRef, error) {
	var refs []ChunkRef
	for _, id := range chunkIDs {
		old, err := rs.GetRefs(ctx, id)
		if err != nil {
			return nil, fmt.Errorf("failed to read old references for chunk %s: %w", id, err)
		}
		refs = append(refs, old...)
	}
	return refs, nil
}

func restoreRefs(ctx context.Context, rs RefStorage, chunkIDs []string, refs []ChunkRef) error {
	for _, id := range chunkIDs {
		if err := rs.DeleteRefsByChunk(ctx, id); err != nil {
			return fmt.Errorf("failed to delete references while restoring chunk %s: %w", id, err)
		}
	}
	if len(refs) == 0 {
		return nil
	}
	if err := rs.StoreRefs(ctx, refs); err != nil {
		return fmt.Errorf("failed to restore old references: %w", err)
	}
	return nil
}

// extractAndStoreRefs checks if the chunker implements RefExtractor and if
// the storage implements RefStorage, then extracts and stores chunk references.
func (m *IndexManager) extractAndStoreRefs(ctx context.Context, chunker Chunker, filePath string, content []byte, chunks []Chunk) error {
	re, ok := chunker.(RefExtractor)
	if !ok {
		return nil
	}
	rs, ok := m.storage.(RefStorage)
	if !ok {
		return nil
	}

	refs, err := re.ExtractRefs(filePath, content, chunks)
	if err != nil {
		return fmt.Errorf("failed to extract references: %w", err)
	}

	chunkIDs := make([]string, 0, len(chunks))
	seen := make(map[string]bool, len(chunks))
	for _, chunk := range chunks {
		if !seen[chunk.ID] {
			chunkIDs = append(chunkIDs, chunk.ID)
			seen[chunk.ID] = true
		}
	}
	oldRefs, err := snapshotRefs(ctx, rs, chunkIDs)
	if err != nil {
		return err
	}
	// StoreRefs is transactional, so cleared chunks are still empty after either
	// failure. Restore only their old refs; reinserting untouched refs would duplicate them.
	deleted := make(map[string]bool, len(chunks))
	rollback := func(refErr error) error {
		var refs []ChunkRef
		for _, old := range oldRefs {
			if deleted[old.ChunkID] {
				refs = append(refs, old)
			}
		}
		if restoreErr := restoreRefs(ctx, rs, nil, refs); restoreErr != nil {
			return fmt.Errorf("%w; restoring old references also failed: %v", refErr, restoreErr)
		}
		return refErr
	}

	// Delete old refs even when the new content has none: a chunk keeps its ID
	// across an edit, so removing its last call must remove the old edge too.
	for _, ch := range chunks {
		if err := rs.DeleteRefsByChunk(ctx, ch.ID); err != nil {
			return rollback(fmt.Errorf("failed to delete old references for chunk %s: %w", ch.ID, err))
		}
		deleted[ch.ID] = true
	}
	if len(refs) == 0 {
		return nil
	}
	if err := rs.StoreRefs(ctx, refs); err != nil {
		return rollback(fmt.Errorf("failed to store references: %w", err))
	}
	return nil
}

// resolveRefs links stored references to the chunks they name. It runs after
// every index and update, because an edge recorded earlier only becomes
// resolvable once its target is indexed, and an edge already resolved has to
// let go of a target that has since been renamed away.
//
// Resolution is best effort: failing here leaves edges unresolved but does not
// invalidate the chunks that were just indexed.
func (m *IndexManager) resolveRefs(ctx context.Context) {
	rs, ok := m.storage.(RefStorage)
	if !ok {
		return
	}
	_ = rs.ResolveRefs(ctx)
}

// fileNeedsUpdate checks if a file has been modified since indexing. It errors when the
// file cannot be read or its stored hash cannot be fetched; callers count the file failed.
func (m *IndexManager) fileNeedsUpdate(ctx context.Context, filePath string) (bool, error) {
	// Get file content
	content, err := readIndexFile(filePath)
	if err != nil {
		return false, err
	}

	// Calculate current content hash
	hash := sha256.Sum256(content)
	currentHash := hex.EncodeToString(hash[:])

	// Get stored hash for this file
	// A store that cannot say is an error, not "needs indexing": re-indexing would hide it.
	storedHash, err := m.storage.GetFileHash(ctx, filePath)
	if err != nil {
		return false, fmt.Errorf("failed to read stored hash: %w", err)
	}

	if storedHash == "" {
		return true, nil // No stored hash = needs indexing
	}

	// Compare hashes - file needs update if hashes differ
	return storedHash != currentHash, nil
}
