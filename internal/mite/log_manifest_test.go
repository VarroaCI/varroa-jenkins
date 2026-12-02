package mite

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/varroaci/varroa-jenkins/internal/recordstore/blob"
)

// newManifestTestStore opens a file:// blob store rooted at a fresh temp
// dir, and writes seq-numbered chunks to key.
func newManifestTestStore(t *testing.T) blob.Store {
	t.Helper()
	store, err := blob.Open(context.Background(), "file://"+t.TempDir(), nil)
	if err != nil {
		t.Fatalf("open blob store: %v", err)
	}
	return store
}

func appendLogPart(t *testing.T, store blob.Store, runID string, seq int64, data string) {
	t.Helper()
	opts := blob.ObjectOptions{ObjectClass: "log", ContentType: "text/plain; charset=utf-8", CreatedAt: runCreatedAtFromUUIDv7(runID)}
	if err := store.Append(context.Background(), blob.LogKey(runID), seq, []byte(data), opts); err != nil {
		t.Fatalf("append log seq %d: %v", seq, err)
	}
}

func appendIndexEntry(t *testing.T, store blob.Store, runID string, e LogIndexEntry) {
	t.Helper()
	line, err := json.Marshal(e)
	if err != nil {
		t.Fatalf("marshal index entry: %v", err)
	}
	line = append(line, '\n')
	opts := indexOptions(runCreatedAtFromUUIDv7(runID), e.Writer)
	if err := store.Append(context.Background(), blob.LogIndexKey(runID), e.Seq, line, opts); err != nil {
		t.Fatalf("append index seq %d: %v", e.Seq, err)
	}
}

// TestBuildLogManifestMissingInteriorChunk asserts a hole in the middle
// of the log — an index entry whose offset lands past bytesRead —
// reports that sequence, and every sequence after it, as missing.
func TestBuildLogManifestMissingInteriorChunk(t *testing.T) {
	runID := newTestRunID()
	store := newManifestTestStore(t)

	// seq 0 durable and indexed; seq 1 never reached the gateway (its
	// bytes are absent, so the log stops at 5 bytes); seq 2's index entry
	// exists but its bytes are unreachable behind the hole at seq 1.
	appendLogPart(t, store, runID, 0, "hello")
	appendIndexEntry(t, store, runID, LogIndexEntry{Seq: 0, Offset: 0, Len: 5})
	appendIndexEntry(t, store, runID, LogIndexEntry{Seq: 2, Offset: 10, Len: 5})

	summary := &StoredLogSummary{ChunkCount: 3, Finalized: true}
	m, err := BuildLogManifest(context.Background(), store, runID, summary)
	if err != nil {
		t.Fatalf("build manifest: %v", err)
	}
	if len(m.MissingSeq) != 2 || m.MissingSeq[0] != 1 || m.MissingSeq[1] != 2 {
		t.Fatalf("missingSeq = %v, want [1 2]", m.MissingSeq)
	}
	if !m.Incomplete {
		t.Error("expected incomplete true with a hole present")
	}
	if m.TruncatedAt == nil || *m.TruncatedAt != 1 {
		t.Errorf("truncatedAt = %v, want 1", m.TruncatedAt)
	}
}

// TestBuildLogManifestReportsAStoredGatewayGap asserts that an index entry
// with gap true makes the manifest incomplete with the reason gateway-gap.
// A moved writer's lost lines leave no hole, and the summary reports the
// log complete. A reason in the summary stays.
func TestBuildLogManifestReportsAStoredGatewayGap(t *testing.T) {
	runID := newTestRunID()
	store := newManifestTestStore(t)
	appendLogPart(t, store, runID, 0, "a0 ")
	appendLogPart(t, store, runID, 1, "b1 ")
	appendIndexEntry(t, store, runID, LogIndexEntry{Seq: 0, Offset: 0, Len: 3})
	appendIndexEntry(t, store, runID, LogIndexEntry{Seq: 1, Offset: 3, Len: 3, Final: true, Gap: true})

	m, err := BuildLogManifest(context.Background(), store, runID, &StoredLogSummary{ChunkCount: 2, Finalized: true})
	if err != nil {
		t.Fatalf("build manifest: %v", err)
	}
	if len(m.MissingSeq) != 0 || !m.Incomplete || m.IncompleteReason != logReasonGatewayGap {
		t.Fatalf("manifest = %+v, want no missing sequence and incomplete with %q", m, logReasonGatewayGap)
	}

	m, err = BuildLogManifest(context.Background(), store, runID,
		&StoredLogSummary{ChunkCount: 2, Finalized: true, Incomplete: true, IncompleteReason: "plugin-drop"})
	if err != nil {
		t.Fatalf("build manifest: %v", err)
	}
	if !m.Incomplete || m.IncompleteReason != "plugin-drop" {
		t.Fatalf("manifest = %+v, want the summary's reason plugin-drop", m)
	}
}

