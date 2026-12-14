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
	return &storageFaultRows{}, nil
}

type storageFaultRows struct {
	done bool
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
	dest[0] = int64(0)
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
