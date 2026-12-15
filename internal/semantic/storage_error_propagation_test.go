package semantic

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"io"
	"path/filepath"
	"strings"
	"testing"
)

type storageFaults struct {
	failExec         string
	execErr          error
	failQuery        string
	queryErr         error
	queryValue       int64
	failStmtClose    string
	stmtCloseErr     error
	rollbackErr      error
	databaseCloseErr error
}

type storageFaultDriver struct {
	faults *storageFaults
}

func (d storageFaultDriver) Open(string) (driver.Conn, error) {
	return &storageFaultConn{faults: d.faults}, nil
}

type storageFaultConn struct {
	faults *storageFaults
}

func (c *storageFaultConn) Prepare(query string) (driver.Stmt, error) {
	return &storageFaultStmt{query: query, faults: c.faults}, nil
}

func (c *storageFaultConn) Close() error {
	return c.faults.databaseCloseErr
}

func (c *storageFaultConn) Begin() (driver.Tx, error) {
	return &storageFaultTx{faults: c.faults}, nil
}

type storageFaultStmt struct {
	query  string
	faults *storageFaults
}

func (s *storageFaultStmt) Close() error {
	if s.faults.failStmtClose != "" && strings.Contains(s.query, s.faults.failStmtClose) {
		return s.faults.stmtCloseErr
	}
	return nil
}

func (s *storageFaultStmt) NumInput() int {
	return -1
}

func (s *storageFaultStmt) Exec([]driver.Value) (driver.Result, error) {
	if s.faults.failExec != "" && strings.Contains(s.query, s.faults.failExec) {
		return nil, s.faults.execErr
	}
	return driver.RowsAffected(0), nil
}

func (s *storageFaultStmt) Query([]driver.Value) (driver.Rows, error) {
	if s.faults.failQuery != "" && strings.Contains(s.query, s.faults.failQuery) {
		return nil, s.faults.queryErr
	}
	return &storageFaultRows{value: s.faults.queryValue}, nil
}

type storageFaultRows struct {
	done  bool
	value int64
}

func (r *storageFaultRows) Columns() []string {
	return []string{"count"}
}

func (r *storageFaultRows) Close() error {
	return nil
}

func (r *storageFaultRows) Next(dest []driver.Value) error {
	if r.done {
		return io.EOF
	}
	r.done = true
	dest[0] = r.value
	return nil
}

type storageFaultTx struct {
	faults *storageFaults
}

func (tx *storageFaultTx) Commit() error {
	return nil
}

func (tx *storageFaultTx) Rollback() error {
	return tx.faults.rollbackErr
}

func openStorageFaultDB(faults *storageFaults) *sql.DB {
	return sql.OpenDB(storageFaultConnector{faults: faults})
}

type storageFaultConnector struct {
	faults *storageFaults
}

func (c storageFaultConnector) Connect(context.Context) (driver.Conn, error) {
	return &storageFaultConn{faults: c.faults}, nil
}

func (c storageFaultConnector) Driver() driver.Driver {
	return storageFaultDriver{faults: c.faults}
}

// TestInitFTS5SchemaReportsTestTableCleanupFailure defends schema initialization:
// failing to remove the temporary FTS5 probe table must reach the caller.
func TestInitFTS5SchemaReportsTestTableCleanupFailure(t *testing.T) {
	fault := errors.New("drop failed")
	storage := &SQLiteStorage{db: openStorageFaultDB(&storageFaults{
		failQuery: "pragma_compile_options",
		queryErr:  errors.New("compile options unavailable"),
		failExec:  "DROP TABLE IF EXISTS _fts5_test",
		execErr:   fault,
	})}

	err := storage.initFTS5Schema()
	if !errors.Is(err, fault) {
		t.Fatalf("initFTS5Schema() error = %v, want the dropped-table error", err)
	}
}

// TestRebuildFTSIndexReportsOptimizeFailure defends both rebuild paths: an
// optimizer write failure must not be reported as a successful rebuild.
func TestRebuildFTSIndexReportsOptimizeFailure(t *testing.T) {
	fault := errors.New("optimize failed")
	tests := []struct {
		name     string
		failExec string
		rebuild  func(*SQLiteStorage) error
	}{
		{"chunks", "chunks_fts(chunks_fts)", (*SQLiteStorage).RebuildFTSIndex},
		{"memory", "memory_fts(memory_fts)", (*SQLiteStorage).RebuildMemoryFTSIndex},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			storage := &SQLiteStorage{db: openStorageFaultDB(&storageFaults{
				failExec: tt.failExec,
				execErr:  fault,
			})}
			if err := tt.rebuild(storage); !errors.Is(err, fault) {
				t.Fatalf("rebuild error = %v, want the optimize error", err)
			}
		})
	}
}