// TestBuildLogManifestMissingTerminalRun asserts a hole at the very end
// (the run stopped short of its declared chunk count) reports every
// trailing sequence as missing.
func TestBuildLogManifestMissingTerminalRun(t *testing.T) {
	runID := newTestRunID()
	store := newManifestTestStore(t)

	appendLogPart(t, store, runID, 0, "abc")
	appendIndexEntry(t, store, runID, LogIndexEntry{Seq: 0, Offset: 0, Len: 3})

	summary := &StoredLogSummary{ChunkCount: 3, Incomplete: true, IncompleteReason: "finalize-deadline"}
	m, err := BuildLogManifest(context.Background(), store, runID, summary)
	if err != nil {
		t.Fatalf("build manifest: %v", err)
	}
	if len(m.MissingSeq) != 2 || m.MissingSeq[0] != 1 || m.MissingSeq[1] != 2 {
		t.Fatalf("missingSeq = %v, want [1 2]", m.MissingSeq)
	}
	if m.IncompleteReason != "finalize-deadline" {
		t.Errorf("incompleteReason = %q, want finalize-deadline", m.IncompleteReason)
	}
}

// TestBuildLogManifestUnattributedChunk asserts a byte range below
// bytesRead that no index entry covers — a writer crash between the log
// append and the index append, on a run that never continued — is served
// (not reported as a hole).
func TestBuildLogManifestUnattributedChunk(t *testing.T) {
	runID := newTestRunID()
	store := newManifestTestStore(t)

	appendLogPart(t, store, runID, 0, "hello")
	appendLogPart(t, store, runID, 1, " world") // durable, but its index entry never landed
	appendIndexEntry(t, store, runID, LogIndexEntry{Seq: 0, Offset: 0, Len: 5})

	summary := &StoredLogSummary{ChunkCount: 2, Finalized: false}
	m, err := BuildLogManifest(context.Background(), store, runID, summary)
	if err != nil {
		t.Fatalf("build manifest: %v", err)
	}
	if len(m.MissingSeq) != 0 {
		t.Fatalf("missingSeq = %v, want none: an unattributed chunk is served, not a hole", m.MissingSeq)
	}
	if m.ByteCount != 11 {
		t.Fatalf("byteCount = %d, want 11", m.ByteCount)
	}
}

// TestBuildLogManifestUnattributedPartsAreEachServed asserts that each
// part above the highest index entry is its own unattributed chunk. A
// crash inside the index flush leaves several such parts, and none of
// them is a hole.
func TestBuildLogManifestUnattributedPartsAreEachServed(t *testing.T) {
	runID := newTestRunID()
	store := newManifestTestStore(t)

	appendLogPart(t, store, runID, 0, "a0 ")
	appendIndexEntry(t, store, runID, LogIndexEntry{Seq: 0, Offset: 0, Len: 3})
	for seq, data := range []string{"a1 ", "a2 ", "a3 "} {
		appendLogPart(t, store, runID, int64(seq)+1, data)
	}

	m, err := BuildLogManifest(context.Background(), store, runID, &StoredLogSummary{ChunkCount: 4})
	if err != nil {
		t.Fatalf("build manifest: %v", err)
	}
	if len(m.MissingSeq) != 0 || m.Incomplete {
		t.Fatalf("missingSeq = %v incomplete = %v, want none: every unattributed part is served", m.MissingSeq, m.Incomplete)
	}

	m, err = BuildLogManifest(context.Background(), store, runID, nil)
	if err != nil {
		t.Fatalf("build manifest with no summary: %v", err)
	}
	if m.ChunkCount != 4 || len(m.MissingSeq) != 0 {
		t.Fatalf("chunkCount = %d missingSeq = %v, want 4 chunks and none missing", m.ChunkCount, m.MissingSeq)
	}
}

// TestBuildLogManifestCountsNoPartOfAnotherWriter asserts that a part
// of another writer above the index is neither an unattributed chunk nor
// a counted byte. A lost cell's late write after a mesh takeover leaves
// such a part, and the moved build later replaces it.
func TestBuildLogManifestCountsNoPartOfAnotherWriter(t *testing.T) {
	runID := newTestRunID()
	store := newManifestTestStore(t)
	ctx := context.Background()
	for seq, part := range []struct{ data, writer string }{
		{"b0 ", "ns1/cell1/inst2"}, {"b1 ", "ns1/cell1/inst2"}, {"a2 ", "ns1/cell1/inst1"},
	} {
		opts := blob.ObjectOptions{ObjectClass: "log", ContentType: "text/plain; charset=utf-8",
			CreatedAt: runCreatedAtFromUUIDv7(runID), Writer: part.writer}
		if err := store.Append(ctx, blob.LogKey(runID), int64(seq), []byte(part.data), opts); err != nil {
			t.Fatalf("append part %d: %v", seq, err)
		}
	}
	appendIndexEntry(t, store, runID, LogIndexEntry{Seq: 0, Offset: 0, Len: 3, Writer: "ns1/cell1/inst2"})

	m, err := BuildLogManifest(ctx, store, runID, nil)
	if err != nil {
		t.Fatalf("build manifest: %v", err)
	}
	if m.ByteCount != 6 || m.ChunkCount != 2 {
		t.Fatalf("byteCount = %d chunkCount = %d, want 6 bytes in 2 chunks", m.ByteCount, m.ChunkCount)
	}
}

