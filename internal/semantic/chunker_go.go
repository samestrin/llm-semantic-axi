package semantic

import (
	"bytes"
	"fmt"
	"go/ast"
	"go/parser"
	"go/printer"
	"go/token"
	"strings"
)

// GoChunker implements the Chunker interface for Go source code
type GoChunker struct {
	generic *GenericChunker
}

// NewGoChunker creates a new Go AST-based chunker
func NewGoChunker() *GoChunker {
	return &GoChunker{generic: NewGenericChunker(GenericMaxChunkSize)}
}

// Chunk parses Go source code and extracts semantic chunks
func (c *GoChunker) Chunk(path string, content []byte) ([]Chunk, error) {
	fset := token.NewFileSet()

	file, err := parser.ParseFile(fset, path, content, parser.ParseComments)
	if err != nil {
		return nil, fmt.Errorf("failed to parse Go file: %w", err)
	}

	var chunks []Chunk

	// Walk the AST and extract chunks
	ast.Inspect(file, func(n ast.Node) bool {
		switch node := n.(type) {
		case *ast.FuncDecl:
			chunks = append(chunks, c.extractFunction(fset, node, path, content))
			return false // Don't recurse into function body

		case *ast.GenDecl:
			switch node.Tok {
			case token.TYPE:
				// Handle type declarations (structs, interfaces)
				for _, spec := range node.Specs {
					if ts, ok := spec.(*ast.TypeSpec); ok {
						chunks = append(chunks, c.extractType(fset, node, ts, path, content))
					}
				}
			case token.CONST, token.VAR:
				chunks = append(chunks, c.extractValues(fset, node, path, content))
			}
			return false
		}
		return true
	})

	// The package clause, imports and stray comments are in no declaration, so
	// they become text windows; without them a search for those lines finds
	// nothing although they are in the file. ExtractRefs skips every ChunkFile
	// chunk, so neither the windows nor the const and var chunks add an edge.
	// Every line here comes from fset.PositionFor(pos, false), the physical
	// line: a //line directive would otherwise shift a chunk's range off the
	// text it holds, and the window pass reads ranges as physical lines.
	generic := c.generic
	if generic == nil { // a zero GoChunker{}
		generic = NewGenericChunker(GenericMaxChunkSize)
	}
	chunks = append(chunks, WindowUncovered(path, content, chunks, "go", generic)...)

	disambiguateChunkIDs(chunks)
	return chunks, nil
}

// SupportedExtensions returns the file extensions this chunker handles
func (c *GoChunker) SupportedExtensions() []string {
	return []string{"go"}
}

// extractFunction extracts a function or method chunk from an AST node.
//
// The path is set here rather than by the caller because the chunk id is
// derived from it. Generating the id before the path is known collapses
// same-named declarations on the same line in different files onto one id, and
// the second one then fails to store.
func (c *GoChunker) extractFunction(fset *token.FileSet, fn *ast.FuncDecl, path string, content []byte) Chunk {
	chunk := Chunk{
		FilePath:  path,
		Language:  "go",
		Name:      fn.Name.Name,
		StartLine: fset.PositionFor(fn.Pos(), false).Line,
		EndLine:   fset.PositionFor(fn.End(), false).Line,
	}

	// Determine if this is a method or function
	if fn.Recv != nil && len(fn.Recv.List) > 0 {
		chunk.Type = ChunkMethod
	} else {
		chunk.Type = ChunkFunction
	}

	// Build signature
	chunk.Signature = c.buildFuncSignature(fn)

	// Extract content (including doc comments if present)
	startPos := fn.Pos()
	if fn.Doc != nil {
		startPos = fn.Doc.Pos()
		chunk.StartLine = fset.PositionFor(startPos, false).Line
	}

	startOffset := fset.PositionFor(startPos, false).Offset
	endOffset := fset.PositionFor(fn.End(), false).Offset
	if startOffset >= 0 && endOffset <= len(content) {
		chunk.Content = string(content[startOffset:endOffset])
	}

	chunk.ID = chunk.GenerateID()
	return chunk
}

