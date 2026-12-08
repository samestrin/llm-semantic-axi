package main

import (
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

// Defends the audit's committed corpus inputs: all twelve languages have an
// immutable commit and the seven additional repositories are the Epic 49 pins.
func TestCommittedCorpora(t *testing.T) {
	var file CorpusFile
	if err := readJSON("corpora.json", &file); err != nil {
		t.Fatal(err)
	}
	if file.Version != corpusFileVersion || len(file.Corpora) != 12 {
		t.Fatalf("corpus version/count = %d/%d, want 1/12", file.Version, len(file.Corpora))
	}
	wantRepos := map[string]string{
		"go": "samestrin/llm-semantic-axi", "python": "psf/requests",
		"javascript": "lodash/lodash", "typescript": "vuejs/core", "rust": "BurntSushi/ripgrep",
		"java": "apache/commons-lang", "csharp": "dotnet/roslyn", "kotlin": "JetBrains/kotlin",
		"php": "composer/composer", "ruby": "rails/rails", "c": "curl/curl", "cpp": "nlohmann/json",
	}
	seen := make(map[string]bool)
	for _, corpus := range file.Corpora {
		if seen[corpus.Language] {
			t.Errorf("duplicate corpus for %s", corpus.Language)
		}
		seen[corpus.Language] = true
		if !strings.HasSuffix(corpus.RepoURL, wantRepos[corpus.Language]) {
			t.Errorf("%s repo = %q, want %s", corpus.Language, corpus.RepoURL, wantRepos[corpus.Language])
		}
		if len(corpus.Commit) != 40 || corpus.Root == "" {
			t.Errorf("%s corpus is not fully pinned: %+v", corpus.Language, corpus)
		}
		corpus.Commit = strings.Repeat("0", 40)
		if _, err := findCorpus(CorpusFile{Version: 1, Corpora: []Corpus{corpus}}, corpus.Language); err != nil {
			t.Errorf("%s cannot be loaded: %v", corpus.Language, err)
		}
	}
	for language := range wantRepos {
		if !seen[language] {
			t.Errorf("no corpus for %s", language)
		}
	}
}

// Defends the frozen query inputs against empty, reordered or under-specified
// generation: every edge language has deterministic old-index selections.
func TestCommittedQuerySets(t *testing.T) {
	var corpora CorpusFile
	if err := readJSON("corpora.json", &corpora); err != nil {
		t.Fatal(err)
	}
	for _, corpus := range corpora.Corpora {
		if noEdgeChunker[corpus.Language] {
			continue
		}
		filename := filepath.Join("queries", corpus.Language+".json")
		var queries QuerySet
		if err := readJSON(filename, &queries); err != nil {
			t.Errorf("%s: %v", corpus.Language, err)
			continue
		}
		if queries.Version != querySetVersion || queries.Corpus != corpus {
			t.Errorf("%s version/corpus = %d/%+v, want %d/%+v", corpus.Language, queries.Version, queries.Corpus, querySetVersion, corpus)
		}
		if queries.Selection.Source != "old index only" || queries.Selection.ResolvedCallees != 20 || queries.Selection.EvenNames != 20 {
			t.Errorf("%s selection metadata = %+v", corpus.Language, queries.Selection)
		}
		if !strings.Contains(queries.Selection.EvenPositions, "selected corpus language") {
			t.Errorf("%s even-position metadata omits the corpus-language filter: %q", corpus.Language, queries.Selection.EvenPositions)
		}
		if corpus.Language == "csharp" && len(queries.Selection.Limitations) == 0 {
			t.Errorf("C# query selection does not record the old-parser OOM exclusion")
		}
		if len(queries.Languages) != 1 || queries.Languages[0].Language != corpus.Language || len(queries.Languages[0].Queries) == 0 {
			t.Errorf("%s query languages = %+v, want one non-empty list", corpus.Language, queries.Languages)
			continue
		}
		names := queries.Languages[0].Queries
		if !sort.StringsAreSorted(names) {
			t.Errorf("%s queries are not bytewise sorted: %v", corpus.Language, names)
		}
		for i, name := range names {
			if name == "" || i > 0 && names[i-1] == name {
				t.Errorf("%s queries contain an empty name or duplicate at %d: %v", corpus.Language, i, names)
			}
		}
	}
	if _, err := os.Stat("queries"); err != nil {
		t.Fatalf("generated query directory: %v", err)
	}
}
