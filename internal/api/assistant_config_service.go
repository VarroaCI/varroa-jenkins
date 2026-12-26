package api

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"

	"github.com/nats-io/nats.go"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/bus"
)

// Error codes of the AssistantConfig routes and tools.
const (
	assistantCfgErrNotFound    = "not_found"
	assistantCfgErrConflict    = "conflict"
	assistantCfgErrInvalid     = "invalid_config"
	assistantCfgErrUnavailable = "operator_unavailable"
	assistantCfgErrTimeout     = "operator_timeout"
	assistantCfgErrNoOperator  = "the assistant config is not served by this BFF"
)

// AssistantConfigError is a refusal of an AssistantConfig read or write. Status
// is the HTTP status; Code names the failure.
type AssistantConfigError struct {
	Status  int
	Code    string
	Message string
}

func (e *AssistantConfigError) Error() string { return e.Message }

// DefaultAssistantConfigObject returns the object that GET answers when the
// stored object does not exist: no provider, the default limits, and no
// resourceVersion.
func DefaultAssistantConfigObject() *v1alpha1.AssistantConfig {
	return &v1alpha1.AssistantConfig{
		TypeMeta:   metav1.TypeMeta{APIVersion: "varroa.dev/v1alpha1", Kind: v1alpha1.AssistantConfigKind},
		ObjectMeta: metav1.ObjectMeta{Name: v1alpha1.AssistantConfigName},
		Spec:       v1alpha1.DefaultAssistantConfigSpec(),
	}
}

// GetConfig reads the AssistantConfig through the operator store. An absent
// object answers the default object.
func (rt *AssistantRuntime) GetConfig(ctx context.Context) (*v1alpha1.AssistantConfig, *AssistantConfigError) {
	if rt.Operator == nil {
		return nil, &AssistantConfigError{Status: http.StatusServiceUnavailable, Code: assistantCfgErrUnavailable, Message: assistantCfgErrNoOperator}
	}
	obj, err := rt.Operator.GetAssistantConfig(ctx, rt.Cluster)
	if err != nil {
		return nil, assistantConfigFailure(err)
	}
	if obj == nil {
		return DefaultAssistantConfigObject(), nil
	}
	return obj, nil
}

// PutConfig sends the object to the operator of this cluster. The operator
// validates it and applies it with its resourceVersion fence. A reply holds
// the stored object. The answer is 400 for a new or changed engine reference while
// the secrets engine is off.
func (rt *AssistantRuntime) PutConfig(ctx context.Context, obj *v1alpha1.AssistantConfig) (*v1alpha1.AssistantConfig, *AssistantConfigError) {
	if rt.Operator == nil {
		return nil, &AssistantConfigError{Status: http.StatusServiceUnavailable, Code: assistantCfgErrUnavailable, Message: assistantCfgErrNoOperator}
	}
	if serr := rt.engineRefRefusal(ctx, obj.Spec); serr != nil {
		return nil, serr
	}
	out, err := rt.Operator.UpdateAssistantConfig(ctx, rt.Cluster, obj)
	if err != nil {
		return nil, assistantConfigFailure(err)
	}
	return out, nil
}

// engineRefRefusal refuses a spec that adds or changes an engine reference while the
// secrets engine is off. A repeat and a removal of a stored reference pass.
func (rt *AssistantRuntime) engineRefRefusal(ctx context.Context, next v1alpha1.AssistantConfigSpec) *AssistantConfigError {
	if rt.SecretsEngine || !slices.ContainsFunc(next.Providers, func(p v1alpha1.AssistantProvider) bool { return p.EngineRef != nil }) {
		return nil
	}
	stored, serr := rt.GetConfig(ctx)
	if serr != nil {
		return serr
	}
	refs := map[string]v1alpha1.AssistantEngineRef{}
	for _, p := range stored.Spec.Providers {
		if p.EngineRef != nil {
			refs[p.Name] = withDefaultEngine(*p.EngineRef)
		}
	}
	for _, p := range next.Providers {
		// No valid reference is equal to the empty one of an absent entry.
		if p.EngineRef != nil && withDefaultEngine(*p.EngineRef) != refs[p.Name] {
			return &AssistantConfigError{Status: http.StatusBadRequest, Code: assistantCfgErrInvalid,
				Message: "the engineRef of the provider " + p.Name + " cannot change while the secrets engine is off: secretsEngine.enabled of the chart is false"}
		}
	}
	return nil
}

// withDefaultEngine sets the engine name that the CRD gives to a reference with none.
func withDefaultEngine(ref v1alpha1.AssistantEngineRef) v1alpha1.AssistantEngineRef {
	if ref.Engine == "" {
		ref.Engine = "main"
	}
	return ref
}

// assistantConfigFailure maps an operator or bus error to a refusal. A reply
// code keeps its meaning: not_found is 404, conflict 409, and invalid 400. A
// request that got no answer is 503, and one that timed out is 504.
func assistantConfigFailure(err error) *AssistantConfigError {
	var fe *BroodError
	if errors.As(err, &fe) {
		switch fe.Code {
		case bus.CodeNotFound:
			return &AssistantConfigError{Status: http.StatusNotFound, Code: assistantCfgErrNotFound, Message: fe.Msg}
		case bus.CodeConflict:
			return &AssistantConfigError{Status: http.StatusConflict, Code: assistantCfgErrConflict, Message: fe.Msg}
		case bus.CodeInvalid:
			return &AssistantConfigError{Status: http.StatusBadRequest, Code: assistantCfgErrInvalid, Message: fe.Msg}
		}
		return &AssistantConfigError{Status: http.StatusInternalServerError, Code: "internal", Message: fe.Msg}
	}
	var unreachable *ErrClusterUnreachable
	if errors.As(err, &unreachable) {
		if errors.Is(unreachable.Err, nats.ErrTimeout) {
			return &AssistantConfigError{Status: http.StatusGatewayTimeout, Code: assistantCfgErrTimeout, Message: "the operator did not answer in time"}
		}
		return &AssistantConfigError{Status: http.StatusServiceUnavailable, Code: assistantCfgErrUnavailable, Message: "the operator is unavailable"}
	}
	return &AssistantConfigError{Status: http.StatusInternalServerError, Code: "internal", Message: fmt.Sprintf("assistant config: %v", err)}
}
