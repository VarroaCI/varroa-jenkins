// Package validate holds the content rules of an AgentTask that the CRD cannot
// express, and the maximum limits that the chart sets. The write routes, the
// status ticker, and the start of a run call it, so each applies one rule set.
package validate

import (
	"fmt"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	v2 "github.com/varroaci/varroa-jenkins/internal/agent/sandbox/v2"
	"github.com/varroaci/varroa-jenkins/internal/forgeurl"
)

// Environment variables that OptionsFromEnv reads. The chart sets each of them
// on the BFF, the agent runner, and the operator.
const (
	EnvMaxTimeout           = "VARROA_AGENT_TASKS_MAX_TIMEOUT"
	EnvMaxCPU               = "VARROA_AGENT_TASKS_MAX_CPU"
	EnvMaxMemory            = "VARROA_AGENT_TASKS_MAX_MEMORY"
	EnvAllowedInternalHosts = "VARROA_AGENT_TASKS_ALLOWED_INTERNAL_HOSTS"
	EnvDashboardURL         = "VARROA_DASHBOARD_URL"
)

const (
	defaultMaxTimeout = 4 * time.Hour
	defaultMaxCPU     = "2"
	defaultMaxMemory  = "4Gi"

	// The limits of a run that sets none. AgentTaskLimits states these values.
	defaultTimeout = 30 * time.Minute
	defaultCPU     = "1"
	defaultMemory  = "1Gi"

	// reservedEnvPrefix starts each variable that Varroa sets in a sandbox.
	reservedEnvPrefix = "VARROA_"
	// defaultPort is the port of a reach entry that names none.
	defaultPort = 443
	// maxPipelineJobs is the largest list of jobs of a pipeline trigger. The CRD
	// holds the same number.
	maxPipelineJobs = 32

	// The largest sizes that Agent Substrate accepts, in characters. The CRD holds
	// the same numbers.
	maxImageLength       = 512
	maxCommandItemLength = 4096
	maxEnvValueLength    = 32768
)

// imagePattern is the image rule of the CRD.
var imagePattern = regexp.MustCompile(`^[^@ ]+@sha256:[a-f0-9]{64}$`)

// forgeEvents lists each event name that the forge door maps. A trigger with
// another name never starts a run.
var forgeEvents = []string{
	"pull_request.opened", "pull_request.synchronize", "pull_request.reopened",
	"issue_comment.created", "push",
}

// ForgeEvents returns the event names that a forge trigger can hold.
func ForgeEvents() []string { return slices.Clone(forgeEvents) }

// Options holds the limits and the host rules of one install.
type Options struct {
	MaxTimeout           time.Duration
	MaxCPU               resource.Quantity
	MaxMemory            resource.Quantity
	AllowedInternalHosts []string
	// DashboardHost is the host of the dashboard URL. Empty skips its check.
	DashboardHost string
}

// Problem is one refused field. Message names the entry and never holds an env
// value.
type Problem struct {
	Field   string
	Message string
}

// OptionsFromEnv reads the options of this process. The BFF, the agent runner,
// and the operator build their Options only with this function. An empty
// variable takes the chart default.
func OptionsFromEnv() (Options, error) {
	o := Options{MaxTimeout: defaultMaxTimeout}
	if raw := os.Getenv(EnvMaxTimeout); raw != "" {
		d, err := time.ParseDuration(raw)
		if err != nil {
			return Options{}, fmt.Errorf("%s: %w", EnvMaxTimeout, err)
		}
		o.MaxTimeout = d
	}
	if o.MaxTimeout <= 0 {
		return Options{}, fmt.Errorf("%s must be more than 0s", EnvMaxTimeout)
	}
	var err error
	if o.MaxCPU, err = quantityEnv(EnvMaxCPU, defaultMaxCPU); err != nil {
		return Options{}, err
	}
	if o.MaxMemory, err = quantityEnv(EnvMaxMemory, defaultMaxMemory); err != nil {
		return Options{}, err
	}
	for _, h := range strings.Split(os.Getenv(EnvAllowedInternalHosts), ",") {
		if h = strings.TrimSpace(h); h != "" {
			o.AllowedInternalHosts = append(o.AllowedInternalHosts, normalizeHost(h))
		}
	}
	if raw := os.Getenv(EnvDashboardURL); raw != "" {
		u, err := url.Parse(raw)
		if err != nil {
			return Options{}, fmt.Errorf("%s: %w", EnvDashboardURL, err)
		}
		o.DashboardHost = normalizeHost(u.Hostname())
	}
	return o, nil
}

func quantityEnv(name, def string) (resource.Quantity, error) {
	raw := os.Getenv(name)
	if raw == "" {
		raw = def
	}
	q, err := resource.ParseQuantity(raw)
	if err != nil {
		return resource.Quantity{}, fmt.Errorf("%s: %w", name, err)
	}
	if q.Sign() <= 0 {
		return resource.Quantity{}, fmt.Errorf("%s must be more than 0", name)
	}
	return q, nil
}

