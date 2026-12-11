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

`callers EnrichForEmbedding` reads the call graph recorded at index time. Go, JavaScript, TypeScript, Python, Rust, Java, C#, Kotlin, C, C++, PHP and Ruby record call edges; a Go symbol is queried because it exercises the richest edge recording. An empty answer in Markdown, HTML or other text would mean "not indexed for edges", not "no callers".

## Render

From the repository root:

```bash
docs/demo/render.sh
```

The script is the supported way to render, because it checks what VHS cannot: it fails with a clear error when `vhs`, `ttyd` or `ffmpeg` is missing from PATH, and when `fc-list` does not list **JetBrains Mono** — the font the tape sets. Without that check VHS silently falls back to a serif font, and a GIF rendered that way was shipped once. The script then builds the binaries with the repo's normal `make build` target, puts `build/` first on PATH so the tape runs the binary from this checkout (ahead of any installed release), and runs `vhs docs/demo/llm-semantic.tape`.

This writes `docs/demo/llm-semantic.gif`. Check the result is under 30 seconds before committing it.

## The committed render

`llm-semantic.gif` was rendered on 2026-12-01 with the `v2.0.1` release binary, against a Qwen3-Embedding-4B endpoint, a Qwen3-Reranker-0.6B endpoint on one GPU (a GTX 1080 Ti) and a fresh index of this repository. It runs **12.9 seconds** at the tape's playback speed of 1.5 (about 19 seconds of real time), inside the 30-second budget.

Three details of the tape come from that render:

- The query is `retry embedding requests with backoff` with `--type method`, which ranks `EmbedBatch` (`internal/semantic/embedder.go`) first. Without the type filter, and with the same 10 candidates, a test that pins the retry loop ranks first.
- `--rerank-candidates 10` keeps the reranked search short: it took 1.6 seconds, against 5.1 seconds with the default of 50 candidates. The top two results are the same.
- `Sleep 6s` follows `search`: about 2 seconds for the search and 4 to read the results. Lengthen it for a slower endpoint, and re-check the total.

To render with a reranker, also export its address:

```bash
export LLM_SEMANTIC_RERANKER_API_URL=http://localhost:8002   # any endpoint that serves /v1/rerank
```
