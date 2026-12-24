package telemetry

import (
	"context"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"regexp"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracegrpc"
	coltrace "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	commonpb "go.opentelemetry.io/proto/otlp/common/v1"
	resourcepb "go.opentelemetry.io/proto/otlp/resource/v1"
	tracepb "go.opentelemetry.io/proto/otlp/trace/v1"
	"google.golang.org/protobuf/encoding/protojson"
)

const (
	// browserBatchBytes is the largest request body. The exporter of the
	// dashboard sends at most 512 spans in one batch.
	browserBatchBytes = 1 << 20
	// browserQueueBatches bounds the memory of the batches that wait.
	browserQueueBatches  = 16
	browserExportTimeout = 10 * time.Second
	browserServiceName   = "varroa-frontend"
)

// browserAttributes names each span attribute that goes to the collector. The
// value is true when the attribute holds a URL or a path, which cleanURL then
// changes. A new key needs a check that its value holds no credential.
var browserAttributes = map[string]bool{
	"url.full":                  true,
	"route.from":                true,
	"route.to":                  true,
	"http.request.method":       false,
	"http.response.status_code": false,
	"error.type":                false,
	"server.address":            false,
	"server.port":               false,
	"user_agent.original":       false,
}

// doorToken matches the token of a door path, which is a credential. It also
// matches the runner name of an API path.
var doorToken = regexp.MustCompile(`/((?:hibernation|runners)/|badges/[^/]*/)[^/]+`)

// BrowserSpans takes the span batches of the dashboard, as OTLP over HTTP with
// a JSON body, and sends them to the collector.
type BrowserSpans struct {
	upload   func(context.Context, []*tracepb.ResourceSpans) error
	queue    chan []*tracepb.ResourceSpans
	resource *resourcepb.Resource
	logger   *slog.Logger
}

// StartBrowserSpans returns the handler of the browser spans, and sends its
// batches until ctx ends. It returns nil when browser traces are off or no
// collector is set. The caller then serves no route for them.
func StartBrowserSpans(ctx context.Context, logger *slog.Logger) (*BrowserSpans, error) {
	if Disabled() || !BrowserTracesEnabled() || OTLPEndpoint() == "" {
		return nil, nil
	}
	client := otlptracegrpc.NewClient(otlptracegrpc.WithEndpoint(OTLPEndpoint()), otlptracegrpc.WithInsecure())
	if err := client.Start(ctx); err != nil {
		return nil, err
	}
	b := newBrowserSpans(client.UploadTraces, logger)
	go b.run(ctx)
	return b, nil
}

func newBrowserSpans(upload func(context.Context, []*tracepb.ResourceSpans) error, logger *slog.Logger) *BrowserSpans {
	return &BrowserSpans{
		upload:   upload,
		queue:    make(chan []*tracepb.ResourceSpans, browserQueueBatches),
		resource: browserResource(),
		logger:   logger,
	}
}

// browserResource is the resource of the BFF with the service name of the
// dashboard. The resource that a browser sends is never read.
func browserResource() *resourcepb.Resource {
	res := &resourcepb.Resource{Attributes: []*commonpb.KeyValue{stringAttribute("service.name", browserServiceName)}}
	for _, kv := range ResourceAttributes() {
		if kv.Key != attribute.Key("service.name") {
			res.Attributes = append(res.Attributes, stringAttribute(string(kv.Key), kv.Value.AsString()))
		}
	}
	return res
}

func stringAttribute(key, value string) *commonpb.KeyValue {
	return &commonpb.KeyValue{Key: key, Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_StringValue{StringValue: value}}}
}

// ServeHTTP reads one batch and puts it in the queue. It never waits for the
// collector. A full queue answers 503, and the exporter of the dashboard sends
// the batch again for 10 seconds. The answer has no Retry-After header, because
// the exporter drops the batch when that wait passes the 10 seconds.
func (b *BrowserSpans) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, browserBatchBytes))
	if err != nil {
		status := http.StatusBadRequest
		if tooLarge := (*http.MaxBytesError)(nil); errors.As(err, &tooLarge) {
			status = http.StatusRequestEntityTooLarge
		}
		w.WriteHeader(status)
		return
	}
	var batch coltrace.ExportTraceServiceRequest
	if err := (protojson.UnmarshalOptions{DiscardUnknown: true}).Unmarshal(body, &batch); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	spans := b.clean(&batch)
	if spans == nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	select {
	case b.queue <- spans:
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, "{}")
	default:
		w.WriteHeader(http.StatusServiceUnavailable)
	}
}

