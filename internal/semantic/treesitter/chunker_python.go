package treesitter

import (
	"strings"

	"github.com/odvcencio/gotreesitter"
	"github.com/odvcencio/gotreesitter/grammars"
	"github.com/samestrin/llm-semantic-axi/v2/internal/semantic"
)

// PythonChunker uses tree-sitter to parse Python source code into semantic chunks.
type PythonChunker struct {
	lang *gotreesitter.Language
}

func init() {
	Register(func() semantic.Chunker { return NewPythonChunker() })
}

// NewPythonChunker creates a new tree-sitter based Python chunker.
func NewPythonChunker() *PythonChunker {
	return &PythonChunker{
		lang: grammars.PythonLanguage(),
	}
}

func (c *PythonChunker) SupportedExtensions() []string {
	return []string{"py", "pyw", "pyi"}
}

// language is the language PythonChunker stores on every chunk, whatever the
// file's extension.
func (c *PythonChunker) language(string) string { return "py" }

func (c *PythonChunker) Chunk(path string, content []byte) ([]semantic.Chunk, error) {
	tree, err := ParseSource(content, c.lang)
	if err != nil {
		return nil, err
	}
	defer tree.Release()

	var chunks []semantic.Chunk
	root := tree.RootNode()

	c.walkNode(root, content, path, &chunks, "")
	return chunks, TreeError(tree)
}

func (c *PythonChunker) walkNode(node *gotreesitter.Node, content []byte, path string, chunks *[]semantic.Chunk, enclosingClass string) {
	WalkNamedChildren(node, c.lang, func(child *gotreesitter.Node, nodeType string) {
		switch nodeType {
		case "function_definition":
			c.extractFunction(child, content, path, chunks, enclosingClass)

		case "class_definition":
			c.extractClass(child, content, path, chunks)

		case "decorated_definition":
			// Look at the definition inside the decorator
			defNode := GetChildByFieldName(child, "definition", c.lang)
			if defNode != nil {
				defType := defNode.Type(c.lang)
				switch defType {
				case "function_definition":
					c.extractFunction(child, content, path, chunks, enclosingClass)
				case "class_definition":
					c.extractClass(defNode, content, path, chunks)
				}
			}
		}
	})
}

func (c *PythonChunker) extractFunction(node *gotreesitter.Node, content []byte, path string, chunks *[]semantic.Chunk, enclosingClass string) {
	// For decorated_definition, the actual function is inside
	funcNode := node
	if node.Type(c.lang) == "decorated_definition" {
		if defNode := GetChildByFieldName(node, "definition", c.lang); defNode != nil {
			funcNode = defNode
		}
	}

	nameNode := GetChildByFieldName(funcNode, "name", c.lang)
	name := GetNodeText(nameNode, content)
	if name == "" {
		return
	}

	chunkType := semantic.ChunkFunction
	if enclosingClass != "" {
		chunkType = semantic.ChunkMethod
	}

	sig := ExtractSignature(funcNode, content)

	chunk := NodeToChunk(node, content, path, "py", chunkType, name, sig)
	*chunks = append(*chunks, chunk)
}

func (c *PythonChunker) extractClass(node *gotreesitter.Node, content []byte, path string, chunks *[]semantic.Chunk) {
	nameNode := GetChildByFieldName(node, "name", c.lang)
	className := GetNodeText(nameNode, content)
	if className == "" {
		return
	}

	sig := ExtractSignature(node, content)
	chunk := NodeToChunk(node, content, path, "py", semantic.ChunkStruct, className, sig)
	*chunks = append(*chunks, chunk)

	// Also extract methods inside the class body
	bodyNode := GetChildByFieldName(node, "body", c.lang)
	if bodyNode != nil {
		c.walkNode(bodyNode, content, path, chunks, className)
	}
}

var _ semantic.RefExtractor = (*PythonChunker)(nil)

