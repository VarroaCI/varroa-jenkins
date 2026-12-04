package controller

import (
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"

	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/bus"
	"github.com/varroaci/varroa-jenkins/internal/crdstore"
)

// logsCRUD returns a CommandCRUD whose store holds one Controller ns/ctrl with a
// fixed UID, and whose client serves the log body of fake.
func logsCRUD(t *testing.T, fake *fakeCRUDClient) (*CommandCRUD, *v1alpha1.Controller) {
	t.Helper()
	cr := &v1alpha1.Controller{ObjectMeta: metav1.ObjectMeta{
		Name: "ctrl", Namespace: "ns", UID: types.UID("0123456789abcdef"),
	}}
	store := crdstore.NewFake()
	crdstore.MustSeed(store, cr)
	return &CommandCRUD{Client: fake, Store: store, Logger: slog.Default()}, cr
}

// callLogs sends req to HandleLogs and decodes the reply.
func callLogs(t *testing.T, crud *CommandCRUD, req bus.ControllersLogsRequest) bus.ControllersLogsResponse {
	t.Helper()
	data, _ := json.Marshal(req)
	var resp bus.ControllersLogsResponse
	if err := json.Unmarshal(crud.HandleLogs(data), &resp); err != nil {
		t.Fatalf("decode reply: %v", err)
	}
	return resp
}

func TestHandleLogs_ReadsTheControllerPodContainer(t *testing.T) {
	fake := newFakeCRUDClient()
	fake.logBody = "2026-12-04T05:00:00.000000000Z boot line\n"
	crud, cr := logsCRUD(t, fake)

	resp := callLogs(t, crud, bus.ControllersLogsRequest{Namespace: "ns", Name: "ctrl", Container: "jenkins", Tail: 50})
	if resp.Code != "" || resp.Error != "" {
		t.Fatalf("reply error %q (%s)", resp.Error, resp.Code)
	}
	if string(resp.Log) != fake.logBody {
		t.Errorf("log = %q, want %q", resp.Log, fake.logBody)
	}
	if len(fake.logPods) != 1 || fake.logPods[0] != PodName(cr, 0) {
		t.Fatalf("pods = %v, want [%s]", fake.logPods, PodName(cr, 0))
	}
	opts := fake.logOpts[0]
	if opts.Container != "jenkins" || opts.TailLines == nil || *opts.TailLines != 50 {
		t.Errorf("container or tail = %q %v, want jenkins 50", opts.Container, opts.TailLines)
	}
	if !opts.Timestamps || opts.LimitBytes == nil || *opts.LimitBytes != bus.ControllerLogReadBytes {
		t.Errorf("timestamps or limit = %v %v, want true %d", opts.Timestamps, opts.LimitBytes, bus.ControllerLogReadBytes)
	}
	if opts.Previous || opts.SinceTime != nil {
		t.Errorf("previous or since set on a plain read: %+v", opts)
	}
}

func TestHandleLogs_PassesPreviousAndSinceTime(t *testing.T) {
	fake := newFakeCRUDClient()
	crud, _ := logsCRUD(t, fake)

	callLogs(t, crud, bus.ControllersLogsRequest{Namespace: "ns", Name: "ctrl", Container: "jenkins", Tail: 20, Previous: true})
	if got := fake.logOpts[0]; !got.Previous {
		t.Errorf("previous request sent Previous = false")
	}

	since := "2026-12-04T05:00:00Z"
	callLogs(t, crud, bus.ControllersLogsRequest{Namespace: "ns", Name: "ctrl", Container: "mite", Tail: 20, SinceTime: since})
	want, _ := time.Parse(time.RFC3339Nano, since)
	got := fake.logOpts[1]
	if got.SinceTime == nil || !got.SinceTime.Time.Equal(want) {
		t.Errorf("since = %v, want %v", got.SinceTime, want)
	}
}

