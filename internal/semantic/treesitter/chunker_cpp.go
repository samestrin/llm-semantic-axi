package treesitter

import (
	"strings"

	"github.com/odvcencio/gotreesitter"
	"github.com/odvcencio/gotreesitter/grammars"
	"github.com/samestrin/llm-semantic-axi/v2/internal/semantic"
)

// CppChunker uses tree-sitter to parse C++ source code. It also owns `.h`: the
// C++ grammar parses C headers, and a header it rejects falls back to text
// windows through the registry's wrapper.
type CppChunker struct {
	lang *gotreesitter.Language
}

func init() {
	Register(func() semantic.Chunker { return NewCppChunker() })
}

// NewCppChunker creates a new tree-sitter based C++ chunker.
func NewCppChunker() *CppChunker {
	return &CppChunker{lang: grammars.CppLanguage()}
}

func (c *CppChunker) SupportedExtensions() []string {
	return []string{"cpp", "cxx", "cc", "hpp", "hxx", "hh", "h"}
}

// language is the language CppChunker stores on every chunk, whatever the
// file's extension.
func (c *CppChunker) language(string) string { return "cpp" }

func (c *CppChunker) Chunk(path string, content []byte) ([]semantic.Chunk, error) {
	tree, err := ParseSource(content, c.lang)
	if err != nil {
		return nil, err
	}
	defer tree.Release()

	var chunks []semantic.Chunk
	c.walk(tree.RootNode(), content, path, &chunks, "")
	return chunks, TreeError(tree)
}

// walk visits the declarations of a scope: the file, a namespace body, an
// extern "C" block, or a class body.
func (c *CppChunker) walk(node *gotreesitter.Node, content []byte, path string, chunks *[]semantic.Chunk, enclosing string) {
	WalkNamedChildren(node, c.lang, func(child *gotreesitter.Node, nodeType string) {
		c.visit(child, child, nodeType, content, path, chunks, enclosing)
	})
}

// visit emits the chunk for one declaration. `outer` is the node whose range
// the chunk should cover: a template_declaration wraps the class or function
// it templates, otherwise it is the node itself.
func (c *CppChunker) visit(node, outer *gotreesitter.Node, nodeType string, content []byte, path string, chunks *[]semantic.Chunk, enclosing string) {
	switch nodeType {
	case "template_declaration":
		WalkNamedChildren(node, c.lang, func(inner *gotreesitter.Node, innerType string) {
			switch innerType {
			case "function_definition", "class_specifier", "struct_specifier", "union_specifier":
				c.visit(inner, node, innerType, content, path, chunks, enclosing)
			}
		})
	case "function_definition":
		c.extractFunction(node, outer, content, path, chunks, enclosing)
	case "class_specifier", "struct_specifier", "union_specifier":
		c.extractClass(node, outer, content, path, chunks)
	case "enum_specifier":
		c.extractNamed(node, outer, content, path, chunks, semantic.ChunkStruct, "enumerator_list")
	case "type_definition":
		// Named by the typedef declarator, covering the whole typedef, as the
		// C chunker does. This is what names `typedef struct {..} P;`.
		if name, _ := c.declaratorName(GetChildByFieldName(node, "declarator", c.lang), content); name != "" {
			*chunks = append(*chunks, NodeToChunk(outer, content, path, "cpp", semantic.ChunkStruct, name, ExtractSignature(outer, content)))
		}
	case "namespace_definition":
		c.extractNamespace(node, content, path, chunks)
	case "preproc_ifdef", "preproc_if", "preproc_else", "preproc_elif", "preproc_elifdef":
		// Include guards wrap a whole header: everything inside is file scope.
		c.walk(node, content, path, chunks, enclosing)
	case "linkage_specification":
		if body := firstChildOfType(node, c.lang, "declaration_list"); body != nil {
			c.walk(body, content, path, chunks, enclosing)
		}
	}
}

