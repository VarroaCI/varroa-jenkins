package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/varroaci/varroa-jenkins/internal/secrets"
	"github.com/varroaci/varroa-jenkins/internal/secrets/identity"
)

// secretsWriteTimeout is the write deadline of the two secrets routes. A read can
// take 15 seconds, and the plugin waits for 16.
const secretsWriteTimeout = 17 * time.Second

// slotLogEvery is the shortest time between two log lines about full slots.
const slotLogEvery = time.Minute

// The values of secretsReadBody.Lookup: what the caller names. The plugin sends
// one of them.
const (
	// lookupRun names a live run.
	lookupRun = "run"
	// lookupItem names a job and no live run. A poll adds the last run of the job
	// with Finished.
	lookupItem = "item"
	// lookupProject names a multibranch project or an organization folder, or reads
	// for one: a scan, a commit status, or the Jenkinsfile of a branch.
	lookupProject = "project"
)

// secretsReadBody is one read of the plugin.
type secretsReadBody struct {
	// Who asks. Lookup is run, item, or project. An item read of a finished run
	// has Finished and the RunID.
	ItemPath    string `json:"item_path"`
	RunID       string `json:"run_id"`
	BuildNumber int64  `json:"build_number"`
	Lookup      string `json:"lookup"`
	Finished    bool   `json:"finished"`
	// Resumed marks the read of a block that continues after a restart.
	Resumed bool `json:"resumed"`

	// The facts of the plugin.
	Job        string `json:"job"`
	RefType    string `json:"ref_type"`
	Ref        string `json:"ref"`
	Fork       string `json:"fork"`
	Repository string `json:"repository"`
	Script     string `json:"script"`

	// What the read wants.
	Engine string           `json:"engine"`
	Role   string           `json:"role"`
	Refs   []secretsReadRef `json:"refs"`
}

type secretsReadRef struct {
	Path   string   `json:"path"`
	Fields []string `json:"fields"`
}

// secretsReadAnswer holds the values, or the reason of a failure.
type secretsReadAnswer struct {
	Values []secretsReadValue `json:"values,omitempty"`
	Reason string             `json:"reason,omitempty"`
	Claim  string             `json:"claim,omitempty"`
	Text   string             `json:"text,omitempty"`
	Retry  bool               `json:"retry,omitempty"`
}

// secretsReadValue is one field. Value is Base64 text.
type secretsReadValue struct {
	Path  string `json:"path"`
	Field string `json:"field"`
	Value string `json:"value"`
}

// secretsDeclarations is the list of the declarations of the cell.
type secretsDeclarations struct {
	Revision string     `json:"revision"`
	Tenants  []struct{} `json:"tenants"`
}

// slotNote limits the log lines about full slots.
type slotNote struct {
	mu       sync.Mutex
	loggedAt time.Time
}

// subject returns who asks. ok is false for a body that names no kind of lookup.
func (b *secretsReadBody) subject() (by secrets.Subject, ok bool) {
	by = secrets.Subject{
		ItemPath: b.ItemPath, Job: b.Job, RefType: b.RefType, Ref: b.Ref,
		Fork: b.Fork, Repository: b.Repository, Script: b.Script, RunID: b.RunID,
	}
	switch {
	case b.ItemPath == "":
		return by, false
	case b.Finished && (b.Lookup != lookupItem || b.RunID == ""):
		return by, false
	case b.Lookup == lookupRun:
		by.Purpose = identity.PurposeBuild
	case b.Lookup == lookupItem:
		// The recorder signs no build identity for a run that ended. The run id of
		// a finished run lets it leave out the test for a replaced script.
		by.Purpose = identity.PurposeJob
	case b.Lookup == lookupProject:
		by.Purpose = identity.PurposeProject
	default:
		return by, false
	}
	return by, b.Lookup != lookupRun || b.RunID != ""
}

func (b *secretsReadBody) references() []secrets.Ref {
	refs := make([]secrets.Ref, len(b.Refs))
	for i, r := range b.Refs {
		refs[i] = secrets.Ref{Engine: b.Engine, Role: b.Role, Path: r.Path, Fields: r.Fields}
	}
	return refs
}

// startSecretsRoute gives the route its own write deadline, and checks the method
// and the loopback token. It answers false after a refusal.
func (a *Agent) startSecretsRoute(w http.ResponseWriter, r *http.Request, method string) bool {
	// An error means that the writer has no deadline.
	_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(secretsWriteTimeout))
	if r.Method != method {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return false
	}
	if !a.authenticated(r) {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return false
	}
	return true
}