func TestHandleLogs_RefusesABadRequest(t *testing.T) {
	cases := map[string]string{
		"bad json":            "{",
		"empty name":          `{"namespace":"ns","container":"jenkins","tail":5}`,
		"init container":      `{"namespace":"ns","name":"ctrl","container":"init","tail":5}`,
		"tail zero":           `{"namespace":"ns","name":"ctrl","container":"jenkins","tail":0}`,
		"tail too large":      `{"namespace":"ns","name":"ctrl","container":"jenkins","tail":501}`,
		"previous with mite":  `{"namespace":"ns","name":"ctrl","container":"mite","tail":5,"previous":true}`,
		"previous with since": `{"namespace":"ns","name":"ctrl","container":"jenkins","tail":5,"previous":true,"sinceTime":"2026-12-04T05:00:00Z"}`,
		"bad since":           `{"namespace":"ns","name":"ctrl","container":"jenkins","tail":5,"sinceTime":"yesterday"}`,
	}
	for name, body := range cases {
		t.Run(name, func(t *testing.T) {
			fake := newFakeCRUDClient()
			crud, _ := logsCRUD(t, fake)
			var resp bus.ControllersLogsResponse
			if err := json.Unmarshal(crud.HandleLogs([]byte(body)), &resp); err != nil {
				t.Fatalf("decode reply: %v", err)
			}
			if resp.Code != bus.CodeInvalid {
				t.Errorf("code = %q, want %q (error %q)", resp.Code, bus.CodeInvalid, resp.Error)
			}
			if len(fake.logPods) != 0 {
				t.Errorf("StreamPodLogs called %d times on a refused request", len(fake.logPods))
			}
		})
	}
}

func TestHandleLogs_MissingControllerIsNotFound(t *testing.T) {
	fake := newFakeCRUDClient()
	crud, _ := logsCRUD(t, fake)
	resp := callLogs(t, crud, bus.ControllersLogsRequest{Namespace: "ns", Name: "absent", Container: "jenkins", Tail: 5})
	if resp.Code != bus.CodeNotFound {
		t.Errorf("code = %q, want %q", resp.Code, bus.CodeNotFound)
	}
	if len(fake.logPods) != 0 {
		t.Errorf("StreamPodLogs called for a missing controller")
	}
}

func TestHandleLogs_NoPreviousInstanceIsEmpty(t *testing.T) {
	fake := newFakeCRUDClient()
	fake.logErr = errors.New(`previous terminated container "jenkins" in pod "x" not found`)
	crud, _ := logsCRUD(t, fake)
	resp := callLogs(t, crud, bus.ControllersLogsRequest{Namespace: "ns", Name: "ctrl", Container: "jenkins", Tail: 5, Previous: true})
	if resp.Code != "" || resp.Error != "" || len(resp.Log) != 0 {
		t.Errorf("reply = %+v, want an empty log with no error", resp)
	}
}

func TestHandleLogs_ReadErrorCarriesTheCode(t *testing.T) {
	fake := newFakeCRUDClient()
	fake.logErr = k8serrors.NewNotFound(schema.GroupResource{Resource: "pods"}, "x")
	crud, _ := logsCRUD(t, fake)
	// A missing pod is an empty log: a hibernated controller has no pod.
	resp := callLogs(t, crud, bus.ControllersLogsRequest{Namespace: "ns", Name: "ctrl", Container: "jenkins", Tail: 5})
	if resp.Code != "" || resp.Error != "" || len(resp.Log) != 0 {
		t.Errorf("missing pod reply = %+v, want an empty log with no error", resp)
	}

	fake.logErr = errors.New("connection reset")
	resp = callLogs(t, crud, bus.ControllersLogsRequest{Namespace: "ns", Name: "ctrl", Container: "jenkins", Tail: 5})
	if resp.Code != bus.CodeInternal {
		t.Errorf("other read code = %q, want %q", resp.Code, bus.CodeInternal)
	}
}

