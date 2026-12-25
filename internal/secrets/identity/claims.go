package identity

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"unicode"
	"unicode/utf8"
)

const (
	// MaxSubBytes is the longest sub claim. A longer text ends with its hash.
	MaxSubBytes = 255
	// MaxRequestString is the longest string of a request, in bytes.
	MaxRequestString = 1024
	// UnknownTenant is the upstream_tenant of a run whose starter Varroa cannot
	// prove. No Tenant can have this name.
	UnknownTenant = "~unknown"
)

// longSubPrefix is the part of a long sub that stays. The text up to the purpose
// is shorter, so a rule on the start of sub always works.
const longSubPrefix = 190

// shortSubSuffix is the length of the "~" and the hash of a short sub.
const shortSubSuffix = 1 + 2*sha256.Size

// The values of Subject.Script.
const (
	ScriptRepository = "repository"
	ScriptJob        = "job"
	ScriptReplaced   = "replaced"
)

// The values of Subject.RefType.
const (
	RefBranch        = "branch"
	RefTag           = "tag"
	RefChangeRequest = "change_request"
)

// Facts is what the recorder knows about one read after its checks.
type Facts struct {
	// Cluster comes from the bus subject of the request.
	Cluster string
	Subject Subject
	// UpstreamTenant is the tenant that started the run. Only a run has it.
	UpstreamTenant string
	// ReplayedRef is the ref of the build that a person replays. Subject.Ref and
	// Subject.RefType are empty when it is set.
	ReplayedRef string
}

// Claims is the body of one identity. A claim that the purpose does not name is
// absent. The signer fills the first six fields.
type Claims struct {
	Issuer    string `json:"iss"`
	Audience  string `json:"aud"`
	IssuedAt  int64  `json:"iat"`
	NotBefore int64  `json:"nbf"`
	Expiry    int64  `json:"exp"`
	ID        string `json:"jti"`

	Sub            string  `json:"sub"`
	Cluster        string  `json:"cluster"`
	Purpose        Purpose `json:"purpose"`
	Tenant         string  `json:"tenant,omitempty"`
	Job            string  `json:"job,omitempty"`
	RefType        string  `json:"ref_type,omitempty"`
	Ref            string  `json:"ref,omitempty"`
	ReplayedRef    string  `json:"replayed_ref,omitempty"`
	Fork           string  `json:"fork,omitempty"`
	Repository     string  `json:"repository,omitempty"`
	Script         string  `json:"script,omitempty"`
	RunID          string  `json:"run_id,omitempty"`
	UpstreamTenant string  `json:"upstream_tenant,omitempty"`
	Task           string  `json:"task,omitempty"`
	ModelProvider  string  `json:"model_provider,omitempty"`
}

// BuildClaims returns the claims of the row that the purpose and the ref of f
// select. It refuses a value that is absent, too long, or not clean text. An error
// names a claim and holds no value.
func BuildClaims(f Facts) (Claims, error) {
	if err := CheckStrings(f.Cluster, f.UpstreamTenant, f.ReplayedRef); err != nil {
		return Claims{}, err
	}
	s := f.Subject
	if err := s.Check(); err != nil {
		return Claims{}, err
	}
	c := Claims{Cluster: f.Cluster, Purpose: s.Purpose}
	need := map[string]string{"cluster": f.Cluster}
	tenant := func() { c.Tenant, need["tenant"] = s.Tenant, s.Tenant }
	job := func() { tenant(); c.Job, need["job"], c.Repository = s.Job, s.Job, s.Repository }
	fork := func() { c.Fork, need["fork"] = s.Fork, s.Fork }
	run := func() {
		c.Script, need["script"] = s.Script, s.Script
		c.RunID, need["run_id"] = s.RunID, s.RunID
		c.UpstreamTenant, need["upstream_tenant"] = f.UpstreamTenant, f.UpstreamTenant
	}
	ref := func() {
		if s.Ref == "" && s.RefType == "" {
			return
		}
		c.Ref, need["ref"] = s.Ref, s.Ref
		c.RefType, need["ref_type"] = s.RefType, s.RefType
		fork()
	}
	replaced := s.Script == ScriptReplaced

	switch s.Purpose {
	case PurposeBuild:
		if replaced {
			return Claims{}, errors.New("a replaced script has the purpose replay")
		}
		job()
		run()
		ref()
	case PurposeReplay:
		if !replaced || s.Ref != "" || s.RefType != "" {
			return Claims{}, errors.New("a replay has a replaced script and no ref")
		}
		job()
		c.Script = s.Script
		// A lookup that names no run knows no run and no starter.
		if s.RunID != "" || f.UpstreamTenant != "" {
			run()
		}
		if f.ReplayedRef != "" {
			c.ReplayedRef = f.ReplayedRef
			fork()
		}
	case PurposeJob:
		job()
		ref()
	case PurposeProject:
		job()
	case PurposeForge:
		tenant()
	case PurposeAgentTask:
		tenant()
		fork()
		c.Task, need["task"] = s.Task, s.Task
	case PurposeAssistant:
		c.ModelProvider, need["model_provider"] = s.ModelProvider, s.ModelProvider
	default:
		return Claims{}, errors.New("the purpose is not known")
	}
	for name, value := range need {
		if value == "" {
			return Claims{}, fmt.Errorf("the claim %s has no value", name)
		}
	}
	// A segment of sub ends at a colon. Only the ref is last and can hold one.
	for _, v := range []string{c.Cluster, c.Tenant, c.Job, c.Task} {
		if strings.Contains(v, ":") {
			return Claims{}, errors.New("a name holds a colon")
		}
	}
	c.Sub = BuildSub(f)
	return c, nil
}

