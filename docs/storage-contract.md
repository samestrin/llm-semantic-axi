# Storage Contract — Version 1

This document is the external contract for the data `llm-semantic` writes into a Qdrant collection. External consumers (such as `atcr`) may rely on the point kinds, payload keys, and value shapes described here. Every key and shape is cited to the function that writes it, in `internal/semantic/storage_qdrant.go` unless noted otherwise. Citations name symbols, not line numbers, so they do not drift as the file changes; a test checks every cited symbol is still declared.

**Scope of version 1:** this contract covers the **Qdrant store only** (the collection selected by `--collection`, default `llm_semantic`). The default storage backend is sqlite (`--storage sqlite`, resolved by `resolveStorageType` in `internal/semantic/commands/root.go`), whose on-disk file is `.index/semantic.db` (`IndexPath` in `internal/semantic/storage_sqlite.go`). The sqlite file is an internal implementation detail and is **not** part of this contract.

## Point ID derivation

Chunk, `file_hash`, `calibration_metadata`, `last_index`, `storage_contract`, and memory point IDs are deterministic UUIDs derived from a string by SHA-256: `stringToUUID(s)` hashes `s` with SHA-256 and formats bytes `0:4-4:6-6:8-8:10-10:16` as a UUID. The exception is `retrieval_log` points, whose IDs are time-based and not stable: `retrievalLogID` (in `storage_qdrant_stats.go`) hashes `"log:<unix-nanos>"`.

## The seven point kinds

One Qdrant collection holds seven kinds of points. They are distinguished by payload, not by collection or by ID namespace alone.

### 1. Chunk points (code chunks)

Written by `chunkToPoint`.

- **ID:** `stringToUUID(chunk.ID)`.
- **Vector:** the real embedding of the chunk content.
- **Payload:**

| Key | Type |
| --- | --- |
| `chunk_id` | string — original chunk ID |
| `file_path` | string |
| `type` | string — `ChunkType.String()` (`internal/semantic/types.go`): the values emitted by the registered chunkers are `function`, `method`, `struct`, `interface`, `file`; the default branch also returns `unknown` for any out-of-range value |
| `name` | string |
| `signature` | string |
| `content` | string — full chunk text |
| `start_line` | int |
| `end_line` | int |
| `language` | string |
| `domain` | string — defaults to `"code"` when unset |
| `content_hash` | string |
| `sym` | string — stable symbol ID derived from file path, symbol name, kind, receiver type and duplicate ordinal; added after version 1, additive, so the contract version is unchanged |

### 2. `file_hash` points (incremental-index bookkeeping)

Written by `SetFileHashWithFallback`, which `SetFileHash` calls.

- **ID:** `stringToUUID("file_hash:" + filePath)` (`fileHashID`).
- **Vector:** a zero vector of `embeddingDim` floats — a dummy, never semantically meaningful.
- **Payload:**

