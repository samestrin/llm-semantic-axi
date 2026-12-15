package semantic

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

func TestSQLiteStorage(t *testing.T) {
	StorageTestSuite(t, func() (Storage, func()) {
		storage, err := NewSQLiteStorage(":memory:", 4)
		if err != nil {
			t.Fatalf("Failed to create SQLite storage: %v", err)
		}
		return storage, func() {
			if err := storage.Close(); err != nil {
				t.Errorf("close storage: %v", err)
			}
		}
	})
}

func TestSQLiteStorageMemory(t *testing.T) {
	MemoryStorageTestSuite(t, func() (Storage, func()) {
		storage, err := NewSQLiteStorage(":memory:", 4)
		if err != nil {
			t.Fatalf("Failed to create SQLite storage: %v", err)
		}
		return storage, func() {
			if err := storage.Close(); err != nil {
				t.Errorf("close storage: %v", err)
			}
		}
	})
}

func TestSQLiteStorage_Close(t *testing.T) {
	storage, err := NewSQLiteStorage(":memory:", 4)
	if err != nil {
		t.Fatalf("Failed to create SQLite storage: %v", err)
	}

	// Close should not error
	if err := storage.Close(); err != nil {
		t.Errorf("Close() error = %v", err)
	}

	// Second close should not error
	if err := storage.Close(); err != nil {
		t.Errorf("Second Close() error = %v", err)
	}
}

// TestSQLiteStorage_LastIndexDatabaseErrors defends the last-index read and write
// against reporting a clean "nothing recorded" or a clean write when the database
// handle itself is gone: the caller must see that the operation failed, and it must
// not be ErrStorageClosed, which would mean the closed flag caught it first.
//
// Closing storage.db directly leaves the closed flag false, so these calls reach the
// database instead of the guard.
func TestSQLiteStorage_LastIndexDatabaseErrors(t *testing.T) {
	storage := newFileStorage(t)
	ctx := context.Background()

	if err := storage.db.Close(); err != nil {
		t.Fatalf("failed to close underlying database: %v", err)
	}

	if _, err := storage.GetLastIndex(ctx); err == nil {
		t.Error("GetLastIndex() with a closed database error = nil, want the database error")
	} else {
		if errors.Is(err, ErrStorageClosed) {
			t.Errorf("GetLastIndex() with a closed database error = %v, want a database error, not ErrStorageClosed", err)
		}
		if !strings.Contains(err.Error(), "failed to get last index") {
			t.Errorf("GetLastIndex() with a closed database error = %v, want it wrapped as failed to get last index", err)
		}
	}

	if err := storage.SetLastIndex(ctx, LastIndex{Commit: "aaaa"}); err == nil {
		t.Error("SetLastIndex() with a closed database error = nil, want the database error")
	} else {
		if errors.Is(err, ErrStorageClosed) {
			t.Errorf("SetLastIndex() with a closed database error = %v, want a database error, not ErrStorageClosed", err)
		}
		if !strings.Contains(err.Error(), "failed to set last index") {
			t.Errorf("SetLastIndex() with a closed database error = %v, want it wrapped as failed to set last index", err)
		}
	}

	// Clear fails at its first delete on a closed handle; the index_metadata delete's
	// own error return is covered by the next test, which cannot rely on closing the
	// handle because that fails earlier.
	if err := storage.Clear(ctx); err == nil {
		t.Error("Clear() with a closed database error = nil, want the database error")
	} else if errors.Is(err, ErrStorageClosed) {
		t.Errorf("Clear() with a closed database error = %v, want a database error, not ErrStorageClosed", err)
	}
}