// Clamp returns a copy of l whose timeout, cpu, and memory are at most their
// maximum. An absent, zero, or negative value becomes the default, which the
// maximum also limits. The chart maximum is not an admission rule, so a stored
// object can hold a higher value.
func Clamp(l v1alpha1.AgentTaskLimits, o Options) v1alpha1.AgentTaskLimits {
	out := *l.DeepCopy()
	if out.Timeout == nil || out.Timeout.Duration <= 0 {
		out.Timeout = &metav1.Duration{Duration: defaultTimeout}
	}
	if out.CPU.Sign() <= 0 {
		out.CPU = resource.MustParse(defaultCPU)
	}
	if out.Memory.Sign() <= 0 {
		out.Memory = resource.MustParse(defaultMemory)
	}
	if out.Timeout.Duration > o.MaxTimeout {
		out.Timeout = &metav1.Duration{Duration: o.MaxTimeout}
	}
	if out.CPU.Cmp(o.MaxCPU) > 0 {
		out.CPU = o.MaxCPU.DeepCopy()
	}
	if out.Memory.Cmp(o.MaxMemory) > 0 {
		out.Memory = o.MaxMemory.DeepCopy()
	}
	return out
}

// Spec returns each problem of a task spec. The result is empty for a valid
// spec. It is in the order image, command, env, triggers, limits, workspace, reach.
func Spec(spec *v1alpha1.AgentTaskSpec, o Options) []Problem {
	var out []Problem
	add := func(field, format string, args ...any) {
		out = append(out, Problem{Field: field, Message: fmt.Sprintf(format, args...)})
	}
	if !imagePattern.MatchString(spec.Image) {
		add("image", "the image must hold a digest (@sha256:)")
	}
	checkLength(add, "image", spec.Image, maxImageLength)
	for i, item := range spec.Command {
		checkLength(add, fmt.Sprintf("command[%d]", i), item, maxCommandItemLength)
	}
	for i, e := range spec.Env {
		field := fmt.Sprintf("env[%d]", i)
		if strings.HasPrefix(e.Name, reservedEnvPrefix) {
			add(field+".name", "the env entry %q has the reserved prefix %s", e.Name, reservedEnvPrefix)
		}
		if v2.LooksLikeCredential(e.Value) {
			add(field+".value", "the value of the env entry %q looks like a credential", e.Name)
		}
		checkLength(add, field+".value", e.Value, maxEnvValueLength)
	}
	pipelines := 0
	for i, t := range spec.Triggers {
		field := fmt.Sprintf("triggers[%d]", i)
		if t.Jobs != nil && t.Type != v1alpha1.AgentTaskTriggerPipeline {
			add(field+".jobs", "jobs is allowed only on a pipeline trigger")
		}
		switch t.Type {
		case v1alpha1.AgentTaskTriggerCron:
			if _, _, err := Cron(t.Schedule, t.TimeZone); err != nil {
				add(field+".schedule", "%v", err)
			}
		case v1alpha1.AgentTaskTriggerForge:
			if _, err := forgeurl.NormalizeRepoURL(t.Repository); err != nil {
				add(field+".repository", "%v", err)
			}
			for _, e := range t.Events {
				if !slices.Contains(forgeEvents, e) {
					add(field+".events", "the forge event %q is not one of %s", e, strings.Join(forgeEvents, ", "))
				}
			}
		case v1alpha1.AgentTaskTriggerPipeline:
			if pipelines++; pipelines > 1 {
				add(field+".type", "at most one trigger can have the type pipeline")
			}
			if len(t.Jobs) > maxPipelineJobs {
				add(field+".jobs", "the list holds %d jobs, above the maximum %d", len(t.Jobs), maxPipelineJobs)
			}
			// One problem is enough, because a request can hold many empty entries.
			if j := slices.Index(t.Jobs, ""); j >= 0 {
				add(fmt.Sprintf("%s.jobs[%d]", field, j), "the job path is empty")
			}
		}
	}
	if l := spec.Limits; l != nil {
		if l.Timeout != nil && l.Timeout.Duration < 0 {
			add("limits.timeout", "the timeout %s is negative", l.Timeout.Duration)
		}
		if l.Timeout != nil && l.Timeout.Duration > o.MaxTimeout {
			add("limits.timeout", "the timeout %s is above the maximum %s", l.Timeout.Duration, o.MaxTimeout)
		}
		checkQuantity(add, "limits.cpu", l.CPU, o.MaxCPU)
		checkQuantity(add, "limits.memory", l.Memory, o.MaxMemory)
	}
	workspaceHost := ""
	if w := spec.Workspace; w != nil {
		repo, err := forgeurl.NormalizeRepoURL(w.Repository)
		if err != nil {
			add("workspace.repository", "%v", err)
		} else if workspaceHost, err = WorkspaceHost(repo.Host, o); err != nil {
			add("workspace.repository", "the forge host %q: %v", repo.Host, err)
		}
	}
	checkReach(add, spec.Reach, workspaceHost, o)
	return out
}

// checkLength counts characters, as the CRD and Agent Substrate do. The message
// never holds the value.
func checkLength(add func(field, format string, args ...any), field, value string, maximum int) {
	if n := utf8.RuneCountInString(value); n > maximum {
		add(field, "the value has %d characters, above the maximum %d", n, maximum)
	}
}

func checkQuantity(add func(field, format string, args ...any), field string, got, maximum resource.Quantity) {
	if got.Sign() < 0 {
		add(field, "the value %s is negative", got.String())
	}
	if got.Cmp(maximum) > 0 {
		add(field, "the value %s is above the maximum %s", got.String(), maximum.String())
	}
}
