package treesitter

import (
	"github.com/odvcencio/gotreesitter"
	"github.com/odvcencio/gotreesitter/grammars"
	"github.com/samestrin/llm-semantic-axi/v2/internal/semantic"
)

// PHPChunker uses tree-sitter to parse PHP source code.
type PHPChunker struct {
	lang *gotreesitter.Language
}

func init() {
	Register(func() semantic.Chunker { return NewPHPChunker() })
}

// NewPHPChunker creates a new tree-sitter based PHP chunker.
func NewPHPChunker() *PHPChunker {
	return &PHPChunker{
		lang: grammars.PhpLanguage(),
	}
}

func (c *PHPChunker) SupportedExtensions() []string {
	return []string{"php", "phtml", "php5", "php7"}
}

// language is the language PHPChunker stores on every chunk, whatever the
// file's extension.
func (c *PHPChunker) language(string) string { return "php" }

func (c *PHPChunker) Chunk(path string, content []byte) ([]semantic.Chunk, error) {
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

func (c *PHPChunker) walkNode(node *gotreesitter.Node, content []byte, path string, chunks *[]semantic.Chunk, enclosingClass string) {
	WalkNamedChildren(node, c.lang, func(child *gotreesitter.Node, nodeType string) {
		switch nodeType {
		case "function_definition":
			c.extractFunction(child, content, path, chunks, enclosingClass)
		case "class_declaration":
			c.extractClass(child, content, path, chunks)
		case "interface_declaration":
			c.extractInterface(child, content, path, chunks)
		case "trait_declaration":
			c.extractTrait(child, content, path, chunks)
		case "method_declaration":
			c.extractFunction(child, content, path, chunks, enclosingClass)
		case "program", "ERROR":
			// PHP wraps in program node, recurse. A declaration the parser
			// recovered can sit inside an ERROR child (gotreesitter v0.58.0),
			// and is kept as it was when the ERROR was the root.
			c.walkNode(child, content, path, chunks, enclosingClass)
		}
	})
}

func (c *PHPChunker) extractFunction(node *gotreesitter.Node, content []byte, path string, chunks *[]semantic.Chunk, enclosingClass string) {
	nameNode := GetChildByFieldName(node, "name", c.lang)
	name := GetNodeText(nameNode, content)
	if name == "" {
		return
	}

	chunkType := semantic.ChunkFunction
	if enclosingClass != "" {
		chunkType = semantic.ChunkMethod
	}

	sig := ExtractSignature(node, content)
	chunk := NodeToChunk(node, content, path, "php", chunkType, name, sig)
	*chunks = append(*chunks, chunk)
}

func (c *PHPChunker) extractClass(node *gotreesitter.Node, content []byte, path string, chunks *[]semantic.Chunk) {
	nameNode := GetChildByFieldName(node, "name", c.lang)
	className := GetNodeText(nameNode, content)
	if className == "" {
		return
	}

	sig := ExtractSignature(node, content)
	chunk := NodeToChunk(node, content, path, "php", semantic.ChunkStruct, className, sig)
	*chunks = append(*chunks, chunk)

	// Extract methods
	bodyNode := GetChildByFieldName(node, "body", c.lang)
	if bodyNode != nil {
		c.walkNode(bodyNode, content, path, chunks, className)
	}
}

func (c *PHPChunker) extractInterface(node *gotreesitter.Node, content []byte, path string, chunks *[]semantic.Chunk) {
	nameNode := GetChildByFieldName(node, "name", c.lang)
	name := GetNodeText(nameNode, content)
	if name == "" {
		return
	}

	sig := ExtractSignature(node, content)
	chunk := NodeToChunk(node, content, path, "php", semantic.ChunkInterface, name, sig)
	*chunks = append(*chunks, chunk)
}

func (c *PHPChunker) extractTrait(node *gotreesitter.Node, content []byte, path string, chunks *[]semantic.Chunk) {
	nameNode := GetChildByFieldName(node, "name", c.lang)
	name := GetNodeText(nameNode, content)
	if name == "" {
		return
	}

	sig := ExtractSignature(node, content)
	chunk := NodeToChunk(node, content, path, "php", semantic.ChunkStruct, name, sig)
	*chunks = append(*chunks, chunk)

	// Extract methods inside trait
	bodyNode := GetChildByFieldName(node, "body", c.lang)
	if bodyNode != nil {
		c.walkNode(bodyNode, content, path, chunks, name)
	}
}

var _ semantic.RefExtractor = (*PHPChunker)(nil)

// ExtractRefs records the calls and use statements in PHP source, in the shape
// of CChunker.ExtractRefs. There are no uses_type edges.
//
// A call belongs to the function_definition or method_declaration around it,
// found in the syntax tree rather than by line, so two functions on one line
// keep their own calls: a top-level script call or one in a fallback text
// window has no function to belong to and writes no edge. A call is recorded
// for a bare name (f()) and for $this->f() (or $this?->f()), self::f() and
// static::f(), recorded as this.f, self.f and static.f, when the caller's own
// class or trait in the same file declares method f; the resolver links on f
// alone, so any other f would be a guess. $this is not bound in a static
// method or a static closure, and inside an anonymous class it names that
// class. $f(), new X() and a namespaced \f() or N\f() write no edge. Any
// other call through an object or a scope ($obj->f(), parent::f(), Foo::f(),
// or $this->f() for a method the class does not declare) writes no calls
// edge, only a calls_by_name name match with its receiver text ($obj, parent,
// Foo, $this). Recursion writes no edge, as in every edge language (see
// isRecursion).
//
// A use statement imports each name by its last segment, the alias ignored,
// and belongs to the file's first chunk, as in GoChunker; one inside a text
// window writes no edge. A trait use in a class body is not an import.
func (c *PHPChunker) ExtractRefs(path string, content []byte, chunks []semantic.Chunk) ([]semantic.ChunkRef, error) {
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
	c.walkRefs(tree.RootNode(), content, owners, windows, phpScope{}, &refs)
	return refs, nil
}

// phpScope is what a call's receiver can name where the walk stands: fn is
// the ID of the chunk the enclosing function or method became ("" for none),
// methods the methods the enclosing class or trait declares (nil outside one,
// or inside an anonymous class), and this whether $this is bound.
type phpScope struct {
	fn      string
	methods map[string]bool
	this    bool
}

func (c *PHPChunker) walkRefs(node *gotreesitter.Node, content []byte, owners, windows []semantic.Chunk, s phpScope, refs *[]semantic.ChunkRef) {
	WalkNamedChildren(node, c.lang, func(child *gotreesitter.Node, nodeType string) {
		inner := s
		switch nodeType {
		case "function_call_expression", "member_call_expression", "nullsafe_member_call_expression", "scoped_call_expression":
			name := c.callName(child, nodeType, content, s)
			if name != "" && s.fn != "" && !isRecursion(owners, s.fn, name) {
				*refs = append(*refs, semantic.ChunkRef{ChunkID: s.fn, RefType: semantic.RefCalls, RefName: name})
			}
			if method, recv := c.receiverCall(child, nodeType, content); name == "" && method != "" && s.fn != "" {
				*refs = append(*refs, semantic.ChunkRef{ChunkID: s.fn, RefType: semantic.RefCallsByName, RefName: method, Receiver: recv})
			}

		case "namespace_use_declaration":
			if innermostChunk(windows, nodeLine(child)) != "" {
				return
			}
			for _, name := range c.useNames(child, content) {
				*refs = append(*refs, semantic.ChunkRef{ChunkID: owners[0].ID, RefType: semantic.RefImports, RefName: name})
			}
			return

		case "class_declaration", "trait_declaration":
			inner = phpScope{methods: c.declaredMethods(child, content)}
		case "interface_declaration", "enum_declaration":
			inner = phpScope{}
		case "anonymous_class":
			// Its constructor arguments are the caller's; only its body
			// rebinds $this and self.
			for i := 0; i < child.ChildCount(); i++ {
				part := child.Child(i)
				if child.FieldNameForChild(i, c.lang) == "body" {
					c.walkRefs(part, content, owners, windows, phpScope{}, refs)
				} else if part.Type(c.lang) == "arguments" {
					c.walkRefs(part, content, owners, windows, s, refs)
				}
			}
			return

		case "function_definition":
			// A definition the chunker made no chunk for (one nested in a
			// function, or inside a text window) has no caller to write from.
			inner = phpScope{fn: phpCallerChunk(owners, child)}
		case "method_declaration":
			inner = phpScope{fn: phpCallerChunk(owners, child), methods: s.methods, this: !c.isStatic(child)}

		case "anonymous_function", "arrow_function":
			// A closure keeps its method's $this unless it is static.
			inner.this = s.this && !c.isStatic(child)
		}
		c.walkRefs(child, content, owners, windows, inner, refs)
	})
}

// phpCallerChunk returns the ID of the function or method chunk the chunker
// made from this definition, matched by where it starts, or "" if it made
// none. Matching by line alone would hand a call to whichever function shares
// it.
func phpCallerChunk(owners []semantic.Chunk, def *gotreesitter.Node) string {
	at := def.StartPoint()
	for _, ch := range owners {
		if (ch.Type == semantic.ChunkFunction || ch.Type == semantic.ChunkMethod) &&
			ch.StartLine == int(at.Row)+1 && ch.StartCol == int(at.Column) {
			return ch.ID
		}
	}
	return ""
}

// callName returns the name a call is recorded under, or "" when its target
// is not a bare name or a method the caller's own class declares.
func (c *PHPChunker) callName(call *gotreesitter.Node, nodeType string, content []byte, s phpScope) string {
	if nodeType == "function_call_expression" {
		fn := GetChildByFieldName(call, "function", c.lang)
		if fn == nil || fn.Type(c.lang) != "name" {
			return ""
		}
		return GetNodeText(fn, content)
	}

	name := GetChildByFieldName(call, "name", c.lang)
	if name == nil || name.Type(c.lang) != "name" || !s.methods[GetNodeText(name, content)] {
		return ""
	}
	var recv string
	if nodeType == "scoped_call_expression" {
		scope := GetChildByFieldName(call, "scope", c.lang)
		if scope == nil || scope.Type(c.lang) != "relative_scope" {
			return ""
		}
		if recv = GetNodeText(scope, content); recv != "self" && recv != "static" {
			return ""
		}
	} else {
		obj := GetChildByFieldName(call, "object", c.lang)
		if !s.this || obj == nil || obj.Type(c.lang) != "variable_name" || GetNodeText(obj, content) != "$this" {
			return ""
		}
		recv = "this"
	}
	return recv + "." + GetNodeText(name, content)
}

// receiverCall returns the method a call through an object or a scope names
// ($obj->f(), $obj?->f(), Foo::f()) and the receiver text before it as
// written ($obj, Foo), or "" for a bare call or a dynamic method name
// ($obj->$m()).
func (c *PHPChunker) receiverCall(call *gotreesitter.Node, nodeType string, content []byte) (method, recv string) {
	field := "object"
	switch nodeType {
	case "member_call_expression", "nullsafe_member_call_expression":
	case "scoped_call_expression":
		field = "scope"
	default:
		return "", ""
	}
	name := GetChildByFieldName(call, "name", c.lang)
	obj := GetChildByFieldName(call, field, c.lang)
	if name == nil || name.Type(c.lang) != "name" || obj == nil {
		return "", ""
	}
	return GetNodeText(name, content), GetNodeText(obj, content)
}

// declaredMethods returns the name of each method a class or trait body
// declares itself.
func (c *PHPChunker) declaredMethods(decl *gotreesitter.Node, content []byte) map[string]bool {
	methods := map[string]bool{}
	if body := GetChildByFieldName(decl, "body", c.lang); body != nil {
		WalkNamedChildren(body, c.lang, func(m *gotreesitter.Node, t string) {
			if t == "method_declaration" {
				methods[GetNodeText(GetChildByFieldName(m, "name", c.lang), content)] = true
			}
		})
	}
	return methods
}

// isStatic reports whether a method, closure or arrow function is declared
// static, so has no $this.
func (c *PHPChunker) isStatic(node *gotreesitter.Node) bool {
	for i := 0; i < node.NamedChildCount(); i++ {
		if node.NamedChild(i).Type(c.lang) == "static_modifier" {
			return true
		}
	}
	return false
}

// useNames returns the names a use statement imports: the last segment of
// each, the alias ignored, so use A\B\C as D gives "C" and a grouped
// use A\{B, C} gives "B" and "C".
func (c *PHPChunker) useNames(decl *gotreesitter.Node, content []byte) []string {
	var names []string
	var walk func(n *gotreesitter.Node)
	walk = func(n *gotreesitter.Node) {
		WalkNamedChildren(n, c.lang, func(child *gotreesitter.Node, t string) {
			switch t {
			case "namespace_use_group":
				walk(child)
			case "namespace_use_clause":
				if name := c.useClauseName(child, content); name != "" {
					names = append(names, name)
				}
			}
		})
	}
	walk(decl)
	return names
}

// useClauseName returns the last segment of the name a use clause imports.
// The alias is the clause's alias field, a name like the imported one, so it
// is skipped by field.
func (c *PHPChunker) useClauseName(clause *gotreesitter.Node, content []byte) string {
	for i := 0; i < clause.ChildCount(); i++ {
		if clause.FieldNameForChild(i, c.lang) == "alias" {
			continue
		}
		switch target := clause.Child(i); target.Type(c.lang) {
		case "name":
			return GetNodeText(target, content)
		case "qualified_name":
			if n := target.NamedChildCount(); n > 0 {
				return GetNodeText(target.NamedChild(n-1), content)
			}
		}
	}
	return ""
}
