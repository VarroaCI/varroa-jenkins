package api

import (
	"bytes"
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/varroaci/varroa-jenkins/internal/recordstore/blob"
)

// newRunLogTestStore opens a file-backed blob.Store rooted at a fresh
// temp directory, standing in for "a fake blob store" (task 5.1).
func newRunLogTestStore(t *testing.T) blob.Store {
	t.Helper()
	store, err := blob.Open(context.Background(), "file://"+t.TempDir(), nil)
	if err != nil {
		t.Fatalf("open blob store: %v", err)
	}
	return store
}

// putRunLogIndex writes entries as logindex/<run_id>, one ndjson line
// per entry in the given order — "a known index".
func putRunLogIndex(t *testing.T, store blob.Store, runID string, entries []runLogIndexEntry) {
	t.Helper()
	var buf bytes.Buffer
	for _, e := range entries {
		line, err := json.Marshal(e)
		if err != nil {
			t.Fatalf("marshal index entry: %v", err)
		}
		buf.Write(line)
		buf.WriteByte('\n')
	}
	opts := blob.ObjectOptions{ObjectClass: "log", ContentType: "application/x-ndjson", CreatedAt: time.Now()}
	if err := store.Put(context.Background(), blob.LogIndexKey(runID), &buf, opts); err != nil {
		t.Fatalf("put index: %v", err)
	}
}

func putRunLogConsole(t *testing.T, store blob.Store, runID string, data []byte) {
	t.Helper()
	opts := blob.ObjectOptions{ObjectClass: "log", ContentType: "text/plain; charset=utf-8", CreatedAt: time.Now()}
	if err := store.Put(context.Background(), blob.LogKey(runID), bytes.NewReader(data), opts); err != nil {
		t.Fatalf("put console: %v", err)
	}
}

// TestReadRunLogObject_StopsBeforeAnotherWritersPart proves the read
// bound. Parts 0 and 1 are indexed for one writer. Part 2 holds bytes of
// another writer that no entry names, as a lost cell's late write after
// a mesh takeover leaves. A reader must not serve them.
func TestReadRunLogObject_StopsBeforeAnotherWritersPart(t *testing.T) {
	store := newRunLogTestStore(t)
	runID := "run-foreign-part"
	ctx := context.Background()
	opts := blob.ObjectOptions{ObjectClass: "log", ContentType: "text/plain; charset=utf-8", CreatedAt: time.Now()}
	for seq, part := range []struct{ data, writer string }{
		{"b0\n", "ns/cell/inst2"}, {"b1\n", "ns/cell/inst2"}, {"a2\n", "ns/cell/inst1"},
	} {
		o := opts
		o.Writer = part.writer
		if err := store.Append(ctx, blob.LogKey(runID), int64(seq), []byte(part.data), o); err != nil {
			t.Fatalf("append part %d: %v", seq, err)
		}
	}
	putRunLogIndex(t, store, runID, []runLogIndexEntry{
		{Seq: 0, Offset: 0, Len: 3, Writer: "ns/cell/inst2"},
		{Seq: 1, Offset: 3, Len: 3, Writer: "ns/cell/inst2"},
	})

	got, err := readRunLogObject(ctx, store, runID)
	if err != nil {
		t.Fatalf("read console: %v", err)
	}
	if string(got) != "b0\nb1\n" {
		t.Fatalf("console = %q, want the indexed parts only", got)
	}
}