// handleSecretsRead serves POST /v1/secrets/read. It answers 200 with the values
// or with one reason, 404 with the secrets engine off, 400 for a body that is not
// valid, 401 for a wrong token, and 413 for a body over the limit. No log line
// holds a part of the body or of the answer.
func (a *Agent) handleSecretsRead(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), secrets.DefaultLimits.Read)
	defer cancel()
	if !a.startSecretsRoute(w, r, http.MethodPost) {
		return
	}
	state := a.currentSecrets()
	switch state.mode {
	case secretsOff:
		http.Error(w, "the secrets engine is off", http.StatusNotFound)
		return
	case secretsUnknown:
		writeSecretsJSON(w, http.StatusOK, refusal(secrets.NewError(secrets.ReasonIdentityUnavailable)))
		return
	case secretsOn:
	}

	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, loopbackMaxBodyBytes))
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			http.Error(w, "the body is too large", http.StatusRequestEntityTooLarge)
			return
		}
		http.Error(w, "the body is not readable", http.StatusBadRequest)
		return
	}
	var body secretsReadBody
	if err := json.Unmarshal(raw, &body); err != nil {
		http.Error(w, "the body is not valid", http.StatusBadRequest)
		return
	}
	by, ok := body.subject()
	if !ok || len(body.Refs) == 0 {
		http.Error(w, "the body names no item, lookup, run, or reference", http.StatusBadRequest)
		return
	}
	answer := a.readSecrets(ctx, state, by, &body)
	a.noteSecretRead(&body, &answer)
	writeSecretsJSON(w, http.StatusOK, answer)
}

// readSecrets waits for a slot and reads.
func (a *Agent) readSecrets(ctx context.Context, state secretsState, by secrets.Subject, body *secretsReadBody) secretsReadAnswer {
	// The first segment is the tenant folder. It only divides the slots: the
	// gateway decides the tenant of the identity.
	tenant, _, _ := strings.Cut(by.ItemPath, "/")
	slotCtx, cancel := context.WithTimeout(ctx, a.slotWait)
	release, err := a.readSlots.acquire(slotCtx, tenant, body.Resumed)
	cancel()
	if err != nil {
		a.noteFullSlots(tenant, time.Now())
		return refusal(secrets.NewError(secrets.ReasonIdentityUnavailable))
	}
	defer release()

	refs := body.references()
	found, err := state.reader.Read(ctx, by, refs)
	if err != nil {
		return refusal(err)
	}
	var answer secretsReadAnswer
	for i, ref := range refs {
		for _, field := range ref.Fields {
			answer.Values = append(answer.Values, secretsReadValue{
				Path: ref.Path, Field: field,
				Value: base64.StdEncoding.EncodeToString(found[i].Fields[field].Reveal()),
			})
		}
	}
	return answer
}

// refusal answers the reason of err. Each error of a Reader is a *secrets.Error.
func refusal(err error) secretsReadAnswer {
	var e *secrets.Error
	if !errors.As(err, &e) {
		e = secrets.NewError(secrets.ReasonEngineUnreachable)
	}
	return secretsReadAnswer{Reason: string(e.Reason), Claim: secrets.KnownClaim(e.Claim), Text: e.Text(), Retry: e.Retry}
}

// noteFullSlots writes at most one line in slotLogEvery.
func (a *Agent) noteFullSlots(tenant string, now time.Time) {
	a.slotNote.mu.Lock()
	defer a.slotNote.mu.Unlock()
	if !a.slotNote.loggedAt.IsZero() && now.Sub(a.slotNote.loggedAt) < slotLogEvery {
		return
	}
	a.slotNote.loggedAt = now
	a.Logger.Warn("a read of the secrets engine found no free slot", "tenant", a.tenantForLog(tenant), "limit", miteReadSlots, "tenant_limit", miteTenantReadSlots)
}

// tenantForLog answers name when it is a tenant of the cell. The name comes from the
// body of a caller, so a log line holds no other text of it.
func (a *Agent) tenantForLog(name string) string {
	if homes := a.tenantHomes.Load(); homes != nil {
		for _, h := range *homes {
			if h != nil && h.Tenant == name {
				return name
			}
		}
	}
	return "unknown"
}

// handleSecretsDeclarations serves GET /v1/secrets/declarations. It answers 200
// with the list, 404 with the secrets engine off, and 503 before the first word of
// the operator.
func (a *Agent) handleSecretsDeclarations(w http.ResponseWriter, r *http.Request) {
	if !a.startSecretsRoute(w, r, http.MethodGet) {
		return
	}
	state := a.currentSecrets()
	switch state.mode {
	case secretsOff:
		http.Error(w, "the secrets engine is off", http.StatusNotFound)
	case secretsUnknown:
		http.Error(w, "the secrets engine is not known yet", http.StatusServiceUnavailable)
	case secretsOn:
		writeSecretsJSON(w, http.StatusOK, secretsDeclarations{Revision: state.revision, Tenants: []struct{}{}})
	}
}

func writeSecretsJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	// An error here means that the client is gone.
	_ = json.NewEncoder(w).Encode(body)
}
