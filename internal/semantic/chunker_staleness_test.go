package semantic

import (
	"context"
	"testing"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// Epic 49 T5. An index built by another chunking version holds chunks whose IDs,
// ranges and types this binary would not produce, so git can say "0 behind" while
// the index no longer matches what an index would hold. The staleness check must
// report it stale with reason chunker_changed, never fresh, before the rebuild.

// TestCheckStaleness_ChunkerChangedIsNeverFresh defends against a version mismatch
// or a legacy index reading as fresh because git finds nothing changed: every case
// sits at the indexed commit with a clean tree, so only the version can make it stale.
func TestCheckStaleness_ChunkerChangedIsNeverFresh(t *testing.T) {
	chunk := Chunk{ID: "c1", FilePath: "/a.go", Name: "A", Type: ChunkFunction, Language: "go", Content: "func A() {}"}

	cases := []struct {
		name       string
		record     *LastIndex // nil: no record at all
		current    int
		wantRec    int
		wantLegacy bool
	}{
		{"older version", &LastIndex{ChunkingVersion: 1, ParserVersion: "v0.13.4"}, 2, 1, false},
		{"newer version", &LastIndex{ChunkingVersion: 3}, 2, 3, false},
		{"record without version", &LastIndex{}, 2, 1, true},
		{"no record, chunks present", nil, 2, 1, true},
	}
	for name, newBackend := range chunkingBackends() {
		for _, tc := range cases {
			t.Run(name+"/"+tc.name, func(t *testing.T) {
				ctx := context.Background()
				repo := t.TempDir()
				gitRun(t, repo, "init")
				commitGoFile(t, repo, "one.go", "One")
				b := newBackend(t)
				mustCreate(t, b.storage, chunk)
				if tc.record != nil {
					li := *tc.record
					li.Commit, li.IndexedAt, li.Root = gitHead(t, repo), recordedIndexTime, repo
					mustSetLast(t, b.storage, li)
				}

				s := checkStaleness(ctx, b.storage, repo, tc.current, nil)
				if s.State != StalenessStale || s.Fresh() {
					t.Fatalf("State = %q (reason %q), want stale", s.State, s.Reason)
				}
				if s.Reason != StalenessReasonChunkerChanged {
					t.Errorf("Reason = %q, want %q", s.Reason, StalenessReasonChunkerChanged)
				}
				if s.IndexedChunkingVersion != tc.wantRec || s.CurrentChunkingVersion != tc.current || s.LegacyChunking != tc.wantLegacy {
					t.Errorf("versions = indexed %d, current %d, legacy %v; want %d, %d, %v",
						s.IndexedChunkingVersion, s.CurrentChunkingVersion, s.LegacyChunking, tc.wantRec, tc.current, tc.wantLegacy)
				}
				if s.CommitsBehind != nil || s.FilesChanged != nil {
					t.Errorf("counts = %v, %v; a chunker mismatch is not measured in commits", s.CommitsBehind, s.FilesChanged)
				}
				if tc.record != nil && (s.IndexedCommit == "" || s.IndexedAt.IsZero()) {
					t.Errorf("the recorded commit and time are dropped: %+v", s)
				}
			})
		}
	}
}

// TestCheckStaleness_MatchingChunkerIsMeasuredByGit defends the other side: a
// matching version, or a legacy index while the current version is still the legacy
// one, keeps today's git measurement, so the version check adds no false stale.
func TestCheckStaleness_MatchingChunkerIsMeasuredByGit(t *testing.T) {
	ctx := context.Background()
	repo := t.TempDir()
	gitRun(t, repo, "init")
	commitGoFile(t, repo, "one.go", "One")

	for _, li := range []LastIndex{{ChunkingVersion: 2}, {}} {
		storage := newFileStorage(t)
		mustCreate(t, storage, Chunk{ID: "c1", FilePath: "/a.go", Name: "A", Type: ChunkFunction, Language: "go"})
		li.Commit, li.IndexedAt = gitHead(t, repo), recordedIndexTime
		mustSetLast(t, storage, li)
		current := li.ChunkingVersion
		if current == 0 {
			current = LegacyChunkingVersion
		}
		if s := checkStaleness(ctx, storage, repo, current, nil); s.State != StalenessFresh || s.Reason != "" {
			t.Errorf("record %+v at version %d: State = %q (reason %q), want fresh", li, current, s.State, s.Reason)
		}
	}

	// The exported check uses this binary's version, which a record of it matches.
	storage := newFileStorage(t)
	mustSetLast(t, storage, LastIndex{Commit: gitHead(t, repo), IndexedAt: recordedIndexTime, ChunkingVersion: CurrentChunkingVersion})
	if s := CheckStaleness(ctx, storage, repo); s.State != StalenessFresh {
		t.Errorf("CheckStaleness at the current version: State = %q (reason %q), want fresh", s.State, s.Reason)
	}
}

// TestCheckStaleness_EmptyIndexWithNoRecordIsNoRecord: an empty index holds no chunks
// of any version, so it stays unknown/no_record rather than chunker_changed.
func TestCheckStaleness_EmptyIndexWithNoRecordIsNoRecord(t *testing.T) {
	repo := t.TempDir()
	gitRun(t, repo, "init")
	commitGoFile(t, repo, "one.go", "One")
	assertUnknown(t, checkStaleness(context.Background(), newFileStorage(t), repo, 2, nil), StalenessReasonNoRecord)
}

// TestCheckStaleness_UnreadableContentsIsUnknown: with no record the check must know
// whether the index holds chunks, and a failure to find out is unknown/read_failed,
// never fresh and never a guess at the version.
func TestCheckStaleness_UnreadableContentsIsUnknown(t *testing.T) {
	repo := t.TempDir()
	gitRun(t, repo, "init")
	commitGoFile(t, repo, "one.go", "One")
	storage, fq := newFakeQdrantStorage(t, "chunker_staleness_contents", 4)
	mustCreate(t, storage, Chunk{ID: "c1", FilePath: "/a.go", Name: "A", Type: ChunkFunction, Language: "go"})
	fq.setFailure("Scroll", status.Error(codes.Unavailable, "no node"))

	s := checkStaleness(context.Background(), storage, repo, 2, nil)
	assertUnknown(t, s, StalenessReasonReadFailed)
	if s.Detail == "" {
		t.Error("Detail is empty, want the read error")
	}
}