// TestReadRunLogObject_ServesTheReservingWriterPastAReservation proves
// the reservation rule in the BFF reader. Index slot 1 holds a moved
// build's reservation. The reader skips the line, serves the reserving
// writer's part 1, and stops at the old writer's part 2.
func TestReadRunLogObject_ServesTheReservingWriterPastAReservation(t *testing.T) {
	store := newRunLogTestStore(t)
	runID := "run-reserved-slot"
	ctx := context.Background()
	opts := blob.ObjectOptions{ObjectClass: "log", ContentType: "text/plain; charset=utf-8", CreatedAt: time.Now()}
	for seq, part := range []struct{ data, writer string }{
		{"a0\n", "ns/cell/inst1"}, {"b1\n", "ns/cell/inst2"}, {"a2\n", "ns/cell/inst1"},
	} {
		o := opts
		o.Writer = part.writer
		if err := store.Append(ctx, blob.LogKey(runID), int64(seq), []byte(part.data), o); err != nil {
			t.Fatalf("append part %d: %v", seq, err)
		}
	}
	for seq, e := range []runLogIndexEntry{
		{Seq: 0, Offset: 0, Len: 3, Writer: "ns/cell/inst1"},
		{Seq: 1, Writer: "ns/cell/inst2", Reserved: true},
	} {
		line, err := json.Marshal(e)
		if err != nil {
			t.Fatalf("marshal index entry: %v", err)
		}
		o := opts
		o.ContentType = "application/x-ndjson"
		o.Writer = e.Writer
		if err := store.Append(ctx, blob.LogIndexKey(runID), int64(seq), append(line, '\n'), o); err != nil {
			t.Fatalf("append index entry %d: %v", seq, err)
		}
	}

	entries, maxSeq, err := readRunLogIndex(ctx, store, blob.LogIndexKey(runID))
	if err != nil {
		t.Fatalf("read index: %v", err)
	}
	if _, ok := entries[1]; ok || maxSeq != 0 {
		t.Fatalf("entries = %+v, maxSeq = %d, want the reservation skipped", entries, maxSeq)
	}
	got, err := readRunLogObject(ctx, store, runID)
	if err != nil {
		t.Fatalf("read console: %v", err)
	}
	if string(got) != "a0\nb1\n" {
		t.Fatalf("console = %q, want the indexed part and the reserving writer's part", got)
	}
}

// --- 5.1: the history reader ---

// TestRunLogHistory_LineNumbersOffsetsStageGroups proves the reader
// numbers lines from one, attributes each line's offset and stage group
// from the index, and reports the manifest's chunk-level fields.
func TestRunLogHistory_LineNumbersOffsetsStageGroups(t *testing.T) {
	store := newRunLogTestStore(t)
	runID := "run-history-1"

	console := []byte("alpha\nbeta\ngamma\n")
	entries := []runLogIndexEntry{
		{Seq: 0, NodeID: "n1", StageID: "s1", TsMs: 1000, Offset: 0, Len: 6, Final: false}, // "alpha\n"
		{Seq: 1, NodeID: "n1", StageID: "s2", TsMs: 2000, Offset: 6, Len: 5, Final: false}, // "beta\n"
		{Seq: 2, NodeID: "n1", StageID: "s2", TsMs: 3000, Offset: 11, Len: 6, Final: true}, // "gamma\n"
	}
	putRunLogConsole(t, store, runID, console)
	putRunLogIndex(t, store, runID, entries)

	consoleData, err := readRunLogObject(context.Background(), store, runID)
	if err != nil {
		t.Fatalf("read console: %v", err)
	}
	idx, maxSeq, err := readRunLogIndex(context.Background(), store, blob.LogIndexKey(runID))
	if err != nil {
		t.Fatalf("read index: %v", err)
	}
	if maxSeq != 2 {
		t.Fatalf("maxSeq = %d, want 2", maxSeq)
	}

	lines := splitRunLogLines(consoleData, idx)
	if len(lines) != 3 {
		t.Fatalf("got %d lines, want 3: %+v", len(lines), lines)
	}
	want := []runLogLine{
		{N: 1, Off: 0, TsMs: 1000, StageID: "s1", NodeID: "n1", Text: "alpha"},
		{N: 2, Off: 6, TsMs: 2000, StageID: "s2", NodeID: "n1", Text: "beta"},
		{N: 3, Off: 11, TsMs: 3000, StageID: "s2", NodeID: "n1", Text: "gamma"},
	}
	for i, w := range want {
		if lines[i] != w {
			t.Fatalf("line %d = %+v, want %+v", i, lines[i], w)
		}
	}

	summary := runLogSummaryFields{ChunkCount: 3, Finalized: true}
	manifest := computeRunLogManifest(int64(len(consoleData)), idx, maxSeq, nil, &summary)
	if manifest.ChunkCount != 3 || manifest.ByteCount != int64(len(console)) || !manifest.Complete {
		t.Fatalf("manifest = %+v", manifest)
	}
	if len(manifest.MissingSeq) != 0 || manifest.TruncatedAt != nil {
		t.Fatalf("expected no gaps, got %+v", manifest)
	}

	stageEvent := buildRunLogStageEvent("s2", "Build", "SUCCESS", lines)
	if stageEvent.StartLine != 2 || stageEvent.StartOffset != 6 {
		t.Fatalf("stage event = %+v, want first s2 line (n=2, off=6)", stageEvent)
	}
}

