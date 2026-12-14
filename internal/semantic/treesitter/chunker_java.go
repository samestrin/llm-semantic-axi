package treesitter

import (
	"strings"

	"github.com/odvcencio/gotreesitter"
	"github.com/odvcencio/gotreesitter/grammars"
	"github.com/samestrin/llm-semantic-axi/v2/internal/semantic"
)

// JavaChunker uses tree-sitter to parse Java source code.
type JavaChunker struct {
	lang *gotreesitter.Language
}

func init() {
	Register(func() semantic.Chunker { return NewJavaChunker() })
}

// NewJavaChunker creates a new tree-sitter based Java chunker.
func NewJavaChunker() *JavaChunker {
	return &JavaChunker{
		lang: grammars.JavaLanguage(),
	}
}

func (c *JavaChunker) SupportedExtensions() []string {
	return []string{"java"}
}

// language is the language JavaChunker stores on every chunk, whatever the
// file's extension.
func (c *JavaChunker) language(string) string { return "java" }

func (c *JavaChunker) Chunk(path string, content []byte) ([]semantic.Chunk, error) {
	tree, err := ParseSource(content, c.lang)
	if err != nil {
		return nil, err
	}
	defer tree.Release()

	var chunks []semantic.Chunk
	c.walkNode(tree.RootNode(), content, path, &chunks)
	return chunks, TreeError(tree)
}

// walkNode emits a chunk for each type and method declaration it reaches.
// An annotation element (String value();) is chunked as a method: it is the
// annotation's API, and it is declared the way an interface method is.
func (c *JavaChunker) walkNode(node *gotreesitter.Node, content []byte, path string, chunks *[]semantic.Chunk) {
	WalkNamedChildren(node, c.lang, func(child *gotreesitter.Node, nodeType string) {
		switch nodeType {
		case "class_declaration", "enum_declaration", "record_declaration":
			c.extractType(child, content, path, chunks, semantic.ChunkStruct)
		case "interface_declaration", "annotation_type_declaration":
			c.extractType(child, content, path, chunks, semantic.ChunkInterface)
		case "method_declaration", "constructor_declaration", "compact_constructor_declaration",
			"annotation_type_element_declaration":
			c.extractMethod(child, content, path, chunks)
		case "enum_body_declarations":
			// Methods of an enum sit one level below enum_body.
			c.walkNode(child, content, path, chunks)
		case "ERROR":
			// A declaration the parser recovered can sit inside an ERROR child
			// (gotreesitter v0.58.0), and is kept as it was when the ERROR
			// was the root.
			c.walkNode(child, content, path, chunks)
		}
	})
}

func (c *JavaChunker) extractType(node *gotreesitter.Node, content []byte, path string, chunks *[]semantic.Chunk, chunkType semantic.ChunkType) {
	name := GetNodeText(GetChildByFieldName(node, "name", c.lang), content)
	if name == "" {
		return
	}

	sig := c.signature(node, content)
	*chunks = append(*chunks, NodeToChunk(node, content, path, "java", chunkType, name, sig))

	if body := GetChildByFieldName(node, "body", c.lang); body != nil {
		c.walkNode(body, content, path, chunks)
	}
}

func (c *JavaChunker) extractMethod(node *gotreesitter.Node, content []byte, path string, chunks *[]semantic.Chunk) {
	name := GetNodeText(GetChildByFieldName(node, "name", c.lang), content)
	if name == "" {
		return
	}

	sig := c.signature(node, content)
	*chunks = append(*chunks, NodeToChunk(node, content, path, "java", semantic.ChunkMethod, name, sig))
}

// signature is the declaration's first line with leading annotations removed.
// ExtractSignature alone would return "@Override" for an annotated method,
// which says nothing about the method.
func (c *JavaChunker) signature(node *gotreesitter.Node, content []byte) string {
	start := node.StartByte()
	for i := 0; i < node.NamedChildCount(); i++ {
		mods := node.NamedChild(i)
		if mods.Type(c.lang) != "modifiers" {
			continue
		}
		for j := 0; j < mods.NamedChildCount(); j++ {
			ann := mods.NamedChild(j)
			if t := ann.Type(c.lang); (t == "annotation" || t == "marker_annotation") && ann.EndByte() > start {
				start = ann.EndByte()
			}
		}
		break
	}
	text := strings.TrimSpace(string(content[start:node.EndByte()]))
	if idx := strings.Index(text, "\n"); idx >= 0 {
		text = text[:idx]
	}
	return strings.TrimRight(text, " {")
}

