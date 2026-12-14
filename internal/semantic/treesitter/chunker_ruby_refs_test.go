package treesitter

import (
	"context"
	"strings"
	"testing"

	"github.com/samestrin/llm-semantic-axi/v2/internal/semantic"
)

// rubyRefsFixture covers each shape epic 28.1 T4 names: require and
// require_relative, a bare call with and without parentheses, self.f to a
// method of the caller's own class, and the calls that must write no edge: a
// bare identifier, a local variable named like a method, and a top-level
// script call. self.f to a method the class does not hold, self.f in a class
// method and a receiver call are calls_by_name name matches (epic 28.2 T4),
// never calls edges.
const rubyRefsFixture = `require 'json'
require_relative "../lib/util/strbuf.rb"

setup_logging()

class Repo
  def save(record)
    validate(record)
    log "saving"
    self.persist
    self.missing
    flush
    other.persist
  end

  def persist
    count = 1
    count
  end

  def self.build
    self.persist
  end
end
`

// Defends the epic 28.1 T4 success line: a Ruby file indexed the way the CLI
// indexes it (through the registered, Fallback-wrapped chunker) stores call
// and import edges. Before T4 RubyChunker had no ExtractRefs, so a Ruby index
// held no edges and callers/refs answered "not indexed for edges". It also
// pins the no-edge cases: a bare flush may be a local variable, and a
// top-level call has no method to belong to. self.missing names no method of
// Repo, self.persist in a class method is Repo itself, and other.persist has
// an unknown receiver, so each is only a name match.
func TestRubyRefs_IndexedThroughTheRegisteredChunker(t *testing.T) {
	storage, mgr, dir := newRefIndex(t, "rb")
	writePython(t, dir, "repo.rb", rubyRefsFixture)
	if _, err := mgr.Index(context.Background(), dir, semantic.IndexOptions{}); err != nil {
		t.Fatalf("Index: %v", err)
	}

	got := storedRefs(t, storage)
	want := map[string][]string{
		// Requires go to the file's first named chunk, named by the path's
		// last segment.
		"Repo": {"imports:json", "imports:strbuf"},
		"save": {"calls:log", "calls:self.persist", "calls:validate",
			"calls_by_name:missing", "calls_by_name:persist"},
		"persist": {},
		"build":   {"calls_by_name:persist"},
	}
	for name, edges := range want {
		if strings.Join(got[name], ",") != strings.Join(edges, ",") {
			t.Errorf("%s edges = %v, want %v", name, got[name], edges)
		}
	}
	for name, edges := range got {
		if _, ok := want[name]; !ok && len(edges) != 0 {
			t.Errorf("unexpected chunk %q with edges %v", name, edges)
		}
	}
}

// Defends against stale Ruby edges: an edit that removes a method's last call
// must leave it with none, through both the full index and the incremental
// update.
func TestRubyRefs_EditDroppingLastCallClearsItsEdges(t *testing.T) {
	for name, reindex := range map[string]func(context.Context, *semantic.IndexManager, string) error{
		"index --force": func(ctx context.Context, mgr *semantic.IndexManager, dir string) error {
			_, err := mgr.Index(ctx, dir, semantic.IndexOptions{Force: true})
			return err
		},
		"update": func(ctx context.Context, mgr *semantic.IndexManager, dir string) error {
			_, err := mgr.Update(ctx, dir, semantic.UpdateOptions{})
			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			storage, mgr, dir := newRefIndex(t, "rb")
			ctx := context.Background()

			writePython(t, dir, "a.rb", "def a\n  b()\nend\n\ndef b\nend\n")
			if _, err := mgr.Index(ctx, dir, semantic.IndexOptions{}); err != nil {
				t.Fatalf("Index: %v", err)
			}
			if got := storedRefs(t, storage)["a"]; len(got) != 1 || got[0] != "calls:b" {
				t.Fatalf("precondition: a edges = %v, want [calls:b]", got)
			}

			writePython(t, dir, "a.rb", "def a\nend\n\ndef b\nend\n")
			if err := reindex(ctx, mgr, dir); err != nil {
				t.Fatalf("re-index: %v", err)
			}
			for chunk, edges := range storedRefs(t, storage) {
				if len(edges) != 0 {
					t.Errorf("%s still has edges %v after the edit removed the file's last call", chunk, edges)
				}
			}
		})
	}
}

