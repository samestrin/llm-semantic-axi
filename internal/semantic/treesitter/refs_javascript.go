package treesitter

import (
	"strings"

	"github.com/odvcencio/gotreesitter"
	"github.com/samestrin/llm-semantic-axi/v2/internal/semantic"
)

var (
	_ semantic.RefExtractor = (*JSChunker)(nil)
	_ semantic.RefExtractor = (*TypeScriptChunker)(nil)
)

// ExtractRefs extracts call and import references from JavaScript source.
func (c *JSChunker) ExtractRefs(path string, content []byte, chunks []semantic.Chunk) ([]semantic.ChunkRef, error) {
	return extractJSRefs(c.jsLang, content, chunks)
}

// ExtractRefs extracts call and import references from TypeScript source,
// with the TSX grammar for `.tsx` as Chunk uses.
func (c *TypeScriptChunker) ExtractRefs(path string, content []byte, chunks []semantic.Chunk) ([]semantic.ChunkRef, error) {
	lang := c.tsLang
	if semantic.LanguageFromExtension(path) == "tsx" {
		lang = c.tsxLang
	}
	return extractJSRefs(lang, content, chunks)
}

// extractJSRefs records calls and imports. It records no uses_type: in
// JavaScript and TypeScript a member access is a value lookup, not a type
// use. Each call goes to the innermost chunk holding its line only, so a class
// does not "call" what its methods call. A call no function, class or method
// chunk holds goes to the `<module>` chunk, which is only ever a fallback
// owner: it spans the whole file, and on a one-line file it would otherwise
// win the tie innermostChunk breaks. A construction (`new Foo()`) is a call to
// its constructor. Recursion writes no edge, by the rule isRecursion states
// for every language. A member call on another receiver (`obj.get()`) is a
// calls_by_name name match with its receiver (jsReceiverCall), never a calls
// edge, and is attributed as a call is. Text windows the fallback put in for code that did not
// parse get no edges, since the tree there is not reliable; such a file has no
// `<module>` chunk either. Imports go to the first chunk, as Go's do, or to
// `<module>` when the file has no other, whatever form records them: import
// statements, re-exports, require() and dynamic import().
func extractJSRefs(lang *gotreesitter.Language, content []byte, chunks []semantic.Chunk) ([]semantic.ChunkRef, error) {
	var parsed []semantic.Chunk
	moduleID := ""
	for _, ch := range chunks {
		switch {
		case ch.Type != semantic.ChunkFile:
			parsed = append(parsed, ch)
		case ch.Name == moduleChunkName:
			moduleID = ch.ID
		}
	}
	importsID := moduleID
	if len(parsed) > 0 {
		importsID = parsed[0].ID
	}
	if importsID == "" {
		return nil, nil
	}

	tree, err := ParseSource(content, lang)
	if err != nil {
		return nil, err
	}
	defer tree.Release()

	var refs []semantic.ChunkRef
	var walk func(n *gotreesitter.Node)
	walk = func(n *gotreesitter.Node) {
		switch n.Type(lang) {
		case "import_statement", "export_statement":
			// An export_statement with a source is a re-export (`export { a }
			// from "./x"`, `export * from "./x"`); without one it exports local
			// bindings and the field lookup gives "", so no edge is recorded.
			if name := jsImportName(GetNodeText(GetChildByFieldName(n, "source", lang), content)); name != "" {
				refs = append(refs, semantic.ChunkRef{ChunkID: importsID, RefType: semantic.RefImports, RefName: name})
			}
		case "call_expression", "new_expression":
			var name string
			if n.Type(lang) == "new_expression" {
				// `new Foo()` constructs Foo, with or without the argument
				// list (`new Foo` constructs too), so it is a caller of Foo.
				// Only a bare identifier is named (owner answer, EST-8928
				// Q3): `new a.Foo()` and `new this.Foo()` stay unrecorded,
				// since the resolver links on the text after the last dot
				// and nothing ties the receiver to a chunk of that name.
				ctor := GetChildByFieldName(n, "constructor", lang)
				if ctor != nil && ctor.Type(lang) == "identifier" {
					name = GetNodeText(ctor, content)
				}
			} else {
				fn := GetChildByFieldName(n, "function", lang)
				if isModuleLoad(fn, lang, content) {
					// require("x") and import("./x") load a module; they are not
					// calls to a chunk named require or import. Only a static
					// module path can be named; anything else records nothing.
					if name := jsImportName(jsStaticModuleArg(n, lang, content)); name != "" {
						refs = append(refs, semantic.ChunkRef{ChunkID: importsID, RefType: semantic.RefImports, RefName: name})
					}
					break
				}
				name = jsCallName(fn, lang, content)
				if name == "" {
					if method, receiver := jsReceiverCall(fn, lang, content); method != "" {
						// A name match, not a call to one chunk, so the
						// recursion rule does not apply: store.save()
						// inside save is another object's save.
						id := innermostChunk(parsed, int(n.StartPoint().Row)+1)
						if id == "" {
							id = moduleID
						}
						if id != "" {
							refs = append(refs, semantic.ChunkRef{ChunkID: id, RefType: semantic.RefCallsByName, RefName: method, Receiver: receiver})
						}
					}
				}
			}
			if name != "" {
				id := innermostChunk(parsed, int(n.StartPoint().Row)+1)
				if id == "" {
					id = moduleID
				}
				if id != "" && !isRecursion(parsed, id, name) {
					refs = append(refs, semantic.ChunkRef{ChunkID: id, RefType: semantic.RefCalls, RefName: name})
				}
			}
		}
		for _, child := range n.Children() {
			walk(child)
		}
	}
	walk(tree.RootNode())
	return refs, nil
}