// ExtractRefs records the calls and imports in Python source, in the shape of
// GoChunker.ExtractRefs, with two differences. There are no uses_type edges:
// a Python attribute access is not a type use. And each edge belongs to the
// innermost chunk around it, because a class chunk spans its methods and would
// otherwise "call" everything they call.
//
// A call is recorded for a bare name (helper()) and for a self. or cls.
// receiver (self.save()); other receivers name nothing the index can resolve,
// so a call through one (obj.get()) is a calls_by_name name match with its
// receiver (receiverCall) instead.
// A bare call is dropped when an enclosing function, lambda or comprehension
// binds that name, or the class body the call sits directly in has bound it
// before the call (see pythonFunctionScope and pythonClassScope), unless a
// global statement keeps it module-bound.
// No edge is attributed to the text windows the fallback puts in place of code
// the grammar could not parse.
func (c *PythonChunker) ExtractRefs(path string, content []byte, chunks []semantic.Chunk) ([]semantic.ChunkRef, error) {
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
	c.walkRefs(tree.RootNode(), content, owners, windows, nil, &refs)
	return refs, nil
}

func (c *PythonChunker) walkRefs(node *gotreesitter.Node, content []byte, owners, windows []semantic.Chunk, scopes []pythonScope, refs *[]semantic.ChunkRef) {
	WalkNamedChildren(node, c.lang, func(child *gotreesitter.Node, _ string) {
		c.visitRefs(child, content, owners, windows, scopes, refs)
	})
}

// visitRefs records the refs in node itself and everything under it.
func (c *PythonChunker) visitRefs(node *gotreesitter.Node, content []byte, owners, windows []semantic.Chunk, scopes []pythonScope, refs *[]semantic.ChunkRef) {
	switch node.Type(c.lang) {
	case "call":
		id := innermostChunk(owners, nodeLine(node))
		name := c.callName(node, content)
		if id == "" {
			// A module-level call (main() under the __main__ guard)
			// belongs to the file's first chunk, as imports do. It is
			// not recursion, so the own-name filter does not apply.
			// The only scopes here are module-level lambdas and
			// comprehensions, and their bindings still shadow it.
			// One inside a fallback text window is code the grammar
			// could not parse, so it gets no edge.
			if name != "" && !pythonScopeShadows(scopes, name, node.StartByte()) && innermostChunk(windows, nodeLine(node)) == "" {
				*refs = append(*refs, semantic.ChunkRef{ChunkID: owners[0].ID, RefType: semantic.RefCalls, RefName: name})
			}
		} else if name != "" && !pythonScopeShadows(scopes, name, node.StartByte()) && !isRecursion(owners, id, name) {
			*refs = append(*refs, semantic.ChunkRef{ChunkID: id, RefType: semantic.RefCalls, RefName: name})
		}
		if name == "" {
			// A name match is attributed as a call is, but no binding
			// shadows an attribute and the recursion rule does not
			// apply: store.save() inside save is another object's save.
			if method, receiver := c.receiverCall(node, content); method != "" {
				if id == "" && innermostChunk(windows, nodeLine(node)) == "" {
					id = owners[0].ID
				}
				if id != "" {
					*refs = append(*refs, semantic.ChunkRef{ChunkID: id, RefType: semantic.RefCallsByName, RefName: method, Receiver: receiver})
				}
			}
		}

	case "function_definition", "lambda":
		// Parameters bind only in the body; defaults, decorators and
		// annotations run in the enclosing scope.
		body := GetChildByFieldName(node, "body", c.lang)
		var scope pythonScope
		if node.Type(c.lang) == "lambda" {
			scope = c.pythonLambdaScope(node, content)
		} else {
			scope = c.pythonFunctionScope(node, content)
		}
		bodyScopes := pushPythonScope(scopes, scope)
		WalkNamedChildren(node, c.lang, func(part *gotreesitter.Node, _ string) {
			partScopes := scopes
			if part == body {
				partScopes = bodyScopes
			}
			c.visitRefs(part, content, owners, windows, partScopes, refs)
		})
		return

	case "class_definition":
		// The class body's own bindings shadow only its direct statements;
		// the bases and keyword arguments run in the enclosing scope.
		body := GetChildByFieldName(node, "body", c.lang)
		scope := c.pythonClassScope(node, content)
		bodyScopes := pushPythonScope(scopes, scope)
		WalkNamedChildren(node, c.lang, func(part *gotreesitter.Node, _ string) {
			partScopes := scopes
			if part == body {
				partScopes = bodyScopes
			}
			c.visitRefs(part, content, owners, windows, partScopes, refs)
		})
		return

	case "list_comprehension", "set_comprehension", "dictionary_comprehension", "generator_expression":
		// Iteration variables bind only inside the comprehension. Its
		// first iterable runs in the enclosing scope; every later part,
		// including later iterables and conditions, runs inside.
		scope := newPythonScope()
		var first *gotreesitter.Node
		WalkNamedChildren(node, c.lang, func(part *gotreesitter.Node, nodeType string) {
			if nodeType == "for_in_clause" {
				c.bindPythonTarget(scope, GetChildByFieldName(part, "left", c.lang), content)
				if first == nil {
					first = GetChildByFieldName(part, "right", c.lang)
				}
			}
		})
		innerScopes := pushPythonScope(scopes, scope)
		var walk func(*gotreesitter.Node)
		walk = func(n *gotreesitter.Node) {
			WalkNamedChildren(n, c.lang, func(part *gotreesitter.Node, nodeType string) {
				switch {
				case part == first:
					c.visitRefs(part, content, owners, windows, scopes, refs)
				case nodeType == "for_in_clause":
					walk(part)
				default:
					c.visitRefs(part, content, owners, windows, innerScopes, refs)
				}
			})
		}
		walk(node)
		return

	case "import_statement", "import_from_statement":
		// A top-level import belongs to the file's first chunk, as in
		// GoChunker; one inside a function belongs to that function.
		id := innermostChunk(owners, nodeLine(node))
		if id == "" {
			id = owners[0].ID
		}
		for _, name := range c.importNames(node, content) {
			*refs = append(*refs, semantic.ChunkRef{ChunkID: id, RefType: semantic.RefImports, RefName: name})
		}
		return
	}
	c.walkRefs(node, content, owners, windows, scopes, refs)
}

