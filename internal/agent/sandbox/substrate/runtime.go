package substrate

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"os"
	"slices"
	"strings"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	"github.com/varroaci/varroa-jenkins/internal/agent/sandbox/substrate/ateapi"
	v2 "github.com/varroaci/varroa-jenkins/internal/agent/sandbox/v2"
)

// The reasons of a runtime that is not ready.
const (
	ReasonNotInstalled      = "SubstrateNotInstalled"
	ReasonUnreachable       = "SubstrateUnreachable"
	ReasonAtespaceMissing   = "AtespaceMissing"
	ReasonNoWorker          = "NoWorker"
	ReasonDashboardNotHTTPS = "DashboardNotHTTPS"
)

// noFitText is the message of a resume of an actor that no worker can hold, also
// when that worker is empty. The API sends it with FailedPrecondition and no
// detail. It uses that code also for an actor in another state, so only the text
// tells the two apart. After a change of the text, the start repeats until the
// start limit of the supervisor.
const noFitText = "the actor is larger than every eligible worker"

// workerPageSize is the largest page that the API returns.
const workerPageSize = 1000

// RuntimeConfig holds the settings that are equal for each run.
type RuntimeConfig struct {
	// Atespace is the space of each object. The administrator creates it.
	Atespace string
	// WorkerSelector selects the workers by the labels of their WorkerPool.
	WorkerSelector map[string]string
	// ShimImage is the image of the in-sandbox program, pinned by digest.
	ShimImage string
	// APIURL is the Varroa API address that the sandbox calls.
	APIURL string
	// TokenURL is the token endpoint that the egress gateway calls.
	TokenURL string
	// DashboardHTTPS is true when the dashboard address uses https. The gateway
	// injects the session token only into an https request to the dashboard.
	DashboardHTTPS bool
}

// Runtime starts sandboxes on Agent Substrate. The template and the actor of a
// run have the run id as their name.
type Runtime struct {
	client *Client
	cfg    RuntimeConfig
}

var _ v2.Runtime = (*Runtime)(nil)

// New returns a runtime that uses the client.
func New(c *Client, cfg RuntimeConfig) *Runtime { return &Runtime{client: c, cfg: cfg} }

// Name returns the runtime name.
func (*Runtime) Name() string { return "substrate" }

// Status checks the install, the API, the atespace, the workers, and the
// dashboard address in this order, and returns the reason of the first check
// that fails. It skips the worker check when the API refuses the worker list.
// The error is always nil.
func (r *Runtime) Status(ctx context.Context) (v2.Status, error) {
	if _, err := os.Stat(r.client.rootsPath); errors.Is(err, fs.ErrNotExist) {
		return notReady(ReasonNotInstalled, "the Agent Substrate trust bundle does not exist"), nil
	}

	_, err := r.client.api.GetAtespace(ctx, &ateapi.GetAtespaceRequest{Atespace: &ateapi.ObjectRef{Name: r.cfg.Atespace}})
	switch status.Code(err) {
	case codes.OK:
	case codes.NotFound, codes.PermissionDenied:
		// The API refuses a caller with no role in the atespace before it looks
		// for the atespace, so a missing atespace answers PermissionDenied.
		return notReady(ReasonAtespaceMissing, fmt.Sprintf(
			"the atespace %q does not exist, or the operator has no role in it: %v", r.cfg.Atespace, err)), nil
	default:
		return r.unreachable(ctx, err), nil
	}

	active, err := r.hasActiveWorker(ctx)
	switch {
	case status.Code(err) == codes.PermissionDenied:
		// The API lets only a global role list the workers, and the operator can
		// work without one. Start then reports a missing worker.
	case err != nil:
		return r.unreachable(ctx, err), nil
	case !active:
		return notReady(ReasonNoWorker, "no active worker matches the worker selector"), nil
	}

	if !r.cfg.DashboardHTTPS {
		return notReady(ReasonDashboardNotHTTPS, "the dashboard address does not use https"), nil
	}
	return v2.Status{Ready: true}, nil
}

func notReady(reason, message string) v2.Status {
	return v2.Status{Reason: reason, Message: message}
}

// unreachable tells an API whose DNS name does not exist from an API that does
// not answer.
func (r *Runtime) unreachable(ctx context.Context, cause error) v2.Status {
	if status.Code(cause) == codes.Unavailable {
		ctx, cancel := context.WithTimeout(ctx, r.client.callTimeout)
		defer cancel()
		_, err := r.client.lookup(ctx, r.client.host)
		var dnsErr *net.DNSError
		if errors.As(err, &dnsErr) && dnsErr.IsNotFound {
			return notReady(ReasonNotInstalled, fmt.Sprintf("the name %s does not exist", r.client.host))
		}
	}
	return notReady(ReasonUnreachable, cause.Error())
}