// isModuleLoad reports whether a call_expression's function node makes the
// call a module load: the `import` keyword (dynamic import) or the bare name
// `require`. A `require` reached through an object (`obj.require()`) is a
// member call, not the CommonJS loader, and stays out.
func isModuleLoad(fn *gotreesitter.Node, lang *gotreesitter.Language, content []byte) bool {
	if fn == nil {
		return false
	}
	switch fn.Type(lang) {
	case "import":
		return true
	case "identifier":
		return GetNodeText(fn, content) == "require"
	}
	return false
}

// jsStaticModuleArg returns the module path of a require() or import() call
// only when it is statically known: exactly one argument, a string literal or
// a template literal with no substitution. A variable, a missing or extra
// argument, or a `${...}` hole gives "": the module cannot be named, and a
// guessed name would be an invented edge.
func jsStaticModuleArg(call *gotreesitter.Node, lang *gotreesitter.Language, content []byte) string {
	args := GetChildByFieldName(call, "arguments", lang)
	if args == nil || args.NamedChildCount() != 1 {
		return ""
	}
	arg := args.NamedChild(0)
	switch arg.Type(lang) {
	case "string":
		return GetNodeText(arg, content)
	case "template_string":
		for i := 0; i < arg.NamedChildCount(); i++ {
			if arg.NamedChild(i).Type(lang) == "template_substitution" {
				return ""
			}
		}
		return GetNodeText(arg, content)
	}
	return ""
}

// jsCallName names a callee only where the name says what is called: a bare
// name as itself, a member of `this` as "this.prop". Any other member call
// (`obj.get()`, `super.get()`, `a.b.get()`) gives "": the resolver links on
// the text after the last dot, so it would link to any lone chunk named
// "get" though nothing ties obj to it. A callee with no name (a call result,
// a computed member) gives "" too. No calls edge is recorded for "";
// jsReceiverCall turns a named member call into a name match. Module loads
// (require, dynamic import) never reach here; extractJSRefs handles them.
func jsCallName(fn *gotreesitter.Node, lang *gotreesitter.Language, content []byte) string {
	if fn == nil {
		return ""
	}
	switch fn.Type(lang) {
	case "identifier":
		return GetNodeText(fn, content)
	case "member_expression":
		prop := GetChildByFieldName(fn, "property", lang)
		obj := GetChildByFieldName(fn, "object", lang)
		if prop == nil || obj == nil || obj.Type(lang) != "this" {
			return ""
		}
		return "this." + GetNodeText(prop, content)
	}
	return ""
}

