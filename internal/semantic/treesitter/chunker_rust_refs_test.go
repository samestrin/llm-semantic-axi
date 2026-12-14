package treesitter

import (
	"context"
	"strings"
	"testing"

	"github.com/samestrin/llm-semantic-axi/v2/internal/semantic"
)

// rustRefsFixture covers each shape epic 03.2 T1 names: a direct call, a
// self. method call, use imports (a plain path, an alias, a {a, b} list with
// self, a wildcard, and one inside a function), an impl whose methods make
// calls the impl itself does not, and calls and a use no function chunk holds
// (an impl const, a static, the body of an inline mod).
const rustRefsFixture = `use std::collections::HashMap;
use crate::store::{self, load, save as persist};
use crate::prelude::*;

pub struct Config {
    items: HashMap<String, u32>,
}

impl Repo {
    const LIMIT: usize = limit();

    pub fn get(&self) -> u32 {
        self.fetch();
        helper()
    }

    fn fetch(&self) {
        self.fetch();
    }
}

fn helper() -> u32 {
    use std::fmt::Write;
    helper();
    0
}

static TABLE: u32 = compute();

mod inner {
    use other::thing;

    fn hidden() {
        buried();
    }
}
`

// Defends the epic 03.2 T1 success line: a Rust file indexed the way the CLI
// indexes it (through the registered, Fallback-wrapped chunker) stores call
// and import edges. Before T1 RustChunker had no ExtractRefs, so a Rust index
// held no edges at all and callers/refs answered empty. It also pins the ways
// copying GoChunker would go wrong for Rust: a field access is not a type use,
// so no uses_type row; an impl spans its methods, so attributing by line range
// would make Repo a caller of everything get calls; and a call in an impl
// const, a static or an inline mod body has no function to belong to, so it
// writes no edge rather than landing on the impl, the first chunk or the mod.
func TestRustRefs_IndexedThroughTheRegisteredChunker(t *testing.T) {
	storage, mgr, dir := newRefIndex(t, "rs")
	writePython(t, dir, "repo.rs", rustRefsFixture)
	if _, err := mgr.Index(context.Background(), dir, semantic.IndexOptions{}); err != nil {
		t.Fatalf("Index: %v", err)
	}

	got := storedRefs(t, storage)
	want := map[string][]string{
		// Top-level imports go to the file's first chunk, as GoChunker
		// does; each is named by its last segment, aliases ignored, and the
		// wildcard names nothing.
		"Config": {"imports:HashMap", "imports:load", "imports:save", "imports:store"},
		"Repo":   {},
		// The clean-parse text window holding the file's top-level lines
		// (Epic 57 T2) is stored and owns no edge: its imports stay on the
		// first named chunk.
		"repo": {},
		"get":  {"calls:helper", "calls:self.fetch"},
		// self.fetch() inside fetch is recursion, so no edge.
		"fetch": {},
		// A use inside a function belongs to it; helper() is recursion.
		"helper": {"imports:Write"},
		// An inline mod is a ChunkFile chunk: it owns nothing, neither the
		// call nor the use in its body.
		"inner": {},
	}
	for name, edges := range want {
		if strings.Join(got[name], ",") != strings.Join(edges, ",") {
			t.Errorf("%s edges = %v, want %v", name, got[name], edges)
		}
	}
	for name, edges := range got {
		if _, ok := want[name]; !ok {
			t.Errorf("unexpected chunk %q with edges %v", name, edges)
		}
		for _, e := range edges {
			if strings.HasPrefix(e, string(semantic.RefUsesType)+":") {
				t.Errorf("%s has a uses_type edge %q; a Rust path or field access is not a type use", name, e)
			}
		}
	}
}

