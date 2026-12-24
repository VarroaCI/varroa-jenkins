package telemetry

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"time"

	promclient "github.com/prometheus/client_golang/prometheus"
	"go.opentelemetry.io/contrib/bridges/otelslog"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/exporters/otlp/otlplog/otlploggrpc"
	"go.opentelemetry.io/otel/exporters/otlp/otlpmetric/otlpmetricgrpc"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracegrpc"
	"go.opentelemetry.io/otel/exporters/prometheus"
	"go.opentelemetry.io/otel/metric"
	sdklog "go.opentelemetry.io/otel/sdk/log"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"

	"github.com/varroaci/varroa-jenkins/internal/logging"
)

var logProvider *sdklog.LoggerProvider

// InitTelemetry initializes OpenTelemetry tracing, metrics, and logging providers.
// It returns a shutdown function that should be deferred.
func InitTelemetry(ctx context.Context) func(context.Context) error {
	return initTelemetry(ctx, func(mp metric.MeterProvider) { otel.SetMeterProvider(mp) })
}

// initTelemetry is InitTelemetry with the step that installs the meter
// provider as a parameter. A test passes a setter that records the provider,
// so the test never replaces the global provider.
func initTelemetry(ctx context.Context, setMeterProvider func(metric.MeterProvider)) func(context.Context) error {
	if Disabled() {
		return func(context.Context) error { return nil }
	}

	res, err := resource.New(ctx, resource.WithAttributes(ResourceAttributes()...))
	if err != nil {
		return func(context.Context) error { return nil }
	}

	var (
		tp *sdktrace.TracerProvider
		mp *sdkmetric.MeterProvider
		lp *sdklog.LoggerProvider
	)

	endpoint := OTLPEndpoint()

	if TracesEnabled() && endpoint != "" {
		exp, err := otlptracegrpc.New(ctx, otlptracegrpc.WithEndpoint(endpoint), otlptracegrpc.WithInsecure())
		if err == nil {
			tp = sdktrace.NewTracerProvider(
				sdktrace.WithBatcher(exp,
					sdktrace.WithMaxExportBatchSize(512),
					sdktrace.WithBatchTimeout(5*time.Second),
					sdktrace.WithMaxQueueSize(2048),
				),
				sdktrace.WithSampler(sdktrace.ParentBased(sdktrace.TraceIDRatioBased(SamplerRatio()))),
				sdktrace.WithResource(res),
			)
			otel.SetTracerProvider(tp)
		}
	}

	if p, err := NewMeterProvider(ctx, res); err == nil && p != nil {
		mp = p
		setMeterProvider(mp)
	}

	if LogsEnabled() && endpoint != "" {
		exp, err := otlploggrpc.New(ctx,
			otlploggrpc.WithEndpoint(endpoint),
			otlploggrpc.WithInsecure(),
		)
		if err == nil {
			lp = sdklog.NewLoggerProvider(
				sdklog.WithProcessor(sdklog.NewBatchProcessor(exp)),
				sdklog.WithResource(res),
			)
			logProvider = lp
		}
	}

	return func(ctx context.Context) error {
		var errs []error
		if tp != nil {
			if err := tp.Shutdown(ctx); err != nil {
				errs = append(errs, err)
			}
		}
		if mp != nil {
			if err := mp.Shutdown(ctx); err != nil {
				errs = append(errs, err)
			}
		}
		if lp != nil {
			if err := lp.Shutdown(ctx); err != nil {
				errs = append(errs, err)
			}
		}
		return errors.Join(errs...)
	}
}

