package semantic

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
)

// RefEdge is a chunk reference paired with the location of the chunk at the far
// end of the edge: the caller for GetCallersByName, the callee for
// GetRefsByName. Sym is that far-end chunk's stable ID. Location fields and Sym
// stay empty when that end is unresolved.
type RefEdge struct {
	ChunkRef
	FilePath  string `json:"file_path,omitempty"`
	Name      string `json:"name,omitempty"`
	Sym       string `json:"sym,omitempty"`
	StartLine int    `json:"start_line,omitempty"`
	EndLine   int    `json:"end_line,omitempty"`
}

// Resolved reports whether this edge points at a known chunk. An unresolved
// edge names a symbol outside the index, such as a standard library call.
func (e RefEdge) Resolved() bool { return e.RefTargetID != "" }

// baseRefName returns the final segment of a possibly-qualified reference:
// "fmt.Println" and "recv.Method" become "Println" and "Method". Chunk names
// are always bare identifiers, so this is the only form that can match one.
func baseRefName(refName string) string {
	if i := strings.LastIndex(refName, "."); i >= 0 {
		return refName[i+1:]
	}
	return refName
}

// chunkRefsTableDDL creates the reference table. Index creation is deliberately
// separate: a database written before ref_base_name existed needs the column
// migration to run before any index can name that column.
const chunkRefsTableDDL = `
CREATE TABLE IF NOT EXISTS chunk_refs (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	chunk_id TEXT NOT NULL,
	ref_type TEXT NOT NULL,
	ref_name TEXT NOT NULL,
	ref_base_name TEXT,
	ref_target_id TEXT,
	receiver TEXT,
	FOREIGN KEY (chunk_id) REFERENCES chunks(id) ON DELETE CASCADE
);`

const chunkRefsIndexDDL = `
CREATE INDEX IF NOT EXISTS idx_chunk_refs_chunk_id ON chunk_refs(chunk_id);
CREATE INDEX IF NOT EXISTS idx_chunk_refs_ref_name ON chunk_refs(ref_name);
CREATE INDEX IF NOT EXISTS idx_chunk_refs_target ON chunk_refs(ref_target_id);
CREATE INDEX IF NOT EXISTS idx_chunk_refs_base_name ON chunk_refs(ref_base_name);
CREATE INDEX IF NOT EXISTS idx_chunks_name ON chunks(name);
`

// initChunkRefsTables creates or upgrades the reference tables. It is safe to
// call on a database created by an older build: the table is left in place and
// only the missing column and indexes are added.
func initChunkRefsTables(db *sql.DB) error {
	if _, err := db.Exec(chunkRefsTableDDL); err != nil {
		return err
	}
	if err := migrateRefBaseNameColumn(db); err != nil {
		return err
	}
	if err := migrateRefReceiverColumn(db); err != nil {
		return err
	}
	_, err := db.Exec(chunkRefsIndexDDL)
	return err
}

// migrateRefBaseNameColumn adds ref_base_name to databases written before the
// column existed, and backfills it so previously stored edges stay resolvable.
func migrateRefBaseNameColumn(db *sql.DB) error {
	var count int
	err := db.QueryRow(`
		SELECT COUNT(*) FROM pragma_table_info('chunk_refs')
		WHERE name = 'ref_base_name'
	`).Scan(&count)
	if err != nil {
		return err
	}
	if count > 0 {
		return nil
	}

	if _, err := db.Exec(`ALTER TABLE chunk_refs ADD COLUMN ref_base_name TEXT`); err != nil {
		return err
	}

	// Backfill legacy rows. Splitting on the first dot is exact for the bare
	// and single-qualifier forms that make up practically all references; a
	// deeper name simply stays unresolved until its chunk is indexed again.
	_, err = db.Exec(`
		UPDATE chunk_refs
		SET ref_base_name = CASE
			WHEN instr(ref_name, '.') > 0 THEN substr(ref_name, instr(ref_name, '.') + 1)
			ELSE ref_name
		END
		WHERE ref_base_name IS NULL
	`)
	return err
}

