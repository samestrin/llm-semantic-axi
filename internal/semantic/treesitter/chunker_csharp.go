package treesitter

import (
	"fmt"
	"strings"

	"github.com/odvcencio/gotreesitter"
	"github.com/odvcencio/gotreesitter/grammars"
	"github.com/samestrin/llm-semantic-axi/v2/internal/semantic"
)

// CSharpChunker uses tree-sitter to parse C# source code.
type CSharpChunker struct {
	lang *gotreesitter.Language
}

func init() {
	Register(func() semantic.Chunker { return NewCSharpChunker() })
}

// NewCSharpChunker creates a new tree-sitter based C# chunker.
func NewCSharpChunker() *CSharpChunker {
	return &CSharpChunker{
		lang: grammars.CSharpLanguage(),
	}
}

func (c *CSharpChunker) SupportedExtensions() []string {
	return []string{"cs"}
}

// language is the language CSharpChunker stores on every chunk, whatever the
// file's extension.
func (c *CSharpChunker) language(string) string { return "cs" }

func (c *CSharpChunker) Chunk(path string, content []byte) ([]semantic.Chunk, error) {
	tree, err := ParseSource(content, c.lang)
	if err != nil {
		return nil, err
	}
	defer tree.Release()
	return c.chunkTree(tree, content, path)
}

// chunkTree chunks an already parsed tree. It is apart from Chunk so a test
// can hand it a tree no current parser produces.
func (c *CSharpChunker) chunkTree(tree *gotreesitter.Tree, content []byte, path string) ([]semantic.Chunk, error) {
	var chunks []semantic.Chunk
	root := tree.RootNode()
	leaked := c.walkNode(root, root, content, path, &chunks)
	if err := TreeError(tree); err != nil {
		return chunks, err
	}
	if leaked != "" {
		// gotreesitter can recover broken source into a tree with no ERROR
		// node that is still wrong: v0.13.4 drops earlier declarations and
		// leaves one of the grammar's hidden (underscore) rules in their
		// place, and both versions can build declarations that carry no field
		// names, so the name guard drops them all. That tree is not a clean
		// parse, whatever HasError says.
		return chunks, fmt.Errorf("%w (%s in tree)", ErrParseTree, leaked)
	}
	return chunks, nil
}

// walkNode emits a chunk for each namespace, type and method declaration it
// reaches. It describes the first hidden grammar node or nameless
// declaration it met, either of which marks a tree the parser silently got
// wrong.
func (c *CSharpChunker) walkNode(node, root *gotreesitter.Node, content []byte, path string, chunks *[]semantic.Chunk) string {
	var leaked string
	WalkNamedChildren(node, c.lang, func(child *gotreesitter.Node, nodeType string) {
		var inner string
		switch nodeType {
		case "namespace_declaration":
			inner = c.extract(child, content, path, chunks, semantic.ChunkFile)
		case "file_scoped_namespace_declaration":
			c.extractFileScopedNamespace(child, root, content, path, chunks)
		case "class_declaration", "struct_declaration", "record_declaration", "record_struct_declaration", "enum_declaration":
			inner = c.extract(child, content, path, chunks, semantic.ChunkStruct)
		case "interface_declaration":
			inner = c.extract(child, content, path, chunks, semantic.ChunkInterface)
		case "method_declaration", "constructor_declaration", "destructor_declaration":
			inner = c.extract(child, content, path, chunks, semantic.ChunkMethod)
		default:
			if strings.HasPrefix(nodeType, "_") {
				inner = "hidden node " + nodeType
			}
		}
		if leaked == "" {
			leaked = inner
		}
	})
	return leaked
}

// extract emits a named declaration and walks its body, if it has one. Below
// a method only its local functions are chunked, so a call inside one belongs
// to it. It returns what walkNode does, and says so for a nameless node.
func (c *CSharpChunker) extract(node *gotreesitter.Node, content []byte, path string, chunks *[]semantic.Chunk, chunkType semantic.ChunkType) string {
	name := GetNodeText(GetChildByFieldName(node, "name", c.lang), content)
	if name == "" {
		// Every declaration this is called for has a name in valid C#.
		return "nameless " + node.Type(c.lang)
	}
	*chunks = append(*chunks, NodeToChunk(node, content, path, "cs", chunkType, name, c.signature(node, content)))

	if chunkType == semantic.ChunkMethod {
		c.extractLocalFunctions(node, content, path, chunks)
		return ""
	}
	if body := firstChildOfType(node, c.lang, "declaration_list"); body != nil {
		return c.walkNode(body, nil, content, path, chunks)
	}
	return ""
}

