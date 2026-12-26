package recordstore

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf16"

	"github.com/google/uuid"
	"github.com/nats-io/nats.go"
	"go.opentelemetry.io/otel/metric/noop"

	"github.com/varroaci/varroa-jenkins/internal/bus"
	"github.com/varroaci/varroa-jenkins/internal/mite"
	"github.com/varroaci/varroa-jenkins/internal/mite/proto/mitev1"
	"github.com/varroaci/varroa-jenkins/internal/recordstore/blob"
)

// The two values of each recorded build. NoStoredValueTest of the plugin
// has the same two texts. They are generated stubs.
const (
	guardToken = "stub-guard-token <&>\"' \u00fc 5f1c0a7e93"
	guardKey   = "stub guard first line 77d0\nstub guard second line e2b9\n"

	// guardRunID is the run identifier of the first recorded build. The other
	// one has the same time.
	guardRunID = "01990000-0000-7000-8000-00000000000a"
)

// encryptedSecret matches the encrypted form of Jenkins. The bytes are a
// version, two lengths, the initial vector, and the data.
var encryptedSecret = regexp.MustCompile(`\{[A-Za-z0-9+/]{40,}={0,2}\}`)

// valueForms returns each form of one value that a consumer of the plugin
// can write: the forms of the run state search, Base64, and JSON.
func valueForms(value string) [][]byte {
	text := strings.TrimSpace(value)
	utf16be := make([]byte, 0, 2*len(text))
	modified := make([]byte, 0, len(text))
	for _, unit := range utf16.Encode([]rune(text)) {
		utf16be = binary.BigEndian.AppendUint16(utf16be, unit)
		switch {
		case unit >= 1 && unit <= 0x7f:
			modified = append(modified, byte(unit))
		case unit <= 0x7ff:
			modified = append(modified, 0xc0|byte(unit>>6), 0x80|byte(unit&0x3f))
		default:
			modified = append(modified, 0xe0|byte(unit>>12), 0x80|byte(unit>>6&0x3f), 0x80|byte(unit&0x3f))
		}
	}
	xml := strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;", `"`, "&quot;", "'", "&apos;", "\r", "&#xd;").Replace(text)
	quoted, _ := json.Marshal(text)
	var plain bytes.Buffer
	encoder := json.NewEncoder(&plain)
	encoder.SetEscapeHTML(false)
	_ = encoder.Encode(text)
	return [][]byte{
		[]byte(text), modified, utf16be, []byte(xml),
		bytes.Trim(quoted, `"`), bytes.Trim(bytes.TrimSpace(plain.Bytes()), `"`),
		[]byte(base64.RawStdEncoding.EncodeToString([]byte(text))),
		[]byte(base64.RawStdEncoding.EncodeToString([]byte(value))),
	}
}

func guardForms() [][]byte {
	values := append([]string{guardToken, guardKey}, strings.Split(strings.TrimSpace(guardKey), "\n")...)
	forms := make([][][]byte, 0, len(values))
	for _, value := range values {
		forms = append(forms, valueForms(value))
	}
	return slices.Concat(forms...)
}

// findValue names what data holds: a form of a value, or an encrypted
// secret that is long enough to be a value. It looks into gzip data.
func findValue(data []byte, forms [][]byte) string {
	for _, form := range forms {
		if bytes.Contains(data, form) {
			return "a value"
		}
	}
	for _, match := range encryptedSecret.FindAll(data, -1) {
		raw, err := base64.StdEncoding.DecodeString(string(match[1 : len(match)-1]))
		// An empty text has one block of data. Each value has more blocks.
		if err == nil && len(raw) > 9 && raw[0] == 1 && binary.BigEndian.Uint32(raw[1:5]) == 16 &&
			binary.BigEndian.Uint32(raw[5:9]) > 16 {
			return "an encrypted secret"
		}
	}
	for rest := data; ; {
		at := bytes.Index(rest, []byte{0x1f, 0x8b, 0x08})
		if at < 0 {
			return ""
		}
		rest = rest[at:]
		if reader, err := gzip.NewReader(bytes.NewReader(rest)); err == nil {
			plain, _ := io.ReadAll(reader)
			if hit := findValue(plain, forms); len(plain) > 0 && hit != "" {
				return hit + " in gzip data"
			}
		}
		rest = rest[3:]
	}
}

// storeHits searches each row of each table of the schema. The table of
// the blobs is one of them.
func storeHits(t *testing.T, db *sql.DB, forms [][]byte) (hits []string, cells int) {
	t.Helper()
	rows, err := db.Query(`
		SELECT c.table_name, c.column_name, c.data_type FROM information_schema.columns c
		JOIN information_schema.tables t USING (table_schema, table_name)
		WHERE c.table_schema = 'varroa' AND t.table_type = 'BASE TABLE'`)
	if err != nil {
		t.Fatalf("list the columns: %v", err)
	}
	type column struct{ table, name, kind string }
	var columns []column
	for rows.Next() {
		var c column
		if err := rows.Scan(&c.table, &c.name, &c.kind); err != nil {
			t.Fatalf("scan a column: %v", err)
		}
		columns = append(columns, c)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("list the columns: %v", err)
	}
	for _, c := range columns {
		cast := "::text"
		if c.kind == "bytea" {
			cast = ""
		}
		values, err := db.Query(fmt.Sprintf(`SELECT %q%s FROM varroa.%q WHERE %q IS NOT NULL`, c.name, cast, c.table, c.name)) //nolint:gosec // the names come from the catalog of the test database
		if err != nil {
			t.Fatalf("read %s.%s: %v", c.table, c.name, err)
		}
		for values.Next() {
			var data []byte
			if err := values.Scan(&data); err != nil {
				t.Fatalf("scan %s.%s: %v", c.table, c.name, err)
			}
			cells++
			if hit := findValue(data, forms); hit != "" {
				hits = append(hits, c.table+"."+c.name+" holds "+hit)
			}
		}
		if err := values.Err(); err != nil {
			t.Fatalf("read %s.%s: %v", c.table, c.name, err)
		}
	}
	return hits, cells
}

// guardStore is the gateway, the bus, and the recorder of the guard test.
type guardStore struct {
	db      *sql.DB
	handler *mite.BusHandler
	token   int64

	mu       sync.Mutex
	messages []*nats.Msg
	answers  []*mitev1.OperatorMessage
}

func newGuardStore(t *testing.T) *guardStore {
	t.Helper()
	pool, db := setupLedgerPool(t)
	// The run identifier of the recorded build fixes the month of its rows.
	sec, nsec := uuid.MustParse(guardRunID).Time().UnixTime()
	if err := EnsurePartitions(context.Background(), pool, time.Unix(sec, nsec).UTC(), 0); err != nil {
		t.Fatalf("make the partitions of the run: %v", err)
	}
	server := startDuplicateTestServer(t)
	if err := server.EnableJetStream(nil); err != nil {
		t.Fatalf("enable JetStream: %v", err)
	}
	conn, err := bus.Connect(server.ClientURL())
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(conn.Close)
	s := &guardStore{db: db}

	// Each message of the bus is searched too, because a stream keeps it.
	tap, err := nats.Connect(server.ClientURL())
	if err != nil {
		t.Fatalf("connect the tap: %v", err)
	}
	t.Cleanup(tap.Close)
	if _, err := tap.Subscribe(">", func(m *nats.Msg) {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.messages = append(s.messages, m)
	}); err != nil {
		t.Fatalf("subscribe the tap: %v", err)
	}

	mp := noop.NewMeterProvider()
	claimMetrics, err := NewClaimMetrics(mp)
	if err != nil {
		t.Fatalf("claim metrics: %v", err)
	}
	if _, err := RegisterClaimResponder(conn, NewLedger(pool, nil), claimMetrics, nil); err != nil {
		t.Fatalf("register the claim responder: %v", err)
	}
	if _, err := RegisterOwnerResponder(conn, pool, nil); err != nil {
		t.Fatalf("register the owner responder: %v", err)
	}
	if err := EnsureBuildsStream(conn, 1); err != nil {
		t.Fatalf("ensure the stream: %v", err)
	}
	if err := EnsureIngestConsumer(conn, bus.BuildsStreamName); err != nil {
		t.Fatalf("ensure the consumer: %v", err)
	}
	ingestMetrics, err := NewIngestMetrics(mp, conn, bus.BuildsStreamName, RecorderConsumerName)
	if err != nil {
		t.Fatalf("ingest metrics: %v", err)
	}
	store := blob.NewPGBlobStore(pool)
	ingester := NewIngester(pool, conn, nil)
	ingester.SetStateDeleter(store)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = RunIngestConsumer(ctx, conn, ingester, ingestMetrics, 24*time.Hour, nil)
	}()
	t.Cleanup(func() { cancel(); <-done })

	s.handler, err = mite.NewBusHandler(mp, testCluster, conn, nil, nil, nil)
	if err != nil {
		t.Fatalf("new handler: %v", err)
	}
	t.Cleanup(s.handler.Close)
	s.handler.SetRecordStoreEnabled(true)
	s.handler.SetLogStore(store, 0, time.Second, 0)
	s.token = s.handler.OnConnect("cell-a", testNamespace, "test", time.Now().Add(time.Hour), func(m *mitev1.OperatorMessage) error {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.answers = append(s.answers, m)
		return nil
	})
	return s
}

// answered counts the answers of the gateway that match.
func (s *guardStore) answered(match func(*mitev1.OperatorMessage) bool) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for _, m := range s.answers {
		if match(m) {
			n++
		}
	}
	return n
}

func waitFor(t *testing.T, what string, done func() bool) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for !done() {
		if time.Now().After(deadline) {
			t.Fatalf("no %s after 30 s", what)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func (r recordedRequest) header(t *testing.T, name string) string {
	t.Helper()
	for key, value := range r.Headers {
		if strings.EqualFold(key, name) {
			text, err := url.QueryUnescape(value)
			if err != nil {
				t.Fatalf("header %s: %v", name, err)
			}
			return text
		}
	}
	return ""
}

func (r recordedRequest) number(t *testing.T, name string) int64 {
	t.Helper()
	text := r.header(t, name)
	if text == "" {
		return 0
	}
	n, err := strconv.ParseInt(text, 10, 64)
	if err != nil {
		t.Fatalf("header %s: %v", name, err)
	}
	return n
}

// send gives one request to the gateway, as the mite does, and waits for
// its answer. The test of the mite covers the headers.
func (s *guardStore) send(t *testing.T, r recordedRequest) {
	t.Helper()
	const cell, instance = "cell-a", "pod-a"
	switch r.Route {
	case "/v1/claim":
		var claim mitev1.ClaimRequest
		if err := json.Unmarshal(r.Body, &claim); err != nil {
			t.Fatalf("decode a claim: %v", err)
		}
		claim.RequestId, claim.CellInstance = "claim-1", instance
		var answer *mitev1.ClaimResponse
		var mu sync.Mutex
		s.handler.OnClaimRequest(cell, testNamespace, s.token, &claim, func(m *mitev1.OperatorMessage) error {
			mu.Lock()
			defer mu.Unlock()
			answer = m.GetClaimResponse()
			return nil
		})
		waitFor(t, "answer to the claim", func() bool {
			mu.Lock()
			defer mu.Unlock()
			return answer != nil
		})
		if answer.Decision != DecisionGranted || answer.RunId != claim.RunId {
			t.Fatalf("claim answer = %+v, want a grant of the recorded run", answer)
		}
	case "/v1/events":
		var events []*mitev1.BuildEvent
		if err := json.Unmarshal(r.Body, &events); err != nil {
			t.Fatalf("decode the events: %v", err)
		}
		for _, event := range events {
			if err := s.handler.OnStreamBuildEvent(cell, testNamespace, instance, s.token, event); err != nil {
				t.Fatalf("event %s: %v", event.Phase, err)
			}
			if event.Phase == "HEARTBEAT" {
				continue
			}
			waitFor(t, "ack of the event "+event.Phase, func() bool {
				return s.answered(func(m *mitev1.OperatorMessage) bool {
					ack := m.GetEventAck()
					return ack != nil && ack.EventSeq == event.Seq && ack.Status == "STORED"
				}) > 0
			})
		}
	case "/v1/log":
		s.handler.OnLogChunk(cell, testNamespace, &mitev1.LogChunk{
			RunId: r.header(t, "X-Varroa-Run-Id"), JobPath: r.header(t, "X-Varroa-Job-Path"),
			BuildNumber: r.number(t, "X-Varroa-Build-Number"), Seq: r.number(t, "X-Varroa-Seq"),
			NodeId: r.header(t, "X-Varroa-Node-Id"), StageId: r.header(t, "X-Varroa-Stage-Id"),
			FirstLineUnixMs: r.number(t, "X-Varroa-First-Line-Unix-Ms"),
			DroppedBytes:    r.number(t, "X-Varroa-Dropped-Bytes"),
			Final:           r.header(t, "X-Varroa-Final") == "true", CellInstance: instance, Data: r.Body,
		})
	case "/v1/run-state":
		isAck := func(m *mitev1.OperatorMessage) bool { return m.GetRunStateAck() != nil }
		before := s.answered(isAck)
		s.handler.OnStreamRunStateChunk(cell, testNamespace, instance, &mitev1.RunStateChunk{
			RunId: r.header(t, "X-Varroa-Run-Id"), JobPath: r.header(t, "X-Varroa-Job-Path"),
			BuildNumber: r.number(t, "X-Varroa-Build-Number"), PusherEpoch: r.number(t, "X-Varroa-Pusher-Epoch"),
			Relpath: r.header(t, "X-Varroa-Relpath"), StateGen: r.number(t, "X-Varroa-State-Gen"),
			Seq: r.number(t, "X-Varroa-Seq"), Total: r.number(t, "X-Varroa-Total"),
			RawSize: r.number(t, "X-Varroa-Raw-Size"), ObjectSize: r.number(t, "X-Varroa-Object-Size"),
			RestartSource: r.header(t, "X-Varroa-Restart-Source") == "1",
			CopyFiles:     r.number(t, "X-Varroa-Copy-Files"), CopyBytes: r.number(t, "X-Varroa-Copy-Bytes"),
			CellInstance: instance, GzipContent: r.Body,
		})
		waitFor(t, "ack of a run state chunk", func() bool { return s.answered(isAck) > before })
	case "/v1/secrets/read", "/v1/secrets/declarations":
		// The request goes to the mite alone. The plugin test searches it.
	default:
		t.Fatalf("the recorded build has the route %s, and this test does not send it", r.Route)
	}
}

func (s *guardStore) hits(t *testing.T) []string {
	t.Helper()
	forms := guardForms()
	hits, cells := storeHits(t, s.db, forms)
	if cells == 0 {
		t.Fatal("the store is empty")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.messages) == 0 {
		t.Fatal("the bus had no message")
	}
	for _, m := range s.messages {
		if hit := findValue(m.Data, forms); hit != "" {
			hits = append(hits, "a message on "+m.Subject+" holds "+hit)
		}
	}
	return hits
}

func (s *guardStore) count(t *testing.T, query string) int {
	t.Helper()
	var n int
	if err := s.db.QueryRow(query).Scan(&n); err != nil {
		t.Fatalf("count: %v", err)
	}
	return n
}

// replay sends the requests in their order. It answers what the store
// holds of the values before the end of the run and after it, because the
// end deletes the stored state.
func (s *guardStore) replay(t *testing.T, requests []recordedRequest) []string {
	t.Helper()
	var hits []string
	ended := false
	for _, r := range requests {
		if !ended && r.Route == "/v1/events" && bytes.Contains(r.Body, []byte(`"phase":"COMPLETED"`)) {
			ended = true
			waitFor(t, "stored program", func() bool {
				return s.count(t, `SELECT count(*) FROM varroa.log_chunks WHERE object_key LIKE 'runstate/%program.dat%'`) > 0
			})
			hits = s.hits(t)
		}
		s.send(t, r)
	}
	if !ended {
		t.Fatal("the recorded build has no end")
	}
	waitFor(t, "end of the run", func() bool {
		return s.count(t, `SELECT count(*) FROM varroa.runs WHERE status = 'COMPLETED'`) == 1
	})
	waitFor(t, "stored log", func() bool {
		return s.count(t, `SELECT count(*) FROM varroa.log_chunks WHERE object_key LIKE 'logs/%'`) > 0
	})
	return append(hits, s.hits(t)...)
}

// TestNoSecretValueInTheStore sends each request of two real builds of the
// plugin through the gateway, the bus, and the ingest, and searches the
// store and the bus for the values of the build.
func TestNoSecretValueInTheStore(t *testing.T) {
	t.Parallel()

	head, requests := readRecordedBuild(t)
	sum := sha256.Sum256([]byte(guardToken + "\x00" + guardKey))
	if head.Values != hex.EncodeToString(sum[:]) {
		t.Fatal("the recorded build used other values than this test")
	}
	for _, build := range []string{recordedStepBuild, recordedCredentialsBuild} {
		t.Run(build, func(t *testing.T) {
			t.Parallel()
			if hits := newGuardStore(t).replay(t, requestsOf(t, requests, build)); len(hits) > 0 {
				t.Fatalf("the store holds a value:\n%s", strings.Join(hits, "\n"))
			}
		})
	}
}

// TestPlantedValueIsFound proves that the guard finds a copy in a file of
// the stored state and in the log.
func TestPlantedValueIsFound(t *testing.T) {
	t.Parallel()

	gzipped := func(text string) []byte {
		var out bytes.Buffer
		w := gzip.NewWriter(&out)
		_, _ = w.Write([]byte(text))
		_ = w.Close()
		return out.Bytes()
	}
	plants := map[string]func(*testing.T, *recordedRequest) bool{
		"state": func(t *testing.T, r *recordedRequest) bool {
			if r.Route != "/v1/run-state" || !strings.HasSuffix(r.header(t, "X-Varroa-Relpath"), "program.dat") {
				return false
			}
			size := strconv.Itoa(len(guardToken))
			r.Headers = map[string]string{
				"X-Varroa-Raw-Size": size, "X-Varroa-Object-Size": size, "X-Varroa-Total": "1", "X-Varroa-Seq": "0",
				"X-Varroa-Run-Id": r.header(t, "X-Varroa-Run-Id"), "X-Varroa-Job-Path": r.header(t, "X-Varroa-Job-Path"),
				"X-Varroa-Relpath":      r.header(t, "X-Varroa-Relpath"),
				"X-Varroa-Build-Number": r.header(t, "X-Varroa-Build-Number"),
				"X-Varroa-Pusher-Epoch": r.header(t, "X-Varroa-Pusher-Epoch"),
				"X-Varroa-State-Gen":    r.header(t, "X-Varroa-State-Gen"),
			}
			r.Body = gzipped(guardToken)
			return true
		},
		"log": func(_ *testing.T, r *recordedRequest) bool {
			if r.Route != "/v1/log" {
				return false
			}
			r.Body = append(slices.Clone(r.Body), "stub guard second line e2b9\n"...)
			return true
		},
	}
	for name, plant := range plants {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			_, requests := readRecordedBuild(t)
			requests = requestsOf(t, requests, recordedStepBuild)
			planted := false
			for i := range requests {
				planted = plant(t, &requests[i]) || planted
			}
			if !planted {
				t.Fatal("the recorded build has no such request")
			}
			if hits := newGuardStore(t).replay(t, requests); len(hits) == 0 {
				t.Fatal("the guard did not find the planted value")
			}
		})
	}
}

// TestFindValueFindsEachForm covers the forms that the recorded build does
// not have.
func TestFindValueFindsEachForm(t *testing.T) {
	t.Parallel()

	forms := guardForms()
	for i, form := range forms {
		if findValue(append([]byte("x"), form...), forms) == "" {
			t.Errorf("form %d is not found", i)
		}
	}
	secret := func(blocks int) []byte {
		raw := append([]byte{1, 0, 0, 0, 16, 0, 0, 0, byte(16 * blocks)}, make([]byte, 16+16*blocks)...)
		return []byte("<token>{" + base64.StdEncoding.EncodeToString(raw) + "}</token>")
	}
	if findValue(secret(3), forms) == "" {
		t.Error("an encrypted value is not found")
	}
	if hit := findValue(secret(1), forms); hit != "" {
		t.Errorf("an encrypted empty text is %s", hit)
	}
	if hit := findValue([]byte("stub-guard"), forms); hit != "" {
		t.Errorf("a cut copy is %s", hit)
	}
}
