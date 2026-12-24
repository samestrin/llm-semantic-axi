package commands

import (
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

// readPublicDoc reads a file from the repository root, failing the test when it
// is missing: a reference page that was never written must not read as a page
// that passed its checks.
func readPublicDoc(t *testing.T, rel string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("..", "..", "..", rel))
	if err != nil {
		t.Fatalf("read %s: %v", rel, err)
	}
	return string(data)
}

// publicDocSection returns the body of the first "## <heading>" section whose
// heading starts with the given text, up to the next "## " heading.
func publicDocSection(t *testing.T, doc, heading, name string) string {
	t.Helper()
	lines := strings.Split(doc, "\n")
	start := -1
	for i, line := range lines {
		if strings.HasPrefix(line, "## "+heading) {
			start = i + 1
			break
		}
	}
	if start < 0 {
		t.Fatalf("%s has no %q section", name, "## "+heading)
	}
	end := len(lines)
	for i := start; i < len(lines); i++ {
		if strings.HasPrefix(lines[i], "## ") {
			end = i
			break
		}
	}
	return strings.Join(lines[start:end], "\n")
}

// paragraphStartingWith returns the blank-line-separated paragraph that begins
// with prefix, or "" when there is none.
func paragraphStartingWith(doc, prefix string) string {
	for _, para := range strings.Split(doc, "\n\n") {
		para = strings.TrimSpace(para)
		if strings.HasPrefix(para, prefix) {
			return para
		}
	}
	return ""
}

// TestLanguagesDocKeepsCallEdgeLimits defends the move of the call-edge reference
// out of README.md into docs/languages.md. The rule this repository exists to
// keep is that an empty callers/refs answer in a language with no recorded edges
// means "not indexed", never "none exist". A move that dropped the bold rule, a
// language's "not proof" sentence, the imports caveat or the rebuild warning
// would make an empty answer read as proof, so each is checked here.
func TestLanguagesDocKeepsCallEdgeLimits(t *testing.T) {
	page := readPublicDoc(t, "docs/languages.md")

	// The rule stays prominent: the line carrying it must still be emphasised.
	rule := ""
	for _, line := range strings.Split(page, "\n") {
		if strings.Contains(line, `not "no callers."`) {
			rule = line
			break
		}
	}
	if rule == "" {
		t.Fatal(`docs/languages.md lost the rule that an empty callers result means "not indexed for edges", not "no callers."`)
	}
	if !strings.Contains(rule, "not indexed for edges") {
		t.Errorf("docs/languages.md rule no longer names the other half of the distinction: %s", rule)
	}
	if !strings.Contains(rule, "**") {
		t.Errorf("docs/languages.md rule is no longer emphasised, so an empty answer reads as proof: %s", rule)
	}
	if !strings.Contains(page, "Do not read it as proof.") {
		t.Error(`docs/languages.md lost "Do not read it as proof."`)
	}

	// Every edge-recording language keeps its own limits and its own "not proof".
	for _, prefix := range []string{
		"JavaScript and TypeScript record a `calls` edge",
		"Python records a `calls` edge",
		"Rust records a `calls` edge",
	} {
		para := paragraphStartingWith(page, prefix)
		if para == "" {
			t.Errorf("docs/languages.md lost the paragraph starting %q", prefix)
			continue
		}
		if !strings.Contains(para, "not proof") {
			t.Errorf("docs/languages.md paragraph %q no longer says an empty answer is not proof", prefix)
		}
	}

	// An imports edge is never resolved to a chunk.
	if !strings.Contains(page, "`refs` always lists it as unresolved") {
		t.Error("docs/languages.md lost the rule that an imports edge is always unresolved")
	}

	// An index built before the edges existed has none, and index-update will not
	// add them: the rebuild warning has to survive the move.
	if !strings.Contains(page, "llm-semantic index --force") {
		t.Error("docs/languages.md lost the index --force rebuild warning")
	}
	if !strings.Contains(page, "does not re-chunk files whose hash is unchanged") {
		t.Error("docs/languages.md lost the note that index-update does not re-chunk unchanged files")
	}

	// A module-level call is recorded against the file's `<module>` chunk
	// (epic 40 T5). The page must name that owner and must not regress to
	// saying the call records no edge, which would tell a user an empty
	// `callers` answer is proof when the edge is there.
	jsPara := paragraphStartingWith(page, "JavaScript and TypeScript record a `calls` edge")
	if strings.Contains(jsPara, "has no caller chunk and records no edge") {
		t.Error("docs/languages.md still says a module-level call has no caller chunk and records no edge")
	}
	if !strings.Contains(jsPara, "`<module>`") {
		t.Error("docs/languages.md does not name `<module>` as the owner of a module-level call")
	}

	// The three cases an empty answer can be, which the commands report.
	for _, want := range []string{"symbol not indexed", "not indexed for edges", "recorded in the call graph"} {
		if !strings.Contains(page, want) {
			t.Errorf("docs/languages.md lost the empty-answer case %q", want)
		}
	}
}