// TestSQLiteStorage_ClearIndexMetadataDeleteFailure defends the Clear step that drops
// the recorded last index: when that DELETE fails, Clear must report it instead of
// carrying on as if the index had been cleared.
//
// Dropping the table rather than closing the whole handle is what reaches this branch:
// a closed handle fails at the earlier DELETE FROM chunks. The chunk is planted so the
// test also proves that earlier delete ran before the metadata delete failed.
func TestSQLiteStorage_ClearIndexMetadataDeleteFailure(t *testing.T) {
	storage := newFileStorage(t)
	ctx := context.Background()

	chunk := Chunk{ID: "chunk-1", FilePath: "one.go", Type: ChunkFunction, Name: "One", Content: "func One() {}", StartLine: 1, EndLine: 1, Language: "go"}
	if err := storage.Create(ctx, chunk, []float32{0.1, 0.2, 0.3, 0.4}); err != nil {
		t.Fatalf("Create() error = %v", err)
	}
	if err := storage.SetLastIndex(ctx, LastIndex{Commit: "aaaa"}); err != nil {
		t.Fatalf("SetLastIndex() error = %v", err)
	}
	if _, err := storage.db.ExecContext(ctx, `DROP TABLE index_metadata`); err != nil {
		t.Fatalf("failed to drop index_metadata: %v", err)
	}

	err := storage.Clear(ctx)
	if err == nil {
		t.Error("Clear() error = nil, want the failed index_metadata delete")
	} else {
		if errors.Is(err, ErrStorageClosed) {
			t.Errorf("Clear() error = %v, want a database error, not ErrStorageClosed", err)
		}
		if !strings.Contains(err.Error(), "index_metadata") {
			t.Errorf("Clear() error = %v, want the failed DELETE FROM index_metadata", err)
		}
	}

	if _, err := storage.Read(ctx, chunk.ID); !errors.Is(err, ErrNotFound) {
		t.Errorf("Read(%q) after the failed Clear() error = %v, want ErrNotFound: Clear must delete the chunk before failing on the metadata", chunk.ID, err)
	}
}

func TestCosineSimilarity(t *testing.T) {
	tests := []struct {
		name string
		a    []float32
		b    []float32
		want float32
	}{
		{
			name: "identical vectors",
			a:    []float32{1, 0, 0, 0},
			b:    []float32{1, 0, 0, 0},
			want: 1.0,
		},
		{
			name: "orthogonal vectors",
			a:    []float32{1, 0, 0, 0},
			b:    []float32{0, 1, 0, 0},
			want: 0.0,
		},
		{
			name: "opposite vectors",
			a:    []float32{1, 0, 0, 0},
			b:    []float32{-1, 0, 0, 0},
			want: -1.0,
		},
		{
			name: "similar vectors",
			a:    []float32{0.9, 0.1, 0, 0},
			b:    []float32{0.8, 0.2, 0, 0},
			want: 0.98, // approximately
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := cosineSimilarity(tt.a, tt.b)
			// Allow small floating point differences
			diff := got - tt.want
			if diff < -0.05 || diff > 0.05 {
				t.Errorf("cosineSimilarity() = %v, want %v (±0.05)", got, tt.want)
			}
		})
	}
}

func TestEncodeDecodeEmbedding(t *testing.T) {
	original := []float32{0.1, 0.2, 0.3, 0.4, 0.5}

	encoded, err := encodeEmbedding(original)
	if err != nil {
		t.Fatalf("encodeEmbedding() error = %v", err)
	}

	decoded, err := decodeEmbedding(encoded)
	if err != nil {
		t.Fatalf("decodeEmbedding() error = %v", err)
	}

	if len(decoded) != len(original) {
		t.Fatalf("decoded length = %d, want %d", len(decoded), len(original))
	}

	for i := range original {
		if decoded[i] != original[i] {
			t.Errorf("decoded[%d] = %v, want %v", i, decoded[i], original[i])
		}
	}
}

