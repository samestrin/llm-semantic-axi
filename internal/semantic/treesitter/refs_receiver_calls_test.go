package treesitter

import (
	"context"
	"sort"
	"testing"

	"github.com/samestrin/llm-semantic-axi/v2/internal/semantic"
)

// receiverCallRows extracts edges through the registered factory chunker for
// path, as refRows does, and renders each as "chunk ref_type ref_name", with
// " on <receiver>" when the ref carries one, sorted.
func receiverCallRows(t *testing.T, path, src string) []string {
	t.Helper()
	factory := semantic.NewChunkerFactory()
	RegisterAll(factory)
	c, ok := factory.GetByExtension(path)
	if !ok {
		t.Fatalf("no chunker for %s", path)
	}
	chunks, err := c.Chunk(path, []byte(src))
	if err != nil {
		t.Fatalf("Chunk: %v", err)
	}
	refs, err := c.(semantic.RefExtractor).ExtractRefs(path, []byte(src), chunks)
	if err != nil {
		t.Fatalf("ExtractRefs: %v", err)
	}
	names := map[string]string{}
	for _, ch := range chunks {
		names[ch.ID] = ch.Name
	}
	var rows []string
	for _, r := range refs {
		row := names[r.ChunkID] + " " + string(r.RefType) + " " + r.RefName
		if r.Receiver != "" {
			row += " on " + r.Receiver
		}
		rows = append(rows, row)
	}
	sort.Strings(rows)
	return rows
}

// Defends the epic 28.2 T2 success line, per language: `obj.f()` is a call
// through another object, which tree-sitter cannot tie to one chunk, so it is
// recorded as exactly one calls_by_name (the method name, with the receiver as
// written) and never as a calls edge, which the resolver would link to any
// lone chunk named f. Before T2 the call wrote nothing, so callers had no way
// to show it even as a name match.
func TestReceiverCall_ObjDotFIsOneCallsByName(t *testing.T) {
	cases := []struct{ path, src string }{
		{"a.js", "function run(obj) {\n    obj.f();\n}\n"},
		{"a.ts", "function run(obj: O) {\n    obj.f();\n}\n"},
		{"a.tsx", "function run(obj: O) {\n    obj.f();\n}\n"},
		{"a.py", "def run(obj):\n    obj.f()\n"},
		{"a.rs", "fn run(obj: O) {\n    obj.f();\n}\n"},
	}
	for _, tc := range cases {
		t.Run(tc.path, func(t *testing.T) {
			assertRows(t, receiverCallRows(t, tc.path, tc.src), "run calls_by_name f on obj")
		})
	}
}

// Defends the receiver shapes the plan names (obj.f(), a.b.f(), Type::f())
// being recorded with the receiver text as written, and the calls that stay
// as they were: a bare call and a this./self. call keep their calls edge
// (the resolver links those within the caller's own file or class), and a
// receiver that is itself a call, a subscript or any other expression writes
// nothing, since multi-step call chains are out of the plan's scope.
func TestReceiverCall_ReceiverShapes(t *testing.T) {
	t.Run("javascript", func(t *testing.T) {
		src := `class Store {
    load(obj) {
        helper();
        this.get();
        obj.get();
        obj?.get();
        a.b.get();
        this.cache.get();
        super.get();
        make().get();
        obj[k].get();
        obj[k]();
    }
}
`
		for _, path := range []string{"s.js", "s.ts"} {
			assertRows(t, receiverCallRows(t, path, src),
				"load calls helper",
				"load calls make",
				"load calls this.get",
				"load calls_by_name get on a.b",
				"load calls_by_name get on obj",
				"load calls_by_name get on obj",
				"load calls_by_name get on super",
				"load calls_by_name get on this.cache",
			)
		}
	})

	t.Run("python", func(t *testing.T) {
		src := `class Store:
    def load(self, obj):
        helper()
        self.get()
        obj.get()
        a.b.get()
        self.cache.get()
        make().get()
        obj[k].get()
        super().get()
`
		assertRows(t, receiverCallRows(t, "s.py", src),
			"load calls helper",
			"load calls make",
			"load calls self.get",
			"load calls super",
			"load calls_by_name get on a.b",
			"load calls_by_name get on obj",
			"load calls_by_name get on self.cache",
		)
	})

	t.Run("rust", func(t *testing.T) {
		src := `impl Store {
    fn load(&self, obj: O) {
        helper();
        self.get();
        obj.get();
        a.b.get();
        self.cache.get();
        Store::get();
        Self::get();
        crate::store::get();
        obj.get::<u8>();
        make().get();
        obj[0].get();
    }

    fn get(&self) {}
}
`
		assertRows(t, receiverCallRows(t, "s.rs", src),
			"load calls helper",
			"load calls make",
			"load calls self.get",
			"load calls_by_name get on Self",
			"load calls_by_name get on Store",
			"load calls_by_name get on a.b",
			"load calls_by_name get on crate::store",
			"load calls_by_name get on obj",
			"load calls_by_name get on obj",
			"load calls_by_name get on self.cache",
		)
	})
}

