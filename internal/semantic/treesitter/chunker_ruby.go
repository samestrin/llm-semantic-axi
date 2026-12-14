package treesitter

import (
	"strings"

	"github.com/odvcencio/gotreesitter"
	"github.com/odvcencio/gotreesitter/grammars"
	"github.com/samestrin/llm-semantic-axi/v2/internal/semantic"
)

// RubyChunker uses tree-sitter to parse Ruby source code. Classes are chunked
// as structs and modules as ChunkFile, the type the Rust and C++ chunkers give
// a namespace.
type RubyChunker struct {
	lang *gotreesitter.Language
}

func init() {
	Register(func() semantic.Chunker { return NewRubyChunker() })
}

// NewRubyChunker creates a new tree-sitter based Ruby chunker.
func NewRubyChunker() *RubyChunker {
	return &RubyChunker{lang: grammars.RubyLanguage()}
}

func (c *RubyChunker) SupportedExtensions() []string {
	return []string{"rb"}
}

// language is the language RubyChunker stores on every chunk, whatever the
// file's extension.
func (c *RubyChunker) language(string) string { return "rb" }

func (c *RubyChunker) Chunk(path string, content []byte) ([]semantic.Chunk, error) {
	tree, err := ParseSource(content, c.lang)
	if err != nil {
		return nil, err
	}
	defer tree.Release()

	var chunks []semantic.Chunk
	c.walkNode(tree.RootNode(), content, path, &chunks, false)
	return chunks, TreeError(tree)
}

// walkNode emits a chunk for each class, module and method it reaches. inType
// is true inside a class or module body, which is what makes a def a method
// rather than a top-level function.
func (c *RubyChunker) walkNode(node *gotreesitter.Node, content []byte, path string, chunks *[]semantic.Chunk, inType bool) {
	WalkNamedChildren(node, c.lang, func(child *gotreesitter.Node, nodeType string) {
		switch nodeType {
		case "class":
			c.extractType(child, content, path, chunks, semantic.ChunkStruct)
		case "module":
			c.extractType(child, content, path, chunks, semantic.ChunkFile)
		case "method", "singleton_method":
			t := semantic.ChunkFunction
			if inType || nodeType == "singleton_method" {
				t = semantic.ChunkMethod
			}
			c.add(child, content, path, t, chunks)
		case "singleton_class", "body_statement":
			// `class << self` holds class methods; body_statement wraps every
			// class, module and singleton-class body.
			c.walkNode(child, content, path, chunks, inType)
		case "call":
			// `private def x ... end` passes the def as a call argument.
			if args := GetChildByFieldName(child, "arguments", c.lang); args != nil {
				c.walkNode(args, content, path, chunks, inType)
			}
		}
	})
}

func (c *RubyChunker) extractType(node *gotreesitter.Node, content []byte, path string, chunks *[]semantic.Chunk, t semantic.ChunkType) {
	if !c.add(node, content, path, t, chunks) {
		return
	}
	c.walkNode(node, content, path, chunks, true)
}

// add appends the node as a chunk named by its name field, and reports
// whether it did. A node without a name is dropped: a nameless row cannot be
// searched for or labelled.
func (c *RubyChunker) add(node *gotreesitter.Node, content []byte, path string, t semantic.ChunkType, chunks *[]semantic.Chunk) bool {
	name := GetNodeText(GetChildByFieldName(node, "name", c.lang), content)
	if name == "" {
		return false
	}
	*chunks = append(*chunks, NodeToChunk(node, content, path, "rb", t, name, ExtractSignature(node, content)))
	return true
}

var _ semantic.RefExtractor = (*RubyChunker)(nil)

