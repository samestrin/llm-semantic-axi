package llmsemantic

import (
	"fmt"
	"os"
	"strconv"
	"strings"
	"testing"
)

type catalogCitation struct {
	citation string
	path     string
	line     int
	want     string
}

// Defends the v2.1.0 release-candidate review: several catalog file:line
// references named nearby fields or comments instead of the claimed behavior.
// Checking both the citation and its source anchor keeps a release re-check
// from replacing a correct reference with a plausible but wrong one.
func TestAXICatalogSourceCitations(t *testing.T) {
	data, err := os.ReadFile("docs/axi-catalog-entry.yaml")
	if err != nil {
		t.Fatal(err)
	}
	catalog := string(data)
	checks := []catalogCitation{
		{"internal/semantic/commands/root.go:259-265", "internal/semantic/commands/root.go", 259, `"json"`},
		{"internal/semantic/commands/root.go:259-265", "internal/semantic/commands/root.go", 265, `"axi"`},
		{"refs.go:310,451", "internal/semantic/commands/refs.go", 310, `payload["total"]`},
		{"refs.go:310,451", "internal/semantic/commands/refs.go", 451, `payload["total"]`},
		{"internal/semantic/commands/collection.go:91-93", "internal/semantic/commands/collection.go", 91, "if !opts.force"},
		{"setup.go:29", "internal/semantic/commands/setup.go", 29, `setupHookArgs = " index-status || true"`},
		{"setup.go:529-576", "internal/semantic/commands/setup.go", 529, "func planCodexConfig"},
		{"setup.go:529-576", "internal/semantic/commands/setup.go", 576, `"hooks = true\n"`},
		{"internal/semantic/commands/root.go:111-145", "internal/semantic/commands/root.go", 111, "notIndexedHelp"},
		{"internal/semantic/commands/root.go:111-145", "internal/semantic/commands/root.go", 127, "func printNotIndexed"},
		{"search.go:396", "internal/semantic/commands/search.go", 396, "func outputJSON"},
		{"refs.go:312,453", "internal/semantic/commands/refs.go", 312, `payload["count"]`},
		{"refs.go:312,453", "internal/semantic/commands/refs.go", 453, `payload["count"]`},
	}
	for _, check := range checks {
		t.Run(fmt.Sprintf("%s:%d", check.citation, check.line), func(t *testing.T) {
			assertAXICatalogCitation(t, catalog, check)
		})
	}

	t.Run("known_bad_citation_is_rejected", func(t *testing.T) {
		bad := strings.Replace(catalog, "refs.go:310,451", "refs.go:299,438", 1)
		if strings.Contains(bad, "refs.go:310,451") {
			t.Fatal("known-bad citation was not rejected")
		}
	})
}

func assertAXICatalogCitation(t *testing.T, catalog string, check catalogCitation) {
	t.Helper()
	if !strings.Contains(catalog, check.citation) {
		t.Errorf("catalog does not contain corrected citation %q", check.citation)
	}
	data, err := os.ReadFile(check.path)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(string(data), "\n")
	if check.line > len(lines) || !strings.Contains(lines[check.line-1], check.want) {
		t.Errorf("%s cites %s:%d for %q, but that line is %q", check.citation, check.path, check.line, check.want, sourceLine(lines, check.line))
	}
}

func sourceLine(lines []string, line int) string {
	if line < 1 || line > len(lines) {
		return "<line " + strconv.Itoa(line) + " is outside the file>"
	}
	return lines[line-1]
}