func TestSQLiteStorage_CalibrationMetadata_Empty(t *testing.T) {
	storage, err := NewSQLiteStorage(":memory:", 4)
	if err != nil {
		t.Fatalf("Failed to create storage: %v", err)
	}
	defer func() {
		if err := storage.Close(); err != nil {
			t.Errorf("close storage: %v", err)
		}
	}()

	ctx := t.Context()

	// Get on fresh database should return nil, nil
	meta, err := storage.GetCalibrationMetadata(ctx)
	if err != nil {
		t.Fatalf("GetCalibrationMetadata() error = %v", err)
	}
	if meta != nil {
		t.Errorf("GetCalibrationMetadata() = %v, want nil", meta)
	}
}

func TestSQLiteStorage_CalibrationMetadata_RoundTrip(t *testing.T) {
	storage, err := NewSQLiteStorage(":memory:", 4)
	if err != nil {
		t.Fatalf("Failed to create storage: %v", err)
	}
	defer func() {
		if err := storage.Close(); err != nil {
			t.Errorf("close storage: %v", err)
		}
	}()

	ctx := t.Context()

	// Create test metadata
	original := &CalibrationMetadata{
		EmbeddingModel:    "test-model",
		PerfectMatchScore: 0.95,
		BaselineScore:     0.20,
		ScoreRange:        0.75,
		HighThreshold:     0.725,
		MediumThreshold:   0.50,
		LowThreshold:      0.3125,
	}

	// Set
	err = storage.SetCalibrationMetadata(ctx, original)
	if err != nil {
		t.Fatalf("SetCalibrationMetadata() error = %v", err)
	}

	// Get
	retrieved, err := storage.GetCalibrationMetadata(ctx)
	if err != nil {
		t.Fatalf("GetCalibrationMetadata() error = %v", err)
	}
	if retrieved == nil {
		t.Fatal("GetCalibrationMetadata() returned nil")
	}

	// Verify fields
	if retrieved.EmbeddingModel != original.EmbeddingModel {
		t.Errorf("EmbeddingModel = %v, want %v", retrieved.EmbeddingModel, original.EmbeddingModel)
	}
	if retrieved.PerfectMatchScore != original.PerfectMatchScore {
		t.Errorf("PerfectMatchScore = %v, want %v", retrieved.PerfectMatchScore, original.PerfectMatchScore)
	}
	if retrieved.BaselineScore != original.BaselineScore {
		t.Errorf("BaselineScore = %v, want %v", retrieved.BaselineScore, original.BaselineScore)
	}
	if retrieved.HighThreshold != original.HighThreshold {
		t.Errorf("HighThreshold = %v, want %v", retrieved.HighThreshold, original.HighThreshold)
	}
	if retrieved.MediumThreshold != original.MediumThreshold {
		t.Errorf("MediumThreshold = %v, want %v", retrieved.MediumThreshold, original.MediumThreshold)
	}
	if retrieved.LowThreshold != original.LowThreshold {
		t.Errorf("LowThreshold = %v, want %v", retrieved.LowThreshold, original.LowThreshold)
	}
}

func TestSQLiteStorage_CalibrationMetadata_Overwrite(t *testing.T) {
	storage, err := NewSQLiteStorage(":memory:", 4)
	if err != nil {
		t.Fatalf("Failed to create storage: %v", err)
	}
	defer func() {
		if err := storage.Close(); err != nil {
			t.Errorf("close storage: %v", err)
		}
	}()

	ctx := t.Context()

	// Set initial
	initial := &CalibrationMetadata{
		EmbeddingModel:    "model-v1",
		PerfectMatchScore: 0.80,
		BaselineScore:     0.10,
	}
	err = storage.SetCalibrationMetadata(ctx, initial)
	if err != nil {
		t.Fatalf("SetCalibrationMetadata() error = %v", err)
	}

	// Set updated
	updated := &CalibrationMetadata{
		EmbeddingModel:    "model-v2",
		PerfectMatchScore: 0.95,
		BaselineScore:     0.15,
	}
	err = storage.SetCalibrationMetadata(ctx, updated)
	if err != nil {
		t.Fatalf("SetCalibrationMetadata() error = %v", err)
	}

	// Get should return updated
	retrieved, err := storage.GetCalibrationMetadata(ctx)
	if err != nil {
		t.Fatalf("GetCalibrationMetadata() error = %v", err)
	}

	if retrieved.EmbeddingModel != "model-v2" {
		t.Errorf("EmbeddingModel = %v, want model-v2", retrieved.EmbeddingModel)
	}
	if retrieved.PerfectMatchScore != 0.95 {
		t.Errorf("PerfectMatchScore = %v, want 0.95", retrieved.PerfectMatchScore)
	}
}