// TestComputeRunLogManifest_ByteLessFinalChunkIsCovered proves the
// final chunk, which carries no bytes and sits at the object length, is
// not reported as a gap, while a non-empty chunk past the object length
// still is.
func TestComputeRunLogManifest_ByteLessFinalChunkIsCovered(t *testing.T) {
	entries := map[int64]runLogIndexEntry{
		0: {Seq: 0, Offset: 0, Len: 6},
		1: {Seq: 1, Offset: 6, Len: 5},
		2: {Seq: 2, Offset: 11, Len: 0, Final: true},
	}
	summary := runLogSummaryFields{ChunkCount: 3, Finalized: true}

	manifest := computeRunLogManifest(11, entries, 2, nil, &summary)
	if len(manifest.MissingSeq) != 0 || !manifest.Complete || manifest.TruncatedAt != nil {
		t.Fatalf("byte-less final chunk reported as a gap: %+v", manifest)
	}

	entries[2] = runLogIndexEntry{Seq: 2, Offset: 11, Len: 4, Final: true}
	manifest = computeRunLogManifest(11, entries, 2, nil, &summary)
	if len(manifest.MissingSeq) != 1 || manifest.MissingSeq[0] != 2 || manifest.Complete {
		t.Fatalf("unwritten final bytes not reported as a gap: %+v", manifest)
	}
}

// TestComputeRunLogManifest_StoredGatewayGapIsIncomplete proves that an
// index entry with gap true makes the log incomplete. A moved writer's
// lost lines leave no hole, and the summary can report the log complete.
// The index line is read from the store, so the wire name is checked too.
func TestComputeRunLogManifest_StoredGatewayGapIsIncomplete(t *testing.T) {
	store := newRunLogTestStore(t)
	runID := "run-stored-gateway-gap"
	opts := blob.ObjectOptions{ObjectClass: "log", ContentType: "text/plain; charset=utf-8", CreatedAt: time.Now()}
	for seq, data := range []string{"a0\n", "b1\n", ""} {
		if err := store.Append(context.Background(), blob.LogKey(runID), int64(seq), []byte(data), opts); err != nil {
			t.Fatalf("append part %d: %v", seq, err)
		}
	}
	indexOpts := blob.ObjectOptions{ObjectClass: "log", ContentType: "application/x-ndjson", CreatedAt: time.Now()}
	for seq, line := range []string{
		`{"seq":0,"offset":0,"len":3}`,
		`{"seq":1,"offset":3,"len":3,"gap":true}`,
		`{"seq":2,"offset":6,"len":0,"final":true,"gap":true}`,
	} {
		if err := store.Append(context.Background(), blob.LogIndexKey(runID), int64(seq), []byte(line+"\n"), indexOpts); err != nil {
			t.Fatalf("append index part %d: %v", seq, err)
		}
	}
	entries, maxSeq, err := readRunLogIndex(context.Background(), store, blob.LogIndexKey(runID))
	if err != nil {
		t.Fatalf("read index: %v", err)
	}
	summary := runLogSummaryFields{ChunkCount: 3, Finalized: true}

	manifest := computeRunLogManifest(6, entries, maxSeq, nil, &summary)
	if len(manifest.MissingSeq) != 0 || manifest.Complete {
		t.Fatalf("manifest = %+v, want no missing sequence and the log incomplete", manifest)
	}

	entries[1] = runLogIndexEntry{Seq: 1, Offset: 3, Len: 3}
	entries[2] = runLogIndexEntry{Seq: 2, Offset: 6, Len: 0, Final: true}
	if manifest := computeRunLogManifest(6, entries, maxSeq, nil, &summary); !manifest.Complete {
		t.Fatalf("manifest = %+v, want an index with no gap field complete", manifest)
	}
}

