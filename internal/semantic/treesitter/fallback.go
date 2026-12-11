package treesitter

import (
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/samestrin/llm-semantic-axi/v2/internal/semantic"
)

// fallbackMaxChunkSize is the size a fallen-back file's text windows use: the
// same number the index chunks plain text files at, shared rather than copied so
// the two cannot drift apart.
const fallbackMaxChunkSize = semantic.GenericMaxChunkSize

// Fallback wraps a tree-sitter chunker. It keeps the chunks the inner chunker
// found and chunks every non-blank run of lines they do not cover into text
// windows with semantic.GenericChunker, so no line is left out of the index
// (except a PHP `<?php` open tag with nothing else in its run, which holds no
// code).
// On a clean parse those runs are top-level lines outside every named chunk
// (`#include`, `using`, `namespace`, imports) and the file is not a fallback.
// When the parse tree has an error, the runs include the code the grammar
// could not parse. When the inner chunker fails any other way (a parser error
// or a panic), the whole file becomes text windows. In both failure cases the
// file is reported as a fallback, so it is neither dropped nor counted as
// parsed.
//
// The wrapper forwards semantic.RefExtractor to the inner chunker, and hides
// any other optional interface the inner chunker implements.
type Fallback struct {
	inner   semantic.Chunker
	generic *semantic.GenericChunker
}

var _ semantic.RefExtractor = (*Fallback)(nil)

// languager is a chunker that names the language it stores on a chunk of a
// path. Every tree-sitter chunker is one, so a text window says `kotlin` beside
// the file's named chunks rather than the generic chunker's `kt`, and a search
// filtered by language finds both.
type languager interface {
	language(path string) string
}

// WithFallback wraps a chunker in the parse-error fallback.
func WithFallback(inner semantic.Chunker) *Fallback {
	return &Fallback{
		inner:   inner,
		generic: semantic.NewGenericChunker(fallbackMaxChunkSize),
	}
}

// Unwrap returns the wrapped chunker.
func (f *Fallback) Unwrap() semantic.Chunker { return f.inner }

// SupportedExtensions returns the inner chunker's extensions.
func (f *Fallback) SupportedExtensions() []string { return f.inner.SupportedExtensions() }

// Chunk chunks with the inner chunker, filling what it could not parse with
// text windows.
func (f *Fallback) Chunk(path string, content []byte) ([]semantic.Chunk, error) {
	chunks, _, err := f.ChunkWithFallback(path, content)
	return chunks, err
}

// ChunkWithFallback is Chunk, and also says why text windows stand in for code,
// if they do.
func (f *Fallback) ChunkWithFallback(path string, content []byte) ([]semantic.Chunk, semantic.FallbackReason, error) {
	chunks, err := f.chunkInner(path, content)
	chunks = dropCopies(chunks)
	reason := semantic.FallbackNone
	switch {
	case err == nil:
	case errors.Is(err, ErrParseBudget):
		reason = semantic.FallbackParseBudget
	case errors.Is(err, ErrParseTree):
		reason = semantic.FallbackParseFailed
	default:
		reason = semantic.FallbackChunkerFailed
		chunks = nil
	}
	chunks = append(chunks, f.windowUncovered(path, content, chunks)...)
	sort.SliceStable(chunks, func(i, j int) bool { return chunks[i].StartLine < chunks[j].StartLine })
	return chunks, reason, nil
}

// dropCopies removes each chunk that repeats an earlier one exactly. A
// recovered tree can hold the same declaration twice (gotreesitter v0.58.0
// nests a copy of a C# namespace inside itself), and two chunks with one ID
// fail the whole index run on the chunks table's primary key. Chunks that
// share an ID but differ are kept: dropping one would lose its text.
func dropCopies(chunks []semantic.Chunk) []semantic.Chunk {
	out := chunks[:0:0]
	seen := map[semantic.Chunk]bool{}
	for _, c := range chunks {
		if !seen[c] {
			seen[c] = true
			out = append(out, c)
		}
	}
	return out
}

// windowUncovered chunks each run of lines that no chunk covers into text
// windows with semantic.WindowUncovered, carrying the inner chunker's language
// when it names one.
//
// A PHP window holding only the `<?php` open tag is dropped: it is the tag line
// above a blank line, with no code to find, and would be embedded as an empty
// search hit in nearly every PHP file. The tag beside other uncovered lines
// stays in their window. The check is here rather than in the shared helper so
// that no other language's windows are touched.
func (f *Fallback) windowUncovered(path string, content []byte, chunks []semantic.Chunk) []semantic.Chunk {
	lang := ""
	if l, ok := f.inner.(languager); ok {
		lang = l.language(path)
	}
	windows := semantic.WindowUncovered(path, content, chunks, lang, f.generic)
	if lang != "php" {
		return windows
	}
	kept := windows[:0]
	for _, w := range windows {
		if !strings.EqualFold(strings.TrimSpace(w.Content), "<?php") {
			kept = append(kept, w)
		}
	}
	return kept
}

// ExtractRefs returns the inner chunker's references, or none if it extracts
// none. A panic becomes an error, as it does in Chunk.
//
// The inner extractors read a text window as code the grammar could not
// parse, and write no edge inside one. On a clean parse the windows hold
// parsed imports and top-level calls instead, so they are taken out and the
// inner extractor sees the chunks it made itself: the edges are the ones the
// file had before clean-parse windows existed. Telling the two cases apart
// chunks the file once more with the inner chunker.
func (f *Fallback) ExtractRefs(path string, content []byte, chunks []semantic.Chunk) (refs []semantic.ChunkRef, err error) {
	re, ok := f.inner.(semantic.RefExtractor)
	if !ok {
		return nil, nil
	}
	defer func() {
		if r := recover(); r != nil {
			refs, err = nil, fmt.Errorf("ref extraction panicked: %v", r)
		}
	}()
	return re.ExtractRefs(path, content, f.withoutCleanWindows(path, content, chunks))
}

// withoutCleanWindows drops the text windows a clean parse added to chunks:
// each window the inner chunker did not make itself. A file whose parse
// failed keeps its windows, so no edge is read from code that did not parse.
func (f *Fallback) withoutCleanWindows(path string, content []byte, chunks []semantic.Chunk) []semantic.Chunk {
	hasWindow := false
	for _, c := range chunks {
		hasWindow = hasWindow || c.Type == semantic.ChunkFile
	}
	if !hasWindow {
		return chunks
	}
	inner, err := f.chunkInner(path, content)
	if err != nil {
		return chunks
	}
	own := make(map[string]bool, len(inner))
	for _, c := range inner {
		own[c.ID] = true
	}
	kept := make([]semantic.Chunk, 0, len(inner))
	for _, c := range chunks {
		if c.Type != semantic.ChunkFile || own[c.ID] {
			kept = append(kept, c)
		}
	}
	return kept
}

// chunkInner runs the inner chunker, turning a panic into an error so one
// malformed file cannot end the whole index run.
func (f *Fallback) chunkInner(path string, content []byte) (chunks []semantic.Chunk, err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("chunker panicked: %v", r)
		}
	}()
	return f.inner.Chunk(path, content)
}
