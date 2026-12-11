# Lines no chunk covers on a clean parse

When a file parses cleanly, the tree-sitter chunkers return their named chunks and nothing else: `Fallback.ChunkWithFallback` returns early on `err == nil`, and `windowUncovered` fills gaps only after a parse error. Any non-blank line outside every named chunk is then in no chunk at all, and the index never sees it. A search that misses it looks the same as a search that found nothing.

This page counts those lines on the pinned corpora, to decide whether Epic 57 T2 (window the gaps on a clean parse too) is worth doing. The rule set in advance: skip T2 only if the whole set is under 1% of non-blank lines **and** no uncovered line is a declaration a user would search for.

**Decision: T2 proceeds.** 17.2% of non-blank lines in cleanly parsed files are uncovered (20.7% for the tree-sitter languages alone), and the uncovered lines include whole function bodies, constants, macros and classes.

All numbers were taken on 2026-12-10 at `8e3a006`, with go1.25.14 on linux/amd64 and gotreesitter v0.58.0.

## Results

A file counts as a clean parse when `chunk-audit` prints `reason=""` for the fallback, that is `FallbackNone`. Files that took the fallback (`parse_failed` or `parse_budget`) are left out: `windowUncovered` already covers them, and `chunk-audit` marks none of their lines `UNCOVERED`. A line is uncovered when `chunk-audit` marks it `UNCOVERED`: non-blank, and inside no chunk's line range. Comment lines count, as they do in `chunk-audit`.

| Language (chunker) | Corpus | Files | Fell back (excluded) | Clean files | Clean files with an uncovered line | Non-blank lines in clean files | Uncovered | Share |
|---|---|---:|---:|---:|---:|---:|---:|---:|
| C++ (`.cpp`) | nlohmann/json | 524 | 190 | 334 | 334 | 8,287 | 2,112 | 25.5% |
| C++ (`.hpp`, `.h`) | nlohmann/json | 111 | 89 | 22 | 22 | 2,831 | 670 | 23.7% |
| PHP | composer/composer | 655 | 2 | 653 | 653 | 127,418 | 12,245 | 9.6% |
| C (`.c`) | curl/curl | 830 | 250 | 580 | 580 | 94,576 | 23,352 | 24.7% |
| C++ chunker on C headers (`.h`) | curl/curl | 258 | 38 | 220 | 220 | 18,202 | 14,389 | 79.1% |
| Python | psf/requests | 37 | 0 | 37 | 36 | 9,841 | 1,513 | 15.4% |
| Rust | BurntSushi/ripgrep | 105 | 0 | 105 | 105 | 52,966 | 10,641 | 20.1% |
| **Tree-sitter total** | | **2,520** | **569** | **1,951** | **1,950** | **314,121** | **64,922** | **20.7%** |
| Go (`GoChunker`, control) | samestrin/llm-semantic-axi | 329 | 0 | 329 | 329 | 93,236 | 5,320 | 5.7% |
| **All** | | **2,849** | **569** | **2,280** | **2,279** | **407,357** | **70,242** | **17.2%** |

Every corpus was available. `.h` files route to the C++ chunker in the registry, so curl's headers are counted on their own row.

## What the uncovered lines are

Most are imports, includes, `namespace`/`use` lines, licence headers and doc comments. Those alone would be a modest loss. But each language also leaves out code a user would search for by name:

| Language | Example | What is lost |
|---|---|---|
| C++ | json `tests/src/fuzzer-parse_json.cpp:60` | `extern "C" int LLVMFuzzerTestOneInput(...)`: the whole function, lines 60 to 123, is in no chunk. 86 of the file's 104 non-blank lines are uncovered. |
| C++ | json `docs/mkdocs/docs/examples/array.cpp:1-4` | `#include` and `using nlohmann::json;` (the case row `4c2b4a55134878c4` reports). |
| C | curl `lib/api.c:48` | `static const struct Curl_eapi_fn_props eapi_fn_props[...]`, a file-scope table. |
| C | curl `lib/mqtt.c:58` | `#define CURL_META_MQTT_EASY ...`. 1,971 uncovered curl lines are `#define`s. |
| PHP | composer `src/Composer/Composer.php:13-26` | `namespace Composer;`, the six `use` lines, and the class's `@author` docblock. |
| Python | requests `src/requests/adapters.py:80` | `DEFAULT_POOLSIZE = 10`, a module constant. |
| Python | requests `src/requests/_types.py:157` | `class BaseRequestKwargs(TypedDict, total=False):`, a class defined under an `if`. |
| Rust | ripgrep `tests/regression.rs` | All 1,646 non-blank lines. The file is 119 `rgtest!(...)` macro calls, each one a test, and the Rust chunker emits no chunk for any of them. |
| Rust | ripgrep `tests/binary.rs:24`, `crates/core/flags/doc/man.rs:14` | `const HAY: ...` and `macro_rules! write`. |
| Go | `internal/semantic/commands/axi.go:21`, `internal/semantic/commands/setup.go:36` | `var GlobalAXIOutput bool` and `const legacySetupHookCommand`. `GoChunker` emits only functions, methods and types, so every top-level `package`, `import`, `const` and `var` line is uncovered. |

Both halves of the skip rule fail: the share is far over 1%, and the uncovered lines include declarations.

**Go does not go through `Fallback`.** `GoChunker` is registered directly, so T2's change to `ChunkWithFallback` will not cover the Go row. Go's 5.7% (its `const` and `var` declarations among them) stays uncovered after T2 unless the Go chunker is changed too.

> **Note (2026-12-11, Epic 59): Go is windowed now.** `GoChunker` stores each top-level `const`/`var` declaration as a chunk and windows the package clause, imports and stray comments, so the Go row's 5.7% — measured on 2026-12-10, before that change — no longer describes what the index holds. The dated measurements on this page are kept exactly as taken; they are the record this epic decided from.

## How it was measured

The corpora are the commits [`benchmarks/cmd/edge-audit/corpora.json`](../benchmarks/cmd/edge-audit/corpora.json) pins, each fetched at that commit into `$S/<name>`:

| Language | Repository | Commit |
|---|---|---|
| C++ | nlohmann/json | `0d64be771432e05b25eca119918c666cf8e9aa0e` |
| PHP | composer/composer | `0dfa8b4c744906792f76e045b803b8587b55972f` |
| C | curl/curl | `f16af7b4c69880c158d7f7226db1230d001c3404` |
| Python | psf/requests | `76dfda3dbbe33933fa68700320ad889a3b97aa6a` |
| Rust | BurntSushi/ripgrep | `3e85c6c148fdce38a99ceeb9d2780dc7b03b4a4f` |
| Go | samestrin/llm-semantic-axi | `798ed5b69e50c98e812d3d2eadc1ef2223c01879` |

Every tracked file with a chunker extension was audited (`git ls-files '*.cpp' '*.hpp' '*.h'` for json, `'*.c' '*.h'` for curl, `'*.php'`, `'*.py'`, `'*.rs'`), one `chunk-audit` call per file, four at a time:

```bash
S="$PAPERCLIP_RUN_SCRATCH_DIR"
go build -o "$S/bin/ca" ./benchmarks/cmd/chunk-audit

# one.sh <corpus> <file>: one TSV row per file, and the UNCOVERED lines beside it
out=$("$S/bin/ca" -dir "$S/$1" "$2")
nonblank=$(grep -cv '^[[:space:]]*$' "$S/$1/$2")
reason=$(printf '%s\n' "$out" | grep -m1 '^reason=' | sed 's/^reason="\([^"]*\)".*/\1/')
uncovered=$(printf '%s\n' "$out" | awk '/^-- coverage/{c=1;next} /^-- refs/{c=0} c && /^ *[0-9]+ UNCOVERED\|/')
```

`chunk-audit` cannot route `.go` files: the Go chunker is not a tree-sitter chunker and is not wrapped in the fallback. The Go row comes from a throwaway probe that calls `semantic.NewGoChunker().Chunk` on each file and applies `chunk-audit`'s rule (a non-blank line inside no chunk's `StartLine`..`EndLine`).

No run timed out or failed: every one of the 2,520 `chunk-audit` calls exited 0.