func TestHandleLogs_KeepsTheNewestWholeLines(t *testing.T) {
	// Each line is 100 bytes: a 31-byte kubelet timestamp, 68 x, and a newline.
	const line = "2026-12-04T05:00:00.000000000Z " + "xxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxx" + "\n"
	var body strings.Builder
	for body.Len() < 900<<10 {
		body.WriteString(line)
	}
	fake := newFakeCRUDClient()
	fake.logBody = body.String()
	crud, _ := logsCRUD(t, fake)

	resp := callLogs(t, crud, bus.ControllersLogsRequest{Namespace: "ns", Name: "ctrl", Container: "jenkins", Tail: 500})
	if len(resp.Log) > bus.ControllerLogReplyBytes {
		t.Fatalf("log = %d bytes, want at most %d", len(resp.Log), bus.ControllerLogReplyBytes)
	}
	if !strings.HasSuffix(fake.logBody, string(resp.Log)) {
		t.Fatalf("reply is not a suffix of the body")
	}
	if before := fake.logBody[len(fake.logBody)-len(resp.Log)-1]; before != '\n' {
		t.Errorf("reply does not start at a line start: byte before it is %q", before)
	}
	data, _ := json.Marshal(bus.ControllersLogsResponse{Log: resp.Log})
	if len(data) > bus.ListPageBudget {
		t.Errorf("reply = %d bytes, want at most ListPageBudget %d", len(data), bus.ListPageBudget)
	}
}

func TestNewestLogLines(t *testing.T) {
	cases := []struct {
		name string
		data string
		max  int
		full bool
		want string
	}{
		{"small data unchanged", "a\nb\n", 100, false, "a\nb\n"},
		{"over max keeps the newest whole lines", "aaaa\nbbbb\ncccc\n", 10, false, "cccc\n"},
		{"full drops the cut last line", "aaaa\nbbbb\ncc", 100, true, "aaaa\nbbbb\n"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := string(newestLogLines([]byte(tc.data), tc.max, tc.full)); got != tc.want {
				t.Errorf("newestLogLines = %q, want %q", got, tc.want)
			}
		})
	}
}

// A line longer than the limit keeps its start, so its kubelet timestamp stays,
// and its end is clipped with the marker.
func TestNewestLogLines_ClipsAnOversizedLineAtTheEnd(t *testing.T) {
	const ts = "2026-12-04T05:00:00.000000000Z "
	data := []byte(ts + strings.Repeat("x", 300))
	const limit = 80
	got := newestLogLines(data, limit, false)
	if len(got) > limit {
		t.Fatalf("len = %d, want at most %d", len(got), limit)
	}
	if !strings.HasPrefix(string(got), ts) {
		t.Errorf("clipped line %q lost its timestamp", got)
	}
	if !strings.HasSuffix(string(got), controllerLogClipMarker) {
		t.Errorf("clipped line %q has no marker", got)
	}
}

// A single line larger than the reply cap is returned the same way on two
// polls, so the BFF can drop the repeat by its timestamp.
func TestHandleLogs_OversizedLineIsClippedOnEveryPoll(t *testing.T) {
	const ts = "2026-12-04T05:00:00.000000000Z "
	body := ts + strings.Repeat("y", bus.ControllerLogReadBytes)
	fake := newFakeCRUDClient()
	fake.logBody = body
	crud, _ := logsCRUD(t, fake)
	req := bus.ControllersLogsRequest{Namespace: "ns", Name: "ctrl", Container: "jenkins", Tail: 500, SinceTime: "2026-12-04T05:00:00Z"}
	first := callLogs(t, crud, req)
	second := callLogs(t, crud, req)
	if len(first.Log) > bus.ControllerLogReplyBytes {
		t.Fatalf("reply = %d bytes, want at most %d", len(first.Log), bus.ControllerLogReplyBytes)
	}
	if !strings.HasPrefix(string(first.Log), ts) {
		t.Errorf("reply lost the timestamp prefix")
	}
	if string(first.Log) != string(second.Log) {
		t.Errorf("second poll differs from the first")
	}
}
