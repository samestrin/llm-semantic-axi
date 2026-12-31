package semantic

import (
	"context"
	"errors"
	"fmt"
	"time"
)

var (
	// ErrNotFound indicates that a chunk was not found in storage
	ErrNotFound = errors.New("chunk not found")

	// ErrMemoryNotFound indicates that a memory entry was not found in storage
	ErrMemoryNotFound = errors.New("memory entry not found")

	// ErrStorageClosed indicates that the storage has been closed
	ErrStorageClosed = errors.New("storage is closed")

	// ErrLastIndexUnsupported indicates that the backend cannot record the last index.
	// It means "unknown", never "not indexed".
	ErrLastIndexUnsupported = errors.New("last index record not supported by this storage backend")
)

// ListOptions configures how chunks are listed
type ListOptions struct {
	Limit    int    // Maximum number of chunks to return (0 = no limit)
	Offset   int    // Number of chunks to skip
	FilePath string // Filter by file path
	Type     string // Filter by chunk type
	Language string // Filter by language
}

// SearchOptions configures how vector search is performed
type SearchOptions struct {
	TopK       int     `json:"top_k,omitempty"`       // Maximum number of results to return (0 = unlimited/all results)
	Threshold  float32 `json:"threshold,omitempty"`   // Minimum similarity score (0.0 - 1.0)
	Type       string  `json:"type,omitempty"`        // Filter by chunk type
	PathFilter string  `json:"path_filter,omitempty"` // Filter by file path pattern (glob)
	// ChunkIDs restricts vector search to only these chunk IDs.
	// Used by prefilter search to narrow down candidates from lexical search.
	// Empty slice means no restriction (search all chunks).
	ChunkIDs []string `json:"chunk_ids,omitempty"`
	// Profiles specifies which profiles (collections) to search across.
	// NOTE: This field is NOT used by Storage.Search directly. It is used by
	// higher-level APIs (Searcher, MultiProfileSearcher) to coordinate multi-profile
	// search and is included here to allow unified option passing through the stack.
	Profiles []string `json:"profiles,omitempty"`

	// Reranking options - applied by Searcher, not Storage
	Rerank           bool    `json:"rerank,omitempty"`            // Enable reranking with cross-encoder
	RerankCandidates int     `json:"rerank_candidates,omitempty"` // Number of candidates to fetch for reranking (default: TopK * 5)
	RerankThreshold  float32 `json:"rerank_threshold,omitempty"`  // Minimum reranker score (0.0 - 1.0)
}

// LastIndex records the commit and time of the last complete index, or an
// incomplete marker written when a first index starts or after a forced clear.
type LastIndex struct {
	Commit    string    `json:"commit"` // HEAD at the time of the index; empty outside git
	IndexedAt time.Time `json:"indexed_at"`
	// Root is the absolute path of the indexed directory, which the staleness
	// check measures from. Empty in a record written before it was recorded.
	Root string `json:"root,omitempty"`
	// ChunkingVersion is the CurrentChunkingVersion of the binary that wrote the
	// record. 0 in a record written before it was recorded, which is LegacyChunkingVersion.
	ChunkingVersion int `json:"chunking_version,omitempty"`
	// ParserVersion is the gotreesitter version of the binary that wrote the record.
	// Empty in a record written before it was recorded.
	ParserVersion string `json:"parser_version,omitempty"`
	// Incomplete marks the partial record written when a first index starts or
	// after a forced clear. It is replaced by a complete record only when a full
	// index or scan succeeds.
	Incomplete bool `json:"incomplete,omitempty"`
}

// CurrentChunkingVersion identifies how this binary splits files into chunks. It
// changes whenever chunk IDs, ranges, types or languages change for unchanged
// source (a parser upgrade, for one), because an incremental update skips
// unchanged files and would otherwise leave old chunks beside new ones. It also
// changes when the refs recorded for unchanged source change: version 9 adds
// calls_by_name refs, which a version 8 index lacks for every file an update
// skips. Version 10 stores a stable symbol ID on every chunk, which a version 9
// index lacks for every file an update skips.
const CurrentChunkingVersion = 10

// LegacyChunkingVersion is the version of an index that holds chunks but records no
// chunking version: every index written before the version was recorded.
const LegacyChunkingVersion = 1

// GotreesitterVersion is the github.com/odvcencio/gotreesitter version in go.mod,
// recorded with each completed index.
const GotreesitterVersion = "v0.58.0"