// TestReceiverCallDocsSeparateNameMatchesFromCallers defends the epic 28.2
// documentation contract: obj.f() is now a calls_by_name name match, shown by
// callers in its own by_name list, not a resolved caller and not absent. Go is
// deliberately different: its receiver and package calls stay calls edges.
func TestReceiverCallDocsSeparateNameMatchesFromCallers(t *testing.T) {
	page := readPublicDoc(t, "docs/languages.md")
	readme := readPublicDoc(t, "README.md")
	skill := readPublicDoc(t, "skills/llm-semantic/SKILL.md")

	for _, want := range []string{
		"`calls_by_name`",
		"`by_name`",
		"never resolved to a chunk",
		"`--resolved-only`",
		"Go keeps `recv.f()` and `pkg.Func()` as `calls` edges",
	} {
		if !strings.Contains(page, want) {
			t.Errorf("docs/languages.md no longer states %s", want)
		}
	}

	// The overview must not imply that this.foo(), self.foo() or cls.foo()
	// become by_name rows when unresolved: those forms stay calls edges.
	overview := paragraphStartingWith(page, "In the tree-sitter languages below,")
	for _, want := range []string{
		"receiver call through another object (`obj.f()`, `a.b.f()`, `Type::f()`)",
		"JavaScript and TypeScript `this.foo()` and Python `self.foo()`/`cls.foo()` remain `calls` edges",
		"they do not become `by_name` rows",
	} {
		if !strings.Contains(overview, want) {
			t.Errorf("docs/languages.md receiver-call overview lacks %q", want)
		}
	}

	for _, prefix := range []string{
		"JavaScript and TypeScript record a `calls` edge",
		"Python records a `calls` edge",
		"Rust records a `calls` edge",
		"Java, C# and Kotlin record a `calls` edge",
		"C, C++, PHP and Ruby record a `calls` edge",
	} {
		para := paragraphStartingWith(page, prefix)
		if para == "" {
			t.Errorf("docs/languages.md lost the paragraph starting %q", prefix)
		} else if !strings.Contains(para, "`calls_by_name`") {
			t.Errorf("docs/languages.md paragraph %q does not record receiver calls as calls_by_name", prefix)
		}
	}

	for _, example := range []string{
		"by_name[1]{file,name,receiver}:",
		"run,s.store",
		"total: 1",
		"not proof of a call",
	} {
		if !strings.Contains(readme, example) {
			t.Errorf("README.md callers example lacks %q", example)
		}
	}
	for _, want := range []string{"`by_name`", "not proof of a call", "`--resolved-only`"} {
		if !strings.Contains(skill, want) {
			t.Errorf("skills/llm-semantic/SKILL.md lacks %q", want)
		}
	}

	// These are the real pre-28.2 claims this task removes. Keep CHANGELOG.md
	// out of the scan: its old release entries are history, not current limits.
	for name, doc := range map[string]string{
		"docs/languages.md":            page,
		"skills/llm-semantic/SKILL.md": skill,
	} {
		for _, old := range []string{
			"`obj.foo()`, `a.b.foo()` and `super.foo()` are not recorded",
			"`obj.foo()` and `a.b.foo()` are not recorded",
			"`obj.f()`, path calls (`Type::f()`, `Self::f()`) and macros are not recorded",
			"`obj.f()`, `p->f()`, `Type::f()`, a template call",
			"`$f()`, `$obj->f()`, `new X()`, `parent::f()`, `Foo::f()`",
			"`obj.f`, `@x.f`, `Foo.f` and `super` record no edge",
			"calls through another object (`obj.foo()`, `a.b.foo()`), `super.foo()`",
		} {
			if strings.Contains(doc, old) {
				t.Errorf("%s still carries the pre-receiver-call claim %q", name, old)
			}
		}
	}
}