// Defends "a wrong edge is worse than none" for code that does not parse: a
// call or require the grammar still found inside a fallback text window must
// not become an edge, from the window or from any other chunk, while the
// clean method keeps its own.
func TestRubyRefs_NoEdgeFromAFallbackTextWindow(t *testing.T) {
	src := []byte("def ok\n  good()\nend\n\nrequire 'a'\nx = bad(1) +\n")
	f := WithFallback(NewRubyChunker())
	chunks, err := f.Chunk("b.rb", src)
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
	refs, err := f.ExtractRefs("b.rb", src, chunks)
	if err != nil {
		t.Fatalf("ExtractRefs: %v", err)
	}
	if len(refs) != 1 || refs[0].RefName != "good" {
		t.Errorf("refs = %+v, want only ok's call to good", refs)
	}
}

// rubyRefStrings extracts refs with a bare RubyChunker and renders each as
// "chunk type:name", plus " on receiver" for a calls_by_name.
func rubyRefStrings(t *testing.T, src string) []string {
	t.Helper()
	c := NewRubyChunker()
	chunks, err := c.Chunk("m.rb", []byte(src))
	if err != nil {
		t.Fatalf("Chunk: %v", err)
	}
	refs, err := c.ExtractRefs("m.rb", []byte(src), chunks)
	if err != nil {
		t.Fatalf("ExtractRefs: %v", err)
	}
	names := map[string]string{}
	for _, ch := range chunks {
		names[ch.ID] = ch.Name
	}
	var got []string
	for _, r := range refs {
		got = append(got, refString(names[r.ChunkID], r))
	}
	return got
}

// Defends require names matching the other languages' imports: the string
// argument's last path segment without a .rb extension, single or double
// quoted, with or without parentheses, require_relative too. The require call
// itself is no calls edge, and a require of a computed path (a variable or an
// interpolated string) names no file and writes nothing.
func TestRubyRefs_RequireIsAnImportAndNoCall(t *testing.T) {
	src := "require 'json'\nrequire \"net/http\"\nrequire_relative '../lib/a/util.rb'\nrequire('x/y')\nrequire path\nrequire \"#{dir}/z\"\n\ndef first\n  require 'inner'\nend\n\ndef second\nend\n"
	want := "first imports:json,first imports:http,first imports:util,first imports:y,first imports:inner"
	if got := strings.Join(rubyRefStrings(t, src), ","); got != want {
		t.Errorf("refs = %q, want %q", got, want)
	}
}

// Defends "nothing to attribute to": a file with a require and a call but no
// chunk yields no edge and no error rather than an edge with an empty chunk
// ID, and a top-level script call records no edge even when the file has a
// method to hand it to.
func TestRubyRefs_TopLevelScriptCallRecordsNoEdge(t *testing.T) {
	c := NewRubyChunker()
	refs, err := c.ExtractRefs("s.rb", []byte("require 'a'\nrun()\n"), nil)
	if err != nil || len(refs) != 0 {
		t.Errorf("no chunks: refs = %v, err = %v; want none", refs, err)
	}
	cases := map[string]string{
		"script":        "run()\nmain ARGV\n\ndef run\nend\n",
		"classBody":     "class A\n  attr_reader :x\n  configure()\n  def m\n  end\nend\n",
		"moduleBody":    "module M\n  setup()\n  def self.m\n  end\nend\n",
		"afterTheDef":   "def run\nend\nrun()\n",
		"oneLineScript": "def run; end; run()\n",
	}
	for name, src := range cases {
		if got := rubyRefStrings(t, src); len(got) != 0 {
			t.Errorf("%s: refs = %v, want none", name, got)
		}
	}
}

