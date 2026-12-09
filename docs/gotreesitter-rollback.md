# Roll back gotreesitter to v0.13.4

Use this runbook if the gotreesitter v0.58.0 upgrade must be withdrawn. The rollback restores the v0.13.4 parser and its parser-specific code, but **keeps plan 49's chunking-version guard**. The rolled-back binary chunks with version 1, so it must refuse to update a version-2, version-3 or version-4 index in place.

**Never run a pre-guard release against a version-2, version-3 or version-4 index.** Without the guard, an incremental update skips unchanged files and mixes new version-1 chunks with the index's existing chunks. Only `llm-semantic index --force` may replace that index. A successful rebuild is required before search can report the index as fresh.

## Build the guarded rollback

Start from the release being withdrawn and revert the parser upgrade and every parser-specific follow-up. Do not revert the chunking-version guard (`9208cf1` and its later guard fixes). At the rehearsed revision, `798ed5b`, the parser changes to revert were the three Kotlin follow-ups followed by the original upgrade:

```bash
ROOT=$(git rev-parse --show-toplevel)
REH="$PAPERCLIP_RUN_SCRATCH_DIR/rehearsal"
mkdir -p "$REH"

cd "$ROOT"
go build -o "$REH/llm-semantic-v2" ./cmd/llm-semantic
git worktree add --detach "$REH/rollback-src" HEAD
git -C "$REH/rollback-src" revert --no-commit \
  798ed5b 68a5f60 e1e28c2 7fc62c3

cd "$REH/rollback-src"
grep -n 'gotreesitter' go.mod
grep -n 'const CurrentChunkingVersion\|const GotreesitterVersion' internal/semantic/storage.go
go test ./internal/semantic -run 'Test(CheckChunkingVersion|ChunkingVersionErrorMessage)$'
go build -o "$REH/llm-semantic-v1" ./cmd/llm-semantic
```

The version checks and guard tests produced:

```text
go.mod:11:	github.com/odvcencio/gotreesitter v0.13.4
internal/semantic/storage.go:76:const CurrentChunkingVersion = 1
internal/semantic/storage.go:84:const GotreesitterVersion = "v0.13.4"
ok  	github.com/samestrin/llm-semantic-axi/v2/internal/semantic	1.623s
```

For a later revision, use its actual parser-upgrade and follow-up commits rather than assuming these hashes still name the right changes. A revision that includes start columns in chunk IDs must revert that change too before returning to version 1. After reviewing the staged revert, verify that `go.mod` pins v0.13.4, `CurrentChunkingVersion` is 1, and `CheckChunkingVersion` is still called before incremental writes. Commit the rollback only after the rehearsal below passes.

## Prepare a disposable index

The rehearsal used one Go source file in a git repository, an empty SQLite index, and the repository's deterministic `benchmarks.HashEmbedder`; it made no external embedding request. Any empty scratch directory can replace `$REH`.

Create `sample/main.go`:

```go
package sample

func Greet(name string) string {
	return "hello " + name
}
```

Create `hash-embedder.go` outside the repository:

```go
package main

import (
	"net"
	"net/http"
	"os"

	"github.com/samestrin/llm-semantic-axi/v2/benchmarks"
)

func main() {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		panic(err)
	}
	if err := os.WriteFile(os.Args[1], []byte("http://"+ln.Addr().String()), 0o600); err != nil {
		panic(err)
	}
	if err := http.Serve(ln, benchmarks.HashEmbedder{Dims: 64}); err != nil {
		panic(err)
	}
}
```

Build and start it, then commit the sample so the final staleness check can measure a clean indexed commit:

```bash
cd "$ROOT"
go build -o "$REH/hash-embedder" "$REH/hash-embedder.go"
cd "$REH"
./hash-embedder "$REH/embedder-url" >embedder.log 2>&1 &
echo $! >embedder.pid
while [ ! -s embedder-url ]; do sleep 0.1; done
API_URL=$(cat embedder-url)

git -C sample init -q
git -C sample config user.name "Rollback Rehearsal"
git -C sample config user.email "rollback@example.invalid"
git -C sample add main.go
git -C sample commit -qm "Sample source"
```

