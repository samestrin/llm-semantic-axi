package treesitter

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/odvcencio/gotreesitter"
	"github.com/odvcencio/gotreesitter/grammars"
	"github.com/samestrin/llm-semantic-axi/v2/internal/semantic"
)

func readTestFile(t *testing.T, parts ...string) []byte {
	t.Helper()
	path := filepath.Join(append([]string{"testdata"}, parts...)...)
	content, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("Failed to read test file %s: %v", path, err)
	}
	return content
}

// --- Python Tests ---

func TestPythonChunker_BasicExtraction(t *testing.T) {
	chunker := NewPythonChunker()
	content := readTestFile(t, "python", "sample.py")
	chunks, err := chunker.Chunk("sample.py", content)
	if err != nil {
		t.Fatalf("Chunk failed: %v", err)
	}

	if len(chunks) == 0 {
		t.Fatal("Expected chunks, got none")
	}

	// Verify we found expected constructs
	found := map[string]semantic.ChunkType{}
	for _, c := range chunks {
		found[c.Name] = c.Type
	}

	// Should find the class
	if typ, ok := found["UserService"]; !ok {
		t.Error("Expected to find UserService class")
	} else if typ != semantic.ChunkStruct {
		t.Errorf("UserService should be ChunkStruct, got %v", typ)
	}

	// Should find methods
	if typ, ok := found["get_user"]; !ok {
		t.Error("Expected to find get_user method")
	} else if typ != semantic.ChunkMethod {
		t.Errorf("get_user should be ChunkMethod, got %v", typ)
	}

	// Should find standalone function
	if _, ok := found["standalone_function"]; !ok {
		t.Error("Expected to find standalone_function")
	}

	// Should find nested_example
	if _, ok := found["nested_example"]; !ok {
		t.Error("Expected to find nested_example")
	}
}

func TestPythonChunker_ChunkFields(t *testing.T) {
	chunker := NewPythonChunker()
	content := readTestFile(t, "python", "sample.py")
	chunks, _ := chunker.Chunk("sample.py", content)

	for _, c := range chunks {
		if c.ID == "" {
			t.Errorf("Chunk %q has empty ID", c.Name)
		}
		if c.Language != "py" {
			t.Errorf("Chunk %q has language %q, want 'py'", c.Name, c.Language)
		}
		if c.StartLine <= 0 {
			t.Errorf("Chunk %q has invalid StartLine: %d", c.Name, c.StartLine)
		}
		if c.EndLine < c.StartLine {
			t.Errorf("Chunk %q has EndLine %d < StartLine %d", c.Name, c.EndLine, c.StartLine)
		}
		if c.Content == "" {
			t.Errorf("Chunk %q has empty Content", c.Name)
		}
	}
}

func TestPythonChunker_Extensions(t *testing.T) {
	chunker := NewPythonChunker()
	exts := chunker.SupportedExtensions()
	if len(exts) != 3 {
		t.Errorf("Expected 3 extensions, got %d: %v", len(exts), exts)
	}
}

// --- Rust Tests ---

func TestRustChunker_BasicExtraction(t *testing.T) {
	chunker := NewRustChunker()
	content := readTestFile(t, "rust", "sample.rs")
	chunks, err := chunker.Chunk("sample.rs", content)
	if err != nil {
		t.Fatalf("Chunk failed: %v", err)
	}

	if len(chunks) == 0 {
		t.Fatal("Expected chunks, got none")
	}

	found := map[string]semantic.ChunkType{}
	for _, c := range chunks {
		found[c.Name] = c.Type
	}

	// Should find struct
	if typ, ok := found["Config"]; !ok {
		t.Error("Expected to find Config struct")
	} else if typ != semantic.ChunkStruct {
		t.Errorf("Config should be ChunkStruct, got %v", typ)
	}

	// Should find enum
	if _, ok := found["Status"]; !ok {
		t.Error("Expected to find Status enum")
	}

	// Should find trait
	if typ, ok := found["Repository"]; !ok {
		t.Error("Expected to find Repository trait")
	} else if typ != semantic.ChunkInterface {
		t.Errorf("Repository should be ChunkInterface, got %v", typ)
	}

	// Should find standalone function
	if _, ok := found["process_data"]; !ok {
		t.Error("Expected to find process_data function")
	}

	// Should find type alias
	if _, ok := found["ConfigMap"]; !ok {
		t.Error("Expected to find ConfigMap type alias")
	}
}