// TestLexicalIndexConstructorReportsCloseFailure defends both constructor
// failure exits: cleanup failure is joined to the WAL or schema error.
func TestLexicalIndexConstructorReportsCloseFailure(t *testing.T) {
	closeFault := errors.New("database close failed")
	tests := []struct {
		name     string
		failExec string
	}{
		{"WAL setup", "PRAGMA journal_mode=WAL"},
		{"schema setup", "CREATE TABLE IF NOT EXISTS chunks"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			openDB := func(string, string) (*sql.DB, error) {
				return openStorageFaultDB(&storageFaults{
					failExec:         tt.failExec,
					execErr:          errors.New("setup failed"),
					databaseCloseErr: closeFault,
				}), nil
			}
			_, err := newLexicalIndex(filepath.Join(t.TempDir(), "index.db"), 4, openDB)
			if !errors.Is(err, closeFault) {
				t.Fatalf("newLexicalIndex() error = %v, want the database close error", err)
			}
		})
	}
}

// TestIndexBatchReportsRollbackFailure defends atomic batch indexing: when an
// insert fails and its rollback also fails, the caller sees both failures.
func TestIndexBatchReportsRollbackFailure(t *testing.T) {
	rollbackFault := errors.New("rollback failed")
	idx := &LexicalIndex{db: openStorageFaultDB(&storageFaults{
		failExec:    "INSERT OR REPLACE INTO chunks",
		execErr:     errors.New("insert failed"),
		rollbackErr: rollbackFault,
	})}

	err := idx.IndexBatch(context.Background(), []Chunk{{ID: "chunk-1", Type: ChunkFunction}})
	if !errors.Is(err, rollbackFault) {
		t.Fatalf("IndexBatch() error = %v, want the rollback error", err)
	}
}

// TestIndexBatchReportsStatementCloseFailure defends statement cleanup on the
// batch write path: a successful commit must not hide a failed statement close.
func TestIndexBatchReportsStatementCloseFailure(t *testing.T) {
	closeFault := errors.New("statement close failed")
	idx := &LexicalIndex{db: openStorageFaultDB(&storageFaults{
		failStmtClose: "INSERT OR REPLACE INTO chunks",
		stmtCloseErr:  closeFault,
	})}

	err := idx.IndexBatch(context.Background(), []Chunk{{ID: "chunk-1", Type: ChunkFunction}})
	if !errors.Is(err, closeFault) {
		t.Fatalf("IndexBatch() error = %v, want the statement close error", err)
	}
}

// TestTrackRetrievalReportsRollbackFailure defends both stats transactions: a
// rollback failure after a write error must reach the tracking caller.
func TestTrackRetrievalReportsRollbackFailure(t *testing.T) {
	rollbackFault := errors.New("rollback failed")
	tests := []struct {
		name  string
		track func(*LexicalIndex) error
	}{
		{"single", func(idx *LexicalIndex) error {
			return idx.TrackRetrieval("mem-1", "query", 0.5)
		}},
		{"batch", func(idx *LexicalIndex) error {
			return idx.TrackRetrievalBatch([]struct {
				MemoryID string
				Score    float32
			}{{MemoryID: "mem-1", Score: 0.5}}, "query")
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			idx := &LexicalIndex{db: openStorageFaultDB(&storageFaults{
				failExec:    "INSERT INTO memory_stats",
				execErr:     errors.New("stats write failed"),
				rollbackErr: rollbackFault,
			})}
			if err := tt.track(idx); !errors.Is(err, rollbackFault) {
				t.Fatalf("tracking error = %v, want the rollback error", err)
			}
		})
	}
}