type pythonScope struct {
	// definitions maps each bound name to the byte offsets where it is bound
	// or unbound. Only a class scope reads the offsets: a function's names
	// are local for the whole body, so its bindings hold from 0.
	definitions map[string][]pythonBinding
	globals     map[string]struct{}
	// class marks a class body's scope, which only its own statements see.
	class bool
}

// pythonBinding is a name being bound, or unbound, from byte offset at.
type pythonBinding struct {
	at    uint32
	bound bool
}

func newPythonScope() pythonScope {
	return pythonScope{
		definitions: make(map[string][]pythonBinding),
		globals:     make(map[string]struct{}),
	}
}

func (s pythonScope) bind(name string) {
	s.bindAt(name, 0)
}

// bindAt binds name from byte offset at.
func (s pythonScope) bindAt(name string, at uint32) {
	if name != "" {
		s.definitions[name] = append(s.definitions[name], pythonBinding{at: at, bound: true})
	}
}

// unbindAt unbinds name from byte offset at.
func (s pythonScope) unbindAt(name string, at uint32) {
	if name != "" {
		s.definitions[name] = append(s.definitions[name], pythonBinding{at: at})
	}
}

// boundAt reports whether the latest of bindings at or before offset at
// binds the name.
func boundAt(bindings []pythonBinding, at uint32) bool {
	var latest *pythonBinding
	for i := range bindings {
		if b := &bindings[i]; b.at <= at && (latest == nil || b.at >= latest.at) {
			latest = b
		}
	}
	return latest != nil && latest.bound
}

