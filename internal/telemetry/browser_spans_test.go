package telemetry

import (
	"context"
	"encoding/hex"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	coltrace "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	tracepb "go.opentelemetry.io/proto/otlp/trace/v1"
	"google.golang.org/grpc"
	"google.golang.org/protobuf/encoding/prototext"
)

// browserBatch is a batch in the JSON form of the OpenTelemetry web exporter.
// Each text SECRET is a credential that no span may carry.
const browserBatch = `{"resourceSpans":[{
  "resource":{"attributes":[{"key":"service.name","value":{"stringValue":"SECRET-other-service"}}],"droppedAttributesCount":0},
  "scopeSpans":[{"scope":{"name":"@opentelemetry/instrumentation-fetch","version":"0.221.0"},"spans":[
    {"traceId":"5b8efff798038103d269b633813fc60c","spanId":"eee19b7ec3c1b174","parentSpanId":"eee19b7ec3c1b173",
     "name":"GET","kind":3,"startTimeUnixNano":"1544712660000000000","endTimeUnixNano":"1544712661000000000",
     "traceState":"SECRET=1","flags":257,"droppedEventsCount":0,
     "status":{"code":2,"message":"SECRET"},
     "attributes":[
       {"key":"url.full","value":{"stringValue":"https://u:SECRET@varroa.example.com/api/v1/runs/r1/events?ticket=SECRET&x=1#SECRET"}},
       {"key":"http.response.status_code","value":{"intValue":401}},
       {"key":"user_agent.original","value":{"stringValue":"Mozilla/5.0 (X11; Linux x86_64)"}},
       {"key":"http.request.header.authorization","value":{"stringValue":"Bearer SECRET"}}],
     "events":[{"timeUnixNano":"1544712660500000000","name":"fetchStart","attributes":[{"key":"k","value":{"stringValue":"SECRET"}}]}],
     "links":[{"traceId":"5b8efff798038103d269b633813fc60c","spanId":"eee19b7ec3c1b174","attributes":[{"key":"k","value":{"stringValue":"SECRET"}}]}]},
    {"traceId":"5b8efff798038103d269b633813fc60c","spanId":"eee19b7ec3c1b175","name":"resourceFetch",
     "attributes":[{"key":"url.full","value":{"stringValue":"https://varroa.example.com/badges/blue/SECRET/app.svg"}}]},
    {"traceId":"5b8efff798038103d269b633813fc60c","spanId":"eee19b7ec3c1b176","name":"frontend.routeChange",
     "attributes":[{"key":"route.from","value":{"stringValue":"/hibernation/SECRET/clusters/core"}},{"key":"route.to","value":{"stringValue":"/pipelines/blue"}}]},
    {"traceId":"5b8efff7","spanId":"eee19b7ec3c1b177","name":"SECRET-short-trace-id"}
  ]}]}]}`

func postBatch(h http.Handler, method, body string) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(method, "/api/v1/otel/v1/traces", strings.NewReader(body)))
	return rec
}

// batchCollector is an OTLP collector that gives each trace request to a test.
type batchCollector struct {
	coltrace.UnimplementedTraceServiceServer
	got chan *coltrace.ExportTraceServiceRequest
}

func (c batchCollector) Export(_ context.Context, req *coltrace.ExportTraceServiceRequest) (*coltrace.ExportTraceServiceResponse, error) {
	c.got <- req
	return &coltrace.ExportTraceServiceResponse{}, nil
}