// migrateRefReceiverColumn adds receiver to databases written before
// calls_by_name existed. Every row already stored is another ref type, which
// has no receiver, so there is nothing to backfill.
func migrateRefReceiverColumn(db *sql.DB) error {
	var count int
	err := db.QueryRow(`
		SELECT COUNT(*) FROM pragma_table_info('chunk_refs')
		WHERE name = 'receiver'
	`).Scan(&count)
	if err != nil || count > 0 {
		return err
	}
	_, err = db.Exec(`ALTER TABLE chunk_refs ADD COLUMN receiver TEXT`)
	return err
}

// storeRefsSQL inserts references in a single transaction, deriving the base
// name each edge will later be resolved on.
func storeRefsSQL(ctx context.Context, db *sql.DB, refs []ChunkRef) (retErr error) {
	if len(refs) == 0 {
		return nil
	}

	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { retErr = joinRollbackError(retErr, tx.Rollback) }()

	stmt, err := tx.PrepareContext(ctx, `
		INSERT INTO chunk_refs (chunk_id, ref_type, ref_name, ref_base_name, ref_target_id, receiver)
		VALUES (?, ?, ?, ?, ?, ?)
	`)
	if err != nil {
		return err
	}
	defer func() {
		retErr = joinStoreCleanupError(retErr, "failed to close reference insert statement", stmt.Close)
	}()

	for _, ref := range refs {
		target := ref.RefTargetID
		if ref.RefType == RefCallsByName {
			target = "" // a name match is never linked, even before a resolve pass runs
		}
		_, err = stmt.ExecContext(ctx, ref.ChunkID, string(ref.RefType), ref.RefName,
			baseRefName(ref.RefName), nullableString(target), nullableString(ref.Receiver))
		if err != nil {
			return err
		}
	}

	if err := stmt.Close(); err != nil {
		return fmt.Errorf("failed to close reference insert statement: %w", err)
	}
	return tx.Commit()
}

const refColumns = `chunk_id, ref_type, ref_name, COALESCE(ref_target_id, ''), COALESCE(receiver, '')`

func queryRefsSQL(ctx context.Context, db *sql.DB, query string, args ...interface{}) ([]ChunkRef, error) {
	rows, err := db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }() // The rows handle is read-only; close errors do not change the query result.

	var refs []ChunkRef
	for rows.Next() {
		var r ChunkRef
		if err := rows.Scan(&r.ChunkID, &r.RefType, &r.RefName, &r.RefTargetID, &r.Receiver); err != nil {
			return nil, err
		}
		refs = append(refs, r)
	}
	return refs, rows.Err()
}

func queryRefEdgesSQL(ctx context.Context, db *sql.DB, query string, args ...interface{}) ([]RefEdge, error) {
	rows, err := db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }() // The rows handle is read-only; close errors do not change the query result.

	var edges []RefEdge
	for rows.Next() {
		var e RefEdge
		if err := rows.Scan(&e.ChunkID, &e.RefType, &e.RefName, &e.RefTargetID,
			&e.FilePath, &e.Name, &e.Sym, &e.StartLine, &e.EndLine); err != nil {
			return nil, err
		}
		edges = append(edges, e)
	}
	return edges, rows.Err()
}

// getRefsSQL returns all references leaving a chunk.
func getRefsSQL(ctx context.Context, db *sql.DB, chunkID string) ([]ChunkRef, error) {
	return queryRefsSQL(ctx, db,
		`SELECT `+refColumns+` FROM chunk_refs WHERE chunk_id = ?`, chunkID)
}

// getCallersSQL returns all references arriving at a chunk.
func getCallersSQL(ctx context.Context, db *sql.DB, chunkID string) ([]ChunkRef, error) {
	return queryRefsSQL(ctx, db,
		`SELECT `+refColumns+` FROM chunk_refs WHERE ref_target_id = ?`, chunkID)
}

// getCallerEdgesSQL returns only resolved calls arriving at exactly this chunk,
// each carrying the location of the caller. Name matches and other edge types
// are excluded even if a legacy row has a target ID.
func getCallerEdgesSQL(ctx context.Context, db *sql.DB, chunkID string) ([]RefEdge, error) {
	return queryRefEdgesSQL(ctx, db, `
		SELECT r.chunk_id, r.ref_type, r.ref_name, COALESCE(r.ref_target_id, ''),
		       COALESCE(c.file_path, ''), COALESCE(c.name, ''), COALESCE(c.sym, ''),
		       COALESCE(c.start_line, 0), COALESCE(c.end_line, 0)
		FROM chunk_refs r
		JOIN chunks c ON c.id = r.chunk_id
		WHERE r.ref_type = '`+string(RefCalls)+`'
		  AND r.ref_target_id = ?
		ORDER BY c.file_path, c.start_line, r.chunk_id, r.id
	`, chunkID)
}