// jsReceiverCall returns the method name and the receiver text of a member
// call on a receiver other than `this` (`obj.get()`, `a.b.get()`,
// `super.get()`, `this.cache.get()`), which extractJSRefs records as a
// calls_by_name name match. It gives "" when the receiver is not a chain of
// names (a call result, a subscript, any other expression), since following a
// call chain is out of scope, and for a computed member, which has no name.
func jsReceiverCall(fn *gotreesitter.Node, lang *gotreesitter.Language, content []byte) (method, receiver string) {
	if fn == nil || fn.Type(lang) != "member_expression" {
		return "", ""
	}
	prop := GetChildByFieldName(fn, "property", lang)
	obj := GetChildByFieldName(fn, "object", lang)
	if prop == nil || obj == nil || obj.Type(lang) == "this" || !jsNameChain(obj, lang) {
		return "", ""
	}
	return GetNodeText(prop, content), GetNodeText(obj, content)
}

// jsNameChain reports whether n is a name, `this`, `super`, or a member
// access on one of those (`a.b`, `this.cache`).
func jsNameChain(n *gotreesitter.Node, lang *gotreesitter.Language) bool {
	switch n.Type(lang) {
	case "identifier", "this", "super":
		return true
	case "member_expression":
		obj := GetChildByFieldName(n, "object", lang)
		return obj != nil && jsNameChain(obj, lang)
	}
	return false
}

// jsImportSuffixes are the module extensions and test conventions stripped
// from a path import's final segment, repeatedly ("./a.spec.test.js" -> "a").
// ".d" is the TypeScript declaration-file marker, so "./types.d.ts" and the
// extensionless "./types.d" both name "types", as "./types.ts" does.
var jsImportSuffixes = []string{".js", ".mjs", ".cjs", ".jsx", ".ts", ".tsx", ".mts", ".cts", ".json", ".test", ".spec", ".d"}

// jsImportName turns an import source into its last path segment: "./util/io.js"
// -> "io", "lodash/debounce" -> "debounce", "react" -> "react". Imports edges
// are never resolved to chunks (resolveRefsSQL unlinks them); the name is what
// `refs` displays and what dedupes identical rows, so a module suffix (an
// extension like .js, or a convention like .test) would be shown as "a.test"
// instead of "a". Only path sources (./, ../, /) get the suffixes above
// stripped; a bare package specifier keeps its dots, since `lodash.debounce`
// and `chart.js` are package names, not file names (epic 40 T4). A suffix is
// stripped only while a non-empty name remains, so a dotfile such as
// "./.hidden" or "./.test" keeps its name, and a module named "d" ("./d",
// "./d.d.ts") keeps "d".
func jsImportName(source string) string {
	source = strings.Trim(source, "\"'`")
	name := source[strings.LastIndex(source, "/")+1:]
	if !strings.HasPrefix(source, "./") && !strings.HasPrefix(source, "../") && !strings.HasPrefix(source, "/") {
		return name
	}
	for {
		stripped := false
		for _, suf := range jsImportSuffixes {
			if len(name) > len(suf) && strings.HasSuffix(name, suf) {
				name = name[:len(name)-len(suf)]
				stripped = true
				break
			}
		}
		if !stripped {
			return name
		}
	}
}

// innermostChunk returns the ID of the narrowest chunk holding line. A tie
// goes to the chunk later in the slice: the chunkers append a class before
// its methods, so on a one-line class the method wins.
func innermostChunk(chunks []semantic.Chunk, line int) string {
	best := -1
	for i, ch := range chunks {
		if line < ch.StartLine || line > ch.EndLine {
			continue
		}
		if best < 0 || ch.EndLine-ch.StartLine <= chunks[best].EndLine-chunks[best].StartLine {
			best = i
		}
	}
	if best < 0 {
		return ""
	}
	return chunks[best].ID
}
