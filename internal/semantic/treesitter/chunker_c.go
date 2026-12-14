package treesitter

import (
	"strings"

	"github.com/odvcencio/gotreesitter"
	"github.com/odvcencio/gotreesitter/grammars"
	"github.com/samestrin/llm-semantic-axi/v2/internal/semantic"
)

// CChunker uses tree-sitter to parse C source code. It owns only the "c"
// extension: ".h" is ambiguous between C and C++ and is claimed by the C++
// chunker.
type CChunker struct {
	lang *gotreesitter.Language
}

func init() {
	Register(func() semantic.Chunker { return NewCChunker() })
}

// NewCChunker creates a new tree-sitter based C chunker.
func NewCChunker() *CChunker {
	return &CChunker{lang: grammars.CLanguage()}
}

func (c *CChunker) SupportedExtensions() []string {
	return []string{"c"}
}

// language is the language CChunker stores on every chunk, whatever the
// file's extension.
func (c *CChunker) language(string) string { return "c" }

func (c *CChunker) Chunk(path string, content []byte) ([]semantic.Chunk, error) {
	tree, err := ParseSource(content, c.lang)
	if err != nil {
		return nil, err
	}
	defer tree.Release()

	var chunks []semantic.Chunk
	c.walkNode(tree.RootNode(), content, path, &chunks)
	return chunks, TreeError(tree)
}

func (c *CChunker) walkNode(node *gotreesitter.Node, content []byte, path string, chunks *[]semantic.Chunk) {
	WalkNamedChildren(node, c.lang, func(child *gotreesitter.Node, nodeType string) {
		switch nodeType {
		case "function_definition":
			name := c.declaratorName(GetChildByFieldName(child, "declarator", c.lang), content)
			c.add(child, content, path, semantic.ChunkFunction, name, chunks)
		case "struct_specifier", "union_specifier", "enum_specifier":
			// A tag without a body is a forward reference, not a definition.
			if GetChildByFieldName(child, "body", c.lang) == nil {
				return
			}
			name := GetNodeText(GetChildByFieldName(child, "name", c.lang), content)
			c.add(child, content, path, semantic.ChunkStruct, name, chunks)
		case "type_definition":
			name := c.declaratorName(GetChildByFieldName(child, "declarator", c.lang), content)
			c.add(child, content, path, semantic.ChunkStruct, name, chunks)
		case "preproc_if", "preproc_ifdef", "preproc_else", "preproc_elif", "linkage_specification":
			// Definitions guarded by #ifdef are still definitions.
			c.walkNode(child, content, path, chunks)
		}
	})
}

func (c *CChunker) add(node *gotreesitter.Node, content []byte, path string, t semantic.ChunkType, name string, chunks *[]semantic.Chunk) {
	if name == "" {
		return
	}
	*chunks = append(*chunks, NodeToChunk(node, content, path, "c", t, name, ExtractSignature(node, content)))
}

// declaratorName unwraps pointer, array, function and parenthesized declarators
// down to the identifier being declared.
func (c *CChunker) declaratorName(node *gotreesitter.Node, content []byte) string {
	for node != nil {
		switch node.Type(c.lang) {
		case "identifier", "type_identifier":
			return GetNodeText(node, content)
		}
		next := GetChildByFieldName(node, "declarator", c.lang)
		if next == nil && node.NamedChildCount() > 0 {
			next = node.NamedChild(0)
		}
		node = next
	}
	return ""
}

var _ semantic.RefExtractor = (*CChunker)(nil)