func TestRustChunker_ImplMethods(t *testing.T) {
	chunker := NewRustChunker()
	content := readTestFile(t, "rust", "sample.rs")
	chunks, _ := chunker.Chunk("sample.rs", content)

	// Should find methods from impl blocks
	methods := map[string]bool{}
	for _, c := range chunks {
		if c.Type == semantic.ChunkMethod {
			methods[c.Name] = true
		}
	}

	if !methods["new"] {
		t.Error("Expected to find 'new' method from impl Config")
	}
	if !methods["with_timeout"] {
		t.Error("Expected to find 'with_timeout' method from impl Config")
	}
}

func TestRustChunker_ChunkFields(t *testing.T) {
	chunker := NewRustChunker()
	content := readTestFile(t, "rust", "sample.rs")
	chunks, _ := chunker.Chunk("sample.rs", content)

	for _, c := range chunks {
		if c.Language != "rs" {
			t.Errorf("Chunk %q has language %q, want 'rs'", c.Name, c.Language)
		}
	}
}

func generatedPHPSource() []byte {
	return []byte("<?php\n" + strings.Repeat("function generated() { return 1; }\n", 2000))
}

// Defends the per-call parse bound: a generated source file that would keep
// parsing must stop at the tiny test budget and be identifiable as a budget
// stop, not an indistinguishable grammar error.
func TestParseSource_ParseBudget(t *testing.T) {
	oldLimit := parseTimeoutMicros
	parseTimeoutMicros = 1
	t.Cleanup(func() { parseTimeoutMicros = oldLimit })

	tree, err := ParseSource(generatedPHPSource(), NewPHPChunker().lang)
	if err != nil {
		t.Fatalf("ParseSource: %v", err)
	}
	defer tree.Release()
	if tree.ParseStopReason() != gotreesitter.ParseStopTimeout && tree.RetryStopReason() != gotreesitter.ParseStopTimeout {
		t.Fatalf("stop = %q, retry stop = %q; the tiny budget did not fire", tree.ParseStopReason(), tree.RetryStopReason())
	}
	if err := TreeError(tree); !errors.Is(err, ErrParseBudget) {
		t.Errorf("TreeError = %v, want ErrParseBudget", err)
	} else if !errors.Is(err, ErrParseTree) {
		t.Errorf("TreeError = %v, want the parse-tree fallback to remain available", err)
	}
}

type sleepOnResetTokenSource struct {
	inner gotreesitter.TokenSource
	delay time.Duration
}

func (s *sleepOnResetTokenSource) Next() gotreesitter.Token { return s.inner.Next() }
func (s *sleepOnResetTokenSource) SetParserState(state gotreesitter.StateID) {
	s.inner.(interface{ SetParserState(gotreesitter.StateID) }).SetParserState(state)
}
func (s *sleepOnResetTokenSource) SetGLRStates(states []gotreesitter.StateID) {
	s.inner.(interface{ SetGLRStates([]gotreesitter.StateID) }).SetGLRStates(states)
}
func (s *sleepOnResetTokenSource) SkipToByte(offset uint32) gotreesitter.Token {
	return s.inner.(gotreesitter.ByteSkippableTokenSource).SkipToByte(offset)
}
func (s *sleepOnResetTokenSource) Reset(source []byte) {
	time.Sleep(s.delay)
	s.inner.(interface{ Reset([]byte) }).Reset(source)
}