// ErrChunkingVersionMismatch indicates that the index was built with another
// chunking version, so it must be rebuilt before it can be updated in place.
var ErrChunkingVersionMismatch = errors.New("index chunking version does not match")

// ChunkingVersionError reports an index whose chunking version differs from the
// binary's. It unwraps to ErrChunkingVersionMismatch.
type ChunkingVersionError struct {
	Recorded       int
	Current        int
	Legacy         bool   // the index records no version; Recorded is LegacyChunkingVersion
	RecordedParser string // empty when the index does not record it
	CurrentParser  string
}

func (e *ChunkingVersionError) Error() string {
	recorded := fmt.Sprintf("chunking version %d", e.Recorded)
	switch {
	case e.Legacy:
		recorded += " (legacy: the index records no chunking version)"
	case e.RecordedParser != "":
		recorded += fmt.Sprintf(" (gotreesitter %s)", e.RecordedParser)
	}
	current := fmt.Sprintf("version %d", e.Current)
	if e.CurrentParser != "" {
		current += fmt.Sprintf(" (gotreesitter %s)", e.CurrentParser)
	}
	return fmt.Sprintf("the index was built with %s, but this llm-semantic chunks with %s; "+
		"updating it in place would mix old and new chunks, so nothing was written. "+
		"Rebuild it with: llm-semantic index --force", recorded, current)
}

func (e *ChunkingVersionError) Unwrap() error { return ErrChunkingVersionMismatch }

// CheckChunkingVersion reports whether storage can be updated in place by a binary
// chunking with version current. It returns nil when the recorded version matches,
// or when the index is empty and records nothing; a *ChunkingVersionError when the
// index holds chunks of another version (an index with chunks and no version is
// LegacyChunkingVersion); an error wrapping ErrLastIndexUnsupported when the backend
// cannot record a version, which is unknown, not a match; and the read error when
// the record or the index contents cannot be read. It writes nothing.
func CheckChunkingVersion(ctx context.Context, storage Storage, current int) error {
	_, err := readCompatibleLastIndex(ctx, storage, current)
	return err
}

// readCompatibleLastIndex is CheckChunkingVersion returning the record it read, nil
// when storage records none. Errors are CheckChunkingVersion's.
func readCompatibleLastIndex(ctx context.Context, storage Storage, current int) (*LastIndex, error) {
	last, err := storage.GetLastIndex(ctx)
	if errors.Is(err, ErrLastIndexUnsupported) {
		return nil, fmt.Errorf("the index's chunking version is unknown, so updating it in place "+
			"could mix old and new chunks, and nothing was written. "+
			"Rebuild it with: llm-semantic index --force: %w", err)
	}
	if err != nil {
		return nil, fmt.Errorf("failed to read the index's chunking version: %w", err)
	}
	if err := compareChunkingVersion(ctx, storage, last, current); err != nil {
		return nil, err
	}
	return last, nil
}

// compareChunkingVersion is CheckChunkingVersion for a record already read: nil
// last means storage records none. Errors are CheckChunkingVersion's.
func compareChunkingVersion(ctx context.Context, storage Storage, last *LastIndex, current int) error {
	if last == nil {
		if current == LegacyChunkingVersion {
			// Empty or legacy, the index matches: no need to read its contents.
			return nil
		}
		empty, err := indexIsEmpty(ctx, storage)
		if err != nil {
			return fmt.Errorf("failed to read the index's chunking version: %w", err)
		}
		if empty {
			return nil
		}
		last = &LastIndex{}
	}
	recorded, legacy := last.ChunkingVersion, false
	if recorded == 0 {
		recorded, legacy = LegacyChunkingVersion, true
	}
	if recorded == current {
		return nil
	}
	return &ChunkingVersionError{
		Recorded:       recorded,
		Current:        current,
		Legacy:         legacy,
		RecordedParser: last.ParserVersion,
		CurrentParser:  GotreesitterVersion,
	}
}

// indexIsEmpty reports whether storage holds no file hash and no chunk. Both are
// checked because a run that stopped between storing a file's chunks and its hash
// leaves chunks with no hash.
func indexIsEmpty(ctx context.Context, storage Storage) (bool, error) {
	files, err := storage.ListIndexedFiles(ctx)
	if err != nil {
		return false, err
	}
	if len(files) > 0 {
		return false, nil
	}
	stats, err := storage.Stats(ctx)
	if err != nil {
		return false, err
	}
	return stats.ChunksTotal == 0, nil
}

