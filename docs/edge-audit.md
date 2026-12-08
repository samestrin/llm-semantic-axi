# Edge audit

`benchmarks/cmd/edge-audit` compares two SQLite indexes without going through the CLI's result deduplication. It is a benchmark tool, not part of the shipped binaries.

Build the indexes without `--embed-batch-size`: the cross-file batching path currently stores no reference edges. The per-file indexing path used for the committed query generation preserves them.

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

Selection uses only the old index. It takes the 20 resolved callee names with the most distinct callers, where a caller's identity is its repository-relative source path and name, and ties break by name. It adds names at 20 bytewise-even positions over all named chunks in the selected corpus language, then sorts and deduplicates the union. PHP, Ruby, C and C++ have no edge chunker, so selection writes no queries for them. `-limitation` records any corpus or old-index limitation in the generated metadata; it must not be used to make an incomplete run look complete.

The committed C# queries come from 298 processed files in the pinned first-300 list. `.github/workflows/scripts/fetch-build-binlogs.cs` is withheld by the indexer's hidden-directory rule. The pre-upgrade gotreesitter v0.13.4 parser exhausts memory on `src/Analyzers/CSharp/CodeFixes/MisplacedUsingDirectives/MisplacedUsingDirectivesCodeFixProvider.cs`, so that file is excluded too. Both limitations are recorded in `selection.limitations`. This is the same known parser failure recorded by Epic 49's parse audit, not a successful 300-file C# index.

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