// rustRefStrings extracts refs with a bare RustChunker and renders each as
// "chunk type:name".
func rustRefStrings(t *testing.T, src string) []string {
	t.Helper()
	c := NewRustChunker()
	chunks, err := c.Chunk("m.rs", []byte(src))
	if err != nil {
		t.Fatalf("Chunk: %v", err)
	}
	refs, err := c.ExtractRefs("m.rs", []byte(src), chunks)
	if err != nil {
		t.Fatalf("ExtractRefs: %v", err)
	}
	names := map[string]string{}
	for _, ch := range chunks {
		names[ch.ID] = ch.Name
	}
	var got []string
	for _, r := range refs {
		got = append(got, names[r.ChunkID]+" "+string(r.RefType)+":"+r.RefName)
	}
	return got
}

// Defends recursion being one rule, as in GoChunker and PythonChunker: f()
// inside f and self.f() inside method f write no self-edge, while a call to a
// differently named function or method keeps its edge.
func TestRustRefs_RecursionIsOneRuleForBareAndSelf(t *testing.T) {
	cases := map[string]string{
		"bare":      "fn f() {\n    f();\n}\n",
		"self":      "impl C {\n    fn f(&self) {\n        self.f();\n    }\n}\n",
		"other":     "impl C {\n    fn f(&self) {\n        self.g();\n    }\n\n    fn g(&self) {}\n}\n",
		"bareOther": "fn f() {\n    g();\n}\n",
		"generic":   "fn f() {\n    g::<u8>();\n}\n",
		"receiver":  "fn f(o: O) {\n    o.g();\n    (self.g)();\n}\n",
	}
	want := map[string]string{
		"bare": "", "self": "",
		"other": "f calls:self.g", "bareOther": "f calls:g", "generic": "f calls:g",
		// Only a self. receiver names a resolvable method; o.g() is a
		// name match (epic 28.2 T2), and (self.g)() calls a field.
		"receiver": "f calls_by_name:g",
	}
	for name, src := range cases {
		if got := strings.Join(rustRefStrings(t, src), ","); got != want[name] {
			t.Errorf("%s: refs = %q, want %q", name, got, want[name])
		}
	}
}

// rustUnresolvableFixture holds a lone free fn get and, around it, every call
// form epic 03.2 T2 says must write no edge: a non-self receiver, path calls,
// macros (one with get() in its arguments), self.get() from an impl with no
// get of its own, a call in a mod tests body, and f(); self.f(); inside a free
// fn f. used() is the control that proves edges are stored and resolved at all.
const rustUnresolvableFixture = `fn get() -> u32 {
    0
}

impl Obj {
    fn run(&self, obj: Obj) {
        obj.get();
        Obj::get();
        Self::get();
        store::get();
        get!();
        println!("{}", get());
        self.get();
        used();
    }
}

fn used() {}

fn f() {
    f();
    self.f();
}

mod tests {
    fn t() {
        get();
    }
}
`

// Defends the epic 03.2 T2 success line: the resolver links a call to the
// only rs chunk carrying the last-dot name, so obj.get(), Obj::get(),
// self.get() from an impl without get, or a get() inside a macro or a test
// mod stored as "get" would all make the free fn get their callee. Each must
// write no calls edge, so get has no callers, while run's call to used
// resolves. Since epic 28.2 T2 the receiver and path calls are calls_by_name
// name matches instead, which the resolver never links; macros and the test
// mod body still write nothing.
func TestRustRefs_UnresolvableCallsWriteNoEdge(t *testing.T) {
	storage, mgr, dir := newRefIndex(t, "rs")
	writePython(t, dir, "lib.rs", rustUnresolvableFixture)
	if _, err := mgr.Index(context.Background(), dir, semantic.IndexOptions{}); err != nil {
		t.Fatalf("Index: %v", err)
	}

	got := storedRefs(t, storage)
	want := map[string][]string{
		"get":   {},
		"Obj":   {},
		"run":   {"calls:used", "calls_by_name:get", "calls_by_name:get", "calls_by_name:get", "calls_by_name:get", "calls_by_name:get"},
		"used":  {},
		"f":     {"calls_by_name:f"},
		"tests": {},
	}
	for name, edges := range want {
		if strings.Join(got[name], ",") != strings.Join(edges, ",") {
			t.Errorf("%s edges = %v, want %v", name, got[name], edges)
		}
	}
	for name, edges := range got {
		if _, ok := want[name]; !ok {
			t.Errorf("unexpected chunk %q with edges %v", name, edges)
		}
	}

	ctx := context.Background()
	chunks, err := storage.List(ctx, semantic.ListOptions{})
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	ids := map[string]string{}
	for _, c := range chunks {
		ids[c.Name] = c.ID
	}
	if callers, err := storage.GetCallers(ctx, ids["get"]); err != nil || len(callers) != 0 {
		t.Errorf("get callers = %+v, err = %v; want none", callers, err)
	}
	if callers, err := storage.GetCallers(ctx, ids["used"]); err != nil || len(callers) != 1 || callers[0].ChunkID != ids["run"] {
		t.Errorf("used callers = %+v, err = %v; want run (the control edge did not resolve)", callers, err)
	}
}