// TestLanguagesDocStatesDeclarationFileImportName defends epic 46 T2 (debt row
// 62f906132636c993): the JS/TS imports paragraph must state the rule T1's test
// pins in code -- a declaration-file import is named without the `.d`, so
// `./types.d.ts` and the extensionless `./types.d` are both `types`, and only
// a module actually named `d` keeps that name. A doc that drops the sentence
// leaves the changed edge names undocumented, so `refs` output a user cannot
// explain.
func TestLanguagesDocStatesDeclarationFileImportName(t *testing.T) {
	page := readPublicDoc(t, "docs/languages.md")
	para := paragraphStartingWith(page, "An `imports` edge, in any language")
	if para == "" {
		t.Fatal("docs/languages.md lost the imports paragraph starting `An `imports` edge, in any language`")
	}
	for _, want := range []string{
		"`./types.d.ts`",
		"the extensionless `./types.d`",
		"are both named `types`",
		"(`./d`, `./d.d.ts`)",
		"keeps that name",
	} {
		if !strings.Contains(para, want) {
			t.Errorf("docs/languages.md imports paragraph lost %s, so it no longer states the rule the T1 test pins", want)
		}
	}
}

// TestLanguagesDocStatesPythonLocalBindings defends the docs side of epic 58
// (EST-11752): the Python paragraph must list every binding kind
// pythonFunctionScope treats as a local, so a reader can explain why a bare
// call to a locally bound name records no edge. The paragraph that still says
// "a nested def or class" only would understate the rule the T1/T2 tests pin,
// and a paragraph that drops the rebuild note lets a user wait on
// index-update for edges that will never arrive.
func TestLanguagesDocStatesPythonLocalBindings(t *testing.T) {
	page := readPublicDoc(t, "docs/languages.md")
	para := paragraphStartingWith(page, "Python records a `calls` edge")
	if para == "" {
		t.Fatal("docs/languages.md lost the paragraph starting `Python records a `calls` edge`")
	}
	for _, want := range []string{
		// Every binding kind T1 collects.
		"its parameters",
		"a nested `def` or `class`",
		"augmented assignment",
		"`for`, `with ... as` or `except ... as`",
		"tuple and list unpacking",
		"walrus `:=` target",
		"`match` capture",
		"`import` or `from ... import`",
		// The boundaries T2 pinned.
		"even after the call",
		"does not enter a nested function, class or lambda",
		"first iterable",
		"`global f`",
		"`nonlocal f`",
		// The rebuild rule: index-update will not fix an old index.
		"does not re-extract a file whose hash is unchanged",
		"llm-semantic index --force",
	} {
		if !strings.Contains(para, want) {
			t.Errorf("docs/languages.md Python paragraph lost %q, so it no longer states the rule the scope walk implements", want)
		}
	}
}

// TestBenchmarksQualityDocNamesTheOneRebaselineCommand defends the docs side
// of the search-quality work: the page must say how to add a query to the
// labelled set and how to rebaseline on purpose, and the rebaseline must be
// one documented command, `make bench-quality-write`. A doc that drops the
// query format, or names a second way to move the baseline, leaves the
// baseline movable through a door nobody guards.
func TestBenchmarksQualityDocNamesTheOneRebaselineCommand(t *testing.T) {
	page := readPublicDoc(t, "docs/benchmarks-quality.md")
	if !strings.Contains(page, "make bench-quality-write") {
		t.Error("docs/benchmarks-quality.md does not name `make bench-quality-write`, the one rebaseline command")
	}
	for _, want := range []string{"queries.yaml", "id", "kind", "labels", "grade", "file", "symbol", "line"} {
		if !strings.Contains(page, want) {
			t.Errorf("docs/benchmarks-quality.md does not document how to add a query: missing %q", want)
		}
	}
}