## Rehearsed refusal and forced rebuild

Run the version-2 binary first, then point the rollback binary at the same index without `--force`. The incremental command must exit 1 and name both versions, the no-write guarantee, and the forced rebuild. `index-status` must also require a rebuild. Only then run `index --force` and verify that the rebuilt index is current.

The following is the real transcript from the rehearsal on 2026-12-08. The loopback port, timestamps, and sample commit are specific to this run.

```text
$ ./llm-semantic-v2 index sample --force --plain --storage sqlite --index-dir index --api-url http://127.0.0.1:38743 --model hash-64 --skip-calibration
Indexing /tmp/paperclip-run-est-11078-6b747100-bb4-ROLDpV/rehearsal/sample...
  [1/1 files] 1 chunks...
Indexed 1 files, created 1 chunks

Calibration: skipped (--skip-calibration)

$ ./llm-semantic-v1 index sample --plain --storage sqlite --index-dir index --api-url "$API_URL" --model hash-64 --skip-calibration
Indexing /tmp/paperclip-run-est-11078-6b747100-bb4-ROLDpV/rehearsal/sample...
Error: indexing failed: the index was built with chunking version 2 (gotreesitter v0.58.0), but this llm-semantic chunks with version 1 (gotreesitter v0.13.4); updating it in place would mix old and new chunks, so nothing was written. Rebuild it with: llm-semantic index --force
exit status: 1

$ ./llm-semantic-v1 index-status --plain --storage sqlite --index-dir index
Semantic Index Status
=====================
Index path:    index/semantic.db
Files indexed: 1
Total chunks:  1
Last updated:  2026-12-08 00:02:49
Rebuild required: it was built with chunking version 2, but this llm-semantic chunks with version 1. Run `llm-semantic index --force` to rebuild it; index-update is refused until then.
Text windows:  0 files

Calibration
-----------
Status:        Not performed
Run 'llm-semantic index' to calibrate

$ ./llm-semantic-v1 index sample --force --plain --storage sqlite --index-dir index --api-url http://127.0.0.1:38743 --model hash-64 --skip-calibration
Indexing /tmp/paperclip-run-est-11078-6b747100-bb4-ROLDpV/rehearsal/sample...
  [1/1 files] 1 chunks...
Indexed 1 files, created 1 chunks

Calibration: skipped (--skip-calibration)

$ ./llm-semantic-v1 index-status --plain --storage sqlite --index-dir index
Semantic Index Status
=====================
Index path:    index/semantic.db
Files indexed: 1
Total chunks:  1
Last updated:  2026-12-08 00:02:49
Text windows:  0 files

Calibration
-----------
Status:        Not performed
Run 'llm-semantic index' to calibrate

$ ./llm-semantic-v1 search Greet --axi --storage sqlite --index-dir index --api-url http://127.0.0.1:38743 --model hash-64
help[2]: "Run `llm-semantic callers <name>` or `llm-semantic refs <name>` on a result to see its call sites (Go, JavaScript, TypeScript, Python, Rust, Java, C# and Kotlin)","Narrow with `--path <prefix>` or `--type <kind>`, or raise `--top` for more results"
query: Greet
results[1]{content,file,name,score}:
  "func Greet(name string) string {\n\treturn \"hello \" + name\n}","/tmp/paperclip-run-est-11078-6b747100-bb4-ROLDpV/rehearsal/sample/main.go:3",Greet,0.36927447
stale:
  commits_behind: 0
  files_changed: 0
  indexed_at: "2026-12-08T00:02:49Z"
  indexed_commit: 4a399190ecca110d1c9295c0daa53335bdaf2b93
  state: fresh
total: 1
```

Stop the disposable embedder after the run:

```bash
kill "$(cat "$REH/embedder.pid")"
```

This demonstrates the guard and recovery path on SQLite. For an operational rollback, repeat the forced rebuild for every affected profile and index. Do not substitute `index-update`: it must remain refused until the forced rebuild completes. The same version guard protects Qdrant, but this rehearsal did not run a Qdrant instance.