// getChunksBySymSQL returns chunks whose stored stable symbol ID matches
// exactly. The ID is expected to be unique, but returning every match keeps a
// corrupt or legacy index visible to the caller instead of picking one silently.
func getChunksBySymSQL(ctx context.Context, db *sql.DB, sym string) ([]Chunk, error) {
	return getChunksByColumnSQL(ctx, db, "sym", sym)
}

// getChunksByNameSQL returns every chunk with exactly this name.
func getChunksByNameSQL(ctx context.Context, db *sql.DB, name string) ([]Chunk, error) {
	return getChunksByColumnSQL(ctx, db, "name", name)
}

func getChunksByColumnSQL(ctx context.Context, db *sql.DB, column, value string) ([]Chunk, error) {
	if column != "sym" && column != "name" {
		return nil, fmt.Errorf("unsupported chunk lookup column %q", column)
	}
	rows, err := db.QueryContext(ctx, `
		SELECT id, file_path, type, name, COALESCE(sym, ''), signature, content,
		       start_line, end_line, language, COALESCE(domain, 'code')
		FROM chunks
		WHERE `+column+` = ?
		ORDER BY file_path, start_line, id
	`, value)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }() // The rows handle is read-only; close errors do not change the query result.

	var chunks []Chunk
	for rows.Next() {
		var chunk Chunk
		var typeStr string
		if err := rows.Scan(&chunk.ID, &chunk.FilePath, &typeStr, &chunk.Name,
			&chunk.Sym, &chunk.Signature, &chunk.Content, &chunk.StartLine,
			&chunk.EndLine, &chunk.Language, &chunk.Domain); err != nil {
			return nil, err
		}
		chunk.Type, _ = ParseChunkType(typeStr)
		chunks = append(chunks, chunk)
	}
	return chunks, rows.Err()
}

// deleteRefsByChunkSQL removes every reference leaving a chunk.
func deleteRefsByChunkSQL(ctx context.Context, db *sql.DB, chunkID string) error {
	_, err := db.ExecContext(ctx, `DELETE FROM chunk_refs WHERE chunk_id = ?`, chunkID)
	return err
}

// getCallersByNameSQL returns the call edges arriving at any chunk with this
// name, each carrying the location of the chunk the edge starts from.
//
// Only call edges count as callers. A single method call also records a
// uses_type edge under the same name, so without this filter every caller of a
// method would be reported twice.
func getCallersByNameSQL(ctx context.Context, db *sql.DB, name string) ([]RefEdge, error) {
	return queryRefEdgesSQL(ctx, db, `
		SELECT r.chunk_id, r.ref_type, r.ref_name, COALESCE(r.ref_target_id, ''),
		       COALESCE(c.file_path, ''), COALESCE(c.name, ''), COALESCE(c.sym, ''),
		       COALESCE(c.start_line, 0), COALESCE(c.end_line, 0)
		FROM chunk_refs r
		JOIN chunks c ON c.id = r.chunk_id
		WHERE r.ref_type = '`+string(RefCalls)+`'
		  AND r.ref_target_id IN (SELECT id FROM chunks WHERE name = ?)
		ORDER BY c.file_path, c.start_line
	`, name)
}

// getNameMatchesByNameSQL returns the calls_by_name rows naming this method,
// each carrying the location of the chunk the call is made from and the
// receiver as written. No row is linked to a chunk, so none is filtered by one:
// the match is on the method name alone.
func getNameMatchesByNameSQL(ctx context.Context, db *sql.DB, name string) ([]RefEdge, error) {
	rows, err := db.QueryContext(ctx, `
		SELECT r.chunk_id, r.ref_type, r.ref_name, COALESCE(r.receiver, ''),
		       COALESCE(c.file_path, ''), COALESCE(c.name, ''), COALESCE(c.sym, ''),
		       COALESCE(c.start_line, 0), COALESCE(c.end_line, 0)
		FROM chunk_refs r
		JOIN chunks c ON c.id = r.chunk_id
		WHERE r.ref_type = '`+string(RefCallsByName)+`'
		  AND r.ref_name = ?
		ORDER BY c.file_path, c.start_line, r.receiver
	`, name)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }() // The rows handle is read-only; close errors do not change the query result.

	var edges []RefEdge
	for rows.Next() {
		var e RefEdge
		if err := rows.Scan(&e.ChunkID, &e.RefType, &e.RefName, &e.Receiver,
			&e.FilePath, &e.Name, &e.Sym, &e.StartLine, &e.EndLine); err != nil {
			return nil, err
		}
		edges = append(edges, e)
	}
	return edges, rows.Err()
}

