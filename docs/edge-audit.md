# Edge audit

`benchmarks/cmd/edge-audit` compares two SQLite indexes without going through the CLI's result deduplication. It is a benchmark tool, not part of the shipped binaries.

## Frozen inputs

`benchmarks/cmd/edge-audit/corpora.json` pins the twelve repositories by language, URL, immutable commit and repository root. `benchmarks/cmd/edge-audit/queries/<language>.json` is generated separately for each of the eight languages with edge chunkers. A query file records its format version, corpus and selection algorithm.

Generate a query file from the **old** index before opening a new index for the comparison:

```sh
edge-audit select \
  -old /path/to/old-index \
  -corpora benchmarks/cmd/edge-audit/corpora.json \
  -language go \
  -output benchmarks/cmd/edge-audit/queries/go.json
```

Selection uses only the old index. It takes the 20 resolved callee names with the most distinct callers, where a caller's identity is its repository-relative source path and name, and ties break by name. It adds names at 20 bytewise-even positions over all named chunks, then sorts and deduplicates the union. PHP, Ruby, C and C++ have no edge chunker, so selection writes no queries for them.

## Compare

```sh
edge-audit audit \
  -old /path/to/old-index \
  -new /path/to/new-index \
  -queries benchmarks/cmd/edge-audit/queries/go.json > edge-report.json
```

For each frozen name, the report contains the raw `GetCallersByName` and `GetRefsByName` rows, old/new `callers` counts and `refs` total/resolved counts, and reduced logical edges. A logical directed-edge identity is:

- source and target repository-relative path and name;
- reference edge type and written reference name.

Chunk IDs, chunk type/signature and line ranges are diagnostics, not identity. Every duplicate occurrence remains in `occurrences` and `diagnostics`. Absolute paths stored by the indexer are made relative to the index's recorded `LastIndex.Root`, so different old and new checkout directories do not create false differences.

`lost_callers`, `gained_callers`, `lost_refs` and `gained_refs` are set differences. A gain never cancels a loss elsewhere. An old resolved reference is listed under `became_unresolved` when the same source, edge type and written reference remains in the new index but has no resolved target. Changed occurrence counts remain visible even when the logical edge itself survives.

PHP, Ruby, C and C++ report `not indexed for edges`; the audit emits no zero-edge query rows for those languages. Missing databases, empty indexes and paths that cannot be made repository-relative are errors, not empty evidence.