// TestSQLiteStorageTransactionsReportRollbackFailure defends every sqlite
// transaction whose rollback error was discarded after a failed stored write.
func TestSQLiteStorageTransactionsReportRollbackFailure(t *testing.T) {
	rollbackFault := errors.New("rollback failed")
	tests := []struct {
		name     string
		failExec string
		call     func(*SQLiteStorage, *sql.DB) error
	}{
		{"create batch", "INSERT INTO chunks", func(s *SQLiteStorage, _ *sql.DB) error {
			return s.CreateBatch(context.Background(), []ChunkWithEmbedding{{Chunk: Chunk{ID: "chunk-1", Type: ChunkFunction}, Embedding: []float32{1}}})
		}},
		{"delete file", "DELETE FROM chunks", func(s *SQLiteStorage, _ *sql.DB) error {
			_, err := s.DeleteByFilePath(context.Background(), "file.go")
			return err
		}},
		{"delete domain", "DELETE FROM file_hashes", func(s *SQLiteStorage, _ *sql.DB) error {
			_, err := s.DeleteByDomain(context.Background(), "code")
			return err
		}},
		{"memory batch", "INSERT INTO memory", func(s *SQLiteStorage, _ *sql.DB) error {
			return s.StoreMemoryBatch(context.Background(), []MemoryWithEmbedding{{Entry: MemoryEntry{ID: "mem-1"}, Embedding: []float32{1}}})
		}},
		{"memory retrieval", "INSERT INTO memory_stats", func(s *SQLiteStorage, _ *sql.DB) error {
			return s.TrackMemoryRetrieval(context.Background(), "mem-1", "query", 0.5)
		}},
		{"memory retrieval batch", "INSERT INTO memory_stats", func(s *SQLiteStorage, _ *sql.DB) error {
			return s.TrackMemoryRetrievalBatch(context.Background(), []MemoryRetrieval{{MemoryID: "mem-1", Score: 0.5}}, "query")
		}},
		{"references", "INSERT INTO chunk_refs", func(_ *SQLiteStorage, db *sql.DB) error {
			return storeRefsSQL(context.Background(), db, []ChunkRef{{ChunkID: "chunk-1", RefType: RefCalls, RefName: "target"}})
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			db := openStorageFaultDB(&storageFaults{
				failExec:    tt.failExec,
				execErr:     errors.New("write failed"),
				rollbackErr: rollbackFault,
			})
			if err := tt.call(&SQLiteStorage{db: db}, db); !errors.Is(err, rollbackFault) {
				t.Fatalf("transaction error = %v, want the rollback error", err)
			}
		})
	}
}

// TestSQLiteStorageBatchStatementsReportCloseFailure defends statement cleanup
// after successful stored writes in sqlite and reference batch operations.
func TestSQLiteStorageBatchStatementsReportCloseFailure(t *testing.T) {
	closeFault := errors.New("statement close failed")
	tests := []struct {
		name          string
		failStmtClose string
		call          func(*SQLiteStorage, *sql.DB) error
	}{
		{"create batch", "INSERT INTO chunks", func(s *SQLiteStorage, _ *sql.DB) error {
			return s.CreateBatch(context.Background(), []ChunkWithEmbedding{{Chunk: Chunk{ID: "chunk-1", Type: ChunkFunction}, Embedding: []float32{1}}})
		}},
		{"memory batch", "INSERT INTO memory", func(s *SQLiteStorage, _ *sql.DB) error {
			return s.StoreMemoryBatch(context.Background(), []MemoryWithEmbedding{{Entry: MemoryEntry{ID: "mem-1"}, Embedding: []float32{1}}})
		}},
		{"sqlite retrieval batch", "INSERT INTO memory_stats", func(s *SQLiteStorage, _ *sql.DB) error {
			return s.TrackMemoryRetrievalBatch(context.Background(), []MemoryRetrieval{{MemoryID: "mem-1", Score: 0.5}}, "query")
		}},
		{"lexical retrieval stats", "INSERT INTO memory_stats", func(s *SQLiteStorage, _ *sql.DB) error {
			idx := &LexicalIndex{db: s.db}
			return idx.TrackRetrievalBatch([]struct {
				MemoryID string
				Score    float32
			}{{MemoryID: "mem-1", Score: 0.5}}, "query")
		}},
		{"lexical retrieval log", "INSERT INTO retrieval_log", func(s *SQLiteStorage, _ *sql.DB) error {
			idx := &LexicalIndex{db: s.db}
			return idx.TrackRetrievalBatch([]struct {
				MemoryID string
				Score    float32
			}{{MemoryID: "mem-1", Score: 0.5}}, "query")
		}},
		{"sqlite retrieval log", "INSERT INTO retrieval_log", func(s *SQLiteStorage, _ *sql.DB) error {
			return s.TrackMemoryRetrievalBatch(context.Background(), []MemoryRetrieval{{MemoryID: "mem-1", Score: 0.5}}, "query")
		}},
		{"references", "INSERT INTO chunk_refs", func(_ *SQLiteStorage, db *sql.DB) error {
			return storeRefsSQL(context.Background(), db, []ChunkRef{{ChunkID: "chunk-1", RefType: RefCalls, RefName: "target"}})
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			db := openStorageFaultDB(&storageFaults{
				failStmtClose: tt.failStmtClose,
				stmtCloseErr:  closeFault,
			})
			if err := tt.call(&SQLiteStorage{db: db}, db); !errors.Is(err, closeFault) {
				t.Fatalf("batch error = %v, want the statement close error", err)
			}
		})
	}
}