// getRefsByNameSQL returns the edges leaving any chunk with this name, each
// carrying the location of the chunk it points at. Unresolved edges are kept
// and carry no location. A calls_by_name row is a name match, not an edge, so
// it is left out: refs stays the resolved and typed-edge view.
func getRefsByNameSQL(ctx context.Context, db *sql.DB, name string) ([]RefEdge, error) {
	return queryRefEdgesSQL(ctx, db, `
		SELECT r.chunk_id, r.ref_type, r.ref_name, COALESCE(r.ref_target_id, ''),
		       COALESCE(t.file_path, ''), COALESCE(t.name, ''), COALESCE(t.sym, ''),
		       COALESCE(t.start_line, 0), COALESCE(t.end_line, 0)
		FROM chunk_refs r
		LEFT JOIN chunks t ON t.id = r.ref_target_id
		WHERE r.chunk_id IN (SELECT id FROM chunks WHERE name = ?)
		  AND r.ref_type <> '`+string(RefCallsByName)+`'
		ORDER BY r.ref_type, r.ref_name
	`, name)
}

// symbolLanguagesSQL returns the languages chunks with this name are indexed
// in, each with whether any edge refs lists (calls_by_name is not one), and
// any call edge, leaves a chunk of that language, and whether every chunk with the name in that language is a file
// chunk, which refTargetEligibleSQL never links to and no chunker records an
// edge from.
//
// Edge support is read from the index rather than from a list of chunkers that
// record edges, so an index built before a language gained edges still reports
// that language as not indexed for edges.
func symbolLanguagesSQL(ctx context.Context, db *sql.DB, name string) ([]SymbolLanguage, error) {
	rows, err := db.QueryContext(ctx, `
		SELECT COALESCE(c.language, ''),
		       EXISTS (SELECT 1 FROM chunk_refs r JOIN chunks e ON e.id = r.chunk_id
		               WHERE r.ref_type <> '`+string(RefCallsByName)+`'
		                 AND COALESCE(e.language, '') = COALESCE(c.language, '')),
		       EXISTS (SELECT 1 FROM chunk_refs r JOIN chunks e ON e.id = r.chunk_id
		               WHERE r.ref_type = '`+string(RefCalls)+`'
		                 AND COALESCE(e.language, '') = COALESCE(c.language, '')),
		       MIN(c.type = '`+ChunkFile.String()+`')
		FROM chunks c
		WHERE c.name = ?
		GROUP BY COALESCE(c.language, '')
		ORDER BY 1
	`, name)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }() // The rows handle is read-only; close errors do not change the query result.

	var langs []SymbolLanguage
	for rows.Next() {
		var l SymbolLanguage
		if err := rows.Scan(&l.Language, &l.HasEdges, &l.HasCallEdges, &l.FileChunksOnly); err != nil {
			return nil, err
		}
		langs = append(langs, l)
	}
	return langs, rows.Err()
}

