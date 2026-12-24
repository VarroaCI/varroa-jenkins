package telemetry

import (
	"context"
	"go/ast"
	"go/token"
	"log/slog"
	"net"
	"testing"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/metric"
	collogs "go.opentelemetry.io/proto/otlp/collector/logs/v1"
	colmetrics "go.opentelemetry.io/proto/otlp/collector/metrics/v1"
	coltrace "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	"google.golang.org/grpc"
	"google.golang.org/protobuf/proto"

	// The operator, gateway, BFF, and mite binaries link the mite protocol
	// package. The import gives this binary the same gRPC codecs.
	_ "github.com/varroaci/varroa-jenkins/internal/mite/proto/mitev1"
)

// collectorCodec decodes protobuf without the codec registry. The collector of
// this test and the exporters share one registry, so a codec that replaces
// protobuf there would read its own output and hide the fault.
type collectorCodec struct{}

func (collectorCodec) Name() string                  { return "proto" }
func (collectorCodec) Marshal(v any) ([]byte, error) { return proto.Marshal(v.(proto.Message)) }
func (collectorCodec) Unmarshal(data []byte, v any) error {
	return proto.Unmarshal(data, v.(proto.Message))
}

// The three services of an OTLP collector. Each one records the name or the
// text of every item that it receives.
type (
	traceCollector struct {
		coltrace.UnimplementedTraceServiceServer
		got chan string
	}
	metricCollector struct {
		colmetrics.UnimplementedMetricsServiceServer
		got chan string
	}
	logCollector struct {
		collogs.UnimplementedLogsServiceServer
		got chan string
	}
)

func (c traceCollector) Export(_ context.Context, req *coltrace.ExportTraceServiceRequest) (*coltrace.ExportTraceServiceResponse, error) {
	for _, r := range req.GetResourceSpans() {
		for _, s := range r.GetScopeSpans() {
			for _, span := range s.GetSpans() {
				c.got <- span.GetName()
			}
		}
	}
	return &coltrace.ExportTraceServiceResponse{}, nil
}

func (c metricCollector) Export(_ context.Context, req *colmetrics.ExportMetricsServiceRequest) (*colmetrics.ExportMetricsServiceResponse, error) {
	for _, r := range req.GetResourceMetrics() {
		for _, s := range r.GetScopeMetrics() {
			for _, m := range s.GetMetrics() {
				c.got <- m.GetName()
			}
		}
	}
	return &colmetrics.ExportMetricsServiceResponse{}, nil
}

func (c logCollector) Export(_ context.Context, req *collogs.ExportLogsServiceRequest) (*collogs.ExportLogsServiceResponse, error) {
	for _, r := range req.GetResourceLogs() {
		for _, s := range r.GetScopeLogs() {
			for _, l := range s.GetLogRecords() {
				c.got <- l.GetBody().GetStringValue()
			}
		}
	}
	return &collogs.ExportLogsServiceResponse{}, nil
}

// TestOTLPExportReachesACollector checks that a collector that reads only
// protobuf receives a span, a metric, and a log record from a process that
// links the mite protocol package.
func TestOTLPExportReachesACollector(t *testing.T) {
	spans, metrics, logs := make(chan string, 16), make(chan string, 16), make(chan string, 16)
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := grpc.NewServer(grpc.ForceServerCodec(collectorCodec{}))
	coltrace.RegisterTraceServiceServer(srv, traceCollector{got: spans})
	colmetrics.RegisterMetricsServiceServer(srv, metricCollector{got: metrics})
	collogs.RegisterLogsServiceServer(srv, logCollector{got: logs})
	go func() { _ = srv.Serve(lis) }()
	t.Cleanup(srv.Stop)

	// The mite serves no /metrics, so its metrics take the OTLP path.
	t.Setenv("VARROA_SERVICE_NAME", "varroa-mite")
	t.Setenv("VARROA_TELEMETRY_DISABLED", "false")
	t.Setenv("OTEL_TRACES_ENABLED", "true")
	t.Setenv("OTEL_METRICS_ENABLED", "true")
	t.Setenv("OTEL_LOGS_ENABLED", "true")
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", lis.Addr().String())

	previous := otel.GetTracerProvider()
	t.Cleanup(func() {
		otel.SetTracerProvider(previous)
		logProvider = nil
	})
	var meters metric.MeterProvider
	shutdown := initTelemetry(context.Background(), func(mp metric.MeterProvider) { meters = mp })

	_, span := otel.Tracer("test").Start(context.Background(), "probe-span")
	span.End()
	counter, err := meters.Meter("test").Int64Counter("probe.counter")
	if err != nil {
		t.Fatal(err)
	}
	counter.Add(context.Background(), 1)
	LogHandler(slog.New(slog.DiscardHandler)).Info("probe-log")

	// The shutdown exports every item that waits, and returns after the export.
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := shutdown(ctx); err != nil {
		t.Errorf("telemetry shutdown: %v", err)
	}

	for _, tc := range []struct {
		signal, want string
		got          chan string
	}{
		{signal: "trace", want: "probe-span", got: spans},
		{signal: "metric", want: "probe.counter", got: metrics},
		{signal: "log", want: "probe-log", got: logs},
	} {
		select {
		case got := <-tc.got:
			if got != tc.want {
				t.Errorf("the collector received the %s %q, want %q", tc.signal, got, tc.want)
			}
		default:
			t.Errorf("the collector received no %s", tc.signal)
		}
	}
}

// TestNoPackageRegistersAGRPCCodec fails when a Go file registers a gRPC codec.
// A registration applies to each gRPC client and server of the process, so it
// can replace the protobuf codec that the OTLP exporters use. A client takes
// its codec from grpc.ForceCodec, and a server from grpc.ForceServerCodec.
func TestNoPackageRegistersAGRPCCodec(t *testing.T) {
	t.Parallel()

	walkModuleGoFiles(t, func(_ string, fset *token.FileSet, file *ast.File) {
		for _, pos := range packageCalls(file, "google.golang.org/grpc/encoding", "RegisterCodec", "RegisterCodecV2") {
			t.Errorf("%s registers a gRPC codec for the complete process: force the codec on the connection", fset.Position(pos))
		}
	})
}