func (r *Runtime) hasActiveWorker(ctx context.Context) (bool, error) {
	opts := &ateapi.ListOptions{PageSize: workerPageSize}
	for {
		page, err := r.client.api.ListWorkers(ctx, &ateapi.ListWorkersRequest{Options: opts})
		if err != nil {
			return false, err
		}
		for _, w := range page.GetWorkers() {
			if w.GetStatus().GetState() == ateapi.WorkerState_WORKER_STATE_ACTIVE && matches(w.GetLabels(), r.cfg.WorkerSelector) {
				return true, nil
			}
		}
		if page.GetNextPageToken() == "" {
			return false, nil
		}
		opts.PageToken = page.GetNextPageToken()
	}
}

func matches(labels, selector map[string]string) bool {
	for k, want := range selector {
		if got, ok := labels[k]; !ok || got != want {
			return false
		}
	}
	return true
}

// Start creates the template, the actor, and the egress policy, and then
// resumes the actor. The API keeps the policy under the actor, so the actor is
// first. The actor runs nothing before the resume, so no process runs without
// the policy. A template or a policy that exists counts as success only when it
// is equal to the one of the spec. Start changes no existing object.
func (r *Runtime) Start(ctx context.Context, spec v2.Spec) error {
	if err := spec.Validate(); err != nil {
		return err
	}
	api, ref := r.client.api, r.ref(spec.RunID)

	tmpl := templateFor(spec, r.cfg)
	_, err := api.CreateActorTemplate(ctx, &ateapi.CreateActorTemplateRequest{ActorTemplate: tmpl})
	if status.Code(err) == codes.AlreadyExists {
		err = r.checkTemplate(ctx, ref, tmpl)
	}
	if err != nil {
		return fmt.Errorf("substrate: create template of run %s: %w", spec.RunID, refusal(err))
	}
	_, err = api.CreateActor(ctx, &ateapi.CreateActorRequest{Actor: actorFor(spec.RunID, r.cfg)})
	if err := ignore(err, codes.AlreadyExists); err != nil {
		return fmt.Errorf("substrate: create actor of run %s: %w", spec.RunID, refusal(err))
	}
	policy := policyFor(spec, r.cfg)
	_, err = api.CreateActorEgressPolicy(ctx, &ateapi.CreateActorEgressPolicyRequest{Actor: ref, EgressPolicy: policy})
	if status.Code(err) == codes.AlreadyExists {
		err = r.checkPolicy(ctx, ref, policy)
	}
	if err != nil {
		return fmt.Errorf("substrate: create egress policy of run %s: %w", spec.RunID, refusal(err))
	}
	// A resume of a running actor succeeds and changes nothing.
	_, err = api.ResumeActor(ctx, &ateapi.ResumeActorRequest{Actor: ref})
	if err != nil {
		return fmt.Errorf("substrate: resume actor of run %s: %w", spec.RunID, r.resumeError(ctx, spec.RunID, err))
	}
	return nil
}

// resumeError adds the final cause of a failed resume. The API refuses each
// resume of a crashed actor, so the state of the actor decides and not the
// error. A failed read of the state leaves the error as it is.
func (r *Runtime) resumeError(ctx context.Context, runID string, err error) error {
	if st, getErr := r.Get(ctx, runID); getErr == nil && st.Phase == v2.PhaseCrashed {
		return fmt.Errorf("%w: %w", &v2.CrashError{Message: st.Message}, err)
	}
	switch st := status.Convert(err); {
	case st.Code() == codes.ResourceExhausted:
		return fmt.Errorf("%w: %w", v2.ErrNoWorker, err)
	case st.Code() == codes.FailedPrecondition && strings.Contains(st.Message(), noFitText):
		return fmt.Errorf("%w: %w", v2.ErrWorkerTooSmall, err)
	}
	return refusal(err)
}

// refusal marks an error of the API validation as final. The API gives the same
// answer to each repeat, because a repeat sends the same objects.
func refusal(err error) error {
	if status.Code(err) == codes.InvalidArgument {
		return fmt.Errorf("%w: %w", v2.ErrInvalidSpec, err)
	}
	return err
}

// checkTemplate compares the stored template with the wanted one. The adapter
// sets each field for which the API has a default, so only the metadata and the
// status can differ for the same spec.
func (r *Runtime) checkTemplate(ctx context.Context, ref *ateapi.ObjectRef, want *ateapi.ActorTemplate) error {
	got, err := r.client.api.GetActorTemplate(ctx, &ateapi.GetActorTemplateRequest{ActorTemplate: ref})
	if err != nil {
		return err
	}
	got = proto.CloneOf(got)
	got.Metadata, got.Status = want.GetMetadata(), nil
	if !proto.Equal(got, want) {
		return fmt.Errorf("%w: the template differs", v2.ErrSpecMismatch)
	}
	return nil
}