// Defends recording self.f only when the caller's own impl or trait holds a
// method f: the resolver would otherwise link self.f to any lone chunk named
// f, a free fn or another type's method. Otherwise it is a calls_by_name name
// match on self (epic 28.2 T2), never a calls edge.
func TestRustRefs_SelfCallNeedsAMethodInTheCallersContainer(t *testing.T) {
	cases := map[string]string{
		"sameImpl":   "impl A {\n    fn f(&self) {\n        self.g();\n    }\n\n    fn g(&self) {}\n}\n",
		"otherImpl":  "impl A {\n    fn f(&self) {\n        self.g();\n    }\n}\n\nimpl B {\n    fn g(&self) {}\n}\n",
		"freeFn":     "fn g() {}\n\nimpl A {\n    fn f(&self) {\n        self.g();\n    }\n}\n",
		"trait":      "trait T {\n    fn f(&self) {\n        self.g();\n    }\n\n    fn g(&self) {}\n}\n",
		"traitDecl":  "trait T {\n    fn f(&self) {\n        self.g();\n    }\n\n    fn g(&self);\n}\n",
		"noReceiver": "impl A {\n    fn g(&self) {}\n}\n\nfn f() {\n    self.g();\n}\n",
	}
	want := map[string]string{
		"sameImpl": "f calls:self.g", "trait": "f calls:self.g",
		"otherImpl": "f calls_by_name:g", "freeFn": "f calls_by_name:g", "noReceiver": "f calls_by_name:g",
		// A declaration without a body is not a chunk, so nothing holds g.
		"traitDecl": "f calls_by_name:g",
	}
	for name, src := range cases {
		if got := strings.Join(rustRefStrings(t, src), ","); got != want[name] {
			t.Errorf("%s: refs = %q, want %q", name, got, want[name])
		}
	}
}

// Defends use names matching PythonChunker.importNames and jsImportName: the
// last path segment, aliases ignored, nested {a, b} lists expanded, a self
// item named by its path, and nothing for a wildcard.
func TestRustRefs_UseNames(t *testing.T) {
	src := "use a::{b::{c, d as e}, f::*, self};\nuse g;\nuse ::h::i;\nuse {j, k};\nuse super::*;\n\nfn first() {}\n"
	want := "first imports:c,first imports:d,first imports:a,first imports:g,first imports:i,first imports:j,first imports:k"
	if got := strings.Join(rustRefStrings(t, src), ","); got != want {
		t.Errorf("refs = %q, want %q", got, want)
	}
}

// Defends "nothing to attribute to": a file with a use and a call but no
// chunk yields no edge and no error rather than an edge with an empty chunk
// ID; so does a file whose only chunk is an inline mod.
func TestRustRefs_NoOwnerYieldsNoEdge(t *testing.T) {
	c := NewRustChunker()
	refs, err := c.ExtractRefs("s.rs", []byte("use a::b;\nstatic X: u32 = f();\n"), nil)
	if err != nil || len(refs) != 0 {
		t.Errorf("no chunks: refs = %v, err = %v; want none", refs, err)
	}
	if got := rustRefStrings(t, "mod m {\n    use a::b;\n    fn g() {\n        h();\n    }\n}\n"); len(got) != 0 {
		t.Errorf("mod only: refs = %v, want none", got)
	}
}