// TestSQLiteStorage_ConcurrentReads verifies thread-safe concurrent reads
func TestSQLiteStorage_ConcurrentReads(t *testing.T) {
	// Use temp file database for reliable concurrent access testing
	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "concurrent_reads_test.db")

	storage, err := NewSQLiteStorage(dbPath, 4)
	if err != nil {
		t.Fatalf("Failed to create storage: %v", err)
	}
	defer func() {
		if err := storage.Close(); err != nil {
			t.Errorf("close storage: %v", err)
		}
	}()

	ctx := context.Background()

	// Create test data
	chunk := Chunk{
		ID:      "test-1",
		Content: "test content",
		Name:    "test.go:TestFunc",
		Type:    ChunkFunction,
	}
	embedding := []float32{0.1, 0.2, 0.3, 0.4}
	if err := storage.Create(ctx, chunk, embedding); err != nil {
		t.Fatalf("Create() error = %v", err)
	}

	// Concurrent reads should not panic or error
	const goroutines = 5
	const iterations = 20

	var wg sync.WaitGroup
	errChan := make(chan error, goroutines*iterations*3)

	for i := 0; i < goroutines; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < iterations; j++ {
				_, err := storage.Read(ctx, "test-1")
				if err != nil {
					errChan <- err
				}

				_, err = storage.List(ctx, ListOptions{Limit: 10})
				if err != nil {
					errChan <- err
				}

				_, err = storage.Search(ctx, embedding, SearchOptions{TopK: 5})
				if err != nil {
					errChan <- err
				}
			}
		}()
	}

	wg.Wait()
	close(errChan)

	for err := range errChan {
		t.Errorf("Concurrent read error: %v", err)
	}
}

// TestSQLiteStorage_ConcurrentWrites verifies thread-safe concurrent writes
func TestSQLiteStorage_ConcurrentWrites(t *testing.T) {
	// Use temp file database for reliable concurrent access testing
	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "concurrent_writes_test.db")

	storage, err := NewSQLiteStorage(dbPath, 4)
	if err != nil {
		t.Fatalf("Failed to create storage: %v", err)
	}
	defer func() {
		if err := storage.Close(); err != nil {
			t.Errorf("close storage: %v", err)
		}
	}()

	ctx := context.Background()

	const goroutines = 3
	const iterations = 10

	var wg sync.WaitGroup
	errChan := make(chan error, goroutines*iterations)

	for i := 0; i < goroutines; i++ {
		wg.Add(1)
		go func(workerID int) {
			defer wg.Done()
			for j := 0; j < iterations; j++ {
				chunk := Chunk{
					ID:      idForWorker(workerID, j),
					Content: "test content",
					Name:    "test.go:TestFunc",
					Type:    ChunkFunction,
				}
				embedding := []float32{0.1, 0.2, 0.3, 0.4}
				if err := storage.Create(ctx, chunk, embedding); err != nil {
					errChan <- err
				}
			}
		}(i)
	}

	wg.Wait()
	close(errChan)

	for err := range errChan {
		t.Errorf("Concurrent write error: %v", err)
	}

	// Verify all chunks were created
	stats, err := storage.Stats(ctx)
	if err != nil {
		t.Fatalf("Stats() error = %v", err)
	}
	expected := goroutines * iterations
	if stats.ChunksTotal != expected {
		t.Errorf("ChunksTotal = %d, want %d", stats.ChunksTotal, expected)
	}
}