// FallbackStore is implemented by backends that keep, with each file's hash, why
// the file was chunked as text windows. A resumed index skips an unchanged file,
// so without the record it could not report that file again, and index-status
// could not show it at all.
type FallbackStore interface {
	// SetFileHashWithFallback stores a file's hash and fallback reason together.
	// FallbackNone records that the file did not fall back; so does SetFileHash.
	SetFileHashWithFallback(ctx context.Context, filePath, hash string, reason FallbackReason) error

	// ListFallbackFiles returns each indexed file that fell back, with why.
	ListFallbackFiles(ctx context.Context) (map[string]FallbackReason, error)

	// GetFallbackReason returns why one file fell back, or FallbackNone when it
	// did not or is not indexed. It reads that file's record alone, so a caller
	// asking about one file does not pay for listing the index.
	GetFallbackReason(ctx context.Context, filePath string) (FallbackReason, error)
}

// ChunkWithEmbedding pairs a chunk with its embedding for batch operations
type ChunkWithEmbedding struct {
	Chunk     Chunk
	Embedding []float32
}

// LexicalSearcher is an optional interface for storage backends that support
// full-text search. Backends implementing this interface can be used with
// hybrid search (dense + lexical fusion).
type LexicalSearcher interface {
	// LexicalSearch performs full-text search using FTS5.
	// Returns results ranked by BM25 relevance score.
	LexicalSearch(ctx context.Context, query string, opts LexicalSearchOptions) ([]SearchResult, error)
}

// LexicalSearchOptions configures lexical search parameters.
// This is defined here to avoid circular imports with fts_sqlite.go.
type LexicalSearchOptions struct {
	TopK       int     // Maximum results to return (0 = unlimited/all results, default: 10)
	Type       string  // Filter by chunk type
	PathFilter string  // Filter by file path prefix
	Threshold  float64 // Minimum BM25 score (more negative = more relevant)
}

// MemoryLexicalSearcher is an optional interface for storage backends that support
// full-text search of memory entries.
type MemoryLexicalSearcher interface {
	// LexicalSearchMemory performs full-text search on memory question and answer fields.
	// Returns results ranked by BM25 relevance score.
	LexicalSearchMemory(ctx context.Context, query string, opts MemoryLexicalSearchOptions) ([]MemorySearchResult, error)
}

// MemoryLexicalSearchOptions configures lexical memory search parameters.
type MemoryLexicalSearchOptions struct {
	TopK   int          // Maximum results to return (default: 10)
	Tags   []string     // Filter by tags (any match)
	Source string       // Filter by source
	Status MemoryStatus // Filter by status
}