// extractType extracts a struct or interface chunk from an AST node. The path
// is set here for the same reason as in extractFunction: the chunk id depends
// on it.
func (c *GoChunker) extractType(fset *token.FileSet, decl *ast.GenDecl, ts *ast.TypeSpec, path string, content []byte) Chunk {
	chunk := Chunk{
		FilePath:  path,
		Language:  "go",
		Name:      ts.Name.Name,
		StartLine: fset.PositionFor(ts.Pos(), false).Line,
		EndLine:   fset.PositionFor(ts.End(), false).Line,
	}

	// Determine type kind
	switch ts.Type.(type) {
	case *ast.InterfaceType:
		chunk.Type = ChunkInterface
	case *ast.StructType:
		chunk.Type = ChunkStruct
	default:
		chunk.Type = ChunkFunction // fallback for type aliases, etc.
	}

	// Build signature
	chunk.Signature = "type " + ts.Name.Name

	// Extract content (including doc comments)
	startPos := ts.Pos()
	if decl.Doc != nil {
		startPos = decl.Doc.Pos()
		chunk.StartLine = fset.PositionFor(startPos, false).Line
	} else if ts.Doc != nil {
		startPos = ts.Doc.Pos()
		chunk.StartLine = fset.PositionFor(startPos, false).Line
	}

	startOffset := fset.PositionFor(startPos, false).Offset
	endOffset := fset.PositionFor(ts.End(), false).Offset
	if startOffset >= 0 && endOffset <= len(content) {
		chunk.Content = string(content[startOffset:endOffset])
	}

	chunk.ID = chunk.GenerateID()
	return chunk
}

// extractValues extracts one top-level const or var declaration as a chunk. A
// grouped block is one chunk and keeps its doc comment. ChunkType has no const
// or var kind, so the chunk is a ChunkFile, as a text window is; the name lists
// the declared names and the signature is "var X" or "const A, B".
func (c *GoChunker) extractValues(fset *token.FileSet, decl *ast.GenDecl, path string, content []byte) Chunk {
	var names []string
	for _, spec := range decl.Specs {
		if vs, ok := spec.(*ast.ValueSpec); ok {
			for _, name := range vs.Names {
				names = append(names, name.Name)
			}
		}
	}
	name := strings.Join(names, ", ")

	startPos := decl.Pos()
	if decl.Doc != nil {
		startPos = decl.Doc.Pos()
	}
	chunk := Chunk{
		FilePath:  path,
		Language:  "go",
		Type:      ChunkFile,
		Name:      name,
		Signature: decl.Tok.String() + " " + name,
		StartLine: fset.PositionFor(startPos, false).Line,
		EndLine:   fset.PositionFor(decl.End(), false).Line,
	}

	startOffset := fset.PositionFor(startPos, false).Offset
	endOffset := fset.PositionFor(decl.End(), false).Offset
	if startOffset >= 0 && endOffset <= len(content) {
		chunk.Content = string(content[startOffset:endOffset])
	}

	chunk.ID = chunk.GenerateID()
	return chunk
}

// buildFuncSignature creates a readable function signature
func (c *GoChunker) buildFuncSignature(fn *ast.FuncDecl) string {
	var buf bytes.Buffer

	buf.WriteString("func ")

	// Add receiver if present
	if fn.Recv != nil && len(fn.Recv.List) > 0 {
		buf.WriteString("(")
		recv := fn.Recv.List[0]
		if len(recv.Names) > 0 {
			buf.WriteString(recv.Names[0].Name)
			buf.WriteString(" ")
		}
		buf.WriteString(c.typeToString(recv.Type))
		buf.WriteString(") ")
	}

	buf.WriteString(fn.Name.Name)

	// Add parameters
	buf.WriteString("(")
	if fn.Type.Params != nil {
		buf.WriteString(c.fieldsToString(fn.Type.Params.List))
	}
	buf.WriteString(")")

	// Add return types
	if fn.Type.Results != nil && len(fn.Type.Results.List) > 0 {
		results := c.fieldsToString(fn.Type.Results.List)
		if len(fn.Type.Results.List) == 1 && len(fn.Type.Results.List[0].Names) == 0 {
			buf.WriteString(" ")
			buf.WriteString(results)
		} else {
			buf.WriteString(" (")
			buf.WriteString(results)
			buf.WriteString(")")
		}
	}

	return buf.String()
}

// fieldsToString converts a field list to a string representation
func (c *GoChunker) fieldsToString(fields []*ast.Field) string {
	var parts []string

	for _, field := range fields {
		typeStr := c.typeToString(field.Type)
		if len(field.Names) == 0 {
			parts = append(parts, typeStr)
		} else {
			names := make([]string, len(field.Names))
			for i, name := range field.Names {
				names[i] = name.Name
			}
			parts = append(parts, strings.Join(names, ", ")+" "+typeStr)
		}
	}

	return strings.Join(parts, ", ")
}

// typeToString converts an AST type expression to a string
func (c *GoChunker) typeToString(expr ast.Expr) string {
	var buf bytes.Buffer
	_ = printer.Fprint(&buf, token.NewFileSet(), expr) // bytes.Buffer writes cannot fail.
	return buf.String()
}