// TestSQLiteStorage_ConcurrentReadWrite verifies thread-safe mixed reads and writes
func TestSQLiteStorage_ConcurrentReadWrite(t *testing.T) {
	// Use temp file database for reliable concurrent access testing
	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "concurrent_readwrite_test.db")

	storage, err := NewSQLiteStorage(dbPath, 4)
	if err != nil {
		t.Fatalf("Failed to create storage: %v", err)
	}
	defer func() {
		if err := storage.Close(); err != nil {
			t.Errorf("close storage: %v", err)
		}
	}()

	ctx := context.Background()

	// Pre-populate with some data
	for i := 0; i < 5; i++ {
		chunk := Chunk{
			ID:      idForWorker(0, i),
			Content: "initial content",
			Name:    "test.go:TestFunc",
			Type:    ChunkFunction,
		}
		embedding := []float32{0.1, 0.2, 0.3, 0.4}
		if err := storage.Create(ctx, chunk, embedding); err != nil {
			t.Fatalf("Create() error = %v", err)
		}
	}

	const goroutines = 4
	const iterations = 10

	var wg sync.WaitGroup
	errChan := make(chan error, goroutines*iterations*3)

	// Writers
	for i := 0; i < goroutines/2; i++ {
		wg.Add(1)
		go func(workerID int) {
			defer wg.Done()
			for j := 0; j < iterations; j++ {
				chunk := Chunk{
					ID:      idForWorker(workerID+100, j),
					Content: "new content",
					Name:    "new.go:NewFunc",
					Type:    ChunkFunction,
				}
				embedding := []float32{0.5, 0.6, 0.7, 0.8}
				if err := storage.Create(ctx, chunk, embedding); err != nil {
					errChan <- err
				}
			}
		}(i)
	}

	// Readers
	for i := 0; i < goroutines/2; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			embedding := []float32{0.1, 0.2, 0.3, 0.4}
			for j := 0; j < iterations; j++ {
				_, err := storage.List(ctx, ListOptions{Limit: 10})
				if err != nil {
					errChan <- err
				}

				_, err = storage.Search(ctx, embedding, SearchOptions{TopK: 5})
				if err != nil {
					errChan <- err
				}

				_, err = storage.Stats(ctx)
				if err != nil {
					errChan <- err
				}
			}
		}()
	}

	wg.Wait()
	close(errChan)

	for err := range errChan {
		t.Errorf("Concurrent read/write error: %v", err)
	}
}

// idForWorker generates a unique ID for a worker and iteration
func idForWorker(workerID, iteration int) string {
	return fmt.Sprintf("worker-%d-%d", workerID, iteration)
}

// ===== Memory Stats Tracking Tests =====

func TestSQLiteStorage_TrackMemoryRetrieval(t *testing.T) {
	storage, err := NewSQLiteStorage(":memory:", 4)
	if err != nil {
		t.Fatalf("Failed to create SQLite storage: %v", err)
	}
	defer func() {
		if err := storage.Close(); err != nil {
			t.Errorf("close storage: %v", err)
		}
	}()

	ctx := context.Background()

	// Track a retrieval
	err = storage.TrackMemoryRetrieval(ctx, "mem-001", "test query", 0.95)
	if err != nil {
		t.Fatalf("TrackMemoryRetrieval failed: %v", err)
	}

	// Verify stats were created
	stats, err := storage.GetMemoryStats(ctx, "mem-001")
	if err != nil {
		t.Fatalf("GetMemoryStats failed: %v", err)
	}
	if stats == nil {
		t.Fatal("Expected stats to be non-nil")
	}
	if stats.RetrievalCount != 1 {
		t.Errorf("Expected RetrievalCount=1, got %d", stats.RetrievalCount)
	}
	if stats.Status != "active" {
		t.Errorf("Expected Status='active', got %q", stats.Status)
	}

	// Track another retrieval - count should increment
	err = storage.TrackMemoryRetrieval(ctx, "mem-001", "another query", 0.85)
	if err != nil {
		t.Fatalf("Second TrackMemoryRetrieval failed: %v", err)
	}

	stats, err = storage.GetMemoryStats(ctx, "mem-001")
	if err != nil {
		t.Fatalf("GetMemoryStats failed: %v", err)
	}
	if stats.RetrievalCount != 2 {
		t.Errorf("Expected RetrievalCount=2, got %d", stats.RetrievalCount)
	}
}