// Defends the retry-only timeout signal: gotreesitter can return an accepted
// first-pass tree while reporting that recovery retries exhausted the budget.
// Looking only at ParseStoppedEarly would call that partial result successful.
func TestTreeError_RetryParseBudget(t *testing.T) {
	source := []byte("class A { void f( { int a = ; return ) } int x }\n")
	lang := NewJavaChunker().lang
	parser := gotreesitter.NewParser(lang)
	parser.SetAdmissionCandidateRoute(false)
	parser.SetTimeoutMicros(100_000)
	tokens := &sleepOnResetTokenSource{
		inner: grammars.NewJavaTokenSourceOrEOF(source, lang),
		delay: 150 * time.Millisecond,
	}
	tree, err := parser.ParseWithTokenSource(source, tokens)
	if err != nil {
		t.Fatalf("ParseWithTokenSource: %v", err)
	}
	defer tree.Release()
	if tree.ParseStopReason() == gotreesitter.ParseStopTimeout || tree.RetryStopReason() != gotreesitter.ParseStopTimeout {
		t.Fatalf("stop = %q, retry stop = %q; want a retry-only timeout", tree.ParseStopReason(), tree.RetryStopReason())
	}
	if err := TreeError(tree); !errors.Is(err, ErrParseBudget) {
		t.Errorf("TreeError = %v, want ErrParseBudget for a retry timeout", err)
	}
}

// Defends batch progress and stored side effects: one file that exhausts its
// budget becomes text windows, while the next file is still parsed and stored.
func TestParseBudget_IndexContinuesBatch(t *testing.T) {
	oldLimit := parseTimeoutMicros
	parseTimeoutMicros = 10_000
	t.Cleanup(func() { parseTimeoutMicros = oldLimit })

	storage, mgr, dir := newRefIndex(t, "php")
	slowPath := filepath.Join(dir, "slow.php")
	goodPath := filepath.Join(dir, "good.php")
	writePython(t, dir, "slow.php", string(generatedPHPSource()))
	writePython(t, dir, "good.php", "<?php\nfunction ok() { return 1; }\n")

	result, err := mgr.Index(context.Background(), dir, semantic.IndexOptions{EmbedBatchSize: 10})
	if err != nil {
		t.Fatalf("Index: %v", err)
	}
	if result.FilesProcessed != 2 {
		t.Errorf("FilesProcessed = %d, want both files", result.FilesProcessed)
	}
	if result.FilesFallback != 1 {
		t.Errorf("FilesFallback = %d, want only the budgeted file", result.FilesFallback)
	}

	good, err := storage.List(context.Background(), semantic.ListOptions{FilePath: goodPath})
	if err != nil {
		t.Fatalf("List good.php: %v", err)
	}
	// good.php parsed, so its `<?php` line is a clean-parse text window
	// (Epic 57 T2) beside the named function ok.
	if len(good) != 2 || good[0].Type != semantic.ChunkFile || good[0].Content != "<?php" ||
		good[1].Name != "ok" || good[1].Type != semantic.ChunkFunction {
		t.Errorf("stored good.php chunks = %+v, want the `<?php` window and the named function ok", good)
	}
	windows, err := storage.List(context.Background(), semantic.ListOptions{FilePath: slowPath})
	if err != nil {
		t.Fatalf("List slow.php: %v", err)
	}
	if len(windows) == 0 {
		t.Fatal("budgeted file stored no chunks; it dropped instead of falling back")
	}
	windowCount := 0
	for _, chunk := range windows {
		if chunk.Type == semantic.ChunkFile {
			windowCount++
		}
	}
	if windowCount == 0 {
		t.Errorf("budgeted file stored %d chunks but no text windows; its partial parse was treated as complete", len(windows))
	}
}

// --- Shared Helpers Tests ---

func TestTruncateContent(t *testing.T) {
	short := "hello world"
	if got := TruncateContent(short, 100); got != short {
		t.Errorf("Short content should not be truncated")
	}

	long := "line1\nline2\nline3\nline4\nline5"
	truncated := TruncateContent(long, 15)
	if len(truncated) > 30 { // 15 + truncation marker
		t.Errorf("Truncated content too long: %d", len(truncated))
	}
}