// TestComputeRunLogManifest_UnattributedPartsAreServed proves that each
// log part above the highest index entry is its own served sequence. A
// gateway crash inside its index flush leaves several such parts, and
// none of them is a gap.
func TestComputeRunLogManifest_UnattributedPartsAreServed(t *testing.T) {
	store := newRunLogTestStore(t)
	runID := "run-unattributed-parts"
	opts := blob.ObjectOptions{ObjectClass: "log", ContentType: "text/plain; charset=utf-8", CreatedAt: time.Now()}
	for seq, data := range []string{"a0\n", "a1\n", "a2\n", "a3\n"} {
		if err := store.Append(context.Background(), blob.LogKey(runID), int64(seq), []byte(data), opts); err != nil {
			t.Fatalf("append part %d: %v", seq, err)
		}
	}
	putRunLogIndex(t, store, runID, []runLogIndexEntry{{Seq: 0, Offset: 0, Len: 3}})

	consoleData, err := readRunLogObject(context.Background(), store, runID)
	if err != nil {
		t.Fatalf("read console: %v", err)
	}
	entries, maxSeq, err := readRunLogIndex(context.Background(), store, blob.LogIndexKey(runID))
	if err != nil {
		t.Fatalf("read index: %v", err)
	}
	unattributed, err := readRunLogUnattributed(context.Background(), store, runID, int64(len(consoleData)), entries, maxSeq)
	if err != nil {
		t.Fatalf("read unattributed parts: %v", err)
	}
	if len(unattributed) != 3 || !unattributed[1] || !unattributed[2] || !unattributed[3] {
		t.Fatalf("unattributed = %v, want 1, 2, and 3", unattributed)
	}

	summary := runLogSummaryFields{ChunkCount: 4}
	manifest := computeRunLogManifest(int64(len(consoleData)), entries, maxSeq, unattributed, &summary)
	if len(manifest.MissingSeq) != 0 || !manifest.Complete {
		t.Fatalf("manifest = %+v, want every part served and the log complete", manifest)
	}
	manifest = computeRunLogManifest(int64(len(consoleData)), entries, maxSeq, unattributed, nil)
	if manifest.ChunkCount != 4 || len(manifest.MissingSeq) != 0 {
		t.Fatalf("manifest with no summary = %+v, want 4 chunks and none missing", manifest)
	}
}

// TestRunLogHistory_RecoveryFormUnattributed proves every line inside a
// recovery-form chunk carries no stage or node attribution and joins no
// stage group.
func TestRunLogHistory_RecoveryFormUnattributed(t *testing.T) {
	console := []byte("normal\nrecovered one\nrecovered two\n")
	entries := map[int64]runLogIndexEntry{
		0: {Seq: 0, NodeID: "n1", StageID: "s1", TsMs: 500, Offset: 0, Len: 7},
		1: {Seq: 1, Offset: 7, Len: int64(len("recovered one\nrecovered two\n")), Recovered: true},
	}

	lines := splitRunLogLines(console, entries)
	if len(lines) != 3 {
		t.Fatalf("got %d lines, want 3: %+v", len(lines), lines)
	}
	if lines[0].StageID != "s1" || lines[0].NodeID != "n1" {
		t.Fatalf("first (attributed) line lost its attribution: %+v", lines[0])
	}
	for _, ln := range lines[1:] {
		if ln.StageID != "" || ln.NodeID != "" {
			t.Fatalf("line inside a recovery-form chunk carries attribution: %+v", ln)
		}
	}
}

// --- 5.3: firstErrorLine ---

func TestComputeFirstErrorLine(t *testing.T) {
	cases := []struct {
		name  string
		lines []runLogLine
		want  int64
	}{
		{"no match", []runLogLine{{N: 1, Text: "all good"}, {N: 2, Text: "still fine"}}, 0},
		{"match on second line", []runLogLine{{N: 1, Text: "starting build"}, {N: 2, Text: "Build FAILED with exit code 1"}, {N: 3, Text: "done"}}, 2},
		{"case-insensitive", []runLogLine{{N: 1, Text: "an ERROR occurred"}}, 1},
		{"failure line beats an earlier word match", []runLogLine{
			{N: 1, Text: "   ✓ snapshot > floor failure deletes captured tiles, world unmodified  3662ms"},
			{N: 2, Text: "ok  \texample.com/app/cmd/agent\t2.121s"},
			{N: 3, Text: "--- FAIL: TestStatusInvalidLogsOncePerGeneration (0.02s)"},
			{N: 4, Text: "ERROR: script returned exit code 2"},
		}, 3},
		{"first failure line wins", []runLogLine{
			{N: 1, Text: "ERROR: Checkout failed"},
			{N: 2, Text: "hudson.plugins.git.GitException: Command \"git checkout -f 06a8c951\" returned status code 128:"},
		}, 1},
		{"no failure line keeps the word match", []runLogLine{
			{N: 1, Text: "agent-1 seems to be removed or offline ; will wait for 5 min 0 sec for it to come back online"},
			{N: 2, Text: "Body of block-scoped step failed"},
			{N: 3, Text: "Timeout waiting for agent to come back"},
		}, 2},
		{"exception head with no word match", []runLogLine{
			{N: 1, Text: "[Pipeline] End of Pipeline"},
			{N: 2, Text: "java.lang.NullPointerException: Cannot invoke method copyArtifact() on null object"},
		}, 2},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := computeFirstErrorLine(tc.lines); got != tc.want {
				t.Fatalf("computeFirstErrorLine() = %d, want %d", got, tc.want)
			}
		})
	}
}

