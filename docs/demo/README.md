# Demo

`llm-semantic.tape` is a [VHS](https://github.com/charmbracelet/vhs) script for a real session of under 30 seconds: `--version`, a `search` and a `callers` query, all in the default TOON output. Nothing in it is mocked; every command runs against the release binary. `llm-semantic.gif` is its rendered output, committed as a file in this directory rather than linked from `vhs.charm.sh`.

## What the session needs

- `llm-semantic` on `PATH` (the release binary; see the README's Install section).
- `vhs`, plus the `ttyd` and `ffmpeg` it drives.
- A reachable OpenAI-compatible **embedding endpoint**. `search` embeds the query at run time, so it fails without one. The tape does not set one; export these before rendering:

  ```bash
  export LLM_SEMANTIC_API_URL=http://localhost:8080   # your TEI / Ollama / vLLM endpoint
  export LLM_SEMANTIC_MODEL=bge-small-en-v1.5         # the model that endpoint serves
  ```

- An index of this repository, built with the same endpoint and model, before recording. The tape runs only the queries, so indexing time is not in the 30 seconds:

  ```bash
  llm-semantic index .   # writes .index/, which is gitignored
  ```

`callers EnrichForEmbedding` reads the call graph recorded at index time. Go, JavaScript, TypeScript, Python and Rust record call edges; a Go symbol is queried because it exercises the richest edge recording. An empty answer in any other language would mean "not indexed for edges", not "no callers".

## Render

From the repository root:

```bash
vhs docs/demo/llm-semantic.tape
```

This writes `docs/demo/llm-semantic.gif`. Check the result is under 30 seconds before committing it.

## The committed render

`llm-semantic.gif` was rendered on 2026-12-01 with the `v2.0.1` release binary, against a Qwen3-Embedding-4B endpoint, a Qwen3-Reranker-0.6B endpoint and a fresh index of this repository. It runs **15.4 seconds** at the tape's playback speed of 1.5 (about 23 seconds of real time), inside the 30-second budget.

Three details of the tape come from that render:

- The query is `retry embedding requests with backoff` with `--type method`, which ranks `EmbedBatch` (`internal/semantic/embedder.go`) first. Without the type filter, the tests that pin the retry loop rank above it.
- `--rerank-candidates 10` keeps the reranked search short: the reranker ran on a CPU, where the default of 50 candidates took about 20 seconds.
- `Sleep 10s` follows `search` because the reranked search took about 6 seconds. Shorten it only against a faster endpoint, and re-check the total.

To render with a reranker, also export its address:

```bash
export LLM_SEMANTIC_RERANKER_API_URL=http://localhost:8477   # any endpoint that serves /v1/rerank
```
