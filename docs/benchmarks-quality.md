# The search quality benchmark

The README's [Performance](../README.md#performance) section measures the tool's speed; the quality baseline measures whether `search` finds the right code. The baseline is `benchmarks/results-quality.json`; the report [`benchmarks/results-quality.md`](../benchmarks/results-quality.md) is generated from it and carries one line per mode.

## What runs

`make bench-quality` scores each mode over the labelled query set, `benchmarks/quality/queries.yaml`, on this repository checked out at its pinned commit, offline: every embedding of the corpus and of every query is replayed from the committed cache `benchmarks/quality/embeddings.cache`, a missing entry fails the run naming the missing key instead of substituting a vector, and the run needs no network and no API key.

| Mode | What it runs |
|---|---|
| `dense` | `search` |
| `lexical` | a direct in-process lexical phrase query: each query is searched as one quoted phrase, so it finds only chunks that contain the whole query verbatim, and its row is not a measure of keyword search. There is no CLI flag for lexical-only search — `--hybrid --fusion-alpha 0` still keeps the dense hits — so the runner does not emulate one |
| `hybrid` | `search --hybrid` |
| `hybrid_rerank` | hybrid, reranked. Runs only when `LLM_SEMANTIC_RERANKER_API_URL` is set, and is the one mode that uses the network |

CI runs the benchmark the same way and fails when hybrid recall@10 or nDCG@10 falls more than 2.0 points below the baseline, on the 0-100 scale the report prints. A drop that is not intended is evidence the change made search worse; a drop that is intended is rebaselined, below.

## Adding a query

A query is one row in `benchmarks/quality/queries.yaml`:

```yaml
  - id: your-query
    kind: concept
    queries: ["how does the index decide a file needs re-indexing"]
    labels:
      - {file: internal/semantic/index_manager.go, symbol: fileNeedsUpdate, line: 1502, grade: 2}
      - {file: internal/semantic/storage_sqlite.go, symbol: GetFileHash, line: 895, grade: 1}
```

- `id` is a unique, stable name for the row.
- `kind` is `concept` (behaviour in words), `name` (an identifier) or `doc` (the docs answer it).
- `queries` is one query, or several for a multi-query row: searched as one `multisearch` and sharing the row's labels, so it scores as one query.
- `labels` name the chunks that answer it, each by corpus-relative file, symbol name (the chunk name the index stores; a Markdown section's is its heading path) and start line at the pinned commit, graded `2` (the answer) or `1` (relevant). Write them from the code at the pinned commit: `TestLabelsResolveToOneChunk` indexes the corpus and fails when a label names no chunk, or more than one, so a label written from a drifted checkout cannot silently score nothing.

The set is what the baseline measures, so adding a query is a rebaseline: the new query's embedding is a key the cache does not hold, the run fails naming the missing key, and `make bench-quality-generate` rebuilds the cache from the model at `LLM_SEMANTIC_API_URL` (it prints the model, dimensions and vector count it wrote) before `make bench-quality-write` writes the new baseline.

## Rebaselining on purpose

`make bench-quality-write` is the one rebaseline command. It scores every mode and rewrites `benchmarks/results-quality.json`; `benchmarks/results-quality.md` is regenerated from it. It writes without asking, so run it only when the change is intended — a new query, a moved corpus pin, another model — and say so in the changelog.

The table in the README's Performance section is copied from the report, and a test fails until it is copied across again: commit the JSON, the report and the README together.