func TestIsFailureLine(t *testing.T) {
	cases := []struct {
		name string
		line string
		want bool
	}{
		{"jenkins step failure", "ERROR: script returned exit code 1", true},
		{"error step", "[Pipeline] error", true},
		{"failed parallel branch", "Failed in branch Bravo", true},
		{"go test failure", "--- FAIL: TestStatusInvalidLogsOncePerGeneration (0.02s)", true},
		{"indented go subtest failure", "    --- FAIL: TestCoderAgent/glm-5.1 (10.86s)", true},
		{"go package failure", "FAIL\texample.com/app/internal/agent\t4.388s", true},
		{"bare FAIL line", "FAIL", true},
		{"go setup failure", "FAIL\t./... [setup failed]", true},
		{"coloured vitest file failure", "\x1b[41m\x1b[1m FAIL \x1b[22m\x1b[49m src/components/Modal.test.tsx\x1b[2m > \x1b[22mModal\x1b[2m > \x1b[22mshows a null schema default as no default, not the word null", true},
		{"gradle test failed", "SessionPolicyTest > does not promote a foreign notification action intent FAILED", true},
		{"gradle task failed", "> Task :app:lintDebug FAILED", true},
		{"gradle task failed with carriage return", "> Task :app:lintDebug FAILED\r", true},
		{"gradle build failed", "FAILURE: Build failed with an exception.", true},
		{"java exception head", "java.lang.NullPointerException: Cannot invoke method copyArtifact() on null object", true},
		{"groovy compile exception head", "org.codehaus.groovy.control.MultipleCompilationErrorsException: startup failed:", true},
		{"remoting exception head", "hudson.remoting.ProxyException: java.nio.file.AccessDeniedException: /home/jenkins/agent/workspace/app/release/SHA256SUMS", true},
		{"java eof exception head", "java.io.EOFException: Bytes to skip: 3092 actual: 16", true},
		{"android lint error", "app/src/main/AndroidManifest.xml:30: Error: Avoid hardcoding the debug mode; leaving it out allows debug and release builds to automatically assign one [HardcodedDebugMode]", true},
		{"go compiler error", "internal/history/file.go:9:2: could not import example.com/app/internal/db", true},
		{"go toolchain error", "/go/pkg/mod/golang.org/x/tools@v0.19.0/internal/tokeninternal/tokeninternal.go:64:9: invalid array length -delta * delta (constant -256 of type int64)", true},
		{"revive lint error", "internal/console/console_test.go:857:5: redefines-builtin-id: redefinition of the built-in function min (revive)", true},
		{"python traceback", "Traceback (most recent call last):", true},
		{"uv error", "error: Failed to create virtual environment", true},
		{"git error", "error: Could not access 'HEAD~1'", true},
		{"kaniko error", "error building image: error building stage: failed to get filesystem from image: local error: tls: bad record MAC", true},
		{"vcs error", "error obtaining VCS status: exit status 128", true},
		{"npm error", "npm error code 1", true},
		{"logrus error", `level=error msg="Timeout exceeded: try increasing it by passing --timeout option"`, true},

		{"passing test name with failure word", "   \x1b[33m\x1b[2m✓\x1b[22m\x1b[39m snapshot\x1b[2m > \x1b[22mfloor failure deletes captured tiles, world unmodified \x1b[33m 4777\x1b[2mms\x1b[22m\x1b[39m", false},
		{"passing test name with limits failure", "   ✓ primitive and extent limits > an oversized box is a limits failure, not a worker kill  623ms", false},
		{"coverage warning", "[Coverage] [-ERROR-] Errors while resolving source files on agent:", false},
		{"non-fatal java version notice", "Java meta versions unavailable: Error: java version metadata unavailable", false},
		{"gradle task description", " - Task provenance in reports and failure messages", false},
		{"branch query", "Querying the current revision of branch scratch-ci-failure-checks...", false},
		{"autoconf check", "-- Check size of off64_t - failed", false},
		{"apt package list", "  dbus-daemon                libgpg-error-l10n    libtheoradec1", false},
		{"git usage listing", "    --ws-error-highlight <kind>", false},
		{"golangci warning", "[WARNING] Failed to build parent project for org.example:app:hpi:1.0-SNAPSHOT", false},
		{"jsdom not implemented", "Error: Not implemented: HTMLCanvasElement.prototype.getContext (without installing the canvas npm package)", false},
		{"recovered panic log line", `2026/12/02 14:15:30 ERROR Recovered from panic in detached event turn session_id=sess-1 panic="simulated detached turn crash"`, false},
		{"git dubious ownership", "fatal: detected dubious ownership in repository at '/home/jenkins/agent/workspace/app'", false},
		{"usage text with exception", "To add an exception for this directory, call:", false},
		{"testify diff line", "                - \t\"resend an already-applied edit. On failure, use any current cont\",", false},
		{"skipped stage", `Stage "Plan" skipped due to earlier failure(s)`, false},
		{"block-scoped step failure", "Body of block-scoped step failed", false},
		{"jenkins error action id", "org.jenkinsci.plugins.workflow.actions.ErrorAction$ErrorId: 52305ba4-81f2-4b13-90fa-3fbeb3f1fecc", false},
		{"indented stack frame", "    java.lang.IllegalStateException at SessionPolicyTest.kt:110", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := isFailureLine(tc.line); got != tc.want {
				t.Fatalf("isFailureLine(%q) = %v, want %v", tc.line, got, tc.want)
			}
		})
	}
}

