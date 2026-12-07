package treesitter

import (
	"strings"

	"github.com/odvcencio/gotreesitter"
	"github.com/odvcencio/gotreesitter/grammars"
	"github.com/samestrin/llm-semantic-axi/v2/internal/semantic"
)

// KotlinChunker uses tree-sitter to parse Kotlin source and scripts.
//
// The Kotlin grammar has no `name` or `body` fields, so names and bodies are
// found by child node type. It also misparses two common shapes at file
// scope, both handled in walk: a bare `object Name { ... }` comes back as an
// infix expression, and an annotation can come back detached from the
// declaration below it (before such an object, and on older grammars before
// any declaration when the annotation has arguments).
type KotlinChunker struct {
	lang *gotreesitter.Language
}

func init() {
	Register(func() semantic.Chunker { return NewKotlinChunker() })
}

// NewKotlinChunker creates a new tree-sitter based Kotlin chunker.
func NewKotlinChunker() *KotlinChunker {
	return &KotlinChunker{lang: grammars.KotlinLanguage()}
}

func (c *KotlinChunker) SupportedExtensions() []string {
	return []string{"kt", "kts"}
}

func (c *KotlinChunker) Chunk(path string, content []byte) ([]semantic.Chunk, error) {
	tree, err := ParseSource(content, c.lang)
	if err != nil {
		return nil, err
	}
	defer tree.Release()

	var chunks []semantic.Chunk
	c.walk(tree.RootNode(), content, path, &chunks, "")
	return chunks, TreeError(tree)
}

// walk visits the declarations of a scope: the file or a type body. owner is
// the enclosing type's name, empty at file scope; it makes a function a method
// and names a secondary constructor.
func (c *KotlinChunker) walk(node *gotreesitter.Node, content []byte, path string, chunks *[]semantic.Chunk, owner string) {
	// lead is the first of a run of detached annotations, and last the most
	// recent node of that run. A declaration that follows the run starts at lead.
	var lead, last *gotreesitter.Node
	WalkNamedChildren(node, c.lang, func(child *gotreesitter.Node, nodeType string) {
		switch {
		case nodeType == "annotation":
			if lead == nil {
				lead = child
			}
			last = child
			return
		case nodeType == "parenthesized_expression" && last != nil &&
			last.Type(c.lang) == "annotation" && child.StartByte() == last.EndByte():
			// The arguments of the annotation just before it: `@Name("x")`.
			last = child
			return
		}
		// A second detached annotation is the operator of a prefix expression
		// whose operand is what follows it, and each further one nests another:
		// `@A @B object O {}` is (annotation) (prefix_expression (annotation)
		// (infix_expression ...)). The annotations join the run; the operand is
		// what is chunked.
		for nodeType == "prefix_expression" && child.NamedChildCount() >= 2 &&
			child.NamedChild(0).Type(c.lang) == "annotation" {
			if lead == nil {
				lead = child.NamedChild(0)
			}
			child = child.NamedChild(int(child.NamedChildCount()) - 1)
			nodeType = child.Type(c.lang)
		}
		outer := child
		if lead != nil {
			outer = lead
		}
		lead, last = nil, nil

		switch nodeType {
		case "class_declaration", "object_declaration", "companion_object":
			c.extractType(child, outer, content, path, chunks)
		case "function_declaration":
			c.extractFunction(child, outer, content, path, chunks, owner != "")
		case "secondary_constructor":
			if owner != "" {
				*chunks = append(*chunks, c.chunk(child, outer, content, path, semantic.ChunkMethod, owner))
			}
		case "infix_expression":
			c.extractBareObject(child, outer, content, path, chunks)
		}
	})
}