// TestBrowserSpansReachTheCollector checks the complete path of a batch, and
// that no credential of a span reaches the collector.
func TestBrowserSpansReachTheCollector(t *testing.T) {
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := grpc.NewServer()
	got := make(chan *coltrace.ExportTraceServiceRequest, 1)
	coltrace.RegisterTraceServiceServer(srv, batchCollector{got: got})
	go func() { _ = srv.Serve(lis) }()
	t.Cleanup(srv.Stop)

	t.Setenv("VARROA_SERVICE_NAME", "varroa-bff")
	t.Setenv("VARROA_TELEMETRY_DISABLED", "false")
	t.Setenv("VARROA_BROWSER_TRACES_ENABLED", "true")
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", lis.Addr().String())
	t.Setenv("OTEL_RESOURCE_ATTRIBUTES", "cluster.name=core")
	h, err := StartBrowserSpans(t.Context(), slog.New(slog.DiscardHandler))
	if err != nil || h == nil {
		t.Fatalf("StartBrowserSpans = %v, %v, want a handler", h, err)
	}
	if rec := postBatch(h, http.MethodPost, browserBatch); rec.Code != http.StatusOK || rec.Body.String() != "{}" {
		t.Fatalf("POST = %d %q, want 200 {}", rec.Code, rec.Body)
	}

	var req *coltrace.ExportTraceServiceRequest
	select {
	case req = <-got:
	case <-time.After(10 * time.Second):
		t.Fatal("the collector received no batch")
	}
	if text := prototext.Format(req); strings.Contains(text, "SECRET") {
		t.Errorf("a credential reached the collector:\n%s", text)
	}

	rs := req.GetResourceSpans()[0]
	res := map[string]string{}
	for _, kv := range rs.GetResource().GetAttributes() {
		res[kv.GetKey()] = kv.GetValue().GetStringValue()
	}
	if res["service.name"] != "varroa-frontend" || res["cluster.name"] != "core" {
		t.Errorf("resource = %v, want service.name varroa-frontend and cluster.name core", res)
	}
	spans := rs.GetScopeSpans()[0].GetSpans()
	if len(spans) != 3 {
		t.Fatalf("the collector received %d spans, want 3", len(spans))
	}
	s := spans[0]
	if hex.EncodeToString(s.GetTraceId()) != "5b8efff798038103d269b633813fc60c" || hex.EncodeToString(s.GetSpanId()) != "eee19b7ec3c1b174" ||
		hex.EncodeToString(s.GetParentSpanId()) != "eee19b7ec3c1b173" {
		t.Errorf("ids = %x %x %x", s.GetTraceId(), s.GetSpanId(), s.GetParentSpanId())
	}
	if s.GetName() != "GET" || s.GetKind() != tracepb.Span_SPAN_KIND_CLIENT || s.GetStatus().GetCode() != tracepb.Status_STATUS_CODE_ERROR ||
		s.GetEndTimeUnixNano()-s.GetStartTimeUnixNano() != 1e9 || s.GetEvents()[0].GetName() != "fetchStart" {
		t.Errorf("span = %v", s)
	}
	attrs := map[string]any{}
	for _, span := range spans {
		for _, kv := range span.GetAttributes() {
			key := span.GetName() + " " + kv.GetKey()
			attrs[key] = kv.GetValue().GetStringValue()
			if kv.GetKey() == "http.response.status_code" {
				attrs[key] = kv.GetValue().GetIntValue()
			}
		}
	}
	want := map[string]any{
		"GET url.full":                    "https://varroa.example.com/api/v1/runs/r1/events",
		"GET http.response.status_code":   int64(401),
		"GET user_agent.original":         "Mozilla/5.0 (X11; Linux x86_64)",
		"resourceFetch url.full":          "https://varroa.example.com/badges/blue/***/app.svg",
		"frontend.routeChange route.from": "/hibernation/***/clusters/core",
		"frontend.routeChange route.to":   "/pipelines/blue",
	}
	if len(attrs) != len(want) {
		t.Errorf("attributes = %v, want %v", attrs, want)
	}
	for k, v := range want {
		if attrs[k] != v {
			t.Errorf("attribute %q = %v, want %v", k, attrs[k], v)
		}
	}
}

// TestBrowserSpansNeedACollector checks that no handler exists while no
// collector takes the spans, so the BFF serves no route that drops them.
func TestBrowserSpansNeedACollector(t *testing.T) {
	for _, tc := range []struct{ name, disabled, browser, endpoint string }{
		{name: "telemetry off", disabled: "true", browser: "true", endpoint: "127.0.0.1:4317"},
		{name: "browser traces off", disabled: "false", browser: "false", endpoint: "127.0.0.1:4317"},
		{name: "no endpoint", disabled: "false", browser: "true", endpoint: ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("VARROA_TELEMETRY_DISABLED", tc.disabled)
			t.Setenv("VARROA_BROWSER_TRACES_ENABLED", tc.browser)
			t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", tc.endpoint)
			if h, err := StartBrowserSpans(t.Context(), slog.New(slog.DiscardHandler)); h != nil || err != nil {
				t.Errorf("StartBrowserSpans = %v, %v, want nil, nil", h, err)
			}
		})
	}
}

// TestBrowserSpansRefusals checks each request that puts no batch in the
// queue. A collector that does not answer never holds a request.
func TestBrowserSpansRefusals(t *testing.T) {
	uploads := make(chan struct{})
	h := newBrowserSpans(func(ctx context.Context, _ []*tracepb.ResourceSpans) error {
		uploads <- struct{}{}
		<-ctx.Done()
		return errors.New("no answer")
	}, slog.New(slog.DiscardHandler))

	for name, tc := range map[string]struct {
		method, body string
		want         int
	}{
		"a read":              {method: http.MethodGet, want: http.StatusMethodNotAllowed},
		"a body over 1 MiB":   {method: http.MethodPost, body: strings.Repeat(" ", browserBatchBytes+1), want: http.StatusRequestEntityTooLarge},
		"no JSON":             {method: http.MethodPost, body: "spans", want: http.StatusBadRequest},
		"a batch of no spans": {method: http.MethodPost, body: `{"resourceSpans":[]}`, want: http.StatusBadRequest},
	} {
		if rec := postBatch(h, tc.method, tc.body); rec.Code != tc.want {
			t.Errorf("%s: status %d, want %d", name, rec.Code, tc.want)
		}
	}

	go h.run(t.Context())
	if rec := postBatch(h, http.MethodPost, browserBatch); rec.Code != http.StatusOK {
		t.Fatalf("the first batch: status %d, want 200", rec.Code)
	}
	<-uploads // The exporter now waits for the collector.
	for i := range browserQueueBatches {
		if rec := postBatch(h, http.MethodPost, browserBatch); rec.Code != http.StatusOK {
			t.Fatalf("queued batch %d: status %d, want 200", i, rec.Code)
		}
	}
	if rec := postBatch(h, http.MethodPost, browserBatch); rec.Code != http.StatusServiceUnavailable {
		t.Errorf("a full queue: status %d, want 503", rec.Code)
	}
}