func TestSQLiteStorage_TrackMemoryRetrievalBatch(t *testing.T) {
	storage, err := NewSQLiteStorage(":memory:", 4)
	if err != nil {
		t.Fatalf("Failed to create SQLite storage: %v", err)
	}
	defer func() {
		if err := storage.Close(); err != nil {
			t.Errorf("close storage: %v", err)
		}
	}()

	ctx := context.Background()

	// Track a batch of retrievals
	retrievals := []MemoryRetrieval{
		{MemoryID: "mem-001", Score: 0.95},
		{MemoryID: "mem-002", Score: 0.85},
		{MemoryID: "mem-003", Score: 0.75},
	}
	err = storage.TrackMemoryRetrievalBatch(ctx, retrievals, "batch query")
	if err != nil {
		t.Fatalf("TrackMemoryRetrievalBatch failed: %v", err)
	}

	// Verify all stats were created
	allStats, err := storage.GetAllMemoryStats(ctx)
	if err != nil {
		t.Fatalf("GetAllMemoryStats failed: %v", err)
	}
	if len(allStats) != 3 {
		t.Errorf("Expected 3 stats entries, got %d", len(allStats))
	}

	// Verify individual stats
	for _, id := range []string{"mem-001", "mem-002", "mem-003"} {
		stats, err := storage.GetMemoryStats(ctx, id)
		if err != nil {
			t.Fatalf("GetMemoryStats for %s failed: %v", id, err)
		}
		if stats == nil {
			t.Errorf("Expected stats for %s to be non-nil", id)
			continue
		}
		if stats.RetrievalCount != 1 {
			t.Errorf("Expected RetrievalCount=1 for %s, got %d", id, stats.RetrievalCount)
		}
	}
}

func TestSQLiteStorage_GetMemoryRetrievalHistory(t *testing.T) {
	storage, err := NewSQLiteStorage(":memory:", 4)
	if err != nil {
		t.Fatalf("Failed to create SQLite storage: %v", err)
	}
	defer func() {
		if err := storage.Close(); err != nil {
			t.Errorf("close storage: %v", err)
		}
	}()

	ctx := context.Background()

	// Track multiple retrievals for the same memory
	queries := []string{"query1", "query2", "query3"}
	for i, q := range queries {
		err = storage.TrackMemoryRetrieval(ctx, "mem-001", q, float32(0.9-float32(i)*0.1))
		if err != nil {
			t.Fatalf("TrackMemoryRetrieval failed: %v", err)
		}
	}

	// Get history
	history, err := storage.GetMemoryRetrievalHistory(ctx, "mem-001", 10)
	if err != nil {
		t.Fatalf("GetMemoryRetrievalHistory failed: %v", err)
	}
	if len(history) != 3 {
		t.Errorf("Expected 3 history entries, got %d", len(history))
	}

	// Verify all queries are present in history (order may vary due to same-second timestamps)
	queryMap := make(map[string]bool)
	for _, h := range history {
		queryMap[h.Query] = true
	}
	for _, q := range queries {
		if !queryMap[q] {
			t.Errorf("Expected query %q in history", q)
		}
	}
}

