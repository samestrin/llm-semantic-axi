package treesitter

import (
	"fmt"
	"strconv"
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
// any declaration when the annotation has arguments). After detached
// annotations, a class can come back as the same infix expression as such an
// object; a declaration the walk cannot recover is reported as ErrParseTree.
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

// language is the language KotlinChunker stores on every chunk, whatever the
// file's extension.
func (c *KotlinChunker) language(string) string { return "kotlin" }

func (c *KotlinChunker) Chunk(path string, content []byte) ([]semantic.Chunk, error) {
	tree, err := ParseSource(content, c.lang)
	if err != nil {
		return nil, err
	}
	defer tree.Release()

	var chunks []semantic.Chunk
	misread := c.walk(tree.RootNode(), content, path, &chunks, "")
	if err := TreeError(tree); err != nil {
		return chunks, err
	}
	if misread != "" {
		// gotreesitter v0.58.0 parses some annotated declarations with no
		// ERROR node, reading a keyword as an identifier; the walk cannot
		// chunk them, so the tree is not a clean parse (see misreadKeyword).
		return chunks, fmt.Errorf("%w (%s)", ErrParseTree, misread)
	}
	return chunks, nil
}

// walk visits the declarations of a scope: the file or a type body. owner is
// the enclosing type's name, empty at file scope; it makes a function a method
// and names a secondary constructor. It describes the first annotated or
// labelled expression it met that holds a declaration it could not chunk, or
// returns "" if there was none.
func (c *KotlinChunker) walk(node *gotreesitter.Node, content []byte, path string, chunks *[]semantic.Chunk, owner string) string {
	// lead is the first of a run of detached annotations, and last the most
	// recent node of that run. A declaration that follows the run starts at lead.
	var lead, last *gotreesitter.Node
	var misread string
	note := func(m string) {
		if misread == "" {
			misread = m
		}
	}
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
		case (nodeType == "line_comment" || nodeType == "multiline_comment") && lead != nil:
			// A comment between detached annotations does not end their run.
			last = child
			return
		}
		outer := child
		if lead != nil {
			outer = lead
		}
		// prefixed is whether an annotation or a label stands before child.
		prefixed := lead != nil || c.isPrefixed(child)
		lead, last = nil, nil

		// A second detached annotation is the operator of a prefix expression
		// whose operand is what follows it, and each further one nests another:
		// `@A @B object O {}` is (annotation) (prefix_expression (annotation)
		// (infix_expression ...)). The operand is what is chunked; outer, taken
		// above, already starts at the first annotation.
		for nodeType == "prefix_expression" && child.NamedChildCount() >= 2 &&
			child.NamedChild(0).Type(c.lang) == "annotation" {
			child = child.NamedChild(int(child.NamedChildCount()) - 1)
			nodeType = child.Type(c.lang)
		}

		switch nodeType {
		case "class_declaration", "object_declaration", "companion_object":
			note(c.extractType(child, outer, content, path, chunks))
			return
		case "function_declaration":
			c.extractFunction(child, outer, content, path, chunks, owner != "")
			return
		case "secondary_constructor":
			if owner != "" {
				*chunks = append(*chunks, c.chunk(child, outer, content, path, semantic.ChunkMethod, owner))
			}
			return
		case "infix_expression":
			if ok, m := c.extractBareObject(child, outer, content, path, chunks); ok {
				note(m)
				return
			}
		}
		// An annotation or a label belongs to a declaration or an expression.
		// After one, a misread keyword in what the walk could not chunk is a
		// declaration the grammar could not parse.
		if prefixed {
			if kw := c.misreadKeyword(child, content); kw != "" {
				note("keyword " + strconv.Quote(kw) + " read as an expression at line " +
					strconv.Itoa(int(child.StartPoint().Row)+1))
			}
		}
	})
	return misread
}

// isPrefixed reports whether node is a prefix expression whose operator is an
// annotation or a label.
func (c *KotlinChunker) isPrefixed(node *gotreesitter.Node) bool {
	if node.Type(c.lang) != "prefix_expression" || node.NamedChildCount() < 2 {
		return false
	}
	op := node.NamedChild(0).Type(c.lang)
	return op == "annotation" || op == "label"
}

// kotlinHardKeywords are the words Kotlin never accepts as an identifier
// unless backquoted.
var kotlinHardKeywords = map[string]bool{
	"as": true, "break": true, "class": true, "continue": true, "do": true,
	"else": true, "false": true, "for": true, "fun": true, "if": true,
	"in": true, "interface": true, "is": true, "null": true, "object": true,
	"package": true, "return": true, "super": true, "this": true,
	"throw": true, "true": true, "try": true, "typealias": true,
	"typeof": true, "val": true, "var": true, "when": true, "while": true,
}

// misreadKeyword returns the first keyword in node that the grammar read as
// something it cannot be, or "" if there is none: a hard keyword as an
// identifier, or `object` as an object expression with neither a supertype
// nor a body. Neither occurs in a correct parse, so either marks a tree that
// is wrong though it holds no ERROR node.
func (c *KotlinChunker) misreadKeyword(node *gotreesitter.Node, content []byte) string {
	switch node.Type(c.lang) {
	case "simple_identifier":
		if text := GetNodeText(node, content); kotlinHardKeywords[text] {
			return text
		}
		return ""
	case "object_literal":
		if node.NamedChildCount() == 0 {
			return "object"
		}
	}
	for i := 0; i < int(node.NamedChildCount()); i++ {
		if kw := c.misreadKeyword(node.NamedChild(i), content); kw != "" {
			return kw
		}
	}
	return ""
}

