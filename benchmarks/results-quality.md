# Search quality

<!-- Generated from results-quality.json by `make bench-quality-write`; do not edit. -->

- **Embeddings:** `sentence-transformers/static-retrieval-mrl-en-v1`, 768 dimensions, replayed offline from the committed cache
- **Corpus:** this repository at `9ff21f649235f6cccc26ee86a6f8d7c84aecd853`
- **Queries:** 45 queries
- **Lexical:** `lexical` searches each query as one quoted phrase, so it finds only chunks that contain the whole query verbatim
- **Gate:** CI fails when hybrid recall@10 or nDCG@10 falls more than 2.0 points below this baseline

| Mode | Recall@5 | Recall@10 | MRR | nDCG@10 | Unlabelled |
|---|---:|---:|---:|---:|---:|
| dense | 30.7 | 40.2 | 43.0 | 33.7 | 402 |
| lexical | 13.7 | 13.7 | 19.3 | 16.2 | 101 |
| hybrid | 30.2 | 41.1 | 43.3 | 34.8 | 401 |
| hybrid_rerank | not recorded: set LLM_SEMANTIC_RERANKER_API_URL |  |  |  |  |

## By query kind

| Mode | Kind | Queries | Recall@5 | Recall@10 | MRR | nDCG@10 |
|---|---|---:|---:|---:|---:|---:|
| dense | concept | 26 | 28.8 | 32.1 | 38.8 | 27.7 |
| dense | doc | 8 | 18.8 | 42.7 | 30.8 | 24.5 |
| dense | name | 11 | 43.9 | 57.6 | 61.8 | 54.9 |
| lexical | concept | 26 | 0.0 | 0.0 | 0.0 | 0.0 |
| lexical | doc | 8 | 0.0 | 0.0 | 0.0 | 0.0 |
| lexical | name | 11 | 56.1 | 56.1 | 79.1 | 66.1 |
| hybrid | concept | 26 | 25.3 | 33.0 | 36.0 | 26.6 |
| hybrid | doc | 8 | 22.9 | 42.7 | 31.1 | 26.0 |
| hybrid | name | 11 | 47.0 | 59.1 | 69.5 | 60.4 |

Every row's scores and unlabelled hits are in [results-quality.json](results-quality.json). Scored by [`cmd/quality`](cmd/quality/main.go).