// TestReadmeDocumentationSectionLinksReferencePages defends the README side of
// the move: the reference pages must stay reachable from a Documentation
// section, docs/axi-audit.md must stay linked as history, every link must resolve
// to a file that exists, and the front page must still name the call-edge
// distinction rather than only pointing at a page that does.
func TestReadmeDocumentationSectionLinksReferencePages(t *testing.T) {
	readme := readPublicDoc(t, "README.md")
	section := publicDocSection(t, readme, "Documentation", "README.md")

	linkRe := regexp.MustCompile(`\(([^)\s#]+\.md)(?:#[^)\s]*)?\)`)
	linked := map[string]bool{}
	for _, m := range linkRe.FindAllStringSubmatch(section, -1) {
		linked[strings.TrimPrefix(m[1], "./")] = true
	}
	for _, want := range []string{
		"docs/languages.md",
		"docs/staleness.md",
		"docs/axi-conformance.md",
		"docs/storage-contract.md",
		"docs/axi-audit.md",
	} {
		if !linked[want] {
			t.Errorf("README.md Documentation section does not link %s", want)
		}
	}
	for target := range linked {
		if strings.HasPrefix(target, "http") {
			continue
		}
		if _, err := os.Stat(filepath.Join("..", "..", "..", target)); err != nil {
			t.Errorf("README.md Documentation section links %s, which does not exist: %v", target, err)
		}
	}

	// The audit is a snapshot, not the current record: its line must say so.
	auditLine := ""
	for _, line := range strings.Split(section, "\n") {
		if strings.Contains(line, "docs/axi-audit.md") {
			auditLine = line
			break
		}
	}
	if auditLine == "" {
		t.Fatal("README.md Documentation section has no line for docs/axi-audit.md")
	}
	if !strings.Contains(strings.ToLower(auditLine), "history") {
		t.Errorf("README.md links docs/axi-audit.md without saying it is history: %s", auditLine)
	}

	// The sharpest limit stays visible on the front page, not only in docs/.
	if !strings.Contains(readme, "not indexed for edges") {
		t.Error(`README.md no longer names "not indexed for edges", so an empty callers answer reads as "none exist"`)
	}
}

// conformanceVerdictOK reports whether a conformance-table status cell states
// a Met or Exception verdict. A cell that starts with "Not" ("Not Met") is a
// failure verdict, not a Met one, even though it contains "Met": accepting it
// would report a failed principle as conforming (debt row 7c7eb10bef97791e).
func conformanceVerdictOK(cell string) bool {
	status := strings.Trim(cell, "*")
	if status == "" || strings.HasPrefix(status, "Not") {
		return false
	}
	return strings.Contains(status, "Met") || strings.Contains(status, "Exception")
}

// TestConformanceVerdictGuardRejectsNotVerdicts is the sabotage list for the
// conformance verdict guard (debt row 7c7eb10bef97791e). The old check accepted
// any cell containing "Met", so a row rewritten to "Not Met" -- a failure
// verdict -- passed a guard whose own message says "want a Met or Exception
// verdict". Each rejected row below is a sabotage the guard must catch; each
// accepted row is a verdict the current docs use, which must keep passing.
func TestConformanceVerdictGuardRejectsNotVerdicts(t *testing.T) {
	cases := []struct {
		cell string
		ok   bool
	}{
		{"Not Met", false},     // the debt row's sabotage: contains "Met" but says the opposite
		{"**Not Met**", false}, // bold cells are trimmed before the verdict is read
		{"Not met", false},
		{"", false},
		{"**", false},
		{"Pending", false},
		{"Met", true},
		{"**Met**", true},
		{"Met, with an exception", true}, // principle 7's actual verdict
		{"Exception", true},
	}
	for _, tc := range cases {
		if got := conformanceVerdictOK(tc.cell); got != tc.ok {
			t.Errorf("conformanceVerdictOK(%q) = %v, want %v", tc.cell, got, tc.ok)
		}
	}
}