// TestSQLiteStorageConstructorReportsCloseFailure defends both sqlite
// constructor failure exits: cleanup failure is joined to the setup error.
func TestSQLiteStorageConstructorReportsCloseFailure(t *testing.T) {
	closeFault := errors.New("database close failed")
	tests := []struct {
		name     string
		failExec string
	}{
		{"WAL setup", "PRAGMA journal_mode=WAL"},
		{"schema setup", "CREATE TABLE IF NOT EXISTS chunks"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			openDB := func(string, string) (*sql.DB, error) {
				return openStorageFaultDB(&storageFaults{
					failExec:         tt.failExec,
					execErr:          errors.New("setup failed"),
					databaseCloseErr: closeFault,
				}), nil
			}
			_, err := newSQLiteStorage(filepath.Join(t.TempDir(), "index.db"), 4, openDB)
			if !errors.Is(err, closeFault) {
				t.Fatalf("newSQLiteStorage() error = %v, want the database close error", err)
			}
		})
	}
}

// TestQdrantStorageReportsParallelFTSWriteFailure defends Qdrant's mirrored
// writes: a successful remote mutation must not hide a failed local FTS update.
func TestQdrantStorageReportsParallelFTSWriteFailure(t *testing.T) {
	writeFault := errors.New("parallel FTS write failed")
	t.Run("delete file", func(t *testing.T) {
		storage, fake := newFakeQdrantStorage(t, "qdrant_fts_delete_error", 4)
		fake.seedChunkPoints("qdrant_fts_delete_error", 1)
		storage.parallelFTS = &LexicalIndex{db: openStorageFaultDB(&storageFaults{failExec: "DELETE FROM chunks", execErr: writeFault, queryValue: 1})}
		_, err := storage.DeleteByFilePath(context.Background(), "/seed/0.go")
		if !errors.Is(err, writeFault) {
			t.Fatalf("DeleteByFilePath() error = %v, want the parallel FTS error", err)
		}
	})
	t.Run("clear", func(t *testing.T) {
		storage, _ := newFakeQdrantStorage(t, "qdrant_fts_clear_error", 4)
		storage.parallelFTS = &LexicalIndex{db: openStorageFaultDB(&storageFaults{failExec: "DELETE FROM chunks", execErr: writeFault, queryValue: 1})}
		if err := storage.Clear(context.Background()); !errors.Is(err, writeFault) {
			t.Fatalf("Clear() error = %v, want the parallel FTS error", err)
		}
	})
}

// TestQdrantStorageClearReportsCalibrationRestoreFailure defends calibration
// restoration after a clear: a failed metadata upsert must reach the caller.
func TestQdrantStorageClearReportsCalibrationRestoreFailure(t *testing.T) {
	storage, fake := newFakeQdrantStorage(t, "qdrant_calibration_restore_error", 4)
	if err := storage.SetCalibrationMetadata(context.Background(), &CalibrationMetadata{EmbeddingModel: "model"}); err != nil {
		t.Fatalf("SetCalibrationMetadata() error = %v", err)
	}
	fake.setFailureAfter("Upsert", 1, errors.New("calibration restore failed"))
	if err := storage.Clear(context.Background()); err == nil || !strings.Contains(err.Error(), "calibration restore failed") {
		t.Fatalf("Clear() error = %v, want the calibration restore error", err)
	}
}

// TestQdrantStorageCloseReportsParallelFTSFailure defends close aggregation:
// closing the remote client must not discard a parallel index close failure.
func TestQdrantStorageCloseReportsParallelFTSFailure(t *testing.T) {
	closeFault := errors.New("parallel FTS close failed")
	storage, _ := newFakeQdrantStorage(t, "qdrant_fts_close_error", 4)
	storage.parallelFTS = &LexicalIndex{db: openStorageFaultDB(&storageFaults{databaseCloseErr: closeFault})}
	if err := storage.parallelFTS.db.Ping(); err != nil {
		t.Fatalf("failed to open fake database connection: %v", err)
	}
	if err := storage.Close(); !errors.Is(err, closeFault) {
		t.Fatalf("Close() error = %v, want the parallel FTS close error", err)
	}
}