// pythonFunctionScope returns the names a function binds locally, and the
// names its global statements bind at module scope. A local binding is a
// parameter (not the names in its default), a nested def or class, an
// assignment, augmented-assignment, for, with or except target, a walrus
// target, a match capture, an import, or a type alias. It descends through control flow and
// comprehensions, whose walrus targets bind in the function (their iteration
// variables bind only inside the comprehension, in visitRefs), but not into
// another function, class or lambda, whose bindings belong to a different
// scope. A nonlocal name binds in an enclosing function, so it is not local
// here and the lookup goes on outward.
func (c *PythonChunker) pythonFunctionScope(fn *gotreesitter.Node, content []byte) pythonScope {
	scope := newPythonScope()
	c.bindPythonParameters(scope, GetChildByFieldName(fn, "parameters", c.lang), content)
	c.bindPythonBlock(scope, GetChildByFieldName(fn, "body", c.lang), content)
	return scope
}

// pythonClassScope returns the names a class body binds, by the same rules as
// a function body without parameters, except that a bare annotation (x: int)
// binds nothing there. A class body runs in order and a name it has not bound
// yet is read from the module, so each binding holds only from the offset
// where it has run: after a whole assignment, def, class, import or type
// alias, after a walrus, with, except or match target, and at the start of a
// for body. A del unbinds a name again after it, and so does the end of an
// except handler, which deletes its as target. Python looks a name up in a
// class scope only from the class body's
// own statements, so the scope is marked and pythonScopeShadows consults it
// only when it is the innermost scope: a method, lambda body, comprehension
// body or nested class body pushes its own scope on top and looks past it.
func (c *PythonChunker) pythonClassScope(class *gotreesitter.Node, content []byte) pythonScope {
	scope := newPythonScope()
	scope.class = true
	c.bindPythonBlock(scope, GetChildByFieldName(class, "body", c.lang), content)
	return scope
}