// TestBuildLogManifestSkipsAReservationAndServesTheReservingWriter
// asserts that a reservation line is no index entry, and that the parts
// of the reserving writer above it are served while the parts of the
// writer that lost the build are not.
func TestBuildLogManifestSkipsAReservationAndServesTheReservingWriter(t *testing.T) {
	runID := newTestRunID()
	store := newManifestTestStore(t)
	ctx := context.Background()
	for seq, part := range []struct{ data, writer string }{
		{"a0 ", "ns1/cell1/inst1"}, {"b1 ", "ns1/cell1/inst2"}, {"a2 ", "ns1/cell1/inst1"},
	} {
		opts := blob.ObjectOptions{ObjectClass: "log", ContentType: "text/plain; charset=utf-8",
			CreatedAt: runCreatedAtFromUUIDv7(runID), Writer: part.writer}
		if err := store.Append(ctx, blob.LogKey(runID), int64(seq), []byte(part.data), opts); err != nil {
			t.Fatalf("append part %d: %v", seq, err)
		}
	}
	appendIndexEntry(t, store, runID, LogIndexEntry{Seq: 0, Offset: 0, Len: 3, Writer: "ns1/cell1/inst1"})
	appendIndexEntry(t, store, runID, LogIndexEntry{Seq: 1, Writer: "ns1/cell1/inst2", Reserved: true})

	entries, maxSeq, _, err := readLogIndex(ctx, store, blob.LogIndexKey(runID))
	if err != nil {
		t.Fatalf("read index: %v", err)
	}
	if _, ok := entries[1]; ok || maxSeq != 0 {
		t.Fatalf("entries = %+v, maxSeq = %d, want the reservation skipped", entries, maxSeq)
	}
	m, err := BuildLogManifest(ctx, store, runID, nil)
	if err != nil {
		t.Fatalf("build manifest: %v", err)
	}
	if m.ByteCount != 6 || m.ChunkCount != 2 {
		t.Fatalf("byteCount = %d chunkCount = %d, want 6 bytes in 2 chunks", m.ByteCount, m.ChunkCount)
	}
}

// TestBuildLogManifestNoSummaryReportsIncomplete asserts a run with no
// LogSummary always reports incomplete with the reason no-summary, and
// still serves every stored chunk by counting an uncovered trailing byte
// range as one more chunk.
func TestBuildLogManifestNoSummaryReportsIncomplete(t *testing.T) {
	runID := newTestRunID()
	store := newManifestTestStore(t)

	appendLogPart(t, store, runID, 0, "abc")
	appendIndexEntry(t, store, runID, LogIndexEntry{Seq: 0, Offset: 0, Len: 3})
	appendLogPart(t, store, runID, 1, "def") // durable, no index entry, no summary either

	m, err := BuildLogManifest(context.Background(), store, runID, nil)
	if err != nil {
		t.Fatalf("build manifest: %v", err)
	}
	if !m.Incomplete || m.IncompleteReason != "no-summary" {
		t.Fatalf("incomplete=%v reason=%q, want true/no-summary", m.Incomplete, m.IncompleteReason)
	}
	if m.ChunkCount != 2 {
		t.Fatalf("chunkCount = %d, want 2 (the uncovered trailing range counted as one more chunk)", m.ChunkCount)
	}
	if len(m.MissingSeq) != 0 {
		t.Fatalf("missingSeq = %v, want none: every stored chunk is still served", m.MissingSeq)
	}
}

// TestBuildLogManifestFinalizedFromIndexOrSweep asserts finalized is true
// when the index holds the final entry, even with no summary, and true
// when the summary alone reports it (the sweep's backstop).
func TestBuildLogManifestFinalizedFromIndexOrSweep(t *testing.T) {
	t.Run("from the index final entry", func(t *testing.T) {
		runID := newTestRunID()
		store := newManifestTestStore(t)
		appendLogPart(t, store, runID, 0, "x")
		appendIndexEntry(t, store, runID, LogIndexEntry{Seq: 0, Offset: 0, Len: 1, Final: true})

		m, err := BuildLogManifest(context.Background(), store, runID, &StoredLogSummary{ChunkCount: 1})
		if err != nil {
			t.Fatalf("build manifest: %v", err)
		}
		if !m.Finalized {
			t.Error("expected finalized true from the index final entry")
		}
	})

	t.Run("from the sweep with no final entry", func(t *testing.T) {
		runID := newTestRunID()
		store := newManifestTestStore(t)
		appendLogPart(t, store, runID, 0, "x")
		appendIndexEntry(t, store, runID, LogIndexEntry{Seq: 0, Offset: 0, Len: 1})

		m, err := BuildLogManifest(context.Background(), store, runID, &StoredLogSummary{ChunkCount: 1, Finalized: true, Incomplete: true, IncompleteReason: "not-finalized"})
		if err != nil {
			t.Fatalf("build manifest: %v", err)
		}
		if !m.Finalized {
			t.Error("expected finalized true from the sweep's summary")
		}
	})
}