// NewMeterProvider builds the meter provider that InitTelemetry installs as
// the global provider, and does not install it. It returns a nil provider
// when metrics are off, or when the process serves no /metrics and has no
// OTLP endpoint. With /metrics on, the Prometheus exporter registers on the
// default Prometheus registerer. The caller shuts the provider down.
func NewMeterProvider(ctx context.Context, res *resource.Resource) (*sdkmetric.MeterProvider, error) {
	if !MetricsEnabled() {
		return nil, nil
	}
	if ServesPrometheusMetrics() {
		exp, err := prometheus.New(prometheus.WithRegisterer(promclient.DefaultRegisterer))
		if err != nil {
			return nil, err
		}
		return sdkmetric.NewMeterProvider(
			sdkmetric.WithReader(exp),
			sdkmetric.WithResource(res),
		), nil
	}
	endpoint := OTLPEndpoint()
	if endpoint == "" {
		return nil, nil
	}
	exp, err := otlpmetricgrpc.New(ctx,
		otlpmetricgrpc.WithEndpoint(endpoint),
		otlpmetricgrpc.WithInsecure(),
	)
	if err != nil {
		return nil, err
	}
	reader := sdkmetric.NewPeriodicReader(exp, sdkmetric.WithInterval(30*time.Second))
	return sdkmetric.NewMeterProvider(
		sdkmetric.WithReader(reader),
		sdkmetric.WithResource(res),
	), nil
}

// LogHandler adds the log export to logger. The handler of logger keeps its own
// level. The export takes the records from LogLevel up.
func LogHandler(logger *slog.Logger) *slog.Logger {
	if logProvider == nil {
		return logger
	}
	level, err := logging.ParseLevel(LogLevel())
	if err != nil {
		level = slog.LevelInfo
	}
	bridge := otelslog.NewHandler("varroa-telemetry",
		otelslog.WithLoggerProvider(logProvider),
	)
	return slog.New(&teeHandler{logger.Handler(), minLevelHandler{bridge, level}})
}

// minLevelHandler drops each record below min.
type minLevelHandler struct {
	slog.Handler
	min slog.Level
}

func (h minLevelHandler) Enabled(ctx context.Context, level slog.Level) bool {
	return level >= h.min && h.Handler.Enabled(ctx, level)
}

func (h minLevelHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	return minLevelHandler{h.Handler.WithAttrs(attrs), h.min}
}

func (h minLevelHandler) WithGroup(name string) slog.Handler {
	return minLevelHandler{h.Handler.WithGroup(name), h.min}
}

type teeHandler struct {
	a, b slog.Handler
}

func (t *teeHandler) Enabled(ctx context.Context, level slog.Level) bool {
	return t.a.Enabled(ctx, level) || t.b.Enabled(ctx, level)
}

// Handle checks the level of each handler again, because Enabled is true when
// only one of them takes the record.
func (t *teeHandler) Handle(ctx context.Context, r slog.Record) error {
	var errs []error
	for _, h := range []slog.Handler{t.a, t.b} {
		if h.Enabled(ctx, r.Level) {
			errs = append(errs, h.Handle(ctx, r.Clone()))
		}
	}
	return errors.Join(errs...)
}

func (t *teeHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	return &teeHandler{t.a.WithAttrs(attrs), t.b.WithAttrs(attrs)}
}

func (t *teeHandler) WithGroup(name string) slog.Handler {
	return &teeHandler{t.a.WithGroup(name), t.b.WithGroup(name)}
}

// MetricsAuthMiddleware protects the /metrics endpoint with a bearer token from METRICS_TOKEN.
func MetricsAuthMiddleware(next http.Handler) http.Handler {
	token := os.Getenv("METRICS_TOKEN")
	if token == "" {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		parts := strings.SplitN(r.Header.Get("Authorization"), " ", 2)
		if len(parts) != 2 || parts[0] != "Bearer" || parts[1] != token {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusUnauthorized)
			json.NewEncoder(w).Encode(map[string]string{"error": "unauthorized"})
			return
		}
		next.ServeHTTP(w, r)
	})
}

// HealthzHandler returns an HTTP handler for the /healthz endpoint.
func HealthzHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		json.NewEncoder(w).Encode(map[string]string{"status": "ok"})
	})
}

// HealthzHandlerWithBus is HealthzHandler plus a "bus" field. It stays 200
// while the bus is down on purpose: the BFF still serves the dashboard and the
// gateway's replicas share one credential, so evicting either from its Service
// would help nothing. The field and the varroa.bus.connected gauge are the
// visibility.
func HealthzHandlerWithBus(connected func() bool) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		bus := "connected"
		if !connected() {
			bus = "disconnected"
		}
		_ = json.NewEncoder(w).Encode(map[string]string{"status": "ok", "bus": bus})
	})
}