func TestSQLiteStorage_UpdateMemoryStatsStatus(t *testing.T) {
	storage, err := NewSQLiteStorage(":memory:", 4)
	if err != nil {
		t.Fatalf("Failed to create SQLite storage: %v", err)
	}
	defer func() {
		if err := storage.Close(); err != nil {
			t.Errorf("close storage: %v", err)
		}
	}()

	ctx := context.Background()

	// Track a retrieval to create the stats entry
	err = storage.TrackMemoryRetrieval(ctx, "mem-001", "test", 0.9)
	if err != nil {
		t.Fatalf("TrackMemoryRetrieval failed: %v", err)
	}

	// Update status
	err = storage.UpdateMemoryStatsStatus(ctx, "mem-001", "archived")
	if err != nil {
		t.Fatalf("UpdateMemoryStatsStatus failed: %v", err)
	}

	// Verify status was updated
	stats, err := storage.GetMemoryStats(ctx, "mem-001")
	if err != nil {
		t.Fatalf("GetMemoryStats failed: %v", err)
	}
	if stats.Status != "archived" {
		t.Errorf("Expected Status='archived', got %q", stats.Status)
	}

	// Retrieval count should be preserved
	if stats.RetrievalCount != 1 {
		t.Errorf("Expected RetrievalCount=1, got %d", stats.RetrievalCount)
	}
}

func TestSQLiteStorage_PruneMemoryRetrievalLog(t *testing.T) {
	storage, err := NewSQLiteStorage(":memory:", 4)
	if err != nil {
		t.Fatalf("Failed to create SQLite storage: %v", err)
	}
	defer func() {
		if err := storage.Close(); err != nil {
			t.Errorf("close storage: %v", err)
		}
	}()

	ctx := context.Background()

	// Track some retrievals
	for i := 0; i < 5; i++ {
		err = storage.TrackMemoryRetrieval(ctx, fmt.Sprintf("mem-%03d", i), "test", 0.9)
		if err != nil {
			t.Fatalf("TrackMemoryRetrieval failed: %v", err)
		}
	}

	// Age two entries well beyond any cutoff used below. Timestamps are stored
	// at one-second resolution, so the test sets them explicitly rather than
	// racing the clock: measuring entries written "now" against a cutoff of
	// "now" turns on whichever side of a second tick each insert happens to
	// land, which made this test fail intermittently.
	_, err = storage.db.ExecContext(ctx, `
		UPDATE retrieval_log
		SET timestamp = datetime('now', '-10 days')
		WHERE memory_id IN ('mem-000', 'mem-001')
	`)
	if err != nil {
		t.Fatalf("Failed to age retrieval log entries: %v", err)
	}

	// A cutoff between the two ages removes only the aged entries.
	deleted, err := storage.PruneMemoryRetrievalLog(ctx, 5)
	if err != nil {
		t.Fatalf("PruneMemoryRetrievalLog failed: %v", err)
	}
	if deleted != 2 {
		t.Errorf("Expected 2 deleted, got %d", deleted)
	}

	// The recent entries survive.
	var remaining int
	if err := storage.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM retrieval_log`).Scan(&remaining); err != nil {
		t.Fatalf("Failed to count retrieval log: %v", err)
	}
	if remaining != 3 {
		t.Errorf("Expected 3 entries remaining, got %d", remaining)
	}

	// A cutoff older than every entry removes nothing.
	deleted, err = storage.PruneMemoryRetrievalLog(ctx, 3650)
	if err != nil {
		t.Fatalf("PruneMemoryRetrievalLog failed: %v", err)
	}
	if deleted != 0 {
		t.Errorf("Expected 0 deleted for a ten-year cutoff, got %d", deleted)
	}
}

func TestSQLiteStorage_MemoryStatsInterface(t *testing.T) {
	storage, err := NewSQLiteStorage(":memory:", 4)
	if err != nil {
		t.Fatalf("Failed to create SQLite storage: %v", err)
	}
	defer func() {
		if err := storage.Close(); err != nil {
			t.Errorf("close storage: %v", err)
		}
	}()

	// Verify SQLiteStorage implements MemoryStatsTracker
	var _ MemoryStatsTracker = storage
}