// refTargetEligibleSQL is the predicate a candidate chunk c must satisfy in
// the global resolution pass to be the target of the reference row chunk_refs.
//
// Today the rule is: the target is in the calling chunk's language family.
// Without it a Python run() links to the only chunk named run in the index, a
// Go one. A chunk's language is its file extension, so the JS/TS extensions
// are folded into one family (languageFamilySQL): a .js file calls into .ts
// and .ts into .tsx all the time. Every other extension is its own family.
//
// A file chunk is never a target: a text window is named after its file, so
// main.py's window named main would otherwise make main() ambiguous beside
// the function main, and a namespace, module or inline mod is not called.
//
// A JS/TS `this.` call also names its class, so its target must be a method
// in the caller's file, inside a class chunk that holds the caller too.
// Without it this.get() links to a lone top-level get, or to another class's
// get, which the call can never reach. The rule is JS/TS only: Go records a
// call on a receiver named this as this.Method, and a Go method is declared
// outside its type, so the class test would drop every such edge.
var refTargetEligibleSQL = `c.type <> 'file' AND ` + languageFamilySQL("c.language") + ` = ` + languageFamilySQL(
	"(SELECT caller.language FROM chunks caller WHERE caller.id = chunk_refs.chunk_id)") + `
	AND (substr(chunk_refs.ref_name, 1, 5) <> 'this.' OR ` + languageFamilySQL("c.language") + ` <> 'js' OR (c.type = 'method' AND EXISTS (
		SELECT 1 FROM chunks caller JOIN chunks cls ON cls.file_path = caller.file_path
		WHERE caller.id = chunk_refs.chunk_id
		  AND cls.type = 'struct'
		  AND c.file_path = caller.file_path
		  AND cls.start_line <= caller.start_line AND caller.end_line <= cls.end_line
		  AND cls.start_line <= c.start_line AND c.end_line <= cls.end_line)))`

// jsTSFamily lists the extensions that resolve edges to one another.
const jsTSFamily = `'js', 'jsx', 'mjs', 'cjs', 'ts', 'tsx', 'mts', 'cts'`

// languageFamilySQL maps a language column expression to its resolution family.
func languageFamilySQL(expr string) string {
	return `(CASE WHEN COALESCE(` + expr + `, '') IN (` + jsTSFamily + `) THEN 'js' ELSE COALESCE(` + expr + `, '') END)`
}

// resolveRefsSQL links stored references to the chunks they name.
//
// Four rules make the result trustworthy. A calls_by_name row is a name match
// through a receiver whose type is unknown, so it is never linked, and a link
// on one, however it got there, is cleared. A reference whose target chunk has
// disappeared is unlinked first, so a rename cannot leave an edge pointing at a
// chunk that no longer exists. An imports edge names a module or package, and
// a module has no chunk, so it never resolves: `import debounce from
// "lodash/debounce"` would otherwise link to any lone local function debounce,
// and Go's `import "net/http"` to a lone func http. One linked by an index
// written before this rule is unlinked too. A reference resolves only among
// chunks of the calling chunk's language family (refTargetEligibleSQL). A
// reference whose name matches more than one chunk is left unresolved, because
// a confidently wrong edge is worse than a missing one. A second pass applies
// only the syntactic scopes in scopedRefResolutionSQL, and only when exactly
// one candidate remains inside that scope.
func resolveRefsSQL(ctx context.Context, db *sql.DB) error {
	_, err := db.ExecContext(ctx, `
		UPDATE chunk_refs
		SET ref_target_id = NULL
		WHERE ref_target_id IS NOT NULL
		  AND (ref_type IN ('`+string(RefImports)+`', '`+string(RefCallsByName)+`')
		       OR NOT EXISTS (SELECT 1 FROM chunks c WHERE c.id = chunk_refs.ref_target_id))
	`)
	if err != nil {
		return err
	}

	_, err = db.ExecContext(ctx, `
		UPDATE chunk_refs
		SET ref_target_id = (
			SELECT CASE WHEN COUNT(*) = 1 THEN MIN(c.id) END
			FROM chunks c
			WHERE c.name = chunk_refs.ref_base_name
			  AND `+refTargetEligibleSQL+`
		)
		WHERE ref_target_id IS NULL
		  AND ref_type NOT IN ('`+string(RefImports)+`', '`+string(RefCallsByName)+`')
	`)
	if err != nil {
		return err
	}

	for _, query := range scopedRefResolutionSQL {
		if _, err := db.ExecContext(ctx, query); err != nil {
			return err
		}
	}
	return nil
}