// bindPythonBlock binds into scope the names a function or class body binds,
// as pythonFunctionScope and pythonClassScope describe.
func (c *PythonChunker) bindPythonBlock(scope pythonScope, body *gotreesitter.Node, content []byte) {
	nonlocals := make(map[string]struct{})
	// bindAt runs bind into a fresh scope and binds what it bound from at;
	// unbindAt unbinds it from at instead.
	collect := func(bind func(pythonScope)) map[string][]pythonBinding {
		names := newPythonScope()
		bind(names)
		return names.definitions
	}
	bindAt := func(at uint32, bind func(pythonScope)) {
		for name := range collect(bind) {
			scope.bindAt(name, at)
		}
	}
	unbindAt := func(at uint32, bind func(pythonScope)) {
		for name := range collect(bind) {
			scope.unbindAt(name, at)
		}
	}
	var walk func(*gotreesitter.Node)
	walk = func(node *gotreesitter.Node) {
		WalkNamedChildren(node, c.lang, func(child *gotreesitter.Node, nodeType string) {
			switch nodeType {
			case "function_definition", "class_definition":
				scope.bindAt(GetNodeText(GetChildByFieldName(child, "name", c.lang), content), child.EndByte())
				return
			case "lambda":
				return
			case "global_statement", "nonlocal_statement":
				names := scope.globals
				if nodeType == "nonlocal_statement" {
					names = nonlocals
				}
				for i := 0; i < child.NamedChildCount(); i++ {
					if name := GetNodeText(child.NamedChild(i), content); name != "" {
						names[name] = struct{}{}
					}
				}
				return
			case "assignment", "augmented_assignment", "for_statement":
				if scope.class && nodeType == "assignment" && GetChildByFieldName(child, "right", c.lang) == nil {
					break // a bare annotation binds nothing in a class body
				}
				at := child.EndByte()
				if body := GetChildByFieldName(child, "body", c.lang); nodeType == "for_statement" && body != nil {
					at = body.StartByte()
				}
				bindAt(at, func(s pythonScope) {
					c.bindPythonTarget(s, GetChildByFieldName(child, "left", c.lang), content)
				})
			case "as_pattern_target":
				bindAt(child.EndByte(), func(s pythonScope) {
					for i := 0; i < child.NamedChildCount(); i++ {
						c.bindPythonTarget(s, child.NamedChild(i), content)
					}
				})
			case "except_clause":
				walk(child)
				if !scope.class {
					return
				}
				// The handler deletes its as target when it ends.
				WalkNamedChildren(child, c.lang, func(as *gotreesitter.Node, asType string) {
					if asType != "as_pattern" {
						return
					}
					WalkNamedChildren(as, c.lang, func(target *gotreesitter.Node, targetType string) {
						if targetType == "as_pattern_target" {
							unbindAt(child.EndByte(), func(s pythonScope) {
								c.bindPythonTarget(s, target.NamedChild(0), content)
							})
						}
					})
				})
				return
			case "delete_statement":
				if scope.class {
					unbindAt(child.EndByte(), func(s pythonScope) {
						for i := 0; i < child.NamedChildCount(); i++ {
							c.bindPythonTarget(s, child.NamedChild(i), content)
						}
					})
				}
				return
			case "named_expression":
				scope.bindAt(GetNodeText(GetChildByFieldName(child, "name", c.lang), content), child.EndByte())
			case "case_pattern":
				bindAt(child.EndByte(), func(s pythonScope) { c.bindPythonPattern(s, child, content) })
				return
			case "import_statement", "import_from_statement":
				bindAt(child.EndByte(), func(s pythonScope) { c.bindPythonImports(s, child, content) })
				return
			case "type_alias_statement":
				// type helper = int, or type helper[T] = list[T]: the
				// alias is the left side's first identifier.
				name := GetChildByFieldName(child, "left", c.lang)
				for name != nil && name.Type(c.lang) != "identifier" && name.NamedChildCount() > 0 {
					name = name.NamedChild(0)
				}
				if name != nil && name.Type(c.lang) == "identifier" {
					scope.bindAt(GetNodeText(name, content), child.EndByte())
				}
				return
			}
			walk(child)
		})
	}
	walk(body)
	// A nonlocal name is not local here. In a function body dropping it
	// changes nothing, since the enclosing function binds it too, but a
	// class scope shadows only from where its binding has run, so a class
	// body's nonlocal name would read from the module before its own
	// assignment instead of from the enclosing function.
	for name := range nonlocals {
		delete(scope.definitions, name)
	}
}

// pythonLambdaScope returns the names a lambda binds in its body: its
// parameters and the walrus targets in the body, including those in a
// comprehension there, but not in a nested lambda, whose bindings are its own.
func (c *PythonChunker) pythonLambdaScope(lambda *gotreesitter.Node, content []byte) pythonScope {
	scope := newPythonScope()
	c.bindPythonParameters(scope, GetChildByFieldName(lambda, "parameters", c.lang), content)
	var walk func(*gotreesitter.Node)
	walk = func(node *gotreesitter.Node) {
		switch node.Type(c.lang) {
		case "lambda":
			return
		case "named_expression":
			scope.bind(GetNodeText(GetChildByFieldName(node, "name", c.lang), content))
		}
		WalkNamedChildren(node, c.lang, func(child *gotreesitter.Node, _ string) {
			walk(child)
		})
	}
	if body := GetChildByFieldName(lambda, "body", c.lang); body != nil {
		walk(body)
	}
	return scope
}

// bindPythonParameters binds each parameter's name: plain, typed, defaulted,
// *args, **kw and keyword-only alike. A default's value binds nothing.
func (c *PythonChunker) bindPythonParameters(scope pythonScope, params *gotreesitter.Node, content []byte) {
	if params == nil {
		return
	}
	WalkNamedChildren(params, c.lang, func(param *gotreesitter.Node, nodeType string) {
		switch nodeType {
		case "identifier":
			scope.bind(GetNodeText(param, content))
		case "default_parameter", "typed_default_parameter":
			scope.bind(GetNodeText(GetChildByFieldName(param, "name", c.lang), content))
		case "typed_parameter", "list_splat_pattern", "dictionary_splat_pattern":
			// The name is the first named child, itself a splat pattern in
			// a typed *args or **kw.
			if param.NamedChildCount() > 0 {
				c.bindPythonParameters(scope, param, content)
			}
		}
	})
}