| Key | Type |
| --- | --- |
| `type` | string — always `"file_hash"` |
| `file_path` | string |
| `content_hash` | string — hash of the file's content at index time |
| `fallback_reason` | string — why the file was chunked as text windows: `"parse_failed"` (the parse tree has errors), `"parse_budget"` (the parser stopped at its per-parse time budget, which says nothing about the file's syntax) or `"chunker_failed"` (the chunker errored or panicked). Written only for a file that fell back; absent otherwise, and in points written before it was recorded. Written by `SetFileHashWithFallback`, read by `ListFallbackFiles` and, for one file, `GetFallbackReason`. Added after version 1; additive, so the version is unchanged |

A domain delete (`DeleteByDomain`) removes a path's `file_hash` point only when the path has no chunk points left in any domain, and keeps it while another domain still holds chunks for that path. A surviving point would make `ListIndexedFiles` report the file as indexed and `Update` skip it as unchanged, so it could never be indexed again. SQLite removes the same rows under the same rule, in the deleting transaction.

`DeleteByFilePath` returns the number of chunk points removed and does not count the `file_hash` point, which it deletes with them; that matches SQLite's chunk count, so `ChunksRemoved` is not over-reported by one per file on this backend.

### 3. The `calibration_metadata` point (singleton)

Written by `SetCalibrationMetadata`; restored across collection clears by `Clear`.

- **ID:** `stringToUUID("calibration_metadata")` (`calibrationMetadataID`). Exactly one such point exists per collection.
- **Vector:** a zero vector of `embeddingDim` floats — a dummy.
- **Payload:**

| Key | Type |
| --- | --- |
| `type` | string — always `"calibration_metadata"` |
| `calibration_json` | string — JSON-serialized `CalibrationMetadata` |

The JSON in `calibration_json` has these fields (`CalibrationMetadata` in `internal/semantic/calibration.go`): `embedding_model` (string), `calibration_date` (RFC 3339 timestamp), `perfect_match_score` (float), `baseline_score` (float), `score_range` (float), `high_threshold` (float), `medium_threshold` (float), `low_threshold` (float).

### 4. Memory entry points

Written by `memoryToPoint`.

- **ID:** `stringToUUID("memory:" + entry.ID)` (`memoryPointID`).
- **Vector:** a **real** embedding — memory entries are semantically searchable, unlike the zero-vector bookkeeping points.
- **Payload.** Note: memory points carry **no `type` key**; their discriminator is `entry_type`.

Keys written at creation:

| Key | Type |
| --- | --- |
| `memory_id` | string — original entry ID |
| `question` | string |
| `answer` | string |
| `tags` | string — comma-joined |
| `source` | string |
| `status` | string — a `MemoryStatus` (`internal/semantic/memory_entry.go`): `pending` or `promoted` |
| `occurrences` | int |
| `entry_type` | string — always `"memory"` |
| `created_at` | string |
| `updated_at` | string |
| `file_path` | string |
| `sprints` | string — comma-joined |
| `files` | string — comma-joined |

Keys added or rewritten later (all in `internal/semantic/storage_qdrant_stats.go`):

| Key | Type | Written by |
| --- | --- | --- |
| `retrieval_count` | int — number of tracked retrievals; absent until the first one | `TrackMemoryRetrieval`, through `SetPayload` |
| `avg_score` | double — running mean of retrieval scores; absent until the first tracked retrieval | `TrackMemoryRetrieval`, through `SetPayload` |
| `last_retrieved` | string — RFC 3339 timestamp; absent until the first tracked retrieval | `TrackMemoryRetrieval`, through `SetPayload` |
| `status` | string — rewritten | `UpdateMemoryStatsStatus` |

### 5. `retrieval_log` points (memory retrieval events)

Written by `TrackMemoryRetrieval` (in `storage_qdrant_stats.go`) into the same collection, once per tracked memory retrieval; `PruneMemoryRetrievalLog` scrolls and deletes them.

- **ID:** time-based, not deterministic — `stringToUUID("log:<unix-nanos>")` (`retrievalLogID`).
- **Vector:** a zero vector of `embeddingDim` floats — a dummy.
- **Payload:**

| Key | Type |
| --- | --- |
| `entry_type` | string — always `"retrieval_log"` |
| `memory_id` | string — the retrieved memory's original ID |
| `query` | string |
| `score` | double — retrieval score |
| `timestamp` | string — RFC 3339 |

Note the shared `memory_id` key: a `retrieval_log` point is not a memory entry. Select memory entries by `entry_type == "memory"`, not by the presence of `memory_id`.

### 6. The `last_index` point (singleton)

The commit and time of the last index that brought the whole collection up to that commit, or an incomplete record of a first index or forced rebuild. Written by `SetLastIndex`, with the payload built by `setLastIndexLocked`; read by `getLastIndexLocked`, which `Stats` uses to report `last_updated`. A collection clear (`Clear`) removes the record, unlike `calibration_metadata`, and `Index` immediately writes an incomplete replacement with the new chunking and parser versions. A first index, with nothing recorded yet, writes the same incomplete record before it stores any chunk. A failed or cancelled first index or forced rebuild leaves that record in place; a complete `Index` or full-scan `Update` replaces it with a complete record. Added after version 1 was published; it is additive, so the version is unchanged.

- **ID:** `stringToUUID("last_index")` (`lastIndexID`). At most one such point exists per collection; it is absent until the first index starts.
- **Vector:** a zero vector of `embeddingDim` floats — a dummy.
- **Payload:**

| Key | Type |
| --- | --- |
| `type` | string — always `"last_index"` |
| `commit` | string — the full commit hash of `HEAD` when the index started; empty when the indexed directory is not in a git repository |
| `indexed_at` | string — RFC 3339 timestamp in UTC, with fractional seconds, of when the index started |
| `root` | string — absolute path of the indexed directory, which the staleness check measures from; empty or absent in a point written before it was recorded, in which case the check measures from the working directory. Added after version 1; additive, so the version is unchanged |
| `chunking_version` | int — the chunking version (`CurrentChunkingVersion`) of the binary that completed the index; absent in a point written before it was recorded, which means version 1 (`LegacyChunkingVersion`). Any other kind is an error, not version 1. Added after version 1; additive, so the version is unchanged |
| `parser_version` | string — the `github.com/odvcencio/gotreesitter` version (`GotreesitterVersion`) of the binary that completed the index, such as `v0.58.0`; absent in a point written before it was recorded. Informational: only `chunking_version` is compared. Added after version 1; additive, so the version is unchanged |
| `incomplete` | bool — `true` on the partial record written when a first index starts or immediately after a forced clear, with an empty `commit` and the new `chunking_version` and `parser_version`; absent or `false` on a complete record and absent in points written before it was recorded. Added after version 1; additive, so the version is unchanged |

The sqlite backend stores the same record, with the same keys, as JSON under the `last_index` key of its `index_metadata` table. Its `incomplete` field is omitted when false.

**The chunking version guards in-place updates.** A change to how files are split into chunks (a parser upgrade, for one) changes chunk IDs, ranges, types or languages for unchanged source, and an incremental update skips unchanged files, so it would leave old chunks beside new ones. The current version is 10: version 5 adds a text window for the non-blank lines outside every named chunk of a tree-sitter file that parses cleanly, so an index built at version 4 lacks those windows for files that have not changed, version 6 stores on each text window the language of the chunker that read its file (`kotlin`, `cpp`) rather than the file extension (`kt`, `hpp`), so an index built at version 5 holds windows that a `--lang` search misses, and version 7 gives every Go file a chunk for each top-level `const`/`var` declaration and text windows for its package clause, imports and remaining uncovered lines, so an index built at version 6 lacks those Go chunks for files that have not changed, and version 8 drops the PHP text window whose only text is the `<?php` open tag, so an index built at version 7 still holds those windows for PHP files that have not changed, and version 9 records calls through another object (`obj.f()`, `a.b.f()`, `Type::f()`) in JavaScript, TypeScript, Python and Rust as `calls_by_name` refs, so an index built at version 8 lacks them for files that have not changed, and version 10 stores a stable `sym` on every chunk, so an index built at version 9 would return an empty symbol ID for files that have not changed. Before writing anything, `index` (without `--force`) and every `index-update` path compare the recorded `chunking_version` with the binary's (`CheckChunkingVersion`). They fail, with nothing written, when the versions differ, or when the collection holds chunks or file hashes but no `last_index` point or no `chunking_version` (version 1, legacy); the error names both versions and `llm-semantic index --force`. A record that cannot be read is an error, never a pass. An empty collection with no record takes the current version. Only `index --force`, which clears the collection first, replaces another version. Its new versions are recorded immediately in the incomplete record, so they survive a failed or cancelled rebuild; the incomplete marker is cleared only when a complete index or full scan succeeds.

### 7. The `storage_contract` point (singleton)

Records the `contract_version` of this document that wrote the collection. Written by `ensureContractVersion` whenever the collection is opened or recreated (including after a collection clear); a collection with no such point predates it, is version 1 by definition, and is stamped on its next open. On open, `llm-semantic` reads the point and refuses to use the collection with a clear error when the stored version differs from the one it implements (`StorageContractVersion`). Added after version 1 was published; it is additive, so the version is unchanged.

- **ID:** `stringToUUID("storage_contract")` (`contractID`). At most one such point exists per collection.
- **Vector:** a zero vector of `embeddingDim` floats — a dummy.
- **Payload** (built by `contractPoint`):

| Key | Type |
| --- | --- |
| `type` | string — always `"storage_contract"` |
| `contract_version` | int — the version in this document's title |

**Checking the version as a reader.** A reader must not stamp a collection: only the writer does that. `CheckStorageContract` is the read-only check. It reads the marker by ID and returns an error naming the stored version and `StorageContractVersion` when they differ. It passes a collection that has no marker without writing one, because that collection is version 1. It returns an error, never a pass, when the marker cannot be read. `CheckStorageContract` lives in an `internal` package, so a tool outside this module, such as `atcr`, cannot import it and has to apply the same rule itself:

1. Retrieve the point with ID `stringToUUID("storage_contract")`, with its payload. Over REST that is `POST /collections/{collection}/points` with `{"ids": ["<that UUID>"], "with_payload": true}`.
2. No point: version 1. Do not write one.
3. A point whose `contract_version` differs from the version the reader was written against: stop and name both versions. Do not read the collection as if its layout were the one you know.
4. The request failed: report the failure. Do not treat it as no marker.

## Filter rule: how to select chunks

**Chunks are exactly the points that carry a `chunk_id` payload key.** Only `chunkToPoint` writes `chunk_id`; none of the other six kinds do. The read path relies on the same key: `payloadToChunk` prefers `chunk_id` from the payload over the point UUID.

**`type` is not chunk-exclusive.** `file_hash` points, the `calibration_metadata` point, the `last_index` point and the `storage_contract` point also carry a `type` key, while memory points carry none at all. Filtering on the presence of `type`, or treating every `type`-bearing point as a chunk, will misclassify points. To select:

- chunks → points having `chunk_id` (this is how `Stats` counts them for `chunks_total` and counts their distinct `file_path` for `files_indexed`; `chunk_id` carries a keyword payload index, created by `ensureCollection` on every open);
- file-hash bookkeeping → `type == "file_hash"` (this is how `ListIndexedFiles` selects them);
- calibration metadata → `type == "calibration_metadata"` (read by ID in `GetCalibrationMetadata`);
- the last index record → `type == "last_index"` (read by ID in `getLastIndexLocked`);
- the contract marker → `type == "storage_contract"` (read by ID);
- memory entries → `entry_type == "memory"` (this is how `SearchMemory` and `ListMemory` filter; also the decode guard in `payloadToMemory`);
- retrieval logs → `entry_type == "retrieval_log"` (written by `TrackMemoryRetrieval`).

Consumers doing vector search over chunk points should also be aware that zero-vector points (`file_hash`, `calibration_metadata`, `last_index`, `storage_contract`, `retrieval_log`) exist in the same collection; the `chunk_id` presence rule is the reliable way to exclude them.

## Bumping this contract

This document carries a `contract_version`, stated in the title (`Storage Contract — Version 1`). The rule:

- **A breaking change raises `contract_version` and is listed in `CHANGELOG.md`.** Breaking means anything an existing consumer may rely on changing underneath it: a point kind removed or split, a payload key renamed or removed, a value type changed, an ID-derivation rule changed, or the filter rule changed (for example chunks no longer selected by `chunk_id` presence).
- **Additive changes do not bump the version.** Adding a new payload key to an existing kind, adding a new point kind alongside the existing ones, or documenting a previously undocumented shape leaves `contract_version` where it is, because a consumer written against an older version still reads the collection correctly.
- **When `contract_version` does change,** the version in the title is updated, and the change is recorded in `CHANGELOG.md` so consumers pinning to a version can see what moved.
