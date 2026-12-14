package treesitter

import (
	"testing"

	"github.com/samestrin/llm-semantic-axi/v2/internal/semantic"
)

// refChunker is a chunker that also extracts refs, as every edge language's
// chunker does.
type refChunker interface {
	semantic.Chunker
	semantic.RefExtractor
}

// extractRefsFor chunks src with c under path and returns its refs.
func extractRefsFor(t *testing.T, c refChunker, path, src string) []semantic.ChunkRef {
	t.Helper()
	chunks, err := c.Chunk(path, []byte(src))
	if err != nil {
		t.Fatalf("Chunk(%s): %v", path, err)
	}
	refs, err := c.ExtractRefs(path, []byte(src), chunks)
	if err != nil {
		t.Fatalf("ExtractRefs(%s): %v", path, err)
	}
	return refs
}

// refString renders a ref as "chunk type:name", plus " on receiver" for a
// calls_by_name, so a test sees what the name match was made through.
func refString(chunk string, r semantic.ChunkRef) string {
	s := chunk + " " + string(r.RefType) + ":" + r.RefName
	if r.RefType == semantic.RefCallsByName {
		s += " on " + r.Receiver
	}
	return s
}

// assertOneNameMatch fails unless refs hold exactly one calls_by_name, for
// method under receiver recv and never linked to a chunk, and no calls edge.
func assertOneNameMatch(t *testing.T, refs []semantic.ChunkRef, method, recv string) {
	t.Helper()
	var byName []semantic.ChunkRef
	for _, r := range refs {
		switch r.RefType {
		case semantic.RefCalls:
			t.Errorf("unexpected calls edge %+v: a receiver call cannot be resolved without types", r)
		case semantic.RefCallsByName:
			byName = append(byName, r)
		}
	}
	if len(byName) != 1 {
		t.Fatalf("calls_by_name refs = %+v, want exactly one", byName)
	}
	r := byName[0]
	if r.RefName != method || r.Receiver != recv || r.RefTargetID != "" || r.ChunkID == "" {
		t.Errorf("calls_by_name = %+v, want RefName %q, Receiver %q, an owning chunk and no target", r, method, recv)
	}
}

// Defends the epic 28.2 T4 success line for C: obj.f() is a name match, not
// a resolved call. Before T4 it wrote nothing, so callers missed every call
// through a struct of function pointers.
func TestCRefs_ReceiverCallIsOneNameMatch(t *testing.T) {
	src := "void run(struct ops obj) {\n    obj.f();\n}\n"
	assertOneNameMatch(t, extractRefsFor(t, NewCChunker(), "m.c", src), "f", "obj")
}

// Defends the epic 28.2 T4 success line for C++: obj.f() is a name match, not
// a resolved call (the resolver links on the last name alone, so a calls
// edge would be a guess).
func TestCppRefs_ReceiverCallIsOneNameMatch(t *testing.T) {
	src := "void run(T obj) {\n    obj.f();\n}\n"
	assertOneNameMatch(t, extractRefsFor(t, NewCppChunker(), "m.cpp", src), "f", "obj")
}

// Defends the epic 28.2 T4 success line for PHP: $obj->f() is a name match,
// not a resolved call.
func TestPHPRefs_ReceiverCallIsOneNameMatch(t *testing.T) {
	src := "<?php\nfunction run($obj) {\n    $obj->f();\n}\n"
	assertOneNameMatch(t, extractRefsFor(t, NewPHPChunker(), "m.php", src), "f", "$obj")
}

// Defends the epic 28.2 T4 success line for Ruby: obj.f is a name match, not
// a resolved call.
func TestRubyRefs_ReceiverCallIsOneNameMatch(t *testing.T) {
	src := "def run(obj)\n  obj.f()\nend\n"
	assertOneNameMatch(t, extractRefsFor(t, NewRubyChunker(), "m.rb", src), "f", "obj")
}