func (b *BrowserSpans) run(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case spans := <-b.queue:
			uploadCtx, cancel := context.WithTimeout(ctx, browserExportTimeout)
			if err := b.upload(uploadCtx, spans); err != nil {
				b.logger.Warn("browser span export failed", "error", err)
			}
			cancel()
		}
	}
}

// clean copies the known fields of each span. A field that is not copied, such
// as a link, a status message, or an event attribute, never reaches the
// collector. It returns nil when the batch holds no valid span.
func (b *BrowserSpans) clean(batch *coltrace.ExportTraceServiceRequest) []*tracepb.ResourceSpans {
	out := &tracepb.ResourceSpans{Resource: b.resource}
	for _, rs := range batch.GetResourceSpans() {
		for _, ss := range rs.GetScopeSpans() {
			scope := &tracepb.ScopeSpans{Scope: &commonpb.InstrumentationScope{Name: ss.GetScope().GetName(), Version: ss.GetScope().GetVersion()}}
			for _, s := range ss.GetSpans() {
				if span := cleanSpan(s); span != nil {
					scope.Spans = append(scope.Spans, span)
				}
			}
			if len(scope.Spans) > 0 {
				out.ScopeSpans = append(out.ScopeSpans, scope)
			}
		}
	}
	if len(out.ScopeSpans) == 0 {
		return nil
	}
	return []*tracepb.ResourceSpans{out}
}

func cleanSpan(s *tracepb.Span) *tracepb.Span {
	traceID, spanID, parentID := jsonID(s.GetTraceId()), jsonID(s.GetSpanId()), jsonID(s.GetParentSpanId())
	if len(traceID) != 16 || len(spanID) != 8 || (len(parentID) != 0 && len(parentID) != 8) {
		return nil
	}
	out := &tracepb.Span{
		TraceId:           traceID,
		SpanId:            spanID,
		ParentSpanId:      parentID,
		Name:              s.GetName(),
		Kind:              s.GetKind(),
		StartTimeUnixNano: s.GetStartTimeUnixNano(),
		EndTimeUnixNano:   s.GetEndTimeUnixNano(),
		Status:            &tracepb.Status{Code: s.GetStatus().GetCode()},
	}
	for _, e := range s.GetEvents() {
		out.Events = append(out.Events, &tracepb.Span_Event{Name: e.GetName(), TimeUnixNano: e.GetTimeUnixNano()})
	}
	for _, kv := range s.GetAttributes() {
		isURL, known := browserAttributes[kv.GetKey()]
		if !known {
			continue
		}
		switch v := kv.GetValue().GetValue().(type) {
		case *commonpb.AnyValue_IntValue:
			out.Attributes = append(out.Attributes, kv)
		case *commonpb.AnyValue_StringValue:
			text := v.StringValue
			if isURL {
				text = cleanURL(text)
			}
			out.Attributes = append(out.Attributes, stringAttribute(kv.GetKey(), text))
		}
	}
	return out
}

// jsonID gives the bytes of a trace or span id. OTLP writes an id in JSON as
// hexadecimal text, and protojson reads each bytes field as base64. The base64
// text of the wrong bytes is the hexadecimal text again.
func jsonID(b []byte) []byte {
	id, err := hex.DecodeString(base64.StdEncoding.EncodeToString(b))
	if err != nil {
		return nil
	}
	return id
}

// cleanURL removes the user, the query, and the fragment of a URL or a path,
// and masks a door token. A stream ticket, an OAuth code, and a return address
// are in the query. Text that is not a URL gives an empty string.
func cleanURL(s string) string {
	u, err := url.Parse(s)
	if err != nil {
		return ""
	}
	u.User, u.RawQuery, u.ForceQuery, u.Fragment, u.RawFragment = nil, "", false, "", ""
	return doorToken.ReplaceAllString(u.String(), "/${1}***")
}
