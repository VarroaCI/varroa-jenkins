package forgeops

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/forge"
	"github.com/varroaci/varroa-jenkins/internal/forge/forgeapi"
	"github.com/varroaci/varroa-jenkins/internal/secrets"
	"github.com/varroaci/varroa-jenkins/internal/secrets/identity"
)

// appGitUser is the user name that GitHub takes with an installation token.
const appGitUser = "x-access-token"

// EngineCredentials reads the declared credentials of a tenant from the secrets
// engine.
type EngineCredentials struct {
	Reader secrets.Reader
	// Events gets the result of each read of a declaration. err is nil for a read
	// that gave the value, and it holds a *secrets.Error otherwise.
	Events func(tenant, credential string, err error)
}

// WithEngine returns a copy of o that reads the declarations with e. The copy shares
// each other part, so call it after o has all its settings.
func (o *Ops) WithEngine(e *EngineCredentials) *Ops {
	out := *o
	out.Engine = e
	return &out
}

// errNotBase64 is an InvalidReference with its own text. The error of the decoder
// holds a part of the value.
type errNotBase64 struct{ field string }

func (e errNotBase64) Error() string {
	return "the encoding is base64, and the field " + e.field + " is not Base64 text"
}

func (errNotBase64) Unwrap() error { return secrets.NewError(secrets.ReasonInvalidReference) }

// declared answers the declarations of the tenant that may reach host. It reads no
// value. The comparison ignores the case, as on a cell.
func (e *EngineCredentials) declared(t *v1alpha1.Tenant, host string) []Credential {
	if t.Spec.Pipelines == nil || t.Spec.Pipelines.Secrets == nil {
		return nil
	}
	var out []Credential
	for _, d := range t.Spec.Pipelines.Secrets.Credentials {
		switch d.Kind {
		case v1alpha1.EngineCredentialUsernamePassword, v1alpha1.EngineCredentialSecretText, v1alpha1.EngineCredentialGitHubApp:
		default:
			continue
		}
		if d.Use == v1alpha1.EngineCredentialUseAgentTask ||
			!slices.ContainsFunc(d.AllowedHosts, func(h string) bool { return strings.EqualFold(h, host) }) {
			continue
		}
		out = append(out, Credential{ID: d.ID, Declaration: &d, tenant: t.Name})
	}
	return out
}

// withDeclared adds the declarations to the Secrets of a tenant. A Secret with the
// id of one of them is no candidate, so a refused read never uses its value.
func withDeclared(fromSecrets, declared []Credential) []Credential {
	out := slices.DeleteFunc(fromSecrets, func(s Credential) bool {
		return slices.ContainsFunc(declared, func(d Credential) bool { return d.ID == s.ID })
	})
	return append(out, declared...)
}

// open reads the value of one declaration. app is not nil for a GitHub App, which
// has no token of its own. An error holds a *secrets.Error and no value.
func (e *EngineCredentials) open(ctx context.Context, tenant string, d v1alpha1.EngineCredential) (user string, tok forge.Token, app *forge.AppKey, err error) {
	// Two fields of a credential can name one field of the secret. A reader counts
	// a field that comes two times twice.
	fields := slices.Compact(slices.Sorted(maps.Values(d.From.Fields)))
	found, err := e.Reader.Read(ctx, secrets.Subject{Purpose: identity.PurposeForge, Tenant: tenant},
		[]secrets.Ref{{Engine: d.From.Engine, Role: d.From.Role, Path: d.From.Path, Fields: fields}})
	if err == nil {
		user, tok, app, err = credentialOf(d, found[0])
	}
	if e.Events != nil {
		e.Events(tenant, d.ID, err)
	}
	return user, tok, app, err
}