// Defends "a wrong edge is worse than none" for code that does not parse: a
// call or use the grammar still found inside a fallback text window must not
// become an edge, from the window or from any other chunk, while the clean
// function keeps its own.
func TestRustRefs_NoEdgeFromAFallbackTextWindow(t *testing.T) {
	src := []byte("fn ok() {\n    good();\n}\n\nuse a::b;\nstatic X: u32 = bad(1) +;\n")
	f := WithFallback(NewRustChunker())
	chunks, err := f.Chunk("b.rs", src)
	if err != nil {
		t.Fatalf("Chunk: %v", err)
	}
	windows := 0
	for _, c := range chunks {
		if c.Type == semantic.ChunkFile {
			windows++
		}
	}
	if windows == 0 {
		t.Fatalf("precondition: no text window in %+v; the fixture no longer falls back", chunks)
	}
	refs, err := f.ExtractRefs("b.rs", src, chunks)
	if err != nil {
		t.Fatalf("ExtractRefs: %v", err)
	}
	if len(refs) != 1 || refs[0].RefName != "good" {
		t.Errorf("refs = %+v, want only ok's call to good", refs)
	}
}

// Defends the true SearchWorker self.search_path edges and the false bare
// search_path targets from pinned ripgrep crates/core/search.rs. The self calls
// must resolve to the method in their impl, not the same-file free helper; the
// two bare calls in search_path itself must stay unresolved between the two.
func TestRustRefs_RipgrepSearchPathEdgesAndBareCallGuard(t *testing.T) {
	src := `impl<W: WriteColor> SearchWorker<W> {
    pub(crate) fn search(
        &mut self,
        haystack: &crate::haystack::Haystack,
    ) -> io::Result<SearchResult> {
        self.search_path(path)
    }

    fn search_decompress(&mut self, path: &Path) -> io::Result<SearchResult> {
        let Some(ref decomp_builder) = self.decomp_builder else {
            return self.search_path(path);
        };
        Ok(search_result)
    }

    fn search_decompress_by_magic(
        &mut self,
        path: &Path,
    ) -> io::Result<SearchResult> {
        let Some(ref decomp_builder) = self.decomp_builder else {
            return self.search_path(path);
        };
        let Some(mut rdr) = decomp_builder.build_by_magic(path).map_err(|err| {
            io::Error::new(io::ErrorKind::Other, format!("{err}"))
        })?
        else {
            return self.search_path(path);
        };
        Ok(search_result)
    }

    fn search_path(&mut self, path: &Path) -> io::Result<SearchResult> {
        match self.matcher {
            RustRegex(ref m) => search_path(m, searcher, printer, path),
            #[cfg(feature = "pcre2")]
            PCRE2(ref m) => search_path(m, searcher, printer, path),
        }
    }
}
`
	var relevant []string
	for _, edge := range rustRefStrings(t, src) {
		if strings.HasSuffix(edge, " calls:self.search_path") || strings.HasSuffix(edge, " calls:search_path") {
			relevant = append(relevant, edge)
		}
	}
	got := strings.Join(relevant, ",")
	want := "search calls:self.search_path," +
		"search_decompress calls:self.search_path," +
		"search_decompress_by_magic calls:self.search_path," +
		"search_decompress_by_magic calls:self.search_path," +
		"search_path calls:search_path,search_path calls:search_path"
	if got != want {
		t.Errorf("refs = %q, want the four true self calls and two unqualified free-helper calls", got)
	}

	storage, mgr, dir := newRefIndex(t, "rs")
	writePython(t, dir, "search.rs", src+`
fn search_path<M: Matcher, W: WriteColor>(
    matcher: M,
    searcher: &mut grep::searcher::Searcher,
    printer: &mut Printer<W>,
    path: &Path,
) -> io::Result<SearchResult> {
    Ok(SearchResult {})
}
`)
	if _, err := mgr.Index(context.Background(), dir, semantic.IndexOptions{}); err != nil {
		t.Fatalf("Index: %v", err)
	}
	chunks, err := storage.List(context.Background(), semantic.ListOptions{})
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	for _, ch := range chunks {
		if ch.Name != "search_path" || ch.Type != semantic.ChunkMethod {
			continue
		}
		callers, err := storage.GetCallers(context.Background(), ch.ID)
		if err != nil {
			t.Fatalf("GetCallers: %v", err)
		}
		if len(callers) != 4 {
			t.Errorf("method search_path has %d resolved callers, want the four self-call occurrences: %+v", len(callers), callers)
		}
		refs, err := storage.GetRefs(context.Background(), ch.ID)
		if err != nil {
			t.Fatalf("GetRefs: %v", err)
		}
		bare := 0
		for _, ref := range refs {
			if ref.RefName == "search_path" {
				bare++
				if ref.RefTargetID != "" {
					t.Errorf("bare free-helper call resolved to %q, want unresolved rather than the same-named method", ref.RefTargetID)
				}
			}
		}
		if bare != 2 {
			t.Errorf("method has %d bare search_path refs, want both match arms", bare)
		}
		return
	}
	t.Fatal("method search_path chunk was not indexed")
}