// checkPolicy compares the rules of the stored policy with the wanted ones.
func (r *Runtime) checkPolicy(ctx context.Context, ref *ateapi.ObjectRef, want *ateapi.EgressPolicy) error {
	got, err := r.client.api.GetActorEgressPolicy(ctx, &ateapi.GetActorEgressPolicyRequest{Actor: ref, Name: policyName})
	if err != nil {
		return err
	}
	if !sameRules(got.GetRules(), want.GetRules()) {
		return fmt.Errorf("%w: the egress policy differs", v2.ErrSpecMismatch)
	}
	return nil
}

// sameRules reports whether two lists hold the same rules in any order. Each
// rule is compared by its deterministic encoding. A list that cannot be encoded
// differs from every other list.
func sameRules(a, b []*ateapi.EgressRule) bool {
	if len(a) != len(b) {
		return false
	}
	keys := func(rules []*ateapi.EgressRule) ([][]byte, bool) {
		out := make([][]byte, 0, len(rules))
		for _, r := range rules {
			key, err := proto.MarshalOptions{Deterministic: true}.Marshal(r)
			if err != nil {
				return nil, false
			}
			out = append(out, key)
		}
		slices.SortFunc(out, bytes.Compare)
		return out, true
	}
	ka, okA := keys(a)
	kb, okB := keys(b)
	if !okA || !okB {
		return false
	}
	for i := range ka {
		if !bytes.Equal(ka[i], kb[i]) {
			return false
		}
	}
	return true
}

// Get returns the state of the actor of a run. An actor in any state other
// than crashed counts as running until it is gone.
func (r *Runtime) Get(ctx context.Context, runID string) (v2.State, error) {
	actor, err := r.client.api.GetActor(ctx, &ateapi.GetActorRequest{Actor: r.ref(runID)})
	if status.Code(err) == codes.NotFound {
		return v2.State{Phase: v2.PhaseGone}, nil
	}
	if err != nil {
		return v2.State{}, fmt.Errorf("substrate: get actor of run %s: %w", runID, err)
	}
	if actor.GetStatus().GetState() == ateapi.ActorState_ACTOR_STATE_CRASHED {
		return v2.State{Phase: v2.PhaseCrashed, Message: actor.GetStatus().GetCrash().GetMessage()}, nil
	}
	return v2.State{Phase: v2.PhaseRunning}, nil
}

// Stop deletes the actor, the egress policy, and the template. The template is
// last and stays when an earlier step fails, so a list of the templates finds
// each run that still has an actor.
func (r *Runtime) Stop(ctx context.Context, runID string) error {
	api, ref := r.client.api, r.ref(runID)

	_, err := api.DeleteActor(ctx, &ateapi.DeleteActorRequest{Actor: ref})
	if err := ignore(err, codes.NotFound); err != nil {
		return fmt.Errorf("substrate: delete actor of run %s: %w", runID, err)
	}
	// The API deletes the policy with the actor, so NotFound is the usual answer.
	_, err = api.DeleteActorEgressPolicy(ctx, &ateapi.DeleteActorEgressPolicyRequest{Actor: ref, Name: policyName})
	if err := ignore(err, codes.NotFound); err != nil {
		return fmt.Errorf("substrate: delete egress policy of run %s: %w", runID, err)
	}
	_, err = api.DeleteActorTemplate(ctx, &ateapi.DeleteActorTemplateRequest{ActorTemplate: ref})
	if err := ignore(err, codes.NotFound); err != nil {
		return fmt.Errorf("substrate: delete template of run %s: %w", runID, err)
	}
	return nil
}

// BaseCommit reads the base commit from the template of a run. Start creates the
// template first, so it exists for each start that made an object.
func (r *Runtime) BaseCommit(ctx context.Context, runID string) (commit string, found bool, err error) {
	tmpl, err := r.client.api.GetActorTemplate(ctx, &ateapi.GetActorTemplateRequest{ActorTemplate: r.ref(runID)})
	if status.Code(err) == codes.NotFound {
		return "", false, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("substrate: get template of run %s: %w", runID, err)
	}
	return templateEnv(tmpl, envBaseCommit), true, nil
}

func (r *Runtime) ref(runID string) *ateapi.ObjectRef {
	return &ateapi.ObjectRef{Atespace: r.cfg.Atespace, Name: runID}
}

// ignore returns nil for an error with the given code.
func ignore(err error, code codes.Code) error {
	if status.Code(err) == code {
		return nil
	}
	return err
}