// extractType chunks a class, interface, enum class, object or companion
// object, then the members of its body.
func (c *KotlinChunker) extractType(node, outer *gotreesitter.Node, content []byte, path string, chunks *[]semantic.Chunk) string {
	name := GetNodeText(firstChildOfType(node, c.lang, "type_identifier"), content)
	if name == "" && node.Type(c.lang) == "companion_object" {
		// An unnamed companion is called Companion, which is how callers refer to it.
		name = "Companion"
	}
	if name == "" {
		return ""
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
			return c.walk(b, content, path, chunks, name)
		}
	}
	return ""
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
// the body as a lambda. After detached annotations, `class` and `interface`
// come back in the same shape, read as identifiers in place of `object`. Any
// other infix expression is ordinary code and is left alone; in particular
// `object {} to {}` is an anonymous object, whose object_literal owns its
// class body. It reports whether it made a chunk, and what the walk of the
// body reports.
func (c *KotlinChunker) extractBareObject(node, outer *gotreesitter.Node, content []byte, path string, chunks *[]semantic.Chunk) (bool, string) {
	var parts []*gotreesitter.Node
	WalkNamedChildren(node, c.lang, func(child *gotreesitter.Node, nodeType string) {
		if nodeType != "line_comment" && nodeType != "multiline_comment" {
			parts = append(parts, child)
		}
	})
	if len(parts) != 3 {
		return false, ""
	}
	kw, id, body := parts[0], parts[1], parts[2]
	if body.Type(c.lang) != "lambda_literal" {
		return false, ""
	}
	chunkType := semantic.ChunkStruct
	switch {
	case kw.Type(c.lang) == "object_literal" && kw.NamedChildCount() == 0:
	case kw.Type(c.lang) == "simple_identifier" && GetNodeText(kw, content) == "class":
	case kw.Type(c.lang) == "simple_identifier" && GetNodeText(kw, content) == "interface":
		chunkType = semantic.ChunkInterface
	default:
		return false, ""
	}
	name := GetNodeText(id, content)
	*chunks = append(*chunks, c.chunk(node, outer, content, path, chunkType, name))
	if stmts := firstChildOfType(body, c.lang, "statements"); stmts != nil {
		return true, c.walk(stmts, content, path, chunks, name)
	}
	return true, ""
}

// chunk builds the chunk for node, starting at outer when detached
// annotations precede it.
func (c *KotlinChunker) chunk(node, outer *gotreesitter.Node, content []byte, path string, chunkType semantic.ChunkType, name string) semantic.Chunk {
	ch := NodeToChunk(node, content, path, "kotlin", chunkType, name, c.signature(node, content))
	if outer.StartByte() < node.StartByte() {
		ch.Content = TruncateContent(string(content[outer.StartByte():node.EndByte()]), maxChunkSize)
		ch.StartLine = int(outer.StartPoint().Row) + 1
		ch.StartCol = int(outer.StartPoint().Column)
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
// names that class (see walkRefs). Every other receiver (obj.f(), obj?.f(),
// super.f(), this@A.f(), and a this.f() that writes no calls edge) writes a
// calls_by_name with the receiver as written (epic 28.2), a name match the
// resolver never links, since it links on the last name alone. A call to the
// caller's own name, bare or through a this that still names the caller's
// class, is recursion and writes nothing; unlike Python and Rust, a bare m() inside method m is the method itself
// (owner decision, epic 28).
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

// addCall records call when the caller is a function chunk: a calls edge for
// a bare name or a this. method of the caller's own class, a calls_by_name
// for any other receiver, and nothing for recursion (a bare call, or a this.
// that still names the caller's class) or a target with no name.
func (c *KotlinChunker) addCall(call *gotreesitter.Node, content []byte, owners []semantic.Chunk, thisOK bool, refs *[]semantic.ChunkRef) {
	id := innermostChunk(owners, nodeLine(call))
	name, receiver := c.callTarget(call, content)
	if name == "" || !isFunctionChunk(owners, id) {
		return
	}
	if receiver == "" || (receiver == "this" && thisOK) {
		for _, ch := range owners {
			if ch.ID == id && ch.Name == name {
				return
			}
		}
	}
	switch {
	case receiver == "":
		*refs = append(*refs, semantic.ChunkRef{ChunkID: id, RefType: semantic.RefCalls, RefName: name})
	case receiver == "this" && thisOK && containerHasMethod(owners, id, name):
		*refs = append(*refs, semantic.ChunkRef{ChunkID: id, RefType: semantic.RefCalls, RefName: "this." + name})
	default:
		*refs = append(*refs, semantic.ChunkRef{ChunkID: id, RefType: semantic.RefCallsByName, RefName: name, Receiver: receiver})
	}
}

// callTarget returns the name a call calls and its receiver as written: ("f",
// "") for f(), ("f", "this") for this.f(), ("f", "a.b") for a.b.f() or
// a.b?.f(), and ("f", "this@A") for this@A.f(). Both are "" for any other
// target, such as an invoked lambda.
func (c *KotlinChunker) callTarget(call *gotreesitter.Node, content []byte) (name, receiver string) {
	if call.NamedChildCount() == 0 {
		return "", ""
	}
	fn := call.NamedChild(0)
	switch fn.Type(c.lang) {
	case "simple_identifier":
		return GetNodeText(fn, content), ""
	case "navigation_expression":
		if fn.NamedChildCount() != 2 {
			return "", ""
		}
		recv, suffix := fn.NamedChild(0), fn.NamedChild(1)
		if id := firstChildOfType(suffix, c.lang, "simple_identifier"); id != nil {
			if receiver := oneLineReceiver(GetNodeText(recv, content)); receiver != "" {
				return GetNodeText(id, content), receiver
			}
		}
	}
	return "", ""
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