// Defends "never a bare identifier": in Ruby a bare name may be a local
// variable, so only a call node (f(), f arg, f! or a call with a block) is a
// call. tree-sitter reads `count -1` and `count [1]` after a local `count` as
// calls, which Ruby does not, so a call without parentheses whose name is
// bound locally before it (a parameter, an assignment, a block parameter, a
// rescue variable) writes no edge either; with parentheses it is always a
// method call and keeps its edge.
func TestRubyRefs_LocalVariableNamedLikeAMethodRecordsNoEdge(t *testing.T) {
	cases := map[string]string{
		"bareIdentifier": "def m\n  helper\nend\n",
		"assigned":       "def m\n  helper = 1\n  helper\nend\n",
		"assignedMinus":  "def m\n  helper = 1\n  helper -1\nend\n",
		"param":          "def m(helper)\n  helper -1\nend\n",
		"optionalParam":  "def m(helper = 2)\n  helper -1\nend\n",
		"keywordParam":   "def m(helper:)\n  helper -1\nend\n",
		"multiAssign":    "def m\n  a, helper = 1, 2\n  helper -1\nend\n",
		"opAssign":       "def m\n  helper ||= 1\n  helper -1\nend\n",
		"blockParam":     "def m\n  xs.each { |helper| helper -1 }\nend\n",
		"rescueVar":      "def m\n  begin\n  rescue => helper\n    helper -1\n  end\nend\n",
		"forVar":         "def m\n  for helper in xs\n    helper -1\n  end\nend\n",
		"parens":         "def m\n  helper = 1\n  helper()\nend\n",
		"assignedAfter":  "def m\n  helper -1\n  helper = 1\nend\n",
		"otherMethod":    "def a(helper)\nend\n\ndef b\n  helper -1\nend\n",
		"bang":           "def m\n  save!\nend\n",
		"withArg":        "def m\n  log 'x'\nend\n",
		"withBlock":      "def m\n  retry_on { 1 }\nend\n",
		"interpolated":   "def m\n  \"#{fmt(1)}\"\nend\n",
	}
	want := map[string]string{
		"bareIdentifier": "", "assigned": "", "assignedMinus": "", "param": "",
		"optionalParam": "", "keywordParam": "", "multiAssign": "", "opAssign": "",
		"rescueVar": "", "forVar": "",
		// xs.each is a receiver call, a name match (epic 28.2 T4).
		"blockParam":    "m calls_by_name:each on xs",
		"parens":        "m calls:helper",
		"assignedAfter": "m calls:helper",
		"otherMethod":   "b calls:helper",
		"bang":          "m calls:save!",
		"withArg":       "m calls:log",
		"withBlock":     "m calls:retry_on",
		"interpolated":  "m calls:fmt",
	}
	for name, src := range cases {
		if got := strings.Join(rubyRefStrings(t, src), ","); got != want[name] {
			t.Errorf("%s: refs = %q, want %q", name, got, want[name])
		}
	}
}

