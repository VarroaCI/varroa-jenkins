package tokenendpoint

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"golang.org/x/net/http/httpguts"
	apierrors "k8s.io/apimachinery/pkg/api/errors"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/agenttask/tokenapi"
	"github.com/varroaci/varroa-jenkins/internal/agenttask/validate"
	"github.com/varroaci/varroa-jenkins/internal/crdstore"
	"github.com/varroaci/varroa-jenkins/internal/secrets"
	"github.com/varroaci/varroa-jenkins/internal/secrets/identity"
)

const (
	// engineIdentityTimeout and engineCallsTimeout bound the two parts of a read.
	// The egress gateway fails the request of the task when the answer takes 4
	// seconds, so requestTimeout still bounds the whole answer.
	engineIdentityTimeout = time.Second
	engineCallsTimeout    = 1500 * time.Millisecond
)

// EngineLimits are the times of each read of the secrets engine for this endpoint,
// also of the read for the audience of the workspace.
var EngineLimits = secrets.Limits{
	Identity:   engineIdentityTimeout,
	EngineCall: engineCallsTimeout,
	Engine:     engineCallsTimeout,
	Read:       engineIdentityTimeout + engineCallsTimeout,
}

// Engine reads the declared credentials of agent tasks from the secrets engine. A
// nil Engine is the feature off, and it refuses each declaration.
type Engine struct {
	Tenants crdstore.Backend
	// Reader has EngineLimits.
	Reader secrets.Reader
	// Events gets the result of each read of a declaration. err is nil for a read
	// that gave the value, and it holds a *secrets.Error otherwise.
	Events func(tenant, task, credential string, err error)
}

// Reach returns the value of the declaration that a reach entry names. An error
// holds a *secrets.Error for each refusal of the read, and never a value.
func (e *Engine) Reach(ctx context.Context, reply tokenapi.Reply) (string, error) {
	ref := reply.Reach
	if e == nil {
		return "", fmt.Errorf("the declaration %s: %w", ref.Declaration, secrets.NewError(secrets.ReasonInvalidReference))
	}
	tenant, err := crdstore.Get[v1alpha1.Tenant](ctx, e.Tenants, reply.Tenant, "")
	if err != nil && !apierrors.IsNotFound(err) {
		return "", fmt.Errorf("read the Tenant: %w", err)
	}
	// This read gives the declaration, so it also proves the object of the run.
	if err != nil || reply.TenantUID == "" || tenant.UID != reply.TenantUID {
		return "", denied("the Tenant of the run changed")
	}
	value, err := e.read(ctx, tenant, *ref)
	if e.Events != nil {
		e.Events(reply.Tenant, ref.Task, ref.Declaration, err)
	}
	if err != nil {
		return "", fmt.Errorf("the declaration %s of the task %s: %w", ref.Declaration, ref.Task, err)
	}
	return value, nil
}

// read tests the declaration and its hosts before it asks for an identity.
func (e *Engine) read(ctx context.Context, tenant *v1alpha1.Tenant, ref tokenapi.ReachRef) (string, error) {
	d, err := validate.Declaration(tenant, ref.Declaration)
	if err != nil {
		return "", fmt.Errorf("%w: %w", err, secrets.NewError(secrets.ReasonInvalidReference))
	}
	if !slices.ContainsFunc(d.AllowedHosts, func(h string) bool { return strings.EqualFold(h, ref.Host) }) {
		refused := secrets.NewError(secrets.ReasonHostRefused)
		refused.Field, refused.Host = d.ID, ref.Host
		return "", refused
	}
	by := secrets.Subject{Purpose: identity.PurposeAgentTask, Tenant: tenant.Name, Task: ref.Task, Fork: strconv.FormatBool(ref.Fork)}
	field := d.From.Fields["secret"]
	found, err := e.Reader.Read(ctx, by, []secrets.Ref{{Engine: d.From.Engine, Role: d.From.Role, Path: d.From.Path, Fields: []string{field}}})
	if err != nil {
		return "", err
	}
	return headerValue(found[0].Fields[field], field, d.Encoding)
}

// headerValue returns the text of a value for a header, with no line end after it. An
// empty text is a missing field. A header cannot hold a second line or another control
// character, and the answer is JSON, so it cannot hold text that is not UTF-8. No error
// holds a part of the value.
func headerValue(v secrets.Value, field, encoding string) (string, error) {
	raw := v.Reveal()
	if encoding == v1alpha1.EngineCredentialEncodingBase64 {
		decoded, err := base64.StdEncoding.DecodeString(string(raw))
		if err != nil {
			return "", fmt.Errorf("%w: %w", errors.New("the encoding is base64, and the field "+field+" is not Base64 text"),
				secrets.NewError(secrets.ReasonInvalidReference))
		}
		raw = decoded
	}
	text := strings.TrimRight(string(raw), "\r\n")
	if text == "" {
		missing := secrets.NewError(secrets.ReasonFieldMissing)
		missing.Field = field
		return "", missing
	}
	if !utf8.ValidString(text) || !httpguts.ValidHeaderFieldValue(text) {
		return "", fmt.Errorf("%w: %w", errors.New("a request header cannot hold the value of the field "+field),
			secrets.NewError(secrets.ReasonInvalidReference))
	}
	return text, nil
}

// codeOf maps a refused read to the answer. The gateway asks again after a 503.
func codeOf(err *secrets.Error) (status int, code string) {
	if err.Retry {
		return http.StatusServiceUnavailable, codeUnavailable
	}
	return http.StatusForbidden, codeAccessDenied
}