// ExtractRefs records the calls and includes in C source, in the shape of
// RustChunker.ExtractRefs. There are no uses_type edges.
//
// A call belongs to the function_definition around it, found in the syntax
// tree rather than by line, so two functions on one line keep their own calls:
// a call in a file-scope initialiser or a fallback text window has no function
// to belong to and writes no edge. A calls edge is recorded for a bare
// name (helper()) alone. A call through a field (p->f(), s.f()) names nothing
// the index can resolve, so it is recorded as a calls_by_name name match with
// its receiver text (p, s); a dereference ((*fp)()) writes nothing. A bare f() is
// dropped when f is bound locally in the caller, as in Python (see cScope),
// when f is a function-like macro this file defines, and inside function f
// itself (recursion). A function-like macro defined in another file cannot be
// told apart from a function and keeps its edge.
//
// An #include belongs to the function_definition it sits in, or else to the
// file's first chunk, as in GoChunker; one inside a text window writes no edge.
func (c *CChunker) ExtractRefs(path string, content []byte, chunks []semantic.Chunk) ([]semantic.ChunkRef, error) {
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

	macros := map[string]bool{}
	c.collectMacros(tree.RootNode(), content, macros)

	var refs []semantic.ChunkRef
	c.walkRefs(tree.RootNode(), content, owners, windows, macros, nil, "", &refs)
	return refs, nil
}

// cScope maps each name a function parameter list, block or for init binds to
// the byte offset it is bound from. C scopes are lexical: a name is local from
// its declaration to the end of the block that declares it, and a parameter
// for the whole body.
type cScope map[string]uint32

// cShadows reports whether a name called at byte offset at is bound by an
// enclosing scope.
func cShadows(scopes []cScope, name string, at uint32) bool {
	for _, s := range scopes {
		if from, ok := s[name]; ok && from <= at {
			return true
		}
	}
	return false
}

func (c *CChunker) walkRefs(node *gotreesitter.Node, content []byte, owners, windows []semantic.Chunk, macros map[string]bool, scopes []cScope, fn string, refs *[]semantic.ChunkRef) {
	WalkNamedChildren(node, c.lang, func(child *gotreesitter.Node, nodeType string) {
		switch nodeType {
		case "call_expression":
			name := c.callName(child, content)
			if name != "" && fn != "" &&
				!macros[name] && !cShadows(scopes, name, child.StartByte()) && !isRecursion(owners, fn, name) {
				*refs = append(*refs, semantic.ChunkRef{ChunkID: fn, RefType: semantic.RefCalls, RefName: name})
			}
			if method, recv := cFieldCall(GetChildByFieldName(child, "function", c.lang), c.lang, content); method != "" && fn != "" {
				*refs = append(*refs, semantic.ChunkRef{ChunkID: fn, RefType: semantic.RefCallsByName, RefName: method, Receiver: recv})
			}

		case "preproc_include":
			id := fn
			if id == "" {
				if innermostChunk(windows, nodeLine(child)) != "" {
					return
				}
				id = owners[0].ID
			}
			if name := cIncludeName(GetChildByFieldName(child, "path", c.lang), c.lang, content); name != "" {
				*refs = append(*refs, semantic.ChunkRef{ChunkID: id, RefType: semantic.RefImports, RefName: name})
			}
			return

		case "function_definition":
			// Parameters bind for the whole body.
			scope := cScope{}
			if params := c.parameters(GetChildByFieldName(child, "declarator", c.lang)); params != nil {
				WalkNamedChildren(params, c.lang, func(p *gotreesitter.Node, _ string) {
					if name := c.declaratorName(GetChildByFieldName(p, "declarator", c.lang), content); name != "" {
						scope[name] = 0
					}
				})
			}
			// A definition the chunker made no chunk for (one inside a
			// text window) has no caller to write an edge from.
			c.walkRefs(child, content, owners, windows, macros, append(scopes[:len(scopes):len(scopes)], scope), functionChunk(owners, child), refs)
			return

		case "compound_statement", "for_statement":
			// A block binds its declarations from where each is made; a for
			// statement binds its init declaration for the loop alone.
			scope := cScope{}
			WalkNamedChildren(child, c.lang, func(stmt *gotreesitter.Node, t string) {
				if t == "declaration" {
					c.bindDeclaration(scope, stmt, content)
				}
			})
			c.walkRefs(child, content, owners, windows, macros, append(scopes[:len(scopes):len(scopes)], scope), fn, refs)
			return
		}
		c.walkRefs(child, content, owners, windows, macros, scopes, fn, refs)
	})
}

// functionChunk returns the ID of the function chunk the chunker made from
// this function_definition, matched by where it starts, or "" if it made none.
// Matching by line alone would hand a call to whichever function shares it.
func functionChunk(owners []semantic.Chunk, def *gotreesitter.Node) string {
	at := def.StartPoint()
	for _, ch := range owners {
		if ch.Type == semantic.ChunkFunction && ch.StartLine == int(at.Row)+1 && ch.StartCol == int(at.Column) {
			return ch.ID
		}
	}
	return ""
}