// ExtractRefs records the calls and requires in Ruby source, in the shape of
// CChunker.ExtractRefs. There are no uses_type edges.
//
// A call belongs to the def around it, found in the syntax tree rather than
// by line, so two methods on one line keep their own calls: a call in a class
// or module body, at the top of a script or in a def the chunker made no chunk
// for has no method to belong to and writes no edge. A call is recorded for a
// call node with a bare method name (f(), f arg, f!) and for self.f when the
// caller's own class or module holds an instance method f and self is still
// its instance (see rubyRefs.visit). A bare identifier is never a call: Ruby
// cannot tell f from a local variable f without the parse-time locals, so a
// call without parentheses to a name the def binds before it writes no edge
// either. A call through any other receiver (obj.f, @x.f, Foo.f, Foo::f, or
// self.f for a method the class does not hold) writes no calls edge, only a
// calls_by_name name match with the receiver text (obj, @x, Foo, self); super
// writes nothing. A call
// from a method to itself, bare or through self, is recursion and writes no
// self-edge: in Ruby a bare f() inside method f is the method itself.
//
// A require or require_relative of a literal path is an imports edge named by
// the path's last segment without .rb, and never a calls edge. It belongs to
// the method it sits in, or else to the file's first named chunk, as in
// GoChunker; one inside a fallback text window writes no edge.
func (c *RubyChunker) ExtractRefs(path string, content []byte, chunks []semantic.Chunk) ([]semantic.ChunkRef, error) {
	var owners, files []semantic.Chunk
	for _, ch := range chunks {
		if ch.Type != semantic.ChunkFile {
			owners = append(owners, ch)
		} else {
			files = append(files, ch)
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

	// A module is chunked as ChunkFile too, so a text window is a ChunkFile
	// chunk no module node starts at.
	modules := map[[2]int]bool{}
	c.collectModules(tree.RootNode(), modules)
	w := &rubyRefs{c: c, content: content, owners: owners}
	for _, ch := range files {
		if !modules[[2]int{ch.StartLine, ch.StartCol}] {
			w.windows = append(w.windows, ch)
		}
	}
	w.visit(tree.RootNode(), rubyScope{})
	return w.refs, nil
}

// rubyRebindingCalls are the methods whose block runs with self rebound to
// another object, so self.f inside it is not the caller's own f.
var rubyRebindingCalls = map[string]bool{
	"instance_eval": true, "instance_exec": true,
	"class_eval": true, "class_exec": true, "module_eval": true, "module_exec": true,
	"define_method": true,
}

// rubyRebindingConstructors are the Class.new-style calls whose block is a
// class body, with self the new class.
var rubyRebindingConstructors = map[string]string{
	"Class": "new", "Module": "new", "Struct": "new", "Data": "define",
}

// rubyScope is what visit knows at a node.
type rubyScope struct {
	// fn is the ID of the method chunk a call here belongs to, or "".
	fn string
	// typeMethods holds the instance methods of the class or module whose
	// body this is; nil outside one and in class << x.
	typeMethods map[string]bool
	// self holds the methods self.f may name: the caller's class's instance
	// methods while self is still its instance, else nil.
	self map[string]bool
	// locals maps each name fn's def binds to the byte offset it is first
	// bound from.
	locals map[string]uint32
}

type rubyRefs struct {
	c               *RubyChunker
	content         []byte
	owners, windows []semantic.Chunk
	refs            []semantic.ChunkRef
}

// visit records the edges at n and below it.
func (w *rubyRefs) visit(n *gotreesitter.Node, s rubyScope) {
	lang := w.c.lang
	switch n.Type(lang) {
	case "class", "module":
		s = rubyScope{typeMethods: w.c.instanceMethods(n, w.content)}
	case "singleton_class":
		// class << x: self is x, and a def here is x's own method.
		s = rubyScope{}
	case "method":
		s = rubyScope{fn: rubyMethodChunk(w.owners, n), self: s.typeMethods, locals: w.c.bindings(n, w.content)}
	case "singleton_method":
		// def self.x: self is the class, not an instance of it.
		s = rubyScope{fn: rubyMethodChunk(w.owners, n), locals: w.c.bindings(n, w.content)}
	case "assignment", "operator_assignment":
		// self.f = v calls the setter f=, not f.
		if left := GetChildByFieldName(n, "left", lang); left != nil && left.Type(lang) == "call" {
			WalkNamedChildren(n, lang, func(child *gotreesitter.Node, _ string) {
				if child == left {
					WalkNamedChildren(left, lang, func(g *gotreesitter.Node, _ string) { w.visit(g, s) })
				} else {
					w.visit(child, s)
				}
			})
			return
		}
	case "call":
		w.addCall(n, s)
		rebinds := w.c.rebindsSelf(n, w.content)
		WalkNamedChildren(n, lang, func(child *gotreesitter.Node, nodeType string) {
			inner := s
			if rebinds && (nodeType == "block" || nodeType == "do_block") {
				inner.self = nil
			}
			w.visit(child, inner)
		})
		return
	}
	WalkNamedChildren(n, lang, func(child *gotreesitter.Node, _ string) { w.visit(child, s) })
}

// addCall records call when its target is a bare method name or a self. method
// of the caller's own class, a call through any other receiver as a
// calls_by_name name match, and a require as an import instead.
func (w *rubyRefs) addCall(call *gotreesitter.Node, s rubyScope) {
	lang := w.c.lang
	method := GetChildByFieldName(call, "method", lang)
	if method == nil || method.Type(lang) != "identifier" {
		return
	}
	name := GetNodeText(method, w.content)
	recv := GetChildByFieldName(call, "receiver", lang)
	switch {
	case recv == nil && (name == "require" || name == "require_relative"):
		w.addRequire(call, s)
		return
	case recv == nil:
		// tree-sitter reads `x -1` as a call even where x is a local, which
		// Ruby does not; with parentheses it is always a call.
		args := GetChildByFieldName(call, "arguments", lang)
		parens := args != nil && strings.HasPrefix(GetNodeText(args, w.content), "(")
		if from, ok := s.locals[name]; ok && !parens && from <= call.StartByte() {
			return
		}
	case recv.Type(lang) == "self" && s.self[name]:
		name = "self." + name
	default:
		if s.fn != "" {
			w.refs = append(w.refs, semantic.ChunkRef{ChunkID: s.fn, RefType: semantic.RefCallsByName, RefName: name, Receiver: GetNodeText(recv, w.content)})
		}
		return
	}
	if s.fn == "" || w.isSelfCall(s.fn, bareName(name)) {
		return
	}
	w.refs = append(w.refs, semantic.ChunkRef{ChunkID: s.fn, RefType: semantic.RefCalls, RefName: name})
}

// isSelfCall reports whether the chunk with this ID is named name.
func (w *rubyRefs) isSelfCall(id, name string) bool {
	for _, ch := range w.owners {
		if ch.ID == id {
			return ch.Name == name
		}
	}
	return false
}

// addRequire records a require of a literal path as an imports edge.
func (w *rubyRefs) addRequire(call *gotreesitter.Node, s rubyScope) {
	name := w.c.requireName(call, w.content)
	if name == "" {
		return
	}
	id := s.fn
	if id == "" {
		if innermostChunk(w.windows, nodeLine(call)) != "" {
			return
		}
		id = w.owners[0].ID
	}
	w.refs = append(w.refs, semantic.ChunkRef{ChunkID: id, RefType: semantic.RefImports, RefName: name})
}

// requireName returns the name a require is recorded under: its literal
// path's last segment without .rb, so require "net/http" gives "http". A
// computed path (a variable or an interpolated string) gives "".
func (c *RubyChunker) requireName(call *gotreesitter.Node, content []byte) string {
	args := GetChildByFieldName(call, "arguments", c.lang)
	if args == nil || args.NamedChildCount() == 0 {
		return ""
	}
	str := args.NamedChild(0)
	if str.Type(c.lang) != "string" || str.NamedChildCount() != 1 || str.NamedChild(0).Type(c.lang) != "string_content" {
		return ""
	}
	text := GetNodeText(str.NamedChild(0), content)
	text = text[strings.LastIndexByte(text, '/')+1:]
	return strings.TrimSuffix(text, ".rb")
}

// rebindsSelf reports whether call's block runs with self rebound: a block
// passed to a rubyRebindingCalls method, or a Class.new-style class body.
func (c *RubyChunker) rebindsSelf(call *gotreesitter.Node, content []byte) bool {
	name := GetNodeText(GetChildByFieldName(call, "method", c.lang), content)
	if rubyRebindingCalls[name] {
		return true
	}
	recv := GetChildByFieldName(call, "receiver", c.lang)
	if recv == nil {
		return false
	}
	if recv.Type(c.lang) == "scope_resolution" { // ::Class.new
		recv = GetChildByFieldName(recv, "name", c.lang)
	}
	return recv != nil && recv.Type(c.lang) == "constant" &&
		rubyRebindingConstructors[GetNodeText(recv, content)] == name
}

// instanceMethods returns the names of the instance methods a class or module
// body defines itself, including one passed to a call (private def f). A def
// self.f, a method in class << self and one of a nested class are not its
// instance methods.
func (c *RubyChunker) instanceMethods(node *gotreesitter.Node, content []byte) map[string]bool {
	methods := map[string]bool{}
	add := func(n *gotreesitter.Node, nodeType string) {
		if nodeType == "method" {
			methods[GetNodeText(GetChildByFieldName(n, "name", c.lang), content)] = true
		}
	}
	body := GetChildByFieldName(node, "body", c.lang)
	if body == nil {
		return methods
	}
	WalkNamedChildren(body, c.lang, func(child *gotreesitter.Node, nodeType string) {
		add(child, nodeType)
		if nodeType == "call" {
			if args := GetChildByFieldName(child, "arguments", c.lang); args != nil {
				WalkNamedChildren(args, c.lang, add)
			}
		}
	})
	return methods
}

// bindings maps each local name a def binds to the byte offset it is first
// bound from: its parameters, an assignment or for target, a rescue variable,
// and the parameters of a block or lambda in it. A def, class or module
// nested in it opens a new scope and is skipped. Treating a block's names as
// bound for the rest of the def can only drop an edge, never add one.
func (c *RubyChunker) bindings(def *gotreesitter.Node, content []byte) map[string]uint32 {
	locals := map[string]uint32{}
	bind := func(id *gotreesitter.Node) {
		if id == nil || id.Type(c.lang) != "identifier" {
			return
		}
		name := GetNodeText(id, content)
		if from, ok := locals[name]; !ok || id.StartByte() < from {
			locals[name] = id.StartByte()
		}
	}
	var params, targets func(n *gotreesitter.Node)
	params = func(n *gotreesitter.Node) {
		WalkNamedChildren(n, c.lang, func(p *gotreesitter.Node, nodeType string) {
			switch nodeType {
			case "identifier":
				bind(p)
			case "destructured_parameter":
				params(p)
			default:
				bind(GetChildByFieldName(p, "name", c.lang))
			}
		})
	}
	targets = func(n *gotreesitter.Node) {
		switch n.Type(c.lang) {
		case "identifier":
			bind(n)
		case "left_assignment_list", "destructured_left_assignment", "rest_assignment", "exception_variable":
			WalkNamedChildren(n, c.lang, func(t *gotreesitter.Node, _ string) { targets(t) })
		}
	}
	var walk func(n *gotreesitter.Node)
	walk = func(n *gotreesitter.Node) {
		WalkNamedChildren(n, c.lang, func(child *gotreesitter.Node, nodeType string) {
			switch nodeType {
			case "method", "singleton_method", "class", "module", "singleton_class":
				return
			case "method_parameters", "block_parameters", "lambda_parameters":
				params(child)
				return
			case "assignment", "operator_assignment":
				targets(GetChildByFieldName(child, "left", c.lang))
			case "for":
				targets(GetChildByFieldName(child, "pattern", c.lang))
			case "exception_variable":
				targets(child)
			}
			walk(child)
		})
	}
	walk(def)
	return locals
}

// collectModules adds the start (1-based line, column) of every module node.
func (c *RubyChunker) collectModules(node *gotreesitter.Node, starts map[[2]int]bool) {
	WalkNamedChildren(node, c.lang, func(child *gotreesitter.Node, nodeType string) {
		if nodeType == "module" {
			at := child.StartPoint()
			starts[[2]int{int(at.Row) + 1, int(at.Column)}] = true
		}
		c.collectModules(child, starts)
	})
}

// rubyMethodChunk returns the ID of the function or method chunk the chunker
// made from this def, matched by where it starts, or "" if it made none.
func rubyMethodChunk(owners []semantic.Chunk, def *gotreesitter.Node) string {
	at := def.StartPoint()
	for _, ch := range owners {
		if (ch.Type == semantic.ChunkFunction || ch.Type == semantic.ChunkMethod) &&
			ch.StartLine == int(at.Row)+1 && ch.StartCol == int(at.Column) {
			return ch.ID
		}
	}
	return ""
}