var _ semantic.RefExtractor = (*JavaChunker)(nil)

// ExtractRefs records the calls and imports in Java source, in the shape of
// PythonChunker.ExtractRefs and RustChunker.ExtractRefs. There are no
// uses_type edges.
//
// A call belongs to the innermost chunk around it, and only when that chunk is
// a method or constructor: a class spans its methods and would otherwise
// "call" everything they call, and a call in a field initialiser or a static
// block has no method to belong to. A call is recorded for a bare name (f())
// and for a this. receiver (this.f()) whose method the caller's own class
// declares. this. inside an anonymous or local class body names that class;
// a lambda keeps the method's this. new X(), this(...) and super(...) write no
// edge: the resolver links on the last name alone, so they would link to
// whatever lone chunk shares it.
//
// Every other call with a receiver (obj.f(), a.b().f(), super.f(), A.f(), and
// a this.f() that writes no calls edge) writes a calls_by_name with the
// receiver as written (epic 28.2): a name match the resolver never links,
// since without types the receiver's class is unknown.
//
// Unlike the shared recursion rule, a bare m() inside method m records no
// edge: Java has no free functions, so it is the method calling itself (owner
// decision, 2026-12-03).
//
// An import belongs to the file's first chunk, as in GoChunker; one inside a
// fallback text window writes no edge.
func (c *JavaChunker) ExtractRefs(path string, content []byte, chunks []semantic.Chunk) ([]semantic.ChunkRef, error) {
	var owners, windows []semantic.Chunk
	for _, ch := range chunks {
		if ch.Type != semantic.ChunkFile {
			owners = append(owners, ch)
		} else {
			windows = append(windows, ch)
		}
	}
	if len(owners) == 0 {
		return nil, nil
	}

	tree, err := ParseSource(content, c.lang)
	if err != nil {
		return nil, err
	}
	defer tree.Release()

	var refs []semantic.ChunkRef
	c.walkRefs(tree.RootNode(), content, owners, windows, false, false, &refs)
	return refs, nil
}

// walkRefs walks the tree below node. inMethod is set once the walk is inside
// a method or constructor body; rebound is set once it has also entered a
// class body there, after which this. no longer names the caller's class.
func (c *JavaChunker) walkRefs(node *gotreesitter.Node, content []byte, owners, windows []semantic.Chunk, inMethod, rebound bool, refs *[]semantic.ChunkRef) {
	WalkNamedChildren(node, c.lang, func(child *gotreesitter.Node, nodeType string) {
		childIn, childRebound := inMethod, rebound
		switch nodeType {
		case "method_declaration", "constructor_declaration", "compact_constructor_declaration":
			childIn = true
		case "class_body", "interface_body", "enum_body", "annotation_type_body":
			childRebound = rebound || inMethod
		case "method_invocation":
			c.addCall(child, content, owners, rebound, refs)
		case "import_declaration":
			if innermostChunk(windows, nodeLine(child)) != "" {
				return
			}
			if name := c.importName(child, content); name != "" {
				*refs = append(*refs, semantic.ChunkRef{ChunkID: owners[0].ID, RefType: semantic.RefImports, RefName: name})
			}
			return
		}
		c.walkRefs(child, content, owners, windows, childIn, childRebound, refs)
	})
}

