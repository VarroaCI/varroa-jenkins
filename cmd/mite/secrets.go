package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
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

	// What the read wants: the id of a declaration, or the engine, the role, and
	// the references of the step.
	Credential string `json:"credential"`
	// Host is the host that the lookup of a declaration names, or "".
	Host string `json:"host"`
	// NamesRun says that the consumer gave its run to the lookup of a declaration.
	// It is false when the plugin found the run by a search. Such a read has the
	// lookup run, and still the host rule of an item.
	NamesRun bool `json:"names_run"`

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

// secretsReadValue is one field. Value is Base64 text. For a declaration, Field is
// the field of the credential, and Path is empty.
type secretsReadValue struct {
	Path  string `json:"path,omitempty"`
	Field string `json:"field"`
	Value string `json:"value"`
}

// secretsDeclarations is the list of the declarations of the cell.
type secretsDeclarations struct {
	Revision string                      `json:"revision"`
	Tenants  []secretsTenantDeclarations `json:"tenants"`
}

type secretsTenantDeclarations struct {
	Tenant      string               `json:"tenant"`
	Credentials []secretsDeclaration `json:"credentials"`
}

// secretsDeclaration is one declaration with no part of its reference and no
// allowed host.
type secretsDeclaration struct {
	ID          string `json:"id"`
	Kind        string `json:"kind"`
	Use         string `json:"use"`
	Description string `json:"description,omitempty"`
	Filename    string `json:"filename,omitempty"`
	Username    string `json:"username,omitempty"`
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

// valid says whether the body names one declaration, or the references of the step.
func (b *secretsReadBody) valid() bool {
	if b.Credential != "" {
		return b.Engine == "" && b.Role == "" && len(b.Refs) == 0
	}
	return len(b.Refs) > 0
}

// hostLookup answers the lookup for the host rule. A run that the plugin found by a
// search has the rule of an item. Otherwise the same library would need the list
// only when the search fails.
func (b *secretsReadBody) hostLookup() string {
	if b.Lookup == lookupRun && !b.NamesRun {
		return lookupItem
	}
	return b.Lookup
}

func (b *secretsReadBody) references() []secrets.Ref {
	refs := make([]secrets.Ref, len(b.Refs))
	for i, r := range b.Refs {
		refs[i] = secrets.Ref{Engine: b.Engine, Role: b.Role, Path: r.Path, Fields: r.Fields}
	}
	return refs
}

// secretsWant is one field of an answer and its place in the read.
type secretsWant struct {
	secretsReadValue
	ref    int
	field  string
	base64 bool
}

// wants answers the references to read and the fields of the answer. For a
// declaration it also checks the host, so a refused host needs no identity.
func (b *secretsReadBody) wants(state *secretsState, tenant string) ([]secrets.Ref, []secretsWant, *secrets.Error) {
	var wants []secretsWant
	if b.Credential == "" {
		refs := b.references()
		for i, ref := range refs {
			for _, field := range ref.Fields {
				wants = append(wants, secretsWant{secretsReadValue: secretsReadValue{Path: ref.Path, Field: field}, ref: i, field: field})
			}
		}
		return refs, wants, nil
	}
	c, ok := state.byTenant[tenant][b.Credential]
	if !ok {
		return nil, nil, secrets.NewError(secrets.ReasonInvalidReference)
	}
	if err := checkHost(c, b.hostLookup(), b.Host, b.Finished); err != nil {
		return nil, nil, err
	}
	for _, name := range slices.Sorted(maps.Keys(c.From.Fields)) {
		wants = append(wants, secretsWant{
			secretsReadValue: secretsReadValue{Field: name}, field: c.From.Fields[name],
			base64: c.Encoding == v1alpha1.EngineCredentialEncodingBase64 && name == mainField[c.Kind],
		})
	}
	// Two fields of a credential can name one field of the secret. A reader refuses
	// a field that comes two times.
	fields := slices.Compact(slices.Sorted(maps.Values(c.From.Fields)))
	return []secrets.Ref{{Engine: c.From.Engine, Role: c.From.Role, Path: c.From.Path, Fields: fields}}, wants, nil
}

// eventName answers the name for the activity event. An id that the tenant of the
// item does not declare gives "", because the text can be anything. The build log
// still has the refusal.
func (b *secretsReadBody) eventName(state *secretsState) string {
	if b.Credential == "" {
		return b.Role
	}
	return state.byTenant[tenantOf(b.ItemPath)][b.Credential].ID
}

// tenantOf answers the first segment of the path of an item, the tenant folder.
func tenantOf(itemPath string) string {
	tenant, _, _ := strings.Cut(itemPath, "/")
	return tenant
}

// mainField is the field of each kind that the encoding of a declaration describes.
var mainField = map[string]string{
	v1alpha1.EngineCredentialUsernamePassword: "password",
	v1alpha1.EngineCredentialSecretText:       "secret",
	v1alpha1.EngineCredentialSSHPrivateKey:    "privateKey",
	v1alpha1.EngineCredentialSecretFile:       "file",
	v1alpha1.EngineCredentialCertificate:      "keystore",
	v1alpha1.EngineCredentialGitHubApp:        "privateKey",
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
	if !ok || !body.valid() {
		http.Error(w, "the body names no item, lookup, run, or reference, or it names a credential and a reference", http.StatusBadRequest)
		return
	}
	answer := a.readSecrets(ctx, state, by, &body)
	a.noteSecretRead(body.eventName(&state), &body, &answer)
	writeSecretsJSON(w, http.StatusOK, answer)
}

// readSecrets finds the references, waits for a slot, and reads.
func (a *Agent) readSecrets(ctx context.Context, state secretsState, by secrets.Subject, body *secretsReadBody) secretsReadAnswer {
	// This tenant divides the slots and finds the declaration. The gateway decides
	// the tenant of the identity.
	tenant := tenantOf(by.ItemPath)
	refs, wants, refused := body.wants(&state, tenant)
	if refused != nil {
		return refusal(refused)
	}
	slotCtx, cancel := context.WithTimeout(ctx, a.slotWait)
	release, err := a.readSlots.acquire(slotCtx, tenant, body.Resumed)
	cancel()
	if err != nil {
		a.noteFullSlots(tenant, time.Now())
		return refusal(secrets.NewError(secrets.ReasonIdentityUnavailable))
	}
	defer release()

	// The operator can change the engine or the declaration during the wait.
	if state = a.currentSecrets(); state.mode != secretsOn {
		return refusal(secrets.NewError(secrets.ReasonIdentityUnavailable))
	}
	if body.Credential != "" {
		if refs, wants, refused = body.wants(&state, tenant); refused != nil {
			return refusal(refused)
		}
	}
	reader := state.reader
	if body.Lookup == lookupProject {
		reader = state.cache
	}
	found, err := reader.Read(ctx, by, refs)
	if err != nil {
		return refusal(err)
	}
	var answer secretsReadAnswer
	for _, want := range wants {
		value := found[want.ref].Fields[want.field].Reveal()
		if want.base64 {
			// The error of the decoder holds a part of its input.
			decoded, err := base64.StdEncoding.DecodeString(string(value))
			if err != nil {
				answer = refusal(secrets.NewError(secrets.ReasonInvalidReference))
				answer.Text = "The credential " + body.Credential + " has the encoding base64, and its field " + want.Field + " is not Base64 text."
				return answer
			}
			value = decoded
		}
		want.Value = base64.StdEncoding.EncodeToString(value)
		answer.Values = append(answer.Values, want.secretsReadValue)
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
	a.noteDeclarationsAsk()
	state := a.currentSecrets()
	switch state.mode {
	case secretsOff:
		http.Error(w, "the secrets engine is off", http.StatusNotFound)
	case secretsUnknown:
		http.Error(w, "the secrets engine is not known yet", http.StatusServiceUnavailable)
	case secretsOn:
		writeSecretsJSON(w, http.StatusOK, state.declarations())
	}
}

func writeSecretsJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	// An error here means that the client is gone.
	_ = json.NewEncoder(w).Encode(body)
}
