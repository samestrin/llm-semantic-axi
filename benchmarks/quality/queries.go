// Package quality holds the search quality test set: labelled queries over a
// pinned corpus, and the code that checks each label names a real chunk.
package quality

import (
	"bytes"
	"fmt"
	"os"
	"strings"

	"github.com/goccy/go-yaml"
)

// QueriesFile is the labelled query set, relative to this package.
const QueriesFile = "queries.yaml"

// Query kinds. A concept query describes behaviour in words, a name query
// spells an identifier, and a doc query asks something the docs answer.
const (
	KindConcept = "concept"
	KindName    = "name"
	KindDoc     = "doc"
)

// Grades. A label is graded 2 when its chunk is the answer and 1 when it is
// relevant but not the answer.
const (
	GradeRelevant = 1
	GradeAnswer   = 2
)

// QuerySet is the parsed queries.yaml.
type QuerySet struct {
	Queries []Row `yaml:"queries"`
}

// Row is one scored query. Queries holds one query, or several for a
// multi-query row, which is searched as one and shares one set of labels.
type Row struct {
	ID      string   `yaml:"id"`
	Kind    string   `yaml:"kind"`
	Queries []string `yaml:"queries"`
	Labels  []Label  `yaml:"labels"`
}

// Label names one chunk of the pinned corpus by its corpus-relative file
// path, its symbol name and its start line, and grades it.
type Label struct {
	File   string `yaml:"file"`
	Symbol string `yaml:"symbol"`
	Line   int    `yaml:"line"`
	Grade  int    `yaml:"grade"`
}

func (l Label) String() string {
	return fmt.Sprintf("%s:%d %s", l.File, l.Line, l.Symbol)
}

// LoadQueries reads and validates a query set. An unknown field is an error,
// so a misspelt key cannot drop a label without anyone noticing.
func LoadQueries(path string) (*QuerySet, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var set QuerySet
	if err := yaml.NewDecoder(bytes.NewReader(data), yaml.Strict()).Decode(&set); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	if err := set.Validate(); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return &set, nil
}

// Validate checks the shape of every row; it does not look at the corpus.
func (s *QuerySet) Validate() error {
	if len(s.Queries) == 0 {
		return fmt.Errorf("no queries")
	}
	ids := map[string]bool{}
	for i, r := range s.Queries {
		where := fmt.Sprintf("row %d (%s)", i+1, r.ID)
		if strings.TrimSpace(r.ID) == "" {
			return fmt.Errorf("row %d: no id", i+1)
		}
		if ids[r.ID] {
			return fmt.Errorf("%s: duplicate id", where)
		}
		ids[r.ID] = true
		switch r.Kind {
		case KindConcept, KindName, KindDoc:
		default:
			return fmt.Errorf("%s: kind %q is not %s, %s or %s", where, r.Kind, KindConcept, KindName, KindDoc)
		}
		if len(r.Queries) == 0 {
			return fmt.Errorf("%s: no queries", where)
		}
		for _, q := range r.Queries {
			if strings.TrimSpace(q) == "" {
				return fmt.Errorf("%s: blank query", where)
			}
		}
		if len(r.Labels) == 0 {
			return fmt.Errorf("%s: no labels", where)
		}
		answer := false
		seen := map[string]bool{}
		for _, l := range r.Labels {
			if l.File == "" || l.Symbol == "" || l.Line < 1 {
				return fmt.Errorf("%s: label %s needs a file, a symbol and a line", where, l)
			}
			if strings.HasPrefix(l.File, "/") || strings.Contains(l.File, "..") {
				return fmt.Errorf("%s: label %s: file must be corpus-relative", where, l)
			}
			if l.Grade != GradeRelevant && l.Grade != GradeAnswer {
				return fmt.Errorf("%s: label %s: grade %d is not %d or %d", where, l, l.Grade, GradeRelevant, GradeAnswer)
			}
			if seen[l.String()] {
				return fmt.Errorf("%s: label %s appears twice", where, l)
			}
			seen[l.String()] = true
			answer = answer || l.Grade == GradeAnswer
		}
		if !answer {
			return fmt.Errorf("%s: no label is graded %d (the answer)", where, GradeAnswer)
		}
	}
	return nil
}