// bindPythonTarget binds the names an assignment, for or as target assigns,
// through tuple and list unpacking and starred names. An attribute or
// subscript target assigns into an object and binds nothing, and so does a
// nil target, whose type is empty.
func (c *PythonChunker) bindPythonTarget(scope pythonScope, target *gotreesitter.Node, content []byte) {
	switch target.Type(c.lang) {
	case "identifier":
		scope.bind(GetNodeText(target, content))
	case "pattern_list", "tuple_pattern", "list_pattern", "tuple", "list", "expression_list",
		"list_splat_pattern", "list_splat", "parenthesized_expression":
		for i := 0; i < target.NamedChildCount(); i++ {
			c.bindPythonTarget(scope, target.NamedChild(i), content)
		}
	}
}

// bindPythonPattern binds a match pattern's captures: a bare name (case f:),
// an as name, a starred name and a keyword pattern's value. A class pattern's
// class, a keyword's attribute and a dotted value pattern bind nothing.
func (c *PythonChunker) bindPythonPattern(scope pythonScope, pattern *gotreesitter.Node, content []byte) {
	WalkNamedChildren(pattern, c.lang, func(child *gotreesitter.Node, nodeType string) {
		parent := pattern.Type(c.lang)
		switch nodeType {
		case "dotted_name":
			if child.NamedChildCount() == 1 && (parent == "case_pattern" || parent == "keyword_pattern") {
				scope.bind(GetNodeText(child, content))
			}
		case "identifier":
			if parent == "as_pattern" || parent == "splat_pattern" {
				scope.bind(GetNodeText(child, content))
			}
		default:
			c.bindPythonPattern(scope, child, content)
		}
	})
}

// bindPythonImports binds the name each import brings into scope: the alias
// if there is one, else the first segment of an import statement's module
// (import a.b binds a) or the name a from import imports.
func (c *PythonChunker) bindPythonImports(scope pythonScope, stmt *gotreesitter.Node, content []byte) {
	for i := 0; i < stmt.ChildCount(); i++ {
		if stmt.FieldNameForChild(i, c.lang) != "name" {
			continue
		}
		target := stmt.Child(i)
		if target.Type(c.lang) == "aliased_import" {
			scope.bind(GetNodeText(GetChildByFieldName(target, "alias", c.lang), content))
			continue
		}
		if target.Type(c.lang) == "dotted_name" && target.NamedChildCount() > 0 {
			scope.bind(GetNodeText(target.NamedChild(0), content))
		}
	}
}

// pushPythonScope returns scopes with scope on top, in a new array. A plain
// append may write into the caller's spare capacity, where a lambda in the
// bases, a default or a first iterable, walked in the outer scopes, would
// push its own scope over this one before its body is walked.
func pushPythonScope(scopes []pythonScope, scope pythonScope) []pythonScope {
	return append(scopes[:len(scopes):len(scopes)], scope)
}

// pythonScopeShadows reports whether a bare call to name at byte offset at
// reaches a local binding rather than the module. A class scope shadows only
// from where its binding has run; before that, Python reads the name from the
// module, not from an enclosing function.
func pythonScopeShadows(scopes []pythonScope, name string, at uint32) bool {
	if strings.IndexByte(name, '.') >= 0 {
		return false
	}
	for i := len(scopes) - 1; i >= 0; i-- {
		if scopes[i].class && i != len(scopes)-1 {
			continue
		}
		if _, ok := scopes[i].globals[name]; ok {
			return false
		}
		if bindings, ok := scopes[i].definitions[name]; ok {
			return !scopes[i].class || boundAt(bindings, at)
		}
	}
	return false
}