// credentialOf makes the credential of a declaration from the fields of its secret.
// An empty value is a missing field: a request with no token is anonymous.
func credentialOf(d v1alpha1.EngineCredential, found secrets.Secret) (user string, tok forge.Token, app *forge.AppKey, err error) {
	// The encoding describes only the main field of the kind.
	main := map[string]string{
		v1alpha1.EngineCredentialUsernamePassword: "password",
		v1alpha1.EngineCredentialSecretText:       "secret",
		v1alpha1.EngineCredentialGitHubApp:        "privateKey",
	}[d.Kind]
	raw := found.Fields[d.From.Fields[main]].Reveal()
	if d.Encoding == v1alpha1.EngineCredentialEncodingBase64 {
		decoded, err := base64.StdEncoding.DecodeString(string(raw))
		if err != nil {
			return "", forge.Token{}, nil, errNotBase64{field: main}
		}
		raw = decoded
	}
	if len(bytes.TrimSpace(raw)) == 0 {
		missing := secrets.NewError(secrets.ReasonFieldMissing)
		missing.Field = d.From.Fields[main]
		return "", forge.Token{}, nil, missing
	}
	text := func(name string) string {
		return strings.TrimSpace(string(found.Fields[d.From.Fields[name]].Reveal()))
	}
	value := forge.NewToken(raw)
	switch {
	case d.Kind == v1alpha1.EngineCredentialGitHubApp:
		return appGitUser, forge.Token{}, &forge.AppKey{AppID: text("appID"), PrivateKey: value, Owner: text("owner"), APIBase: text("apiUri")}, nil
	case d.Username != "":
		return d.Username, value, nil, nil
	default:
		return text("username"), value, nil, nil
	}
}

// isApp says whether the credential is a GitHub App.
func (c *Credential) isApp() bool {
	return c.Declaration != nil && c.Declaration.Kind == v1alpha1.EngineCredentialGitHubApp
}

// ready reads the value of a declaration when its turn comes in a walk. c keeps the
// value or the error, so one request reads each declaration one time and writes one
// warning. A credential from a Secret is always ready.
func (o *Ops) ready(ctx context.Context, kind forge.Kind, host string, repo forge.Repo, c *Credential) error {
	if c.Declaration == nil || c.opened {
		return c.openErr
	}
	c.opened = true
	c.User, c.Token, c.openErr = o.openDeclaration(ctx, kind, host, repo, c)
	return c.openErr
}

func (o *Ops) openDeclaration(ctx context.Context, kind forge.Kind, host string, repo forge.Repo, c *Credential) (string, forge.Token, error) {
	none := forge.Token{}
	if c.isApp() && kind != forge.KindGitHub {
		o.logger.Warn("forge credential refused", "credential", c.ID, "host", host, "reason", "a GitHub App works only with GitHub")
		return "", none, replyErr(forgeapi.CodeForgeAuthFailed, "credential %q: a GitHub App works only with GitHub", c.ID)
	}
	user, tok, app, err := o.Engine.open(ctx, c.tenant, *c.Declaration)
	if err != nil {
		return "", none, o.refusedRead(host, c.ID, err)
	}
	if app == nil {
		return user, tok, nil
	}
	tok, err = o.installationToken(ctx, o.http, host, *app, repo, time.Now())
	switch {
	case errors.Is(err, forge.ErrAppKey), errors.Is(err, forge.ErrAppAPIBase):
		text := strings.TrimPrefix(err.Error(), "forge: ")
		o.logger.Warn("forge credential refused", "credential", c.ID, "host", host, "reason", text)
		return "", none, replyErr(forgeapi.CodeForgeAuthFailed, "credential %q: %s", c.ID, text)
	case errors.Is(err, forge.ErrNoInstallation):
		o.logger.Warn("the GitHub App has no installation for the repository", "credential", c.ID, "host", host)
		return "", none, err
	case err != nil:
		return "", none, fmt.Errorf("get an installation token: %w", err)
	}
	return user, tok, nil
}

// refusedRead logs a read that the engine refused and answers its reply. The reply
// holds the text of the reason, and no part of the reference.
func (o *Ops) refusedRead(host, credID string, err error) error {
	var refused *secrets.Error
	if !errors.As(err, &refused) {
		refused = secrets.NewError(secrets.ReasonEngineUnreachable)
	}
	text := refused.Text()
	var encoding errNotBase64
	if errors.As(err, &encoding) {
		text = encoding.Error()
	}
	o.logger.Warn("the secrets engine gives no value for a forge credential", "credential", credID, "host", host,
		"reason", string(refused.Reason), "claim", secrets.KnownClaim(refused.Claim))
	code := forgeapi.CodeForgeAuthFailed
	if refused.Retry {
		code = forgeapi.CodeForgeUnreachable
	}
	return replyErr(code, "credential %q: %s", credID, text)
}
