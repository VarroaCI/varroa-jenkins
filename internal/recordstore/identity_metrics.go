package recordstore

import (
	"context"
	"fmt"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
)

// The results of an identity request, the values of the label result.
const (
	identityResultSigned      = "signed"
	identityResultPublicKeys  = "public_keys"
	identityResultRefused     = "refused"
	identityResultUnavailable = "unavailable"
	identityResultExpired     = "expired"
)

// IdentityMetrics counts the identity requests and measures their time. A label
// holds the kind of the subject and the result, and no fact of a request.
type IdentityMetrics struct {
	requests metric.Int64Counter
	duration metric.Float64Histogram
}

// NewIdentityMetrics registers the two instruments on meter.
func NewIdentityMetrics(meter metric.Meter) (*IdentityMetrics, error) {
	requests, err := meter.Int64Counter("recorder_identity_requests_total",
		metric.WithDescription("Identity requests by subject kind and result"))
	if err != nil {
		return nil, fmt.Errorf("register recorder_identity_requests_total: %w", err)
	}
	duration, err := meter.Float64Histogram("recorder_identity_request_duration_seconds",
		metric.WithDescription("Time from the arrival of an identity request to its answer"),
		metric.WithUnit("s"),
		metric.WithExplicitBucketBoundaries(0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2, 3.5, 5))
	if err != nil {
		return nil, fmt.Errorf("register recorder_identity_request_duration_seconds: %w", err)
	}
	return &IdentityMetrics{requests: requests, duration: duration}, nil
}

// record counts one request. A nil receiver is a no-op.
func (m *IdentityMetrics) record(kind, result string, took time.Duration) {
	if m == nil {
		return
	}
	labels := metric.WithAttributes(attribute.String("kind", kind), attribute.String("result", result))
	m.requests.Add(context.Background(), 1, labels)
	m.duration.Record(context.Background(), took.Seconds(), labels)
}
