package semantic

import "context"

// RefType represents the kind of reference between chunks.
type RefType string

const (
	RefCalls      RefType = "calls"
	RefImports    RefType = "imports"
	RefUsesType   RefType = "uses_type"
	RefImplements RefType = "implements"

	// RefCallsByName is a call through another object, such as obj.f(),
	// a.b.f() or Type::f(): RefName is the method name and Receiver the text
	// before it as written. Without type information the call cannot be tied
	// to one chunk, so it is a name match, never a resolved call: resolution
	// never links it, and refs does not list it.
	RefCallsByName RefType = "calls_by_name"
)

// ChunkRef represents a reference from one chunk to another symbol.
type ChunkRef struct {
	ChunkID     string  `json:"chunk_id"`
	RefType     RefType `json:"ref_type"`
	RefName     string  `json:"ref_name"`                // symbol name (e.g., "fmt.Println", "UserService")
	RefTargetID string  `json:"ref_target_id,omitempty"` // resolved chunk ID (nullable, resolved post-index)
	Receiver    string  `json:"receiver,omitempty"`      // receiver text as written, calls_by_name only (e.g., "s.store")
}

// RefExtractor is an optional interface that chunkers can implement
// to extract dependency/call references during chunking.
type RefExtractor interface {
	// ExtractRefs extracts references from previously-generated chunks.
	// Called after Chunk() with the same content.
	ExtractRefs(path string, content []byte, chunks []Chunk) ([]ChunkRef, error)
}

// RefStorage is an optional interface for storage backends that support
// chunk reference tracking. Backends implementing this interface can store
// and query call graph edges.
type RefStorage interface {
	// StoreRefs stores chunk references in a single transaction.
	StoreRefs(ctx context.Context, refs []ChunkRef) error

	// GetRefs retrieves all references FROM a chunk (outgoing edges).
	GetRefs(ctx context.Context, chunkID string) ([]ChunkRef, error)

	// GetCallers retrieves all references TO a chunk (incoming edges).
	GetCallers(ctx context.Context, chunkID string) ([]ChunkRef, error)

	// GetCallerEdges retrieves resolved call edges arriving at exactly this
	// chunk, each carrying the caller's location in deterministic file/line order.
	GetCallerEdges(ctx context.Context, chunkID string) ([]RefEdge, error)

	// GetChunksBySym retrieves chunks with exactly this stable symbol ID. An
	// unknown symbol returns no chunks and no error.
	GetChunksBySym(ctx context.Context, sym string) ([]Chunk, error)

	// GetChunksByName retrieves every chunk with exactly this symbol name in
	// deterministic file/line order.
	GetChunksByName(ctx context.Context, name string) ([]Chunk, error)

	// DeleteRefsByChunk removes all references from a chunk.
	DeleteRefsByChunk(ctx context.Context, chunkID string) error

	// ResolveRefs batch-resolves ref_name to ref_target_id by matching
	// against chunk names in the database.
	ResolveRefs(ctx context.Context) error

	// GetCallersByName retrieves the call edges arriving at any chunk with the
	// given symbol name. Each edge carries the location of the chunk the edge
	// starts from. Only calls count: a method call also records a uses_type
	// edge under the same name, which would otherwise double every caller.
	GetCallersByName(ctx context.Context, name string) ([]RefEdge, error)

	// GetRefsByName retrieves the edges leaving any chunk with the given
	// symbol name. Each edge carries the location of the chunk it points at,
	// which is empty for a reference to something outside the index.
	GetRefsByName(ctx context.Context, name string) ([]RefEdge, error)

	// GetNameMatchesByName retrieves the calls_by_name rows naming a method
	// with the given name, each carrying the location of the calling chunk and
	// the receiver text. They are name matches, not resolved calls: nothing
	// ties the receiver to any chunk named name.
	GetNameMatchesByName(ctx context.Context, name string) ([]RefEdge, error)

	// SymbolLanguages reports each language a chunk with this name is indexed
	// in, and whether the index holds any edge, and any call edge, leaving a
	// chunk of that language. It is what tells an empty callers or refs answer
	// apart: no chunk means the symbol is not indexed, and a language with no
	// edges at all means it was never indexed for edges, so empty does not
	// mean none.
	SymbolLanguages(ctx context.Context, name string) ([]SymbolLanguage, error)
}

// SymbolLanguage is one language a symbol is indexed in. HasEdges counts an edge of any type, which is what refs answers from;
// HasCallEdges counts call edges only, which is what callers answers from.
// FileChunksOnly is set when every chunk with the name in that language is a
// file chunk (a text window, a Go const or var, a namespace or module): no edge
// leaves one or points at one, so the language's edges say nothing about it.
type SymbolLanguage struct {
	Language       string
	HasEdges       bool
	HasCallEdges   bool
	FileChunksOnly bool
}