// extractLocalFunctions emits each local function below node, nested ones
// included, as a function chunk.
func (c *CSharpChunker) extractLocalFunctions(node *gotreesitter.Node, content []byte, path string, chunks *[]semantic.Chunk) {
	WalkNamedChildren(node, c.lang, func(child *gotreesitter.Node, nodeType string) {
		if nodeType == "local_function_statement" {
			if name := GetNodeText(GetChildByFieldName(child, "name", c.lang), content); name != "" {
				*chunks = append(*chunks, NodeToChunk(child, content, path, "cs", semantic.ChunkFunction, name, c.signature(child, content)))
			}
		}
		c.extractLocalFunctions(child, content, path, chunks)
	})
}

// extractFileScopedNamespace emits `namespace X;` as a file-type chunk running
// to the end of the last declaration in the file. The node itself is the one
// line `namespace X;`, and its declarations are its siblings, which the walk
// of the root chunks on its own.
func (c *CSharpChunker) extractFileScopedNamespace(node, root *gotreesitter.Node, content []byte, path string, chunks *[]semantic.Chunk) {
	name := GetNodeText(GetChildByFieldName(node, "name", c.lang), content)
	if name == "" || root == nil {
		return
	}
	last := root.NamedChild(root.NamedChildCount() - 1)
	chunk := NodeToChunk(node, content, path, "cs", semantic.ChunkFile, name, c.signature(node, content))
	chunk.Content = TruncateContent(string(content[node.StartByte():last.EndByte()]), maxChunkSize)
	chunk.EndLine = int(last.EndPoint().Row) + 1
	chunk.ID = chunk.GenerateID()
	*chunks = append(*chunks, chunk)
}

// signature is the declaration's first line with leading attributes removed.
// ExtractSignature alone would return "[Serializable]" for an attributed
// class, which says nothing about the class.
func (c *CSharpChunker) signature(node *gotreesitter.Node, content []byte) string {
	start := node.StartByte()
	for i := 0; i < node.NamedChildCount(); i++ {
		attr := node.NamedChild(i)
		if attr.Type(c.lang) == "attribute_list" && attr.EndByte() > start {
			start = attr.EndByte()
		}
	}
	text := strings.TrimSpace(string(content[start:node.EndByte()]))
	if idx := strings.Index(text, "\n"); idx >= 0 {
		text = text[:idx]
	}
	return strings.TrimRight(text, " {;")
}

var _ semantic.RefExtractor = (*CSharpChunker)(nil)

// csharpCallables are the declarations whose calls are recorded: each is a
// chunk, and a call inside one belongs to the innermost of them.
var csharpCallables = map[string]semantic.ChunkType{
	"method_declaration":       semantic.ChunkMethod,
	"constructor_declaration":  semantic.ChunkMethod,
	"destructor_declaration":   semantic.ChunkMethod,
	"local_function_statement": semantic.ChunkFunction,
}

// csharpTypes are the declarations whose own methods a this. call can name.
var csharpTypes = map[string]bool{
	"class_declaration":         true,
	"struct_declaration":        true,
	"record_declaration":        true,
	"record_struct_declaration": true,
	"interface_declaration":     true,
}

