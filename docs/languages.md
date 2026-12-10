# Languages and call edges

What `llm-semantic index` indexes, and what `callers` and `refs` can answer for it. The README's Limits section summarises this page.

**Empty means "not indexed", not "none exist".** Only the Go, JavaScript, TypeScript, Python, Rust, Java, C# and Kotlin chunkers record call edges, so an empty `callers` or `refs` answer in any other language is not proof that nothing calls the symbol. The table and the per-language limits are below.

## Language table

Every extension `RegisterAllChunkers` registers, and what indexes it. A test (`TestReadmeLanguageTable_MatchesRegisteredExtensions`) fails when this table and the registered extensions disagree.

| Language | Extensions | Chunker | Call edges |
|---|---|---|---|
| Go | `.go` | Go (`go/ast`) | yes |
| C | `.c` | tree-sitter | no |
| C++ | `.cpp` `.cxx` `.cc` `.hpp` `.hxx` `.hh` `.h` | tree-sitter | no |
| C# | `.cs` | tree-sitter | yes |
| Java | `.java` | tree-sitter | yes |
| JavaScript | `.js` `.jsx` `.mjs` `.cjs` | tree-sitter | yes |
| Kotlin | `.kt` `.kts` | tree-sitter | yes |
| PHP | `.php` `.php5` `.php7` `.phtml` | tree-sitter | no |
| Python | `.py` `.pyi` `.pyw` | tree-sitter | yes |
| Ruby | `.rb` | tree-sitter | no |
| Rust | `.rs` | tree-sitter | yes |
| TypeScript | `.ts` `.tsx` `.mts` `.cts` | tree-sitter | yes |
| Markdown | `.md` `.markdown` | markdown | no |
| HTML | `.html` `.htm` | HTML | no |
| Other text | `.adoc` `.bash` `.cfg` `.conf` `.csv` `.diff` `.fish` `.ini` `.json` `.log` `.patch` `.rst` `.sh` `.text` `.toml` `.txt` `.xml` `.yaml` `.yml` `.zsh` | generic text windows | no |

In a tree-sitter language, a non-blank line outside every function, method and type chunk (an `#include`, `using`, `namespace` or import line, a macro, a top-level statement) is indexed in a text window named after the file, even when the file parses cleanly; such a file is not reported as a fallback. The windows own no call or import edge, and a call never resolves to one: a top-level import still belongs to the file's first named chunk. Go is the exception: `go/ast` chunks only functions, methods and types, so a Go file's `package`, `import`, `const` and `var` lines are in no chunk ([measured](clean-parse-uncovered-lines.md)).

## Known limit: call edges exist for Go, JavaScript, TypeScript, Python, Rust, Java, C# and Kotlin only

`callers` and `refs` read call edges from the index, and only the Go, JavaScript, TypeScript, Python, Rust, Java, C# and Kotlin chunkers emit them (see the table above). **An empty `callers` result in a C, C++, PHP, Ruby or any other file whose row says `no` means "not indexed for edges", not "no callers."** Do not read it as proof.

JavaScript and TypeScript record a call only when the callee is a bare name (`foo()`) or has a `this.` receiver (`this.foo()`). A bare constructor (`new Foo()`) records a call too; a constructor with a receiver (`new a.Foo()`) does not. `obj.foo()`, `a.b.foo()` and `super.foo()` are not recorded until plan 28.2 adds receiver calls as name matches, so an empty `callers` for a method that is only called through another object is still not proof. A call at module level, outside any function, method or class, is recorded and owned by the file's `<module>` chunk, which spans the whole file; `callers` and `search` print that reserved name where a function name would otherwise appear, and a file that fell back to text windows has no `<module>` chunk and records no such edge. A `this.foo()` call links only to a `foo` method of the caller's own class, in the same file; when that class has none, or the call is not inside a class, `refs` lists it as unresolved rather than linking it to some other `foo`.

Python records a call when the callee is a bare name (`foo()`) or has a `self.` or `cls.` receiver, and records an `imports` edge for each imported module or name. `obj.foo()` and `a.b.foo()` are not recorded and there are no type-use edges, so an empty `callers` for a method that is only called through another object is not proof there. A call is attributed to the innermost function or method that contains it, never to the enclosing class. A bare `f()` is not recorded when an enclosing function body defines a nested `def f` or `class f`, because that name is local rather than the module-level chunk. A `global f` declaration keeps the call module-bound even when an outer function defines its own `f`. Calls in default arguments use the enclosing scope and are not hidden by the new function's own body definitions. When a bare call's name is ambiguous globally, one same-file function or class is still a valid target; a same-named method in another class is not.