// Defends the self.f rule epic 28.1 T4 takes from Java, C# and Kotlin: self.f
// is recorded only from an ordinary instance method whose own class or module
// in the same file holds an instance method f, and only while self is still
// that instance. In def self.x, in class << self and in a block that rebinds
// self (instance_eval, instance_exec, class_eval, define_method, Class.new or
// Struct.new with a block, and their kin class_exec, module_eval,
// module_exec, Module.new and Data.define) self is another object, so self.f
// records no calls edge there, only a calls_by_name name match on self (epic
// 28.2 T4); an ordinary block, a lambda and another constructor's block
// (Thread.new) keep it. A receiver other than self is a name match too, and
// a setter (self.f = 1) records nothing.
func TestRubyRefs_SelfCallOnlyToTheCallersOwnClass(t *testing.T) {
	cases := map[string]string{
		"ownClass":       "class A\n  def m\n    self.f\n  end\n  def f\n  end\nend\n",
		"ownModule":      "module M\n  def m\n    self.f(1)\n  end\n  def f(x)\n  end\nend\n",
		"privateDef":     "class A\n  def m\n    self.f\n  end\n  private def f\n  end\nend\n",
		"safeNav":        "class A\n  def m\n    self&.f\n  end\n  def f\n  end\nend\n",
		"notHeld":        "class A\n  def m\n    self.f\n  end\nend\n\nclass B\n  def f\n  end\nend\n",
		"classMethodF":   "class A\n  def m\n    self.f\n  end\n  def self.f\n  end\nend\n",
		"topLevel":       "def m\n  self.f\nend\n\ndef f\nend\n",
		"defSelf":        "class A\n  def self.m\n    self.f\n  end\n  def f\n  end\nend\n",
		"classLtLtSelf":  "class A\n  class << self\n    def m\n      self.f\n    end\n  end\n  def f\n  end\nend\n",
		"instanceEval":   "class A\n  def m\n    o.instance_eval { self.f }\n  end\n  def f\n  end\nend\n",
		"instanceExec":   "class A\n  def m\n    o.instance_exec(1) { |x| self.f }\n  end\n  def f\n  end\nend\n",
		"classEval":      "class A\n  def m\n    K.class_eval do\n      self.f\n    end\n  end\n  def f\n  end\nend\n",
		"defineMethod":   "class A\n  def m\n    define_method(:x) { self.f }\n  end\n  def f\n  end\nend\n",
		"classNew":       "class A\n  def m\n    Class.new { self.f }\n  end\n  def f\n  end\nend\n",
		"structNew":      "class A\n  def m\n    Struct.new(:a) do\n      self.f\n    end\n  end\n  def f\n  end\nend\n",
		"moduleNew":      "class A\n  def m\n    Module.new { self.f }\n  end\n  def f\n  end\nend\n",
		"rootClassNew":   "class A\n  def m\n    ::Class.new { self.f }\n  end\n  def f\n  end\nend\n",
		"classExec":      "class A\n  def m\n    K.class_exec { self.f }\n  end\n  def f\n  end\nend\n",
		"otherNew":       "class A\n  def m\n    Thread.new { self.f }\n  end\n  def f\n  end\nend\n",
		"privateCaller":  "class A\n  private def m\n    self.f\n    g()\n  end\n  def f\n  end\nend\n",
		"ordinaryBlock":  "class A\n  def m\n    xs.each do |x|\n      self.f\n    end\n  end\n  def f\n  end\nend\n",
		"lambda":         "class A\n  def m\n    -> { self.f }\n  end\n  def f\n  end\nend\n",
		"bareInRebind":   "class A\n  def m\n    o.instance_eval { g() }\n  end\nend\n",
		"otherReceiver":  "class A\n  def m\n    other.f\n    @x.f\n    A.f\n  end\n  def f\n  end\nend\n",
		"setter":         "class A\n  def m\n    self.f = 1\n    self.f += 1\n  end\n  def f\n  end\nend\n",
		"nestedClassF":   "class A\n  def m\n    self.f\n  end\n  class B\n    def f\n    end\n  end\nend\n",
		"outerClassF":    "class A\n  def f\n  end\n  class B\n    def m\n      self.f\n    end\n  end\nend\n",
		"bareSelfMethod": "class A\n  def m\n    f()\n  end\n  def f\n  end\nend\n",
	}
	want := map[string]string{
		"ownClass":      "m calls:self.f",
		"ownModule":     "m calls:self.f",
		"privateDef":    "m calls:self.f",
		"safeNav":       "m calls:self.f",
		"notHeld":       "m calls_by_name:f on self",
		"classMethodF":  "m calls_by_name:f on self",
		"topLevel":      "m calls_by_name:f on self",
		"defSelf":       "m calls_by_name:f on self",
		"classLtLtSelf": "m calls_by_name:f on self",
		"instanceEval":  "m calls_by_name:instance_eval on o,m calls_by_name:f on self",
		"instanceExec":  "m calls_by_name:instance_exec on o,m calls_by_name:f on self",
		"classEval":     "m calls_by_name:class_eval on K,m calls_by_name:f on self",
		// define_method(:x) is itself a bare call; the self.f in its block
		// is only a name match.
		"defineMethod": "m calls:define_method,m calls_by_name:f on self",
		"classNew":     "m calls_by_name:new on Class,m calls_by_name:f on self",
		"structNew":    "m calls_by_name:new on Struct,m calls_by_name:f on self",
		"moduleNew":    "m calls_by_name:new on Module,m calls_by_name:f on self",
		"rootClassNew": "m calls_by_name:new on ::Class,m calls_by_name:f on self",
		"classExec":    "m calls_by_name:class_exec on K,m calls_by_name:f on self",
		// Only the constructors whose block is a class body rebind self.
		"otherNew":       "m calls_by_name:new on Thread,m calls:self.f",
		"privateCaller":  "m calls:self.f,m calls:g",
		"ordinaryBlock":  "m calls_by_name:each on xs,m calls:self.f",
		"lambda":         "m calls:self.f",
		"bareInRebind":   "m calls_by_name:instance_eval on o,m calls:g",
		"otherReceiver":  "m calls_by_name:f on other,m calls_by_name:f on @x,m calls_by_name:f on A",
		"setter":         "",
		"nestedClassF":   "m calls_by_name:f on self",
		"outerClassF":    "m calls_by_name:f on self",
		"bareSelfMethod": "m calls:f",
	}
	for name, src := range cases {
		if got := strings.Join(rubyRefStrings(t, src), ","); got != want[name] {
			t.Errorf("%s: refs = %q, want %q", name, got, want[name])
		}
	}
}