// Defends a Rust self.g() that the caller's own impl does not define: the
// resolver would link self.g to any lone chunk named g, so it is not a calls
// edge, but it is still a call through a receiver, so it is a name match
// rather than nothing.
func TestReceiverCall_RustSelfCallOutsideTheContainerIsANameMatch(t *testing.T) {
	src := "impl A {\n    fn f(&self) {\n        self.g();\n    }\n}\n\nimpl B {\n    fn g(&self) {}\n}\n"
	assertRows(t, receiverCallRows(t, "m.rs", src), "f calls_by_name g on self")
}

// Defends a name match not being dropped as recursion: in `def save(self):
// self.store.save()` the inner save is another object's method, the common
// delegation shape, and a name match says only that the names agree.
func TestReceiverCall_SameNameIsNotRecursion(t *testing.T) {
	cases := []struct{ path, src string }{
		{"a.js", "function save(store) {\n    store.save();\n}\n"},
		{"a.py", "def save(store):\n    store.save()\n"},
		{"a.rs", "fn save(store: S) {\n    store.save();\n}\n"},
	}
	for _, tc := range cases {
		t.Run(tc.path, func(t *testing.T) {
			assertRows(t, receiverCallRows(t, tc.path, tc.src), "save calls_by_name save on store")
		})
	}
}

// Defends where a name match is attributed: like a calls edge, to the
// innermost function holding it (never to a class that spans the method),
// a file-scope call where that language puts a file-scope call (JavaScript's
// <module> chunk, Python's first chunk), and with no edge from a place that
// has no function to belong to in the language's own rule (a Rust static
// initialiser).
func TestReceiverCall_AttributedToTheInnermostFunction(t *testing.T) {
	assertRows(t, receiverCallRows(t, "a.js", "class C {\n    m(o) {\n        o.f();\n    }\n}\n"), "m calls_by_name f on o")
	assertRows(t, receiverCallRows(t, "a.py", "class C:\n    def m(self, o):\n        o.f()\n"), "m calls_by_name f on o")
	assertRows(t, receiverCallRows(t, "a.js", "app.listen(80);\n"), "<module> calls_by_name listen on app")
	assertRows(t, receiverCallRows(t, "a.py", "def first():\n    pass\n\napp.run()\n"), "first calls_by_name run on app")
	assertRows(t, receiverCallRows(t, "a.rs", "static T: u32 = o.f();\n\nfn first() {}\n"))
}

// Defends the stored form end to end, for each language, through the index
// the CLI builds: the row is calls_by_name with its receiver, it is never
// linked to the lone chunk named f (so callers f lists no resolved caller),
// and refs leaves it out, so refs stays the resolved and typed-edge view.
func TestReceiverCall_StoredUnlinkedThroughTheIndex(t *testing.T) {
	cases := []struct{ ext, src string }{
		{"js", "function f() {}\n\nfunction run(obj) {\n    obj.f();\n}\n"},
		{"ts", "function f() {}\n\nfunction run(obj: O) {\n    obj.f();\n}\n"},
		{"py", "def f():\n    pass\n\ndef run(obj):\n    obj.f()\n"},
		{"rs", "fn f() {}\n\nfn run(obj: O) {\n    obj.f();\n}\n"},
	}
	for _, tc := range cases {
		t.Run(tc.ext, func(t *testing.T) {
			ctx := context.Background()
			storage, mgr, dir := newRefIndex(t, tc.ext)
			writePython(t, dir, "m."+tc.ext, tc.src)
			if _, err := mgr.Index(ctx, dir, semantic.IndexOptions{}); err != nil {
				t.Fatalf("Index: %v", err)
			}
			chunks, err := storage.List(ctx, semantic.ListOptions{})
			if err != nil {
				t.Fatalf("List: %v", err)
			}
			ids := map[string]string{}
			for _, c := range chunks {
				ids[c.Name] = c.ID
			}
			if ids["f"] == "" || ids["run"] == "" {
				t.Fatalf("precondition: chunks f and run must be indexed, got %v", ids)
			}

			refs, err := storage.GetRefs(ctx, ids["run"])
			if err != nil {
				t.Fatalf("GetRefs: %v", err)
			}
			if len(refs) != 1 {
				t.Fatalf("run refs = %+v, want exactly one calls_by_name", refs)
			}
			want := semantic.ChunkRef{ChunkID: ids["run"], RefType: semantic.RefCallsByName, RefName: "f", Receiver: "obj"}
			if refs[0] != want {
				t.Errorf("run ref = %+v, want %+v (unlinked)", refs[0], want)
			}

			if callers, err := storage.GetCallersByName(ctx, "f"); err != nil || len(callers) != 0 {
				t.Errorf("callers f = %+v, err = %v; want no resolved caller", callers, err)
			}
			if listed, err := storage.GetRefsByName(ctx, "run"); err != nil || len(listed) != 0 {
				t.Errorf("refs run = %+v, err = %v; want none (a name match is not a refs edge)", listed, err)
			}
		})
	}
}