// Defends MultiLine's three true self.sink_matched edges from pinned ripgrep
// glue.rs: calls nested in a match arm, a match else arm and a while body must
// resolve to their own impl's method, not a same-named free function.
func TestRustRefs_RipgrepMultiLineSinkMatchedEdges(t *testing.T) {
	src := `impl<'s, M: Matcher, S: Sink> MultiLine<'s, M, S> {
    pub(crate) fn run(mut self) -> Result<(), S::Error> {
        keepgoing = match self.last_match.take() {
            None => true,
            Some(last_match) => {
                if self.sink_context(&last_match)? {
                    self.sink_matched(&last_match)?;
                }
                true
            }
        };
        Ok(())
    }

    fn sink(&mut self) -> Result<bool, S::Error> {
        match self.last_match.take() {
            None => Ok(true),
            Some(last_match) => {
                if last_match.end() >= line.start() {
                    Ok(true)
                } else {
                    self.sink_matched(&last_match)
                }
            }
        }
    }

    fn sink_matched_inverted(&mut self) -> Result<bool, S::Error> {
        while let Some(line) = stepper.next_match(self.slice) {
            if !self.sink_matched(&line)? {
                return Ok(false);
            }
        }
        Ok(true)
    }

    fn sink_context(&mut self, range: &Range) -> Result<bool, S::Error> {
        Ok(true)
    }

    fn sink_matched(&mut self, range: &Range) -> Result<bool, S::Error> {
        self.core.matched(self.slice, range)
    }
}
`
	var relevant []string
	for _, edge := range rustRefStrings(t, src) {
		if strings.HasSuffix(edge, " calls:self.sink_matched") || edge == "run calls:self.sink_context" {
			relevant = append(relevant, edge)
		}
	}
	got := strings.Join(relevant, ",")
	want := "run calls:self.sink_context,run calls:self.sink_matched," +
		"sink calls:self.sink_matched,sink_matched_inverted calls:self.sink_matched"
	if got != want {
		t.Errorf("refs = %q, want all three sink_matched callers", got)
	}

	storage, mgr, dir := newRefIndex(t, "rs")
	writePython(t, dir, "glue.rs", src)
	writePython(t, dir, "other.rs", "fn sink_matched() {}\n")
	if _, err := mgr.Index(context.Background(), dir, semantic.IndexOptions{}); err != nil {
		t.Fatalf("Index: %v", err)
	}
	chunks, err := storage.List(context.Background(), semantic.ListOptions{})
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	for _, ch := range chunks {
		if ch.Name != "sink_matched" || ch.Type != semantic.ChunkMethod {
			continue
		}
		callers, err := storage.GetCallers(context.Background(), ch.ID)
		if err != nil {
			t.Fatalf("GetCallers: %v", err)
		}
		if len(callers) != 3 {
			t.Errorf("method sink_matched has %d resolved callers, want run, sink and sink_matched_inverted: %+v", len(callers), callers)
		}
		return
	}
	t.Fatal("method sink_matched chunk was not indexed")
}
