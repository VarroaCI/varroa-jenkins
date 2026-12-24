package telemetry

import (
	"bytes"
	"context"
	"log/slog"
	"slices"
	"testing"

	sdklog "go.opentelemetry.io/otel/sdk/log"

	"github.com/varroaci/varroa-jenkins/internal/logging"
)

// logRecorder is a log processor that keeps the text of each record.
type logRecorder struct{ got []string }

func (r *logRecorder) OnEmit(_ context.Context, rec *sdklog.Record) error {
	r.got = append(r.got, rec.Body().AsString())
	return nil
}
func (r *logRecorder) Enabled(context.Context, sdklog.EnabledParameters) bool { return true }
func (r *logRecorder) Shutdown(context.Context) error                         { return nil }
func (r *logRecorder) ForceFlush(context.Context) error                       { return nil }

// TestLogHandlerLevels checks that the export and the local log each keep
// their own level.
func TestLogHandlerLevels(t *testing.T) {
	for _, tc := range []struct {
		name, exportLevel string
		localLevel        slog.Level
		exported, local   []string
	}{
		{name: "export above local", exportLevel: "error", localLevel: slog.LevelInfo, exported: []string{"error"}, local: []string{"info", "warn", "error"}},
		{name: "export below local", exportLevel: "debug", localLevel: slog.LevelWarn, exported: []string{"debug", "info", "warn", "error"}, local: []string{"warn", "error"}},
		{name: "no level", exportLevel: "", localLevel: slog.LevelError, exported: []string{"info", "warn", "error"}, local: []string{"error"}},
		{name: "level that does not parse", exportLevel: "loud", localLevel: slog.LevelError, exported: []string{"info", "warn", "error"}, local: []string{"error"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("OTEL_LOG_LEVEL", tc.exportLevel)
			rec := &logRecorder{}
			logProvider = sdklog.NewLoggerProvider(sdklog.WithProcessor(rec))
			t.Cleanup(func() { logProvider = nil })

			var local bytes.Buffer
			// The attribute and the group make new handlers, which keep the level.
			logger := LogHandler(logging.New(tc.localLevel, "json", &local)).With("k", "v").WithGroup("g")
			logger.Debug("debug")
			logger.Info("info")
			logger.Warn("warn")
			logger.Error("error")

			if !slices.Equal(rec.got, tc.exported) {
				t.Errorf("exported %v, want %v", rec.got, tc.exported)
			}
			for _, text := range []string{"debug", "info", "warn", "error"} {
				got := bytes.Contains(local.Bytes(), []byte(`"msg":"`+text+`"`))
				if want := slices.Contains(tc.local, text); got != want {
					t.Errorf("local log holds %q = %v, want %v", text, got, want)
				}
			}
		})
	}
}
