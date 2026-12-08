# How stale the index is

The search family (`search`, its profile aliases, `multisearch`, `callers`, `refs`) reports how far the index is behind the working tree, so a search over old code does not read like a search over current code.

- The default TOON output (and `--min`, which shapes it) carries a `stale` object. `state` is `fresh`, `stale` or `unknown`; a stale or fresh answer that was measured adds `commits_behind`, `files_changed`, `indexed_commit` and `indexed_at`, and an `unknown` one adds a `reason` (for example `no_record` for an index built before the record existed), as does a `stale` one from a chunking version change (`chunker_changed`, below). Counts appear only when measured, so nothing reads as "0 behind" that was never checked. `memory search` reports `state: not_applicable` — memories are stored, not indexed from the working tree.
- `--plain` output ends with a line such as `Index is stale: 3 commits behind HEAD, 1 uncommitted file changed (indexed at 1a2b3c4d5e6f on 2026-11-02T19:37:48Z). Run llm-semantic index <path> to bring it up to date.` — or `Index staleness unknown: <reason>...` when it cannot be measured.
- `--json` (with or without `--min`) keeps its stdout schema unchanged so existing scripts keep working; the same line goes to **stderr** instead, so the JSON stays parseable.
- A fresh index prints no line. Only TOON says `fresh`, because that is the output an agent branches on.
- A complete `index` or `index-update` writes the record only when every file indexed. An ordinary run where any file failed leaves the previous record in place, so the index keeps reporting how far behind it was. A forced run writes an incomplete record immediately after clearing; if it then fails or is cancelled, staleness is `unknown` with reason `incomplete_rebuild`, and the plain explanation says to finish it with `llm-semantic index --force` rather than claiming the index was built outside git.

## After the chunking version changes

An index records the chunking version that built it (see [storage-contract.md](storage-contract.md)). When this binary chunks with another version, the index's chunk IDs, ranges and types are not the ones it would produce, however little git says has changed. Until the index is rebuilt:

- The search family still returns the old results, and reports the index **stale** with reason `chunker_changed`, never `fresh`, even at the indexed commit with a clean working tree. The check runs before git, so no commit or file counts are reported with it.
- This binary chunks with version 3 (gotreesitter v0.58.0). Every index built before the gotreesitter v0.58.0 upgrade was chunked with version 1 (gotreesitter v0.13.4), and an index built at version 2 predates start columns in chunk IDs, so both are `chunker_changed` until rebuilt.
- An index that holds chunks but records no chunking version counts as version 1 (legacy), so it is `chunker_changed` too. An empty index is never `chunker_changed`.
- TOON (and `--min`) carries `stale` with `state: stale`, `reason: chunker_changed`, `indexed_chunking_version`, `current_chunking_version`, `legacy_chunking: true` for a legacy index, and the recorded `indexed_commit` and `indexed_at`; `help[]` leads with ``Run `llm-semantic index --force` to rebuild the index; an in-place update is refused until then``.
- `--plain` ends with a line such as ``Index is stale: it was built with chunking version 1 (legacy: no version recorded) (indexed at 1a2b3c4d5e6f on 2026-11-02T19:37:48Z), but this llm-semantic chunks with version 3, so these results come from chunks this version would not produce. Run `llm-semantic index --force` to rebuild it.``
- `--json` (with or without `--min`) keeps its stdout schema; the same line goes to stderr.
- `index-status` shows the requirement: plain prints `Rebuild required: ...` with both versions and `llm-semantic index --force`; `--json` adds `rebuild_required` with `reason: chunker_changed`, `indexed_chunking_version`, `current_chunking_version`, `legacy_chunking` (legacy only) and `command: llm-semantic index --force`, absent when the versions match; TOON adds the same and its `help[]` offers only the rebuild, since `index-update` would be refused. If the version cannot be read, `index-status` fails rather than report a healthy index.
- `index` without `--force` and every `index-update` refuse to write, naming the same command. `llm-semantic index --force` clears the index and immediately records the current version as incomplete; a complete rebuild clears that marker, after which staleness is measured by git again.
- If the index's contents cannot be read while deciding, the staleness is `unknown` with reason `read_failed`, never `fresh`.

For the reverse transition—restoring gotreesitter v0.13.4 and chunking version 1 over a version-2 index—see [the guarded rollback runbook](gotreesitter-rollback.md), including its rehearsed refusal and forced rebuild.