// addCall records call when the innermost chunk around it is a method or
// constructor: a calls edge for f() and for a this.f() the caller's own class
// declares, and a calls_by_name for any other receiver, a this.f() it does not
// declare or a this. that names another class included. A call to the
// caller's own name, bare or through a this. that still names the caller's
// class, is recursion and records nothing.
func (c *JavaChunker) addCall(call *gotreesitter.Node, content []byte, owners []semantic.Chunk, rebound bool, refs *[]semantic.ChunkRef) {
	id := innermostChunk(owners, nodeLine(call))
	name := GetNodeText(GetChildByFieldName(call, "name", c.lang), content)
	if name == "" || !isFunctionChunk(owners, id) {
		return
	}
	obj := GetChildByFieldName(call, "object", c.lang)
	isThis := obj != nil && obj.Type(c.lang) == "this"
	if (obj == nil || (isThis && !rebound)) && javaIsRecursion(owners, id, name) {
		return
	}
	switch {
	case obj == nil:
		*refs = append(*refs, semantic.ChunkRef{ChunkID: id, RefType: semantic.RefCalls, RefName: name})
	case isThis && !rebound && javaClassHasMethod(owners, id, name):
		*refs = append(*refs, semantic.ChunkRef{ChunkID: id, RefType: semantic.RefCalls, RefName: "this." + name})
	default:
		*refs = append(*refs, semantic.ChunkRef{ChunkID: id, RefType: semantic.RefCallsByName, RefName: name, Receiver: oneLineReceiver(GetNodeText(obj, content))})
	}
}

// oneLineReceiver returns a receiver as written with a chain split over lines
// joined back onto one: each line is trimmed and the lines run together, so
// "o\n    .chain()" reads "o.chain()".
func oneLineReceiver(text string) string {
	lines := strings.Split(text, "\n")
	for i, line := range lines {
		lines[i] = strings.TrimSpace(line)
	}
	return strings.Join(lines, "")
}

// javaIsRecursion is isRecursion with the Java exception: a bare m() inside
// method m is the method itself, as this.m() is.
func javaIsRecursion(chunks []semantic.Chunk, id, name string) bool {
	for _, ch := range chunks {
		if ch.ID == id {
			return bareName(name) == ch.Name
		}
	}
	return false
}

// javaClassHasMethod reports whether the class around the method with this ID
// itself declares a method named name. Unlike containerHasMethod, a method of
// a class nested inside the caller's class does not count: this.f() cannot
// reach it, and the resolver would link to it.
func javaClassHasMethod(chunks []semantic.Chunk, id, name string) bool {
	for i := range chunks {
		if chunks[i].ID != id {
			continue
		}
		caller := chunks[i]
		if caller.Type != semantic.ChunkMethod {
			return false
		}
		class := enclosingType(chunks, caller)
		if class == nil {
			return false
		}
		for _, ch := range chunks {
			if ch.Type == semantic.ChunkMethod && ch.Name == name {
				if own := enclosingType(chunks, ch); own != nil && own.ID == class.ID {
					return true
				}
			}
		}
		return false
	}
	return false
}

// enclosingType returns the smallest class, interface, enum or record chunk
// whose lines hold ch, or nil.
func enclosingType(chunks []semantic.Chunk, ch semantic.Chunk) *semantic.Chunk {
	var best *semantic.Chunk
	for i := range chunks {
		t := &chunks[i]
		if t.Type != semantic.ChunkStruct && t.Type != semantic.ChunkInterface {
			continue
		}
		if t.StartLine > ch.StartLine || t.EndLine < ch.EndLine {
			continue
		}
		if best == nil || t.EndLine-t.StartLine < best.EndLine-best.StartLine {
			best = t
		}
	}
	return best
}

// importName returns the name an import declaration brings in: the last
// segment of its path, so a static import names its member. A wildcard
// import names nothing.
func (c *JavaChunker) importName(decl *gotreesitter.Node, content []byte) string {
	var path *gotreesitter.Node
	for i := 0; i < decl.NamedChildCount(); i++ {
		switch n := decl.NamedChild(i); n.Type(c.lang) {
		case "asterisk":
			return ""
		case "identifier", "scoped_identifier":
			path = n
		}
	}
	if path == nil {
		return ""
	}
	if path.Type(c.lang) == "scoped_identifier" {
		path = GetChildByFieldName(path, "name", c.lang)
	}
	return GetNodeText(path, content)
}