// isRecursion reports whether a call recorded as name, made from the chunk
// with this ID, is that chunk calling itself, which writes no edge. One rule
// holds in every language that writes call edges, GoChunker's included:
// f() inside function f is recursion, and so is a receiver call such as
// self.f(), cls.f() or this.f() inside f. A bare f() inside method f is not:
// no language calls a method by its bare name, so it calls the free function
// f and keeps its edge.
func isRecursion(chunks []semantic.Chunk, id, name string) bool {
	for _, ch := range chunks {
		if ch.ID != id {
			continue
		}
		if strings.IndexByte(name, '.') >= 0 {
			return bareName(name) == ch.Name
		}
		return name == ch.Name && ch.Type != semantic.ChunkMethod
	}
	return false
}

// bareName drops a self., cls. or this. receiver from a call name.
func bareName(name string) string {
	if i := strings.IndexByte(name, '.'); i >= 0 {
		return name[i+1:]
	}
	return name
}

// callName returns the name a call is recorded under, or "" when its target
// is not a bare name or a self./cls. method.
func (c *PythonChunker) callName(call *gotreesitter.Node, content []byte) string {
	fn := GetChildByFieldName(call, "function", c.lang)
	if fn == nil {
		return ""
	}
	switch fn.Type(c.lang) {
	case "identifier":
		return GetNodeText(fn, content)
	case "attribute":
		obj := GetChildByFieldName(fn, "object", c.lang)
		attr := GetChildByFieldName(fn, "attribute", c.lang)
		if obj == nil || attr == nil || obj.Type(c.lang) != "identifier" {
			return ""
		}
		if recv := GetNodeText(obj, content); recv == "self" || recv == "cls" {
			return recv + "." + GetNodeText(attr, content)
		}
	}
	return ""
}

// receiverCall returns the method name and the receiver text of an attribute
// call that callName does not record (obj.get(), a.b.get(),
// self.cache.get()), which ExtractRefs stores as a calls_by_name name match.
// It gives "" when the receiver is not a chain of names (a call result such
// as super(), a subscript, any other expression), since following a call
// chain is out of scope.
func (c *PythonChunker) receiverCall(call *gotreesitter.Node, content []byte) (method, receiver string) {
	fn := GetChildByFieldName(call, "function", c.lang)
	if fn == nil || fn.Type(c.lang) != "attribute" {
		return "", ""
	}
	obj := GetChildByFieldName(fn, "object", c.lang)
	attr := GetChildByFieldName(fn, "attribute", c.lang)
	if obj == nil || attr == nil || !c.nameChain(obj) {
		return "", ""
	}
	return GetNodeText(attr, content), GetNodeText(obj, content)
}

// nameChain reports whether n is a name or an attribute of one (a.b.c).
func (c *PythonChunker) nameChain(n *gotreesitter.Node) bool {
	switch n.Type(c.lang) {
	case "identifier":
		return true
	case "attribute":
		obj := GetChildByFieldName(n, "object", c.lang)
		return obj != nil && c.nameChain(obj)
	}
	return false
}

// importNames returns the names an import statement brings in: the last
// segment of each imported module or name, ignoring aliases, so
// "import os.path" gives "path" and "from m import a as b" gives "a". A
// wildcard import names nothing.
func (c *PythonChunker) importNames(stmt *gotreesitter.Node, content []byte) []string {
	var names []string
	for i := 0; i < stmt.ChildCount(); i++ {
		if stmt.FieldNameForChild(i, c.lang) != "name" {
			continue
		}
		target := stmt.Child(i)
		if target.Type(c.lang) == "aliased_import" {
			target = GetChildByFieldName(target, "name", c.lang)
		}
		if target == nil || target.Type(c.lang) != "dotted_name" || target.NamedChildCount() == 0 {
			continue
		}
		if last := GetNodeText(target.NamedChild(target.NamedChildCount()-1), content); last != "" {
			names = append(names, last)
		}
	}
	return names
}

// nodeLine returns the 1-based line a node starts on.
func nodeLine(n *gotreesitter.Node) int { return int(n.StartPoint().Row) + 1 }