// bindDeclaration binds each variable a declaration declares, from the start
// of the declaration. A block-scope prototype (void h(void);) declares the
// function h itself, not a local, so it binds nothing.
func (c *CChunker) bindDeclaration(scope cScope, decl *gotreesitter.Node, content []byte) {
	for i := 0; i < decl.ChildCount(); i++ {
		if decl.FieldNameForChild(i, c.lang) != "declarator" {
			continue
		}
		d := decl.Child(i)
		if d.Type(c.lang) == "init_declarator" {
			d = GetChildByFieldName(d, "declarator", c.lang)
		}
		if d == nil || c.parameters(d) != nil {
			continue
		}
		if name := c.declaratorName(d, content); name != "" {
			scope[name] = decl.StartByte()
		}
	}
}

// parameters returns the parameter list of the function a declarator
// declares: that of the function_declarator wrapping its identifier directly,
// so int (*cb)(int) has none (cb is a pointer) and int *(*get(int a))(void)
// has get's (int a). It returns nil for a declarator that declares no
// function.
func (c *CChunker) parameters(node *gotreesitter.Node) *gotreesitter.Node {
	for node != nil {
		next := GetChildByFieldName(node, "declarator", c.lang)
		if next == nil && node.NamedChildCount() > 0 {
			next = node.NamedChild(0)
		}
		if node.Type(c.lang) == "function_declarator" && next != nil && next.Type(c.lang) == "identifier" {
			return GetChildByFieldName(node, "parameters", c.lang)
		}
		node = next
	}
	return nil
}

// collectMacros adds the name of every function-like macro the file defines.
func (c *CChunker) collectMacros(node *gotreesitter.Node, content []byte, macros map[string]bool) {
	WalkNamedChildren(node, c.lang, func(child *gotreesitter.Node, nodeType string) {
		if nodeType == "preproc_function_def" {
			macros[GetNodeText(GetChildByFieldName(child, "name", c.lang), content)] = true
			return
		}
		c.collectMacros(child, content, macros)
	})
}

// callName returns the name a call is recorded under, or "" when its target
// is not a bare name.
func (c *CChunker) callName(call *gotreesitter.Node, content []byte) string {
	fn := GetChildByFieldName(call, "function", c.lang)
	if fn == nil || fn.Type(c.lang) != "identifier" {
		return ""
	}
	return GetNodeText(fn, content)
}

// cFieldCall returns the field a call through a field names (f for s.f() or
// p->f()) and the receiver text before it as written, or "" for any other
// call target. It is a free function so the C++ chunker can share it.
func cFieldCall(target *gotreesitter.Node, lang *gotreesitter.Language, content []byte) (method, recv string) {
	if target == nil || target.Type(lang) != "field_expression" {
		return "", ""
	}
	arg := GetChildByFieldName(target, "argument", lang)
	field := GetChildByFieldName(target, "field", lang)
	if arg == nil || field == nil || field.Type(lang) != "field_identifier" {
		return "", ""
	}
	return GetNodeText(field, content), GetNodeText(arg, content)
}

// cIncludeName returns the name an #include path is recorded under: the
// header path's last segment without its extension, so <sys/stat.h> gives
// "stat" and "util.h" gives "util". A computed #include (#include CONFIG)
// names no header and gives "". It is a free function so the C++ chunker
// can share it.
func cIncludeName(path *gotreesitter.Node, lang *gotreesitter.Language, content []byte) string {
	if path == nil {
		return ""
	}
	var text string
	switch path.Type(lang) {
	case "system_lib_string":
		text = strings.TrimSuffix(strings.TrimPrefix(GetNodeText(path, content), "<"), ">")
	case "string_literal":
		text = strings.Trim(GetNodeText(path, content), `"`)
	default:
		return ""
	}
	text = text[strings.LastIndexAny(text, `/\`)+1:]
	if i := strings.LastIndexByte(text, '.'); i > 0 {
		text = text[:i]
	}
	return text
}