// extractType chunks a class, interface, enum class, object or companion
// object, then the members of its body.
func (c *KotlinChunker) extractType(node, outer *gotreesitter.Node, content []byte, path string, chunks *[]semantic.Chunk) {
	name := GetNodeText(firstChildOfType(node, c.lang, "type_identifier"), content)
	if name == "" && node.Type(c.lang) == "companion_object" {
		// An unnamed companion is called Companion, which is how callers refer to it.
		name = "Companion"
	}
	if name == "" {
		return
	}

	chunkType := semantic.ChunkStruct
	for _, child := range node.Children() {
		if !child.IsNamed() && child.Type(c.lang) == "interface" {
			chunkType = semantic.ChunkInterface
			break
		}
	}
	*chunks = append(*chunks, c.chunk(node, outer, content, path, chunkType, name))

	for _, body := range []string{"class_body", "enum_class_body"} {
		if b := firstChildOfType(node, c.lang, body); b != nil {
			c.walk(b, content, path, chunks, name)
		}
	}
}

func (c *KotlinChunker) extractFunction(node, outer *gotreesitter.Node, content []byte, path string, chunks *[]semantic.Chunk, inType bool) {
	name := GetNodeText(firstChildOfType(node, c.lang, "simple_identifier"), content)
	if name == "" {
		return
	}
	chunkType := semantic.ChunkFunction
	if inType {
		chunkType = semantic.ChunkMethod
	}
	*chunks = append(*chunks, c.chunk(node, outer, content, path, chunkType, name))
}

// extractBareObject chunks the infix expression the grammar produces for a
// file-scope `object Name { ... }` with no modifiers or supertypes: ignoring
// comments, the children are exactly the bare `object` keyword, the name, and
// the body as a lambda. Any other infix expression is ordinary code and is
// left alone; in particular `object {} to {}` is an anonymous object, whose
// object_literal owns its class body.
func (c *KotlinChunker) extractBareObject(node, outer *gotreesitter.Node, content []byte, path string, chunks *[]semantic.Chunk) {
	var parts []*gotreesitter.Node
	WalkNamedChildren(node, c.lang, func(child *gotreesitter.Node, nodeType string) {
		if nodeType != "line_comment" && nodeType != "multiline_comment" {
			parts = append(parts, child)
		}
	})
	if len(parts) != 3 {
		return
	}
	kw, id, body := parts[0], parts[1], parts[2]
	if kw.Type(c.lang) != "object_literal" || kw.NamedChildCount() != 0 ||
		body.Type(c.lang) != "lambda_literal" {
		return
	}
	name := GetNodeText(id, content)
	*chunks = append(*chunks, c.chunk(node, outer, content, path, semantic.ChunkStruct, name))
	if stmts := firstChildOfType(body, c.lang, "statements"); stmts != nil {
		c.walk(stmts, content, path, chunks, name)
	}
}

// chunk builds the chunk for node, starting at outer when detached
// annotations precede it.
func (c *KotlinChunker) chunk(node, outer *gotreesitter.Node, content []byte, path string, chunkType semantic.ChunkType, name string) semantic.Chunk {
	ch := NodeToChunk(node, content, path, "kotlin", chunkType, name, c.signature(node, content))
	if outer.StartByte() < node.StartByte() {
		ch.Content = TruncateContent(string(content[outer.StartByte():node.EndByte()]), maxChunkSize)
		ch.StartLine = int(outer.StartPoint().Row) + 1
		ch.ID = ch.GenerateID()
	}
	return ch
}

// signature is the declaration's first line with leading annotations removed.
// ExtractSignature alone would return "@JvmStatic" for an annotated function,
// which says nothing about the function.
func (c *KotlinChunker) signature(node *gotreesitter.Node, content []byte) string {
	start := node.StartByte()
	if mods := firstChildOfType(node, c.lang, "modifiers"); mods != nil {
		WalkNamedChildren(mods, c.lang, func(m *gotreesitter.Node, nodeType string) {
			if nodeType == "annotation" && m.EndByte() > start {
				start = m.EndByte()
			}
		})
	}
	text := strings.TrimSpace(string(content[start:node.EndByte()]))
	if idx := strings.Index(text, "\n"); idx >= 0 {
		text = text[:idx]
	}
	return strings.TrimRight(text, " {")
}

var _ semantic.RefExtractor = (*KotlinChunker)(nil)