// scopedRefResolutionSQL resolves only references the global unique-name pass
// left open. Each rule retains the no-guessing rule inside its narrower scope:
// no eligible target or more than one leaves the reference unresolved.
var scopedRefResolutionSQL = []string{
	// A Python bare call names a top-level function or class in its own module,
	// never a nested class or a method of an unrelated class with the same name.
	`UPDATE chunk_refs
	 SET ref_target_id = (
		SELECT CASE WHEN COUNT(*) = 1 THEN MIN(c.id) END
		FROM chunks c
		JOIN chunks caller ON caller.id = chunk_refs.chunk_id
		WHERE c.name = chunk_refs.ref_base_name
		  AND c.file_path = caller.file_path
		  AND c.type IN ('function', 'struct')
		  AND NOT EXISTS (
			SELECT 1 FROM chunks parent
			WHERE parent.file_path = c.file_path
			  AND parent.id <> c.id
			  AND parent.type IN ('struct', 'function', 'method')
			  AND parent.start_line <= c.start_line AND c.end_line <= parent.end_line
		  )
	 )
	 WHERE ref_target_id IS NULL
	   AND ref_type = 'calls'
	   AND instr(ref_name, '.') = 0
	   AND EXISTS (
		SELECT 1 FROM chunks caller
		WHERE caller.id = chunk_refs.chunk_id AND caller.language = 'py'
	   )`,
	// A C# bare method call stays in the caller's innermost type. A method of
	// a nested, sibling or outer type is not a bare-call target, constructors
	// are not methods, and overloads remain unresolved.
	`UPDATE chunk_refs
	 SET ref_target_id = (
		SELECT CASE WHEN COUNT(*) = 1 THEN MIN(c.id) END
		FROM chunks c
		JOIN chunks caller ON caller.id = chunk_refs.chunk_id
		WHERE c.name = chunk_refs.ref_base_name
		  AND c.file_path = caller.file_path
		  AND c.type = 'method'
		  AND EXISTS (
			SELECT 1 FROM chunks cls
			WHERE cls.file_path = caller.file_path
			  AND cls.type IN ('struct', 'interface')
			  AND cls.start_line <= caller.start_line AND caller.end_line <= cls.end_line
			  AND cls.start_line <= c.start_line AND c.end_line <= cls.end_line
			  AND c.name <> cls.name
			  AND NOT EXISTS (
				SELECT 1 FROM chunks nested
				WHERE nested.file_path = cls.file_path
				  AND nested.id <> cls.id
				  AND nested.type IN ('struct', 'interface')
				  AND nested.start_line >= cls.start_line AND nested.end_line <= cls.end_line
				  AND (nested.start_line > cls.start_line OR nested.end_line < cls.end_line)
				  AND nested.start_line <= caller.start_line AND caller.end_line <= nested.end_line
			  )
			  AND NOT EXISTS (
				SELECT 1 FROM chunks nested
				WHERE nested.file_path = cls.file_path
				  AND nested.id <> cls.id
				  AND nested.type IN ('struct', 'interface')
				  AND nested.start_line >= cls.start_line AND nested.end_line <= cls.end_line
				  AND (nested.start_line > cls.start_line OR nested.end_line < cls.end_line)
				  AND nested.start_line <= c.start_line AND c.end_line <= nested.end_line
			  )
		  )
	 )
	 WHERE ref_target_id IS NULL
	   AND ref_type = 'calls'
	   AND instr(ref_name, '.') = 0
	   AND EXISTS (
		SELECT 1 FROM chunks caller
		WHERE caller.id = chunk_refs.chunk_id AND caller.language = 'cs'
	   )`,
	// Rust self.f() names a method in the same impl or trait, not a free fn f
	// in that file or a method f in another container. Bare f() does not use
	// this rule, so a free helper and a same-named method stay ambiguous.
	`UPDATE chunk_refs
	 SET ref_target_id = (
		SELECT CASE WHEN COUNT(*) = 1 THEN MIN(c.id) END
		FROM chunks c
		JOIN chunks caller ON caller.id = chunk_refs.chunk_id
		WHERE c.name = chunk_refs.ref_base_name
		  AND c.file_path = caller.file_path
		  AND c.type = 'method'
		  AND EXISTS (
			SELECT 1 FROM chunks cls
			WHERE cls.file_path = caller.file_path
			  AND cls.type IN ('struct', 'interface')
			  AND cls.start_line <= caller.start_line AND caller.end_line <= cls.end_line
			  AND cls.start_line <= c.start_line AND c.end_line <= cls.end_line
		  )
	 )
	 WHERE ref_target_id IS NULL
	   AND ref_type = 'calls'
	   AND substr(ref_name, 1, 5) = 'self.'
	   AND EXISTS (
		SELECT 1 FROM chunks caller
		WHERE caller.id = chunk_refs.chunk_id AND caller.language = 'rs'
	   )`,
}
