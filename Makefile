.PHONY: build build-all test test-race test-cover lint vet fmt install clean hooks bench-tokens bench-tokens-write bench-generate bench-perf bench-perf-write bench-quality bench-quality-write bench-quality-generate

CLI_BINARY := llm-semantic
MCP_BINARY := llm-semantic-mcp
BUILD_DIR  := build
DIST_DIR   := dist

VERSION := $(shell git describe --tags --always --dirty 2>/dev/null || echo "dev")

# Version is stamped into each binary's own package. Both targets are vars
# rather than consts, because -X rewrites a symbol and a const has none.
CLI_LDFLAGS := -ldflags "-s -w -X main.version=$(VERSION)"
MCP_LDFLAGS := -ldflags "-s -w -X main.serverVersion=$(VERSION)"

PLATFORMS := darwin/amd64 darwin/arm64 linux/amd64 linux/arm64 windows/amd64

build:
	@mkdir -p $(BUILD_DIR)
	go build $(CLI_LDFLAGS) -o $(BUILD_DIR)/$(CLI_BINARY) ./cmd/llm-semantic
	go build $(MCP_LDFLAGS) -o $(BUILD_DIR)/$(MCP_BINARY) ./cmd/llm-semantic-mcp

build-all:
	@mkdir -p $(DIST_DIR)
	@for platform in $(PLATFORMS); do \
		os=$${platform%/*}; arch=$${platform#*/}; \
		ext=""; [ "$$os" = "windows" ] && ext=".exe"; \
		echo "Building $$os/$$arch..."; \
		GOOS=$$os GOARCH=$$arch go build $(CLI_LDFLAGS) -o $(DIST_DIR)/$(CLI_BINARY)-$$os-$$arch$$ext ./cmd/llm-semantic; \
		GOOS=$$os GOARCH=$$arch go build $(MCP_LDFLAGS) -o $(DIST_DIR)/$(MCP_BINARY)-$$os-$$arch$$ext ./cmd/llm-semantic-mcp; \
	done

test:
	go test ./...

test-race:
	go test -race ./...

test-cover:
	go test -coverprofile=coverage.txt -covermode=atomic ./...
	go tool cover -func=coverage.txt | tail -1

lint: vet fmt

vet:
	go vet ./...

fmt:
	gofmt -s -l .

install: build
	@echo "Installing to /usr/local/bin (may require sudo)..."
	install -m 755 $(BUILD_DIR)/$(CLI_BINARY) /usr/local/bin/$(CLI_BINARY)
	install -m 755 $(BUILD_DIR)/$(MCP_BINARY) /usr/local/bin/$(MCP_BINARY)

hooks:
	git config core.hooksPath .githooks

# Token benchmark (benchmarks/results-tokens.md). bench-tokens re-counts the
# checked-in outputs offline and fails if the file's numbers disagree.
bench-tokens:
	go run ./benchmarks/cmd/count-tokens

bench-tokens-write:
	go run ./benchmarks/cmd/count-tokens -write

# Performance benchmark (benchmarks/results-performance.md). bench-perf
# regenerates the table from results-performance.json; bench-perf-write times
# the release build against a loopback fake embedder and rewrites both. The
# large input is generated unless BENCH_DIR names a directory of 3,000+ files.
bench-perf:
	go run ./benchmarks/cmd/perf

bench-perf-write: build
	go run ./benchmarks/cmd/perf -measure -cli $(BUILD_DIR)/$(CLI_BINARY)

# Regenerates the outputs from the pinned commit; needs git and go, no network.
bench-generate:
	go run ./benchmarks/cmd/generate

# Search quality benchmark (benchmarks/quality). bench-quality scores each
# search mode offline from the committed embedding cache and writes nothing.
# bench-quality-write also rewrites benchmarks/results-quality.json; it is the
# one way to rebaseline. bench-quality-generate rebuilds the cache from the real
# model at LLM_SEMANTIC_API_URL and prints the model and dimensions it wrote.
# The hybrid + reranker mode runs only when LLM_SEMANTIC_RERANKER_API_URL is set.
bench-quality:
	go run ./benchmarks/cmd/quality

bench-quality-write:
	go run ./benchmarks/cmd/quality -write

bench-quality-generate:
	go run ./benchmarks/cmd/quality -generate

clean:
	rm -rf $(BUILD_DIR) $(DIST_DIR) coverage.txt coverage.html