// ExtractRefs records the calls and using directives in C# source, in the
// shape of RustChunker.ExtractRefs. There are no uses_type edges.
//
// A call belongs to the innermost method, constructor, destructor or local
// function around it in the tree; a lambda or an anonymous method is part of
// the declaration it sits in and keeps its this. A call no such declaration
// holds (a field initialiser, a property or its accessors, an indexer, an
// operator, a top-level statement, a fallback text window) writes no edge:
// none of those is a chunk, and the class chunk would otherwise "call"
// everything its members call.
//
// A call is recorded for a bare name (Helper(), Helper<T>()) and for a this.
// receiver (this.Save()) whose method the caller's own class declares. nameof
// and the constructor calls new X(), : this(...) and : base(...) write no
// edge: the resolver links on the last name alone. Every other receiver
// (obj.Get(), obj?.Get(), base.Get(), Type.Get(), and a this.Get() the class
// does not declare) writes a calls_by_name with the receiver as written (epic
// 28.2), a name match the resolver never links. A bare m() or this.m() inside
// m is recursion and writes no edge (owner decision 2026-12-03: in C# a bare
// m() inside method m is the method itself, unlike the free-function rule
// isRecursion keeps).
//
// Every using directive belongs to the file's first chunk that is not a
// namespace or a text window, as a top-level import does in GoChunker, and is
// named by the last segment of its target, an alias or a using static
// included. One inside a text window writes no edge.
func (c *CSharpChunker) ExtractRefs(path string, content []byte, chunks []semantic.Chunk) ([]semantic.ChunkRef, error) {
	var owners, windows []semantic.Chunk
	for _, ch := range chunks {
		switch {
		case ch.Type != semantic.ChunkFile:
			owners = append(owners, ch)
		case !strings.HasPrefix(ch.Signature, "namespace"):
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

	callables := map[string]*semantic.Chunk{}
	for i := range owners {
		ch := &owners[i]
		callables[csharpCallableKey(ch.Type, ch.Name, ch.StartLine, ch.EndLine)] = ch
	}
	w := &csharpRefWalk{c: c, content: content, callables: callables, first: owners[0].ID, windows: windows}
	w.walk(tree.RootNode(), nil, nil)
	return w.refs, nil
}

func csharpCallableKey(t semantic.ChunkType, name string, start, end int) string {
	return fmt.Sprintf("%s %s %d-%d", t, name, start, end)
}

type csharpRefWalk struct {
	c         *CSharpChunker
	content   []byte
	callables map[string]*semantic.Chunk
	first     string
	windows   []semantic.Chunk
	refs      []semantic.ChunkRef
}

// walk visits node's children. owner is the chunk of the innermost callable
// declaration around them, nil when there is none; class is the innermost
// type declaration.
func (w *csharpRefWalk) walk(node *gotreesitter.Node, owner *semantic.Chunk, class *gotreesitter.Node) {
	lang := w.c.lang
	WalkNamedChildren(node, lang, func(child *gotreesitter.Node, nodeType string) {
		// A type and its members other than callables (fields, properties
		// and their accessors) sit outside every callable, so owner is nil
		// for the calls inside them.
		childOwner, childClass := owner, class
		chunkType, callable := csharpCallables[nodeType]
		switch {
		case csharpTypes[nodeType]:
			childClass = child
		case callable:
			name := GetNodeText(GetChildByFieldName(child, "name", lang), w.content)
			childOwner = w.callables[csharpCallableKey(chunkType, name, nodeLine(child), int(child.EndPoint().Row)+1)]
		case nodeType == "invocation_expression":
			w.call(child, owner, class)
		case nodeType == "using_directive":
			if innermostChunk(w.windows, nodeLine(child)) == "" {
				if name := w.c.usingName(child, w.content); name != "" {
					w.refs = append(w.refs, semantic.ChunkRef{ChunkID: w.first, RefType: semantic.RefImports, RefName: name})
				}
			}
			return
		}
		w.walk(child, childOwner, childClass)
	})
}

// call records the edge for one invocation: a calls edge for a bare name or a
// this. method of the caller's own class, a calls_by_name for any other
// receiver, and nothing for recursion or a target with no method name.
func (w *csharpRefWalk) call(call *gotreesitter.Node, owner *semantic.Chunk, class *gotreesitter.Node) {
	if owner == nil {
		return
	}
	name, receiver := w.c.callTarget(call, w.content)
	if name == "" || ((receiver == "" || receiver == "this") && name == owner.Name) {
		return
	}
	switch {
	case receiver == "":
		w.refs = append(w.refs, semantic.ChunkRef{ChunkID: owner.ID, RefType: semantic.RefCalls, RefName: name})
	case receiver == "this" && w.c.declaresMethod(class, name, w.content):
		w.refs = append(w.refs, semantic.ChunkRef{ChunkID: owner.ID, RefType: semantic.RefCalls, RefName: "this." + name})
	default:
		w.refs = append(w.refs, semantic.ChunkRef{ChunkID: owner.ID, RefType: semantic.RefCallsByName, RefName: name, Receiver: receiver})
	}
}

// declaresMethod reports whether the type declaration class declares a method
// named name itself, not in a nested type.
func (c *CSharpChunker) declaresMethod(class *gotreesitter.Node, name string, content []byte) bool {
	if class == nil {
		return false
	}
	body := firstChildOfType(class, c.lang, "declaration_list")
	if body == nil {
		return false
	}
	found := false
	WalkNamedChildren(body, c.lang, func(child *gotreesitter.Node, nodeType string) {
		if nodeType == "method_declaration" && GetNodeText(GetChildByFieldName(child, "name", c.lang), content) == name {
			found = true
		}
	})
	return found
}

// callTarget returns the method name an invocation calls and its receiver as
// written: ("Helper", "") for Helper() or Helper<T>(), ("Save", "this") for
// this.Save(), ("Get", "a.b") for a.b.Get() and ("Get", "a") for a?.Get().
// Both are "" for nameof and for a target with no method name (a delegate
// call such as handlers[0]()).
func (c *CSharpChunker) callTarget(call *gotreesitter.Node, content []byte) (name, receiver string) {
	fn := GetChildByFieldName(call, "function", c.lang)
	if fn == nil {
		return "", ""
	}
	switch fn.Type(c.lang) {
	case "identifier", "generic_name":
		if name := c.simpleName(fn, content); name != "nameof" {
			return name, ""
		}
	case "member_access_expression":
		member := GetChildByFieldName(fn, "name", c.lang)
		if name := c.simpleName(member, content); name != "" {
			// base has no named node, so the receiver is the text before
			// the member, less the . or -> between them and any space
			// around it (this .Save() is this.Save()).
			recv := oneLineReceiver(string(content[fn.StartByte():member.StartByte()]))
			recv = strings.TrimSpace(strings.TrimSuffix(strings.TrimSuffix(recv, "."), "->"))
			if recv != "" {
				return name, recv
			}
		}
	case "conditional_access_expression":
		if fn.NamedChildCount() == 2 && fn.NamedChild(1).Type(c.lang) == "member_binding_expression" {
			binding := fn.NamedChild(1)
			if binding.NamedChildCount() > 0 {
				if name := c.simpleName(binding.NamedChild(0), content); name != "" {
					return name, oneLineReceiver(GetNodeText(fn.NamedChild(0), content))
				}
			}
		}
	}
	return "", ""
}

// simpleName returns the identifier of an identifier or a generic name
// (Helper<T> gives Helper), or "" for anything else.
func (c *CSharpChunker) simpleName(n *gotreesitter.Node, content []byte) string {
	if n == nil {
		return ""
	}
	switch n.Type(c.lang) {
	case "identifier":
		return GetNodeText(n, content)
	case "generic_name":
		return GetNodeText(firstChildOfType(n, c.lang, "identifier"), content)
	}
	return ""
}

// usingName returns the name a using directive brings in: the last segment of
// its target, so "using A.B;" gives "B", "using X = A.B<int>;" gives "B" and
// "using static A.B;" gives "B". A target with no name (a tuple alias) gives "".
func (c *CSharpChunker) usingName(using *gotreesitter.Node, content []byte) string {
	alias := GetChildByFieldName(using, "name", c.lang)
	for i := 0; i < using.NamedChildCount(); i++ {
		if target := using.NamedChild(i); target != alias {
			return c.lastSegment(target, content)
		}
	}
	return ""
}

func (c *CSharpChunker) lastSegment(n *gotreesitter.Node, content []byte) string {
	switch n.Type(c.lang) {
	case "qualified_name", "alias_qualified_name":
		if name := GetChildByFieldName(n, "name", c.lang); name != nil {
			return c.lastSegment(name, content)
		}
		return ""
	}
	return c.simpleName(n, content)
}