// --- 5.4: from/fromLine resume ---

func TestResumeLineIndex(t *testing.T) {
	lines := []runLogLine{
		{N: 1, Off: 0},
		{N: 2, Off: 8192},
		{N: 3, Off: 8200},
	}
	cases := []struct {
		name string
		from int64
		want int
	}{
		{"cold load starts at zero", 0, 0},
		{"exact line boundary resumes at that line", 8192, 1},
		{"mid-line offset resumes at the next line", 8195, 2},
		{"past the end resumes at nothing", 100000, 3},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := resumeLineIndex(lines, tc.from); got != tc.want {
				t.Fatalf("resumeLineIndex(%d) = %d, want %d", tc.from, got, tc.want)
			}
		})
	}
}

// TestSplitRunLogLines_NotePayloadOnlyForNodelessChunks proves that a
// line keeps its flow-node note only when its chunk names no node and
// is not a recovery entry.
func TestSplitRunLogLines_NotePayloadOnlyForNodelessChunks(t *testing.T) {
	plain := testNewNodeNoteLine("17", "18", "18", "[Pipeline] { (boom)")
	nodeLine := testNewNodeNoteLine("17", "19", "19", "[Pipeline] { (node)")
	recovery := testNewNodeNoteLine("17", "20", "20", "[Pipeline] { (rec)")

	var console []byte
	entries := map[int64]runLogIndexEntry{}
	for i, ln := range []runLogLine{plain, nodeLine, recovery} {
		raw := append(testNoteRawBytes(ln), '\n')
		e := runLogIndexEntry{Seq: int64(i), Offset: int64(len(console)), Len: int64(len(raw))}
		switch i {
		case 1:
			e.NodeID = "n1"
		case 2:
			e.Recovered = true
		}
		entries[e.Seq] = e
		console = append(console, raw...)
	}

	lines := splitRunLogLines(console, entries)
	if len(lines) != 3 {
		t.Fatalf("got %d lines, want 3", len(lines))
	}
	if lines[0].notePayload != plain.notePayload {
		t.Errorf("nodeless line payload = %q, want %q", lines[0].notePayload, plain.notePayload)
	}
	if lines[1].notePayload != "" {
		t.Errorf("node-attributed line payload = %q, want empty", lines[1].notePayload)
	}
	if lines[2].notePayload != "" {
		t.Errorf("recovery line payload = %q, want empty", lines[2].notePayload)
	}
}