// TestAxiConformanceDocKeepsTenPrinciples defends the move of the conformance
// table into docs/axi-conformance.md: all ten principles must arrive, in order,
// each with a verdict and a note. A truncated move that dropped a row would
// silently drop an exception, which is the same failure as reporting success for
// work that did not happen.
func TestAxiConformanceDocKeepsTenPrinciples(t *testing.T) {
	page := readPublicDoc(t, "docs/axi-conformance.md")

	var rows [][]string
	for _, line := range strings.Split(page, "\n") {
		if !strings.HasPrefix(strings.TrimSpace(line), "|") {
			continue
		}
		cells := strings.Split(strings.Trim(strings.TrimSpace(line), "|"), "|")
		if len(cells) != 4 {
			continue
		}
		for i := range cells {
			cells[i] = strings.TrimSpace(cells[i])
		}
		if _, err := strconv.Atoi(cells[0]); err != nil {
			continue // header or separator row
		}
		rows = append(rows, cells)
	}
	if len(rows) != 10 {
		t.Fatalf("docs/axi-conformance.md has %d numbered principle rows, want 10", len(rows))
	}
	for i, cells := range rows {
		if cells[0] != strconv.Itoa(i+1) {
			t.Errorf("docs/axi-conformance.md row %d is numbered %q, want %d", i+1, cells[0], i+1)
		}
		if cells[1] == "" {
			t.Errorf("docs/axi-conformance.md principle %s has no name", cells[0])
		}
		if !conformanceVerdictOK(cells[2]) {
			t.Errorf("docs/axi-conformance.md principle %s status = %q, want a Met or Exception verdict", cells[0], cells[2])
		}
		if cells[3] == "" {
			t.Errorf("docs/axi-conformance.md principle %s has no note, so its verdict is unexplained", cells[0])
		}
	}

	// The standing --json exception is part of the record, not a footnote that
	// can fall off in a move.
	if !strings.Contains(page, "`--json` keeps its pre-AXI schema") {
		t.Error("docs/axi-conformance.md lost the --json scope note")
	}
	if !strings.Contains(page, "standing exception") {
		t.Error("docs/axi-conformance.md no longer calls the --json schema a standing exception")
	}
}

// TestStalenessDocKeepsHonestReportingRules defends the move of the staleness
// reference into docs/staleness.md. The parts that keep a stale or unmeasured
// index from reading as a fresh one -- counts only when measured, the plain line
// on stderr for --json/--min, and a record written only when every file indexed
// -- must survive the move.
func TestStalenessDocKeepsHonestReportingRules(t *testing.T) {
	page := readPublicDoc(t, "docs/staleness.md")

	for _, want := range []string{
		"Counts appear only when measured",
		"stderr",
		"every file indexed",
		"leaves the previous record in place",
		"not_applicable",
	} {
		if !strings.Contains(page, want) {
			t.Errorf("docs/staleness.md lost %q", want)
		}
	}
	for _, state := range []string{"fresh", "stale", "unknown"} {
		if !strings.Contains(page, "`"+state+"`") {
			t.Errorf("docs/staleness.md lost the %q state", state)
		}
	}
}

// TestCallersWalkDocsCoverStableIDsDepthAndTotals defends the public contract
// for exact-symbol caller walks: without the name/sym distinction a reader can
// merge same-named symbols, and without the emitted-total/truncation distinction
// a capped answer reads as the complete call graph.
func TestCallersWalkDocsCoverStableIDsDepthAndTotals(t *testing.T) {
	readme := readPublicDoc(t, "README.md")
	const callersHeading = "### `callers`"
	start := strings.Index(readme, callersHeading)
	if start < 0 {
		t.Fatalf("README.md has no %q subsection", callersHeading)
	}
	section := readme[start+len(callersHeading):]
	if end := strings.Index(section, "\n### "); end >= 0 {
		section = section[:end]
	}
	for _, want := range []string{
		"`sym`",
		"every indexed symbol with that name",
		"exactly one",
		"`--depth N`",
		"breadth-first",
		"1-5",
		"default 1",
		"`--limit N`",
		"default 100",
		"unique",
		"`total`",
		"emitted",
		"`truncated`",
		"never walked",
		"above depth 1",
		"`--full`",
		"`--json`",
		"unless `--min` is set",
	} {
		if !strings.Contains(section, want) {
			t.Errorf("README.md callers section lacks %q", want)
		}
	}

	conformance := readPublicDoc(t, "docs/axi-conformance.md")
	rows := map[string]string{}
	for _, line := range strings.Split(conformance, "\n") {
		for _, number := range []string{"2", "4"} {
			if strings.HasPrefix(line, "| "+number+" |") {
				rows[number] = line
			}
		}
	}
	for _, want := range []string{"`sym`", "`depth`", "above depth 1", "`--full`", "`--json`", "unless `--min` is set"} {
		if !strings.Contains(rows["2"], want) {
			t.Errorf("docs/axi-conformance.md row 2 lacks %q", want)
		}
	}
	for _, want := range []string{"emitted", "`truncated`", "name matches"} {
		if !strings.Contains(rows["4"], want) {
			t.Errorf("docs/axi-conformance.md row 4 lacks %q", want)
		}
	}

	languages := readPublicDoc(t, "docs/languages.md")
	for _, want := range []string{"`callers --depth`", "resolved call edges", "languages with call edges", "Name matches"} {
		if !strings.Contains(languages, want) {
			t.Errorf("docs/languages.md caller-walk note lacks %q", want)
		}
	}
}