// Storage defines the interface for persisting and querying chunks with embeddings
type Storage interface {
	// Create stores a new chunk with its embedding
	Create(ctx context.Context, chunk Chunk, embedding []float32) error

	// CreateBatch stores multiple chunks with their embeddings in a single operation
	// This is more efficient than multiple Create calls, especially for network-based storage
	CreateBatch(ctx context.Context, chunks []ChunkWithEmbedding) error

	// Read retrieves a chunk by its ID
	Read(ctx context.Context, id string) (*Chunk, error)

	// Update replaces an existing chunk and its embedding
	Update(ctx context.Context, chunk Chunk, embedding []float32) error

	// Delete removes a chunk by its ID
	Delete(ctx context.Context, id string) error

	// DeleteByFilePath removes all chunks for a given file path, and the
	// file's hash record (with its fallback reason) with them, so a deleted
	// file is no longer reported as indexed.
	DeleteByFilePath(ctx context.Context, filePath string) (int, error)

	// DeleteByDomain removes all chunks for a given domain (e.g., "code", "docs", "memory")
	// Returns the number of chunks deleted
	DeleteByDomain(ctx context.Context, domain string) (int, error)

	// List retrieves chunks based on filter options
	List(ctx context.Context, opts ListOptions) ([]Chunk, error)

	// Search finds chunks similar to the query embedding
	Search(ctx context.Context, queryEmbedding []float32, opts SearchOptions) ([]SearchResult, error)

	// Stats returns statistics about the stored index
	Stats(ctx context.Context) (*IndexStats, error)

	// Clear removes all chunks from storage (for force re-index)
	Clear(ctx context.Context) error

	// ListIndexedFiles returns the set of file paths that have been indexed.
	// This is a lightweight operation that does not fetch chunk content or embeddings.
	ListIndexedFiles(ctx context.Context) (map[string]bool, error)

	// GetFileHash retrieves the stored content hash for a file path
	// Returns empty string if file is not indexed
	GetFileHash(ctx context.Context, filePath string) (string, error)

	// SetFileHash stores the content hash for a file path
	SetFileHash(ctx context.Context, filePath string, hash string) error

	// GetChunksByFilePath returns lightweight chunk summaries for a given file path.
	// Used for diff-based re-indexing to compare old vs new chunks.
	GetChunksByFilePath(ctx context.Context, filePath string) ([]ChunkSummary, error)

	// ReadEmbeddings retrieves embeddings for the given chunk IDs.
	// Returns a map of chunk ID → embedding. Missing IDs are silently skipped.
	ReadEmbeddings(ctx context.Context, ids []string) (map[string][]float32, error)

	// Close releases any resources held by the storage
	Close() error

	// ===== Memory Entry Methods =====

	// StoreMemory stores a memory entry with its embedding
	StoreMemory(ctx context.Context, entry MemoryEntry, embedding []float32) error

	// StoreMemoryBatch stores multiple memory entries with their embeddings in a single operation
	StoreMemoryBatch(ctx context.Context, entries []MemoryWithEmbedding) error

	// SearchMemory finds memory entries similar to the query embedding
	SearchMemory(ctx context.Context, queryEmbedding []float32, opts MemorySearchOptions) ([]MemorySearchResult, error)

	// GetMemory retrieves a memory entry by ID
	GetMemory(ctx context.Context, id string) (*MemoryEntry, error)

	// DeleteMemory removes a memory entry by ID
	DeleteMemory(ctx context.Context, id string) error

	// ListMemory retrieves memory entries based on filter options
	ListMemory(ctx context.Context, opts MemoryListOptions) ([]MemoryEntry, error)

	// ===== Calibration Metadata Methods =====

	// GetCalibrationMetadata retrieves stored calibration data.
	// Returns (nil, nil) if no calibration has been performed yet.
	// Returns (nil, error) on storage errors.
	GetCalibrationMetadata(ctx context.Context) (*CalibrationMetadata, error)

	// SetCalibrationMetadata stores calibration data.
	// Overwrites any existing calibration data.
	SetCalibrationMetadata(ctx context.Context, meta *CalibrationMetadata) error

	// ===== Last Index Methods =====

	// GetLastIndex retrieves the record of the last index.
	// Returns (nil, nil) if none has been recorded yet.
	// Returns ErrLastIndexUnsupported if the backend cannot record one.
	GetLastIndex(ctx context.Context) (*LastIndex, error)

	// SetLastIndex stores the record of the last index, replacing any previous one.
	// Returns ErrLastIndexUnsupported if the backend cannot record one.
	SetLastIndex(ctx context.Context, li LastIndex) error
}

// MemoryStatsTracker is an optional interface for tracking memory retrieval statistics.
// Storage implementations that support memory stats should implement this interface.
type MemoryStatsTracker interface {
	// TrackMemoryRetrieval records a single memory retrieval event.
	TrackMemoryRetrieval(ctx context.Context, memoryID string, query string, score float32) error

	// TrackMemoryRetrievalBatch records multiple memory retrieval events in a single transaction.
	TrackMemoryRetrievalBatch(ctx context.Context, retrievals []MemoryRetrieval, query string) error

	// GetMemoryStats returns stats for a specific memory entry.
	GetMemoryStats(ctx context.Context, memoryID string) (*RetrievalStats, error)

	// GetAllMemoryStats returns stats for all tracked memories.
	GetAllMemoryStats(ctx context.Context) ([]RetrievalStats, error)

	// GetMemoryRetrievalHistory returns recent retrieval log entries for a memory.
	GetMemoryRetrievalHistory(ctx context.Context, memoryID string, limit int) ([]RetrievalLogEntry, error)

	// PruneMemoryRetrievalLog removes retrieval log entries older than the specified duration.
	PruneMemoryRetrievalLog(ctx context.Context, olderThanDays int) (int64, error)

	// UpdateMemoryStatsStatus updates the status of a memory entry.
	UpdateMemoryStatsStatus(ctx context.Context, memoryID string, status string) error
}