func (c *CppChunker) extractFunction(node, outer *gotreesitter.Node, content []byte, path string, chunks *[]semantic.Chunk, enclosing string) {
	name, qualified := c.declaratorName(GetChildByFieldName(node, "declarator", c.lang), content)
	if name == "" {
		return
	}
	chunkType := semantic.ChunkFunction
	if enclosing != "" || qualified {
		chunkType = semantic.ChunkMethod
	}
	*chunks = append(*chunks, NodeToChunk(outer, content, path, "cpp", chunkType, name, ExtractSignature(outer, content)))
}

// extractClass emits a class, struct or union that has a body, then walks the
// body for its methods. A forward declaration (`class Fwd;`) has no body and
// no code, so it is not a chunk.
func (c *CppChunker) extractClass(node, outer *gotreesitter.Node, content []byte, path string, chunks *[]semantic.Chunk) {
	body := firstChildOfType(node, c.lang, "field_declaration_list")
	if body == nil {
		return
	}
	name := GetNodeText(GetChildByFieldName(node, "name", c.lang), content)
	if name == "" {
		return
	}
	*chunks = append(*chunks, NodeToChunk(outer, content, path, "cpp", semantic.ChunkStruct, name, ExtractSignature(outer, content)))
	c.walk(body, content, path, chunks, name)
}

func (c *CppChunker) extractNamed(node, outer *gotreesitter.Node, content []byte, path string, chunks *[]semantic.Chunk, chunkType semantic.ChunkType, bodyType string) {
	if firstChildOfType(node, c.lang, bodyType) == nil {
		return
	}
	name := GetNodeText(GetChildByFieldName(node, "name", c.lang), content)
	if name == "" {
		return
	}
	*chunks = append(*chunks, NodeToChunk(outer, content, path, "cpp", chunkType, name, ExtractSignature(outer, content)))
}

// extractNamespace emits a namespace that has a body as a file-type chunk
// (as the Rust chunker does for `mod`) and walks into it. An anonymous
// namespace has no name to search by, so it is walked but not emitted.
func (c *CppChunker) extractNamespace(node *gotreesitter.Node, content []byte, path string, chunks *[]semantic.Chunk) {
	body := firstChildOfType(node, c.lang, "declaration_list")
	if body == nil {
		return
	}
	if nameNode := GetChildByFieldName(node, "name", c.lang); nameNode != nil {
		*chunks = append(*chunks, NodeToChunk(node, content, path, "cpp", semantic.ChunkFile, GetNodeText(nameNode, content), ExtractSignature(node, content)))
	}
	c.walk(body, content, path, chunks, "")
}

// declaratorName digs the callable's own name out of a declarator, through
// pointer, reference and parenthesised wrappers. It reports whether the name
// was qualified (`Foo::bar`), which marks an out-of-line method definition.
func (c *CppChunker) declaratorName(d *gotreesitter.Node, content []byte) (name string, qualified bool) {
	for d != nil {
		switch d.Type(c.lang) {
		case "function_declarator", "pointer_declarator", "reference_declarator", "parenthesized_declarator", "array_declarator":
			next := GetChildByFieldName(d, "declarator", c.lang)
			if next == nil && d.NamedChildCount() > 0 {
				next = d.NamedChild(0)
			}
			d = next
		default:
			text := GetNodeText(d, content)
			if i := strings.LastIndex(text, "::"); i >= 0 {
				return text[i+2:], true
			}
			return text, false
		}
	}
	return "", false
}

func firstChildOfType(node *gotreesitter.Node, lang *gotreesitter.Language, want string) *gotreesitter.Node {
	var found *gotreesitter.Node
	WalkNamedChildren(node, lang, func(child *gotreesitter.Node, nodeType string) {
		if found == nil && nodeType == want {
			found = child
		}
	})
	return found
}

var _ semantic.RefExtractor = (*CppChunker)(nil)