// BuildSub returns the sub claim of f.
func BuildSub(f Facts) string {
	s := f.Subject
	parts := []string{"cluster", f.Cluster}
	add := func(name, value string) { parts = append(parts, name, value) }

	switch s.Purpose {
	case PurposeAssistant:
		add("purpose", string(s.Purpose))
		add("model_provider", s.ModelProvider)
		return shortSub(strings.Join(parts, ":"))
	case PurposeForge:
		add("tenant", s.Tenant)
		add("purpose", string(s.Purpose))
		return shortSub(strings.Join(parts, ":"))
	case PurposeAgentTask:
		add("tenant", s.Tenant)
		add("fork", s.Fork)
		add("purpose", string(s.Purpose))
		add("task", s.Task)
		return shortSub(strings.Join(parts, ":"))
	}
	add("tenant", s.Tenant)
	hasRef := s.Ref != "" && s.Purpose != PurposeProject
	if hasRef || f.ReplayedRef != "" {
		add("fork", s.Fork)
	}
	add("purpose", string(s.Purpose))
	add("job", s.Job)
	switch {
	case f.ReplayedRef != "":
		add("replayed", f.ReplayedRef)
	case hasRef:
		add("ref_type", s.RefType)
		add("ref", s.Ref)
	}
	return shortSub(strings.Join(parts, ":"))
}

// shortSub keeps the start of a long text and adds the hash of the whole text, so
// two long names never give one sub. A job name can hold "~", so a text that looks
// like a short sub is shortened too. No other text then equals a short sub.
func shortSub(sub string) string {
	if len(sub) <= MaxSubBytes && !looksShort(sub) {
		return sub
	}
	cut := longSubPrefix
	for cut > 0 && !utf8.RuneStart(sub[cut]) {
		cut--
	}
	sum := sha256.Sum256([]byte(sub))
	return sub[:cut] + "~" + hex.EncodeToString(sum[:])
}

// looksShort reports whether sub has the form of a result of shortSub. The cut of
// shortSub moves back by less than utf8.UTFMax bytes.
func looksShort(sub string) bool {
	tail := len(sub) - shortSubSuffix
	if tail <= longSubPrefix-utf8.UTFMax || tail > longSubPrefix || sub[tail] != '~' {
		return false
	}
	return strings.Trim(sub[tail+1:], "0123456789abcdef") == ""
}

// Check refuses a Subject with a string that cannot be a claim.
func (s Subject) Check() error {
	if err := CheckStrings(string(s.Purpose), s.Tenant, s.ItemPath, s.Job, s.RefType, s.Ref, s.Fork,
		s.Repository, s.Script, s.RunID, s.Task, s.ModelProvider); err != nil {
		return err
	}
	switch s.Fork {
	case "", "true", "false":
	default:
		return errors.New("the value of fork is not true or false")
	}
	switch s.RefType {
	case "", RefBranch, RefTag, RefChangeRequest:
	default:
		return errors.New("the value of ref_type is not known")
	}
	switch s.Script {
	case "", ScriptRepository, ScriptJob, ScriptReplaced:
	default:
		return errors.New("the value of script is not known")
	}
	return nil
}

// CheckStrings refuses a string that is longer than MaxRequestString, is not
// valid UTF-8, or holds a control character. The error holds no part of it.
func CheckStrings(values ...string) error {
	for _, v := range values {
		switch {
		case len(v) > MaxRequestString:
			return errors.New("a string of the request is too long")
		case !utf8.ValidString(v):
			return errors.New("a string of the request is not valid UTF-8")
		case strings.ContainsFunc(v, unicode.IsControl):
			return errors.New("a string of the request holds a control character")
		}
	}
	return nil
}
