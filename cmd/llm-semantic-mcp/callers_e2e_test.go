package main

import (
	"context"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/samestrin/llm-semantic-axi/v2/benchmarks"
	"github.com/samestrin/llm-semantic-axi/v2/internal/semantic/mcpserver"
)

// TestServer_CallersDepthAndLimitReachTheBuiltCLI defends the whole path of
// the callers walk options, from an MCP client to the answer of the real
// binary: a dropped depth answers with direct callers only, and a dropped
// limit answers with more rows than asked for, and neither says so. It needs
// ./build/llm-semantic, which CI builds before the tests (make build).
func TestServer_CallersDepthAndLimitReachTheBuiltCLI(t *testing.T) {
	cli, err := filepath.Abs(filepath.Join("..", "..", "build", "llm-semantic"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(cli); err != nil {
		t.Skip("no ./build/llm-semantic; run make build")
	}
	original := mcpserver.BinaryPath
	mcpserver.BinaryPath = cli
	t.Cleanup(func() { mcpserver.BinaryPath = original })

	embedder := httptest.NewServer(benchmarks.HashEmbedder{Dims: 8})
	t.Cleanup(embedder.Close)
	t.Setenv("LLM_SEMANTIC_API_URL", embedder.URL)
	t.Setenv("LLM_SEMANTIC_MODEL", "fake")

	// Outer calls Middle and Middle calls Target, so Outer is a caller of
	// Target only at depth 2.
	dir := t.TempDir()
	const source = `package chain

func Target() int { return 1 }

func Middle() int { return Target() }

func Outer() int { return Middle() }
`
	if err := os.WriteFile(filepath.Join(dir, "chain.go"), []byte(source), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Chdir(dir)
	if out, err := exec.Command(cli, "index", ".", "--api-url", embedder.URL, "--model", "fake").CombinedOutput(); err != nil {
		t.Fatalf("index: %v\n%s", err, out)
	}

	session := startServer(t).session
	callers := func(args map[string]any) string {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		args["symbol"] = "Target"
		res, err := session.CallTool(ctx, &mcp.CallToolParams{Name: mcpserver.ToolPrefix + "callers", Arguments: args})
		if err != nil {
			t.Fatalf("CallTool: %v", err)
		}
		if msg := toolCallFailure(res); msg != "" {
			t.Fatal(msg)
		}
		text, ok := res.Content[0].(*mcp.TextContent)
		if !ok {
			t.Fatalf("content block is %T, want *mcp.TextContent", res.Content[0])
		}
		return text.Text
	}

	// Without a limit the same walk has two rows, so the single row below can
	// only come from limit.
	if out := callers(map[string]any{"depth": 2}); !strings.Contains(out, "total: 2") || !strings.Contains(out, "Outer") {
		t.Fatalf("depth 2 did not reach the CLI, want Middle and Outer:\n%s", out)
	}

	// Rows carry depth only when the walk goes past depth 1, so the depth
	// column shows that depth arrived in the same call as limit.
	out := callers(map[string]any{"depth": 2, "limit": 1})
	if !strings.Contains(out, "]{depth,") {
		t.Errorf("depth 2 did not reach the CLI: the rows have no depth column:\n%s", out)
	}
	if !strings.Contains(out, "total: 1") || !strings.Contains(out, "truncated: true") ||
		!strings.Contains(out, "Middle") || strings.Contains(out, "Outer") {
		t.Errorf("limit 1 did not reach the CLI, want Middle alone and truncated:\n%s", out)
	}
}