// TestImpactDocsCoverWalkHistoryAndFailures defends the public impact contract:
// the reader must be able to bound the caller walk, distinguish its compact rows
// from full output, and tell unavailable history from a failed git query. The
// conformance rows carry the same distinctions so the two references cannot
// drift into claiming that missing history is a successful empty history.
func TestImpactDocsCoverWalkHistoryAndFailures(t *testing.T) {
	readme := readPublicDoc(t, "README.md")
	section := publicDocSection(t, readme, "Usage", "README.md")
	start := strings.Index(section, "### `impact`")
	if start < 0 {
		t.Fatal("README.md Usage has no `impact` subsection")
	}
	section = section[start+len("### `impact`"):]
	if end := strings.Index(section, "\n### "); end >= 0 {
		section = section[:end]
	}
	for _, want := range []string{
		"`impact <symbol|sym>`",
		"resolved call edges",
		"breadth-first",
		"cycle",
		"`--depth N`",
		"1-5",
		"default 1",
		"`--limit N`",
		"default 100",
		"`total`",
		"emitted",
		"`truncated`",
		"`summary`",
		"`by_depth`",
		"test files",
		"`--full`",
		"`--json`",
		"`--history`",
		"20",
		"`commits`",
		"`fix_commits`",
		"`stale_index`",
		"`staleness_unknown`",
		"`not_a_git_repo`",
		"`timeout`",
		"`git_failed`",
	} {
		if !strings.Contains(section, want) {
			t.Errorf("README.md impact section lacks %q", want)
		}
	}
	mcp := paragraphStartingWith(readme, "`llm-semantic-mcp` is an MCP server")
	if !strings.Contains(mcp, "`llm_semantic_impact`") {
		t.Error("README.md MCP paragraph does not name llm_semantic_impact")
	}

	conformance := readPublicDoc(t, "docs/axi-conformance.md")
	rows := map[string]string{}
	for _, line := range strings.Split(conformance, "\n") {
		for _, number := range []string{"2", "4", "5", "6"} {
			if strings.HasPrefix(line, "| "+number+" |") {
				rows[number] = line
			}
		}
	}
	for _, want := range []string{"`impact`", "`file`", "`name`", "`depth`", "`ref`", "`--full`", "`--json`"} {
		if !strings.Contains(rows["2"], want) {
			t.Errorf("docs/axi-conformance.md row 2 lacks impact schema detail %q", want)
		}
	}
	for _, want := range []string{"`impact`", "`total`", "emitted", "`truncated`", "`by_depth`"} {
		if !strings.Contains(rows["4"], want) {
			t.Errorf("docs/axi-conformance.md row 4 lacks impact aggregate detail %q", want)
		}
	}
	for _, want := range []string{"`impact`", "`none_recorded`", "`symbol_not_indexed`", "`not_indexed_for_edges`"} {
		if !strings.Contains(rows["5"], want) {
			t.Errorf("docs/axi-conformance.md row 5 lacks impact empty-state detail %q", want)
		}
	}
	for _, want := range []string{"`impact --history`", "`stale_index`", "`staleness_unknown`", "`not_a_git_repo`", "`timeout`", "`git_failed`", "exit 0", "exit 1"} {
		if !strings.Contains(rows["6"], want) {
			t.Errorf("docs/axi-conformance.md row 6 lacks impact history failure detail %q", want)
		}
	}
}