// ExtractRefs records the calls and includes in C++ source by CChunker's
// rules, plus a this-> call. There are no uses_type edges.
//
// A call belongs to the function_definition around it, found in the syntax
// tree, so a call in a field initialiser, at namespace scope or in a fallback
// text window has no function to belong to and writes no edge. A call is
// recorded for a bare name (helper()), dropped as in C when the name is bound
// locally in the caller (see cScope), is a function-like macro this file
// defines, or names the caller itself. this->f() is recorded as this.f only
// when the caller's own class holds a method f in this file, as Java, C# and
// Kotlin do (epic 28 Q1). No other target writes a calls edge: the resolver
// links on the last name alone, so obj.f(), p->f(), Type::f(), f<T>() and an
// explicit operator call would link to whatever lone chunk shares that name.
// Instead obj.f(), p->f(), any other this->f(), Type::f() and ns::f() are
// recorded as a calls_by_name name match with the receiver text before the
// method (obj, p, this, Type, a::B); f<T>() and an operator call write
// nothing.
//
// An #include is named by cIncludeName and belongs to the function_definition
// it sits in, or else to the file's first named chunk; one inside a text
// window writes no edge.
func (c *CppChunker) ExtractRefs(path string, content []byte, chunks []semantic.Chunk) ([]semantic.ChunkRef, error) {
	var owners, windows []semantic.Chunk
	for _, ch := range chunks {
		switch {
		case ch.Type != semantic.ChunkFile:
			owners = append(owners, ch)
		case ch.Signature == "":
			// A namespace is a file chunk too, but it carries its
			// signature; a text window has none.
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

	w := &cppRefWalk{c: c, content: content, owners: owners, windows: windows,
		macros: map[string]bool{}, classes: map[string][]*gotreesitter.Node{}}
	w.collect(tree.RootNode())
	w.walk(tree.RootNode(), nil, "", nil, nil)
	return w.refs, nil
}

type cppRefWalk struct {
	c       *CppChunker
	content []byte
	owners  []semantic.Chunk
	windows []semantic.Chunk
	// macros holds every function-like macro the file defines, classes every
	// class, struct or union with a body, by name.
	macros  map[string]bool
	classes map[string][]*gotreesitter.Node
	refs    []semantic.ChunkRef
}

func (w *cppRefWalk) collect(node *gotreesitter.Node) {
	lang := w.c.lang
	WalkNamedChildren(node, lang, func(child *gotreesitter.Node, nodeType string) {
		switch nodeType {
		case "preproc_function_def":
			w.macros[GetNodeText(GetChildByFieldName(child, "name", lang), w.content)] = true
		case "class_specifier", "struct_specifier", "union_specifier":
			if name := GetNodeText(GetChildByFieldName(child, "name", lang), w.content); name != "" && GetChildByFieldName(child, "body", lang) != nil {
				w.classes[name] = append(w.classes[name], child)
			}
		}
		w.collect(child)
	})
}

// walk visits node's children. fn is the ID of the chunk of the function
// around them, "" when there is none; self is the class this-> names there,
// nil when it is not known; member is the class whose body node is, so a
// function_definition met there is one of its methods.
func (w *cppRefWalk) walk(node *gotreesitter.Node, scopes []cScope, fn string, self, member *gotreesitter.Node) {
	WalkNamedChildren(node, w.c.lang, func(child *gotreesitter.Node, nodeType string) {
		w.visit(child, child, nodeType, scopes, fn, self, member)
	})
}

// visit handles one node met by walk. outer is the node a function's chunk
// covers: the template_declaration around it, or the node itself.
func (w *cppRefWalk) visit(node, outer *gotreesitter.Node, nodeType string, scopes []cScope, fn string, self, member *gotreesitter.Node) {
	lang := w.c.lang
	switch nodeType {
	case "call_expression":
		w.call(node, scopes, fn, self)

	case "preproc_include":
		id := fn
		if id == "" {
			if innermostChunk(w.windows, nodeLine(node)) != "" {
				return
			}
			id = w.owners[0].ID
		}
		if name := cIncludeName(GetChildByFieldName(node, "path", lang), lang, w.content); name != "" {
			w.refs = append(w.refs, semantic.ChunkRef{ChunkID: id, RefType: semantic.RefImports, RefName: name})
		}
		return

	case "template_declaration":
		WalkNamedChildren(node, lang, func(inner *gotreesitter.Node, innerType string) {
			w.visit(inner, node, innerType, scopes, fn, self, member)
		})
		return

	case "function_definition":
		w.function(node, outer, scopes, member)
		return

	case "class_specifier", "struct_specifier", "union_specifier":
		// A field initialiser runs in no function, and this inside a class
		// nested in a function names that class.
		if body := GetChildByFieldName(node, "body", lang); body != nil {
			w.walk(body, scopes, "", nil, node)
		}
		return

	case "lambda_expression":
		// A lambda keeps this; its parameters and init captures bind in its
		// body alone.
		scope := cScope{}
		if d := GetChildByFieldName(node, "declarator", lang); d != nil {
			w.bindParameters(scope, GetChildByFieldName(d, "parameters", lang))
		}
		if captures := GetChildByFieldName(node, "captures", lang); captures != nil {
			WalkNamedChildren(captures, lang, func(capture *gotreesitter.Node, t string) {
				if t == "lambda_capture_initializer" {
					scope[GetNodeText(GetChildByFieldName(capture, "left", lang), w.content)] = 0
				}
			})
		}
		w.walk(node, append(scopes[:len(scopes):len(scopes)], scope), fn, self, nil)
		return

	case "compound_statement", "for_statement", "for_range_loop", "if_statement", "while_statement", "switch_statement", "catch_clause":
		w.walk(node, append(scopes[:len(scopes):len(scopes)], w.statementScope(node, nodeType)), fn, self, nil)
		return
	}
	w.walk(node, scopes, fn, self, member)
}

// statementScope returns what a block or statement binds: a block its
// declarations from where each is made, a for statement its init declaration,
// a range-for its loop variable, an if, while or switch the declarations in
// its condition, and a catch clause its parameter, the last four for the
// whole statement.
func (w *cppRefWalk) statementScope(stmt *gotreesitter.Node, nodeType string) cScope {
	lang := w.c.lang
	scope := cScope{}
	switch nodeType {
	case "for_range_loop":
		if name := cppBoundName(GetChildByFieldName(stmt, "declarator", lang), lang, w.content); name != "" {
			scope[name] = 0
		}
	case "catch_clause":
		w.bindParameters(scope, GetChildByFieldName(stmt, "parameters", lang))
	case "if_statement", "while_statement", "switch_statement":
		if cond := GetChildByFieldName(stmt, "condition", lang); cond != nil {
			WalkNamedChildren(cond, lang, func(d *gotreesitter.Node, t string) {
				if t == "declaration" {
					w.bindDeclaration(scope, d, 0)
				}
			})
		}
	default:
		WalkNamedChildren(stmt, lang, func(d *gotreesitter.Node, t string) {
			if t == "declaration" {
				from := d.StartByte()
				if nodeType == "for_statement" {
					from = 0
				}
				w.bindDeclaration(scope, d, from)
			}
		})
	}
	return scope
}

// function walks one function_definition. outer is the node its chunk
// covers: the template_declaration around it, or the definition itself.
func (w *cppRefWalk) function(def, outer *gotreesitter.Node, scopes []cScope, member *gotreesitter.Node) {
	lang := w.c.lang
	declarator := GetChildByFieldName(def, "declarator", lang)
	self := member
	if self == nil {
		self = w.ownClass(declarator)
	}
	// Parameters bind for the whole body.
	scope := cScope{}
	for d := declarator; d != nil; {
		if d.Type(lang) == "function_declarator" {
			w.bindParameters(scope, GetChildByFieldName(d, "parameters", lang))
			break
		}
		d = GetChildByFieldName(d, "declarator", lang)
	}
	// A definition the chunker made no chunk for (a method of a local class)
	// has no caller to write an edge from.
	w.walk(def, append(scopes[:len(scopes):len(scopes)], scope), w.chunkAt(outer), self, nil)
}

// chunkAt returns the ID of the function or method chunk the chunker made
// from the node starting where outer does, or "".
func (w *cppRefWalk) chunkAt(outer *gotreesitter.Node) string {
	at := outer.StartPoint()
	for _, ch := range w.owners {
		if (ch.Type == semantic.ChunkFunction || ch.Type == semantic.ChunkMethod) && ch.StartLine == int(at.Row)+1 && ch.StartCol == int(at.Column) {
			return ch.ID
		}
	}
	return ""
}

// ownClass returns the class an out-of-line definition (Foo::bar, n::Foo::bar,
// Foo<T>::bar) belongs to: the class named by the last qualifier, when this
// file holds exactly one class body of that name. Otherwise it returns nil.
func (w *cppRefWalk) ownClass(declarator *gotreesitter.Node) *gotreesitter.Node {
	lang := w.c.lang
	d := declarator
	for d != nil && d.Type(lang) != "qualified_identifier" {
		next := GetChildByFieldName(d, "declarator", lang)
		if next == nil && d.NamedChildCount() > 0 {
			next = d.NamedChild(0)
		}
		d = next
	}
	var scope *gotreesitter.Node
	for d != nil && d.Type(lang) == "qualified_identifier" {
		scope = GetChildByFieldName(d, "scope", lang)
		d = GetChildByFieldName(d, "name", lang)
	}
	if scope == nil {
		return nil
	}
	if scope.Type(lang) == "template_type" {
		scope = GetChildByFieldName(scope, "name", lang)
	}
	if found := w.classes[GetNodeText(scope, w.content)]; len(found) == 1 {
		return found[0]
	}
	return nil
}

// call records the edge for one call_expression, if it names a target the
// index can resolve.
func (w *cppRefWalk) call(call *gotreesitter.Node, scopes []cScope, fn string, self *gotreesitter.Node) {
	if fn == "" {
		return
	}
	lang := w.c.lang
	target := GetChildByFieldName(call, "function", lang)
	if target == nil {
		return
	}
	var name string
	switch target.Type(lang) {
	case "identifier":
		name = GetNodeText(target, w.content)
		if w.macros[name] || cShadows(scopes, name, call.StartByte()) {
			return
		}
		// A data member of the caller's own class is called like a local.
		if _, fields := w.members(self); fields[name] {
			return
		}
	case "field_expression":
		method, recv := cFieldCall(target, lang, w.content)
		if method == "" {
			return
		}
		if methods, _ := w.members(self); recv != "this" || !methods[method] {
			w.nameMatch(fn, method, recv)
			return
		}
		name = "this." + method
	case "qualified_identifier":
		// Type::f() or ns::f(): the scope is the receiver, through every
		// qualifier, and the last name the method.
		last := target
		for {
			next := GetChildByFieldName(last, "name", lang)
			if next == nil || next.Type(lang) != "qualified_identifier" {
				break
			}
			last = next
		}
		scope := GetChildByFieldName(last, "scope", lang)
		method := GetChildByFieldName(last, "name", lang)
		if scope != nil && method != nil && method.Type(lang) == "identifier" {
			w.nameMatch(fn, GetNodeText(method, w.content), string(w.content[target.StartByte():scope.EndByte()]))
		}
		return
	default:
		return
	}
	if javaIsRecursion(w.owners, fn, name) {
		return
	}
	w.refs = append(w.refs, semantic.ChunkRef{ChunkID: fn, RefType: semantic.RefCalls, RefName: name})
}

// nameMatch records a call through a receiver as a calls_by_name name match.
func (w *cppRefWalk) nameMatch(fn, method, recv string) {
	w.refs = append(w.refs, semantic.ChunkRef{ChunkID: fn, RefType: semantic.RefCallsByName, RefName: method, Receiver: recv})
}

// members returns the names of the member functions and of the data members
// class's own body declares, through #ifdef and template wrappers; a nested
// class's members are not its own.
func (w *cppRefWalk) members(class *gotreesitter.Node) (methods, fields map[string]bool) {
	methods, fields = map[string]bool{}, map[string]bool{}
	if class == nil {
		return methods, fields
	}
	lang := w.c.lang
	var scan func(node *gotreesitter.Node)
	scan = func(node *gotreesitter.Node) {
		WalkNamedChildren(node, lang, func(member *gotreesitter.Node, t string) {
			switch t {
			case "template_declaration", "preproc_if", "preproc_ifdef", "preproc_else", "preproc_elif", "preproc_elifdef":
				scan(member)
			case "function_definition", "field_declaration", "declaration":
				for i := 0; i < member.ChildCount(); i++ {
					if member.FieldNameForChild(i, lang) != "declarator" {
						continue
					}
					d := member.Child(i)
					if name := cppMethodName(d, lang, w.content); name != "" {
						methods[name] = true
					} else if t == "field_declaration" {
						if name := cppBoundName(d, lang, w.content); name != "" {
							fields[name] = true
						}
					}
				}
			}
		})
	}
	scan(GetChildByFieldName(class, "body", lang))
	return methods, fields
}

// cppMethodName returns the name a member declarator declares when it
// declares a member function (through pointer or reference return types), or
// "" for a data member, including a function pointer.
func cppMethodName(d *gotreesitter.Node, lang *gotreesitter.Language, content []byte) string {
	for d != nil {
		switch d.Type(lang) {
		case "function_declarator":
			inner := GetChildByFieldName(d, "declarator", lang)
			if inner != nil && (inner.Type(lang) == "field_identifier" || inner.Type(lang) == "identifier") {
				return GetNodeText(inner, content)
			}
			return ""
		case "pointer_declarator", "reference_declarator":
			next := GetChildByFieldName(d, "declarator", lang)
			if next == nil && d.NamedChildCount() > 0 {
				next = d.NamedChild(d.NamedChildCount() - 1)
			}
			d = next
		default:
			return ""
		}
	}
	return ""
}

// bindParameters binds each name a parameter list declares, for the whole
// scope.
func (w *cppRefWalk) bindParameters(scope cScope, params *gotreesitter.Node) {
	if params == nil {
		return
	}
	WalkNamedChildren(params, w.c.lang, func(p *gotreesitter.Node, _ string) {
		if name := cppBoundName(GetChildByFieldName(p, "declarator", w.c.lang), w.c.lang, w.content); name != "" {
			scope[name] = 0
		}
	})
}

// bindDeclaration binds each variable a declaration declares, from byte from.
// A block-scope prototype (void h();) declares the function h itself, not a
// local, so it binds nothing.
func (w *cppRefWalk) bindDeclaration(scope cScope, decl *gotreesitter.Node, from uint32) {
	lang := w.c.lang
	for i := 0; i < decl.ChildCount(); i++ {
		if decl.FieldNameForChild(i, lang) != "declarator" {
			continue
		}
		d := decl.Child(i)
		if d.Type(lang) == "init_declarator" {
			d = GetChildByFieldName(d, "declarator", lang)
		}
		if d == nil || cppDeclaresFunction(d, lang) {
			continue
		}
		if name := cppBoundName(d, lang, w.content); name != "" {
			scope[name] = from
		}
	}
}

// cppDeclaresFunction reports whether a declarator declares a function: one
// whose function_declarator wraps its identifier directly, so void (*h)() is a
// pointer and void h() a function.
func cppDeclaresFunction(d *gotreesitter.Node, lang *gotreesitter.Language) bool {
	for d != nil {
		next := GetChildByFieldName(d, "declarator", lang)
		if next == nil && d.NamedChildCount() > 0 {
			next = d.NamedChild(0)
		}
		if d.Type(lang) == "function_declarator" && next != nil && next.Type(lang) == "identifier" {
			return true
		}
		d = next
	}
	return false
}

// cppBoundName unwraps pointer, reference, array, function, variadic and
// parenthesized declarators down to the identifier, or the field identifier,
// being declared.
func cppBoundName(d *gotreesitter.Node, lang *gotreesitter.Language, content []byte) string {
	for d != nil {
		if t := d.Type(lang); t == "identifier" || t == "field_identifier" {
			return GetNodeText(d, content)
		}
		next := GetChildByFieldName(d, "declarator", lang)
		if next == nil && d.NamedChildCount() > 0 {
			next = d.NamedChild(0)
		}
		d = next
	}
	return ""
}