Rust records a call when the callee is a bare name (`helper()`, `helper::<T>()`) or has a `self.` receiver and the caller's own `impl` or trait defines a method of that name, and records an `imports` edge for each `use`, named by the path's last segment with aliases ignored and nothing for a wildcard. `obj.f()`, path calls (`Type::f()`, `Self::f()`) and macros are not recorded, and there are no type-use edges. A call is attributed to the innermost function or method that contains it, as in Python. A `self.f()` call resolves only to a method in the caller's own `impl` or trait, even when a free function or another method has the same name. A bare `f()` does not get that receiver scope: if both a free function and a method named `f` exist, it stays unresolved rather than guessing the method. A call inside an inline `mod` body or in a `const` or `static` initialiser has no function to belong to and records no edge, and neither does `self.f()` when `f` is defined in a second `impl` block rather than the caller's own; nothing tracks that last miss. So an empty `callers` for a method reached only through those forms is not proof.

Java, C# and Kotlin record a call when the callee is a bare name (`f()`; C#'s `F<T>()` too) or has a `this.` receiver and the caller's own class declares a method of that name, and record an `imports` edge for each `import` (Java, Kotlin) or `using` directive (C#), named by the path's last segment with aliases ignored and nothing for a wildcard. A Java static import names its member, and a C# alias or `using static` names its target's last segment. A `this.f()` whose own class has no method `f` records no edge at all, not an unresolved one. In Java and C#, a method of a class nested inside the caller's class does not count; Kotlin's check is looser and also accepts a method of a class nested inside it. When a C# bare call's name is ambiguous globally, one method in the caller's own type remains a valid target; overloaded candidates stay unresolved. `obj.f()`, `super.f()`, C#'s `base.F()` and static `Type.f()` calls are not recorded until plan 28.2, and there are no type-use edges. A call is attributed to the innermost method or constructor that contains it (in C# also a destructor or local function; in Kotlin a function or secondary constructor); a call in a field or property initialiser, a Java static block, a Kotlin `init` block, a C# property accessor, indexer or operator, or a C# top-level statement has no method chunk to belong to and records no edge.

Constructors are not call targets in Java or C#: `new X()`, `this(...)`, `super(...)` and C#'s `base(...)` record no edge. Kotlin has no `new`, so a bare `Foo()` is recorded like any other bare call, whether it constructs a `Foo` or calls a function.

`this.` is recorded only while it still names the caller's class. Inside a Java anonymous or local class body, and inside a Kotlin object expression, anonymous function, local class or extension function, `this` is another object, so `this.f()` records no edge there. A Java or C# lambda and a C# anonymous method keep the method's `this`. A Kotlin lambda is taken to rebind `this`, since syntax cannot tell a receiver lambda (`with`, `apply`, `run`, any builder) from a plain one; only a lambda passed to a known plain-lambda standard function (`let`, `also`, `forEach`, `map`, `filter` and similar) keeps it. A labelled `this@A.f()` records nothing. So an empty `callers` for a method reached only through those forms is not proof.

Recursion follows one rule in all eight languages: a call from a function or method to itself records no self-edge. This includes a bare `f()` inside function `f` and receiver calls such as `this.f()`, `self.f()`, `cls.f()` or Go's `r.f()` inside method `f`. In Go, JavaScript, TypeScript, Python and Rust a bare `f()` inside a method named `f` is different: it calls the free function `f`, not the method, so its edge is kept. Java, C# and Kotlin are the exception: there a bare `m()` inside method `m` is the method calling itself, so it records no self-edge either.

An `imports` edge, in any language, names a module or package and is never resolved to a chunk, so `refs` always lists it as unresolved. `import debounce from "lodash/debounce"` is not linked to a local `function debounce`, and Go's `import "net/http"` is not linked to a `func http`. In JavaScript and TypeScript the name is the source's last path segment, and a module extension or a `.test` or `.spec` convention is stripped only from a path source (`./a.test` is `a`); a bare package specifier keeps its dots (`lodash.debounce`), since that is a package name, not a file name. A TypeScript declaration file is named by the same rule: `./types.d.ts` and the extensionless `./types.d` are both named `types`, because `.d` is the declaration-file marker and is stripped like any other path suffix, so only a module actually named `d` (`./d`, `./d.d.ts`) keeps that name.

**An index built before those edges were recorded has no JavaScript, TypeScript, Python, Rust, Java, C# or Kotlin edges, and one built before the `<module>` chunk existed has no module-level JavaScript or TypeScript edges. Run `llm-semantic index --force` to rebuild it;** `index-update` does not re-chunk files whose hash is unchanged.

The commands say which case an empty answer is, in the default TOON output and `--plain` (TOON adds a `status` field): `symbol not indexed` when no chunk carries the name, `not indexed for edges` when the symbol is indexed only in languages the index holds no edges for, and `recorded in the call graph` only when an empty answer is genuine. `--json` keeps its old shape and does not carry this. The status is read from the index, not from the list of chunkers, so an index built before Java, C# and Kotlin recorded edges keeps answering `not indexed for edges` for them until `llm-semantic index --force` rebuilds it.