// Defends the recursion rule every edge language shares (epic 37 T1): a call
// from a method to itself writes no self-edge. In Ruby a bare f() inside
// method f calls the method itself through the implicit self, so it is
// recursion as in Java, C# and Kotlin, and so is self.f inside f; a call to
// another method from the same place keeps its own.
func TestRubyRefs_RecursionRecordsNoSelfEdge(t *testing.T) {
	cases := map[string]string{
		"function": "def f\n  f()\n  g()\nend\n\ndef g\nend\n",
		"method":   "class A\n  def f\n    f()\n    f 1\n    self.f\n    self.g\n  end\n  def g\n  end\nend\n",
	}
	want := map[string]string{
		"function": "f calls:g",
		"method":   "f calls:self.g",
	}
	for name, src := range cases {
		if got := strings.Join(rubyRefStrings(t, src), ","); got != want[name] {
			t.Errorf("%s: refs = %q, want %q", name, got, want[name])
		}
	}
}

// Defends attributing a call to the def that encloses it, not to whichever
// chunk shares its line: two methods on one line each keep their own calls,
// and a method the chunker made no chunk for (a def nested in another) hands
// its calls to no one.
func TestRubyRefs_CallBelongsToItsEnclosingMethodNotItsLine(t *testing.T) {
	cases := map[string]string{
		"twoOnOneLine": "def f; g(); end; def h; i(); end\n",
		"nestedDef":    "def f\n  def inner\n    g()\n  end\n  h()\nend\n",
	}
	want := map[string]string{
		"twoOnOneLine": "f calls:g,h calls:i",
		"nestedDef":    "f calls:h",
	}
	for name, src := range cases {
		if got := strings.Join(rubyRefStrings(t, src), ","); got != want[name] {
			t.Errorf("%s: refs = %q, want %q", name, got, want[name])
		}
	}
}