// ExtractRefs records the calls and imports in Kotlin source, in the shape of
// RustChunker.ExtractRefs. There are no uses_type edges.
//
// A call belongs to the innermost chunk around it, and only when that chunk is
// a function, a method or a secondary constructor: a class spans its members,
// so a call in an init block or a property initialiser has no function to
// belong to and writes no edge. A call is recorded for a bare name (helper(),
// and Foo(), which may construct a Foo but is recorded like any bare call) and
// for this.f() when the caller's own class holds a method f and this still
// names that class (see walkRefs). Other receivers (obj.f(), super.f(),
// this@A.f()) write no edge: the resolver links on the last name alone. A
// call to the caller's own name, bare or through this, is recursion and
// writes no self-edge; unlike Python and Rust, a bare m() inside method m is
// the method itself (owner decision, epic 28).
//
// An import belongs to the file's first chunk, as in GoChunker. Nothing is
// recorded for an import inside a fallback text window; a window covers only
// lines no chunk holds, so a call in one has no caller either.
func (c *KotlinChunker) ExtractRefs(path string, content []byte, chunks []semantic.Chunk) ([]semantic.ChunkRef, error) {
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

// kotlinPlainLambdaCallees are standard library functions whose lambda has no
// receiver, so this inside it is still the caller's class. Syntax cannot tell
// a receiver lambda from a plain one (with, apply, run and every builder DSL
// rebind this), so a lambda passed to any other function is taken to rebind
// it: a missed this. edge rather than a wrong one.
var kotlinPlainLambdaCallees = map[string]bool{
	"also": true, "let": true, "takeIf": true, "takeUnless": true, "use": true,
	"repeat": true, "lazy": true,
	"forEach": true, "forEachIndexed": true, "onEach": true,
	"map": true, "mapIndexed": true, "mapNotNull": true, "flatMap": true,
	"filter": true, "filterNot": true, "filterIndexed": true,
	"any": true, "all": true, "none": true, "count": true,
	"first": true, "firstOrNull": true, "last": true, "lastOrNull": true,
	"find": true, "findLast": true, "single": true, "singleOrNull": true,
	"sortedBy": true, "sortedByDescending": true, "sortBy": true, "sortByDescending": true,
	"sumOf": true, "maxByOrNull": true, "minByOrNull": true, "maxOf": true, "minOf": true,
	"groupBy": true, "associate": true, "associateBy": true, "associateWith": true,
	"partition": true, "fold": true, "foldIndexed": true, "reduce": true,
	"takeWhile": true, "dropWhile": true, "distinctBy": true,
	"getOrElse": true, "getOrPut": true, "ifEmpty": true,
	"removeIf": true, "removeAll": true, "retainAll": true,
	"indexOfFirst": true, "indexOfLast": true,
}

// walkRefs records the edges below node. thisOK reports whether this at node
// is an instance of the class around the chunk that holds it: a member
// function or secondary constructor sets it; an object expression, a lambda
// not passed to a kotlinPlainLambdaCallees function, an extension function,
// an anonymous function and a local class clear it; a local function keeps
// what it is declared in. plain reports whether a lambda reached from node is
// the argument of a kotlinPlainLambdaCallees call.
func (c *KotlinChunker) walkRefs(node *gotreesitter.Node, content []byte, owners, windows []semantic.Chunk, thisOK, plain bool, refs *[]semantic.ChunkRef) {
	WalkNamedChildren(node, c.lang, func(child *gotreesitter.Node, nodeType string) {
		childThis, childPlain := thisOK, false
		switch nodeType {
		case "import_header":
			if name := c.importName(child, content); name != "" && innermostChunk(windows, nodeLine(child)) == "" {
				id := innermostChunk(owners, nodeLine(child))
				if id == "" {
					id = owners[0].ID
				}
				*refs = append(*refs, semantic.ChunkRef{ChunkID: id, RefType: semantic.RefImports, RefName: name})
			}
			return
		case "call_expression":
			c.addCall(child, content, owners, thisOK, refs)
		case "call_suffix":
			childPlain = kotlinPlainLambdaCallees[c.calleeName(node, content)]
		case "annotated_lambda", "value_arguments", "value_argument":
			childPlain = plain
		case "lambda_literal":
			childThis = thisOK && plain
		case "object_literal", "anonymous_function", "class_declaration", "object_declaration", "companion_object":
			childThis = false
		case "function_declaration":
			if firstChildOfType(child, c.lang, "receiver_type") != nil {
				childThis = false
			} else if c.isMemberChunk(owners, child, content) {
				childThis = true
			}
		case "secondary_constructor":
			childThis = true
		}
		c.walkRefs(child, content, owners, windows, childThis, childPlain, refs)
	})
}

// addCall records call when its target is a bare name or a this. method of
// the caller's own class, the caller is a function chunk, and it is not
// recursion.
func (c *KotlinChunker) addCall(call *gotreesitter.Node, content []byte, owners []semantic.Chunk, thisOK bool, refs *[]semantic.ChunkRef) {
	id := innermostChunk(owners, nodeLine(call))
	name := c.callName(call, content)
	if name == "" || !isFunctionChunk(owners, id) {
		return
	}
	if strings.HasPrefix(name, "this.") && (!thisOK || !containerHasMethod(owners, id, bareName(name))) {
		return
	}
	for _, ch := range owners {
		if ch.ID == id && ch.Name == bareName(name) {
			return
		}
	}
	*refs = append(*refs, semantic.ChunkRef{ChunkID: id, RefType: semantic.RefCalls, RefName: name})
}

// callName returns the name a call is recorded under: "f" for f(), "this.f"
// for this.f(), and "" for any other target.
func (c *KotlinChunker) callName(call *gotreesitter.Node, content []byte) string {
	if call.NamedChildCount() == 0 {
		return ""
	}
	fn := call.NamedChild(0)
	switch fn.Type(c.lang) {
	case "simple_identifier":
		return GetNodeText(fn, content)
	case "navigation_expression":
		if fn.NamedChildCount() != 2 {
			return ""
		}
		recv, suffix := fn.NamedChild(0), fn.NamedChild(1)
		// A labelled this@A carries the label as a child.
		if recv.Type(c.lang) != "this_expression" || recv.NamedChildCount() != 0 {
			return ""
		}
		if id := firstChildOfType(suffix, c.lang, "simple_identifier"); id != nil {
			return "this." + GetNodeText(id, content)
		}
	}
	return ""
}

// calleeName returns the last name of call's target: "forEach" for both
// forEach {} and xs.forEach {}.
func (c *KotlinChunker) calleeName(call *gotreesitter.Node, content []byte) string {
	if call.NamedChildCount() == 0 {
		return ""
	}
	fn := call.NamedChild(0)
	switch fn.Type(c.lang) {
	case "simple_identifier":
		return GetNodeText(fn, content)
	case "navigation_expression":
		if n := fn.NamedChildCount(); n > 0 {
			return GetNodeText(firstChildOfType(fn.NamedChild(n-1), c.lang, "simple_identifier"), content)
		}
	}
	return ""
}

// importName returns the name an import brings in: the last segment of its
// path, ignoring an alias, so "import a.b.C as D" gives "C". A wildcard names
// nothing.
func (c *KotlinChunker) importName(n *gotreesitter.Node, content []byte) string {
	path := firstChildOfType(n, c.lang, "identifier")
	if path == nil || firstChildOfType(n, c.lang, "wildcard_import") != nil {
		return ""
	}
	// A one-segment path is a bare identifier with no segment children.
	name := GetNodeText(path, content)
	WalkNamedChildren(path, c.lang, func(seg *gotreesitter.Node, nodeType string) {
		if nodeType == "simple_identifier" {
			name = GetNodeText(seg, content)
		}
	})
	return name
}

// isMemberChunk reports whether the function declaration fn is itself a
// chunk, which makes it a member of a class or the file rather than a local
// function inside another function's body.
func (c *KotlinChunker) isMemberChunk(owners []semantic.Chunk, fn *gotreesitter.Node, content []byte) bool {
	name := GetNodeText(firstChildOfType(fn, c.lang, "simple_identifier"), content)
	end := int(fn.EndPoint().Row) + 1
	for _, ch := range owners {
		if ch.Name == name && ch.EndLine == end &&
			(ch.Type == semantic.ChunkFunction || ch.Type == semantic.ChunkMethod) {
			return true
		}
	}
	return false
}
