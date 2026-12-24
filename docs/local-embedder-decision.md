# Local embedder decision

## Recommendation

Choose **route (a): document the Ollama recipe only**. Reject **route (b)** for the measured self-contained `localembed` build: embedding quantized `all-MiniLM-L6-v2` and its tokenizer adds **24,162,412 bytes (24.16 MB, 23.04 MiB)** to the CLI, exceeding the 20 MB limit. The model's retrieval quality is good and the spike builds without CGO, but those results do not waive the size gate.

The prototype was measurement scaffolding and is not part of the proposed change.

## Results

All sizes are bytes from `stat`, with decimal MB and binary MiB shown where useful. Binary builds use `CGO_ENABLED=0` and `-ldflags '-s -w'`.

| Route | CLI without tag | CLI with tag | Added by tag | CGO required | Five CI targets | First index, this repo | Hybrid recall@10 | Hybrid nDCG@10 |
|---|---:|---:|---:|---|---|---:|---:|---:|
| (a) Ollama 0.40.25, `nomic-embed-text` | 50,467,000 | N/A | 0 bytes | No CGO in the CLI; Ollama is a separate program | Existing default cross-build path | 687.292 s | 51.1 | 44.3 |
| (b) embedded quantized MiniLM, `localembed` | 50,467,000 | 74,629,412 | **24,162,412 (24.16 MB; fails)** | No | 5/5 compile with `CGO_ENABLED=0` | 93.779 s | 50.4 | 44.0 |
| Committed quality baseline (`static-retrieval-mrl-en-v1`) | — | — | — | — | — | — | 41.1 | 34.8 |

The ONNX quality result is **9.3 recall points and 9.2 nDCG points above** the committed baseline; Ollama is **10.0 and 9.5 points above** it. The CI tolerance is a drop of no more than 2.0 points. Both routes pass on quality; ONNX fails on binary size. ONNX also indexed the repository **7.33 times faster** than Ollama on this host (93.779 seconds against 687.292 seconds).

### Binary packaging detail

The tagged inference code alone produces a 50,946,340-byte linux/amd64 CLI, only 479,340 bytes (0.457 MiB) above the untagged spike. That variant leaves the model and tokenizer as external files. Embedding those assets for a self-contained model build gives the 74,629,412-byte binary rejected above.

| ONNX asset | Download bytes | Installed bytes on linux/amd64 |
|---|---:|---:|
| Quantized `Xenova/all-MiniLM-L6-v2` model | 22,972,370 | 22,972,370 |
| MiniLM `tokenizer.json` | 711,661 | 711,661 |
| ONNX Runtime 1.24.1 | 8,115,952 (archive) | 22,044,576 (`libonnxruntime.so.1.24.1`) |
| pure-tokenizers rust-v0.1.4 | 1,894,886 (archive) | 5,636,384 (`libtokenizers.so`) |
| **External asset total** | **33,694,869 (33.69 MB)** | **51,364,991 (51.36 MB)** |

The Go bindings use `purego`: no C compiler or CGO is needed to compile the CLI. At runtime they dynamically load ONNX Runtime and tokenizer native libraries. Every embedded `localembed` cross-build passed with Go 1.24.0 and `CGO_ENABLED=0`:

| Target | Embedded CLI bytes | Compile result |
|---|---:|---|
| darwin/amd64 | 75,477,648 | Pass |
| darwin/arm64 | 74,235,010 | Pass |
| linux/amd64 | 74,629,412 | Pass; inference also passed |
| linux/arm64 | 72,876,324 | Pass |
| windows/amd64 | 75,382,272 | Pass |

Only linux/amd64 inference was executed; the other four targets are cross-compile results. ONNX Runtime 1.24.1 has no official `osx-x86_64` release asset, so darwin/amd64 would need an older runtime such as 1.23.2 or another distribution.

### Search quality detail

Scores use the 45-query Epic 29 set and pinned corpus `9ff21f649235f6cccc26ee86a6f8d7c84aecd853`. The new models were run through the same generator used by `make bench-quality-generate`, then replayed offline through the same scorer as `make bench-quality`. Explicit `-corpus-dir` and `-dir` arguments kept all generated files in the run scratch directory.

| Model | Mode | Recall@5 | Recall@10 | MRR | nDCG@10 |
|---|---|---:|---:|---:|---:|
| MiniLM quantized, 384 dimensions | dense | 40.4 | 53.3 | 53.9 | 45.7 |
| MiniLM quantized, 384 dimensions | hybrid | 38.5 | 50.4 | 52.0 | 44.0 |
| Ollama `nomic-embed-text`, 768 dimensions | dense | 44.6 | 55.0 | 54.3 | 48.3 |
| Ollama `nomic-embed-text`, 768 dimensions | hybrid | 41.9 | 51.1 | 50.1 | 44.3 |
| Committed baseline, 768 dimensions | dense | 30.7 | 40.2 | 43.0 | 33.7 |
| Committed baseline, 768 dimensions | hybrid | 30.2 | 41.1 | 43.3 | 34.8 |

Lexical scores are model-independent (13.7 recall@10). Reranking was not enabled. Each new-model cache contains 4,153 real vectors, not synthetic or reused baseline embeddings.

## Measurement setup

- Source: clean detached checkout of `bd340f2` (`origin/main` when measured).
- Host: linux/amd64, Intel Xeon W-2295; 36 online CPUs, with `nproc` reporting 4 in the container.
- Go: timing binaries used the installed 1.25.14 toolchain; the final size and cross-build matrix was rebuilt with 1.24.0, matching CI.
- Index command: `llm-semantic index <clean-checkout> --embed-batch-size 64 --json`, with an empty SQLite index. Each route processed 486 files into 6,115 chunks, with zero skipped files and zero errors. Model downloads and server installation happened before timing.
- ONNX spike: `github.com/amikos-tech/pure-onnx` v0.0.1, `pure-tokenizers` v0.1.4, ONNX Runtime 1.24.1, and [`Xenova/all-MiniLM-L6-v2`](https://huggingface.co/Xenova/all-MiniLM-L6-v2/tree/751bff37182d3f1213fa05d7196b954e230abad9) at commit `751bff37182d3f1213fa05d7196b954e230abad9`. The quantized model's SHA-256 is `afdb6f1a0e45b715d0bb9b11772f032c399babd23bfc31fed1c170afc848bdb1`; inference uses 256-token truncation, attention-mask mean pooling and L2 normalization.
- Ollama: `nomic-embed-text:latest`, model ID `0a109f422b47`, served only on loopback. Its model occupies 274 MB according to `ollama list`; the linux/amd64 0.40.25 server archive is 1,756,992,961 bytes.

## Ollama recipe

Install Ollama using the instructions for the host platform at <https://ollama.com/download>, then run:

```sh
ollama pull nomic-embed-text
ollama serve  # omit when the Ollama service is already running

export LLM_SEMANTIC_API_URL=http://127.0.0.1:11434
export LLM_SEMANTIC_MODEL=nomic-embed-text
llm-semantic index . --embed-batch-size 64
```

Keep that Ollama endpoint available for both indexing and searches. A fresh search against the new index verifies the setup:

```sh
llm-semantic search "how does incremental indexing decide that a file changed"
```

No `localembed` release or extra CLI provider is needed for this route.
