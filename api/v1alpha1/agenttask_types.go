package v1alpha1

import (
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
)

// Trigger types of an AgentTask. The enum on AgentTaskTrigger.Type lists these
// values. The event names of a platform trigger are the trigger types of a
// TenantAgent without manual.
const (
	AgentTaskTriggerManual   = "manual"
	AgentTaskTriggerCron     = "cron"
	AgentTaskTriggerWebhook  = "webhook"
	AgentTaskTriggerForge    = "forge"
	AgentTaskTriggerPlatform = "platform"
	AgentTaskTriggerPipeline = "pipeline"
)

// Concurrency policies of an AgentTask. The enum on
// AgentTaskLimits.ConcurrencyPolicy lists these values.
const (
	AgentTaskConcurrencySkip    = "Skip"
	AgentTaskConcurrencyReplace = "Replace"
)

// AgentTaskUnattendedPullRequest is the one unattended value that names no
// tool. The other values are the tools of policy.UnattendedEligible.
const AgentTaskUnattendedPullRequest = "pull_request"

// Condition types of an AgentTask.
const (
	AgentTaskCondAccepted          = "Accepted"
	AgentTaskCondSpecValid         = "SpecValid"
	AgentTaskCondSandboxReady      = "SandboxReady"
	AgentTaskCondReachResolved     = "ReachResolved"
	AgentTaskCondUnattendedAllowed = "UnattendedAllowed"
	AgentTaskCondPaused            = "Paused"
)

// Condition reasons of an AgentTask. The first four belong to Accepted, the
// next two belong to SpecValid, and the others belong to UnattendedAllowed.
const (
	AgentTaskReasonTenantDeleted     = "TenantDeleted"
	AgentTaskReasonNamespaceNotOwned = "NamespaceNotOwned"
	AgentTaskReasonNameConflict      = "NameConflict"
	AgentTaskReasonOverLimit         = "OverLimit"
	AgentTaskReasonValid             = "Valid"
	AgentTaskReasonInvalid           = "Invalid"
	AgentTaskReasonSpecChanged       = "SpecChanged"
	AgentTaskReasonGranted           = "Granted"
	AgentTaskReasonPartiallyGranted  = "PartiallyGranted"
	AgentTaskReasonNotGranted        = "NotGranted"
	AgentTaskReasonNotRequested      = "NotRequested"
)

// Labels that the operator writes on the VarroaRoleBinding of an AgentTask.
const (
	LabelAgentTask          = "varroa.dev/agent-task"
	LabelAgentTaskNamespace = "varroa.dev/agent-task-namespace"
	LabelAgentTaskName      = "varroa.dev/agent-task-name"
)

// AgentTask is the Schema for the agent tasks API. It defines one task that
// runs a tenant image in a sandbox for one pipelines Tenant.
// +kubebuilder:resource:scope=Namespaced
// +kubebuilder:subresource:status
// +kubebuilder:printcolumn:name="TENANT",type="string",JSONPath=".spec.tenantRef.name"
// +kubebuilder:printcolumn:name="ENABLED",type="boolean",JSONPath=".spec.enabled"
// +kubebuilder:printcolumn:name="ACCEPTED",type="string",JSONPath=".status.conditions[?(@.type=='Accepted')].status"
// +kubebuilder:printcolumn:name="AGE",type="date",JSONPath=".metadata.creationTimestamp"
// +kubebuilder:validation:XValidation:rule="self.metadata.name.size() <= 40",message="metadata.name must be at most 40 characters"
// +kubebuilder:validation:XValidation:rule="self.metadata.name.matches('^[a-z0-9]([-a-z0-9]*[a-z0-9])?$')",message="metadata.name must be a DNS label"
// +kubebuilder:validation:XValidation:rule="self.spec.tenantRef == oldSelf.spec.tenantRef",message="spec.tenantRef is immutable"
type AgentTask struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   AgentTaskSpec   `json:"spec"`
	Status AgentTaskStatus `json:"status,omitempty"`
}

// AgentTaskSpec configures one agent task.
// +kubebuilder:validation:XValidation:rule="!has(self.outputs) || !has(self.outputs.pullRequest) || has(self.workspace)",message="outputs.pullRequest needs workspace"
type AgentTaskSpec struct {
	// TenantRef names the pipelines Tenant the task works for. It cannot
	// change after creation.
	TenantRef AgentTaskTenantRef `json:"tenantRef"`
	// Enabled lets the task start runs. An absent value means true.
	// +optional
	Enabled *bool `json:"enabled,omitempty"`
	// Image is the container image of a run, as name@sha256:digest with 64 hex
	// digits.
	// ---
	// The sandbox runtime accepts 512 characters.
	// +kubebuilder:validation:MaxLength=512
	// +kubebuilder:validation:XValidation:rule="self.matches('^[^@ ]+@sha256:[a-f0-9]{64}$')",message="image must hold a digest (@sha256:)"
	Image string `json:"image"`
	// Command is the command that a run starts in the image. Each item is one
	// argument.
	// ---
	// The sandbox runtime accepts 64 items, and the shim adds two. It accepts 4096
	// characters for each item.
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=62
	// +kubebuilder:validation:items:MaxLength=4096
	Command []string `json:"command"`
	// Env lists literal variables of a run. It holds no credential.
	// +listType=map
	// +listMapKey=name
	// +kubebuilder:validation:MaxItems=24
	// +optional
	Env []AgentTaskEnv `json:"env,omitempty"`
	// Goal is the text of the task. The command reads it from the task file.
	// +kubebuilder:validation:MaxLength=16384
	// +kubebuilder:validation:XValidation:rule="bytes(self).size() <= 16384",message="goal must be at most 16384 bytes"
	// +optional
	Goal string `json:"goal,omitempty"`
	// Model is copied to the task file. Varroa calls no model for a task.
	// +kubebuilder:validation:MaxLength=256
	// +optional
	Model string `json:"model,omitempty"`
	// DataSharing selects the pipeline data that a run reads with its tools. The
	// value none gives no read tool, and only logs gives log text.
	// +kubebuilder:validation:Enum=none;metadata;logs
	// +kubebuilder:default=metadata
	// +optional
	DataSharing string `json:"dataSharing,omitempty"`
	// Triggers lists the events that start a run. A manual start needs no
	// entry.
	// +kubebuilder:validation:MaxItems=8
	// +kubebuilder:validation:XValidation:rule="self.filter(t, t.type == 'pipeline').size() <= 1",message="at most one trigger can have the type pipeline"
	// +optional
	Triggers []AgentTaskTrigger `json:"triggers,omitempty"`
	// Workspace names the repository that a run gets as its work directory.
	// +optional
	Workspace *AgentTaskWorkspace `json:"workspace,omitempty"`
	// Reach lists the hosts that a run may connect to. Leave out Varroa and the
	// forge host of the workspace, because each run reaches them.
	// +kubebuilder:validation:MaxItems=32
	// +optional
	Reach []AgentTaskReach `json:"reach,omitempty"`
	// Outputs turns on the outputs that a run may make. Each one is off by default.
	// +optional
	Outputs AgentTaskOutputs `json:"outputs,omitempty"`
	// Limits bounds the runs of the task. The administrator sets a maximum for
	// timeout, cpu, and memory.
	// +optional
	Limits *AgentTaskLimits `json:"limits,omitempty"`
	// Unattended lists the writes that the task requests to make with no
	// approval. A request has no effect until an administrator grants it.
	// +listType=set
	// +kubebuilder:validation:MaxItems=4
	// +kubebuilder:validation:items:Enum=pull_request;run_pipeline;restart_run;scan_multibranch
	// +optional
	Unattended []string `json:"unattended,omitempty"`
}

// AgentTaskTenantRef names a pipelines Tenant.
type AgentTaskTenantRef struct {
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=47
	// +kubebuilder:validation:Pattern=`^[^/.]+$`
	Name string `json:"name"`
}

// AgentTaskEnv is one literal variable of a run.
type AgentTaskEnv struct {
	// Name is the variable name.
	// +kubebuilder:validation:MaxLength=256
	// +kubebuilder:validation:Pattern=`^[A-Za-z_][A-Za-z0-9_]*$`
	// +kubebuilder:validation:XValidation:rule="!self.startsWith('VARROA_')",message="an env name must not start with VARROA_"
	Name string `json:"name"`
	// Value is the literal value. A value that looks like a credential is refused.
	// ---
	// The sandbox runtime accepts 32768 characters.
	// +kubebuilder:validation:MaxLength=32768
	// +optional
	Value string `json:"value,omitempty"`
}

// AgentTaskTrigger starts a run when its event occurs.
// +kubebuilder:validation:XValidation:rule="self.type != 'cron' || has(self.schedule)",message="a cron trigger needs schedule"
// +kubebuilder:validation:XValidation:rule="self.type != 'forge' || (has(self.events) && self.events.size() > 0 && has(self.repository))",message="a forge trigger needs events and repository"
// +kubebuilder:validation:XValidation:rule="self.type != 'platform' || (has(self.events) && self.events.size() > 0 && self.events.all(e, e in ['run.failed', 'run.interrupted', 'cron.missed', 'signature.refused', 'scan.failed', 'lock.held', 'placement.moved']))",message="a platform trigger needs events from the platform event list"
// +kubebuilder:validation:XValidation:rule="!has(self.debounce) || self.type == 'platform'",message="debounce is allowed only on a platform trigger"
// +kubebuilder:validation:XValidation:rule="!has(self.jobs) || self.type == 'pipeline'",message="jobs is allowed only on a pipeline trigger"
// +kubebuilder:validation:XValidation:rule="!has(self.debounce) || (duration(self.debounce) >= duration('1m') && duration(self.debounce) <= duration('24h'))",message="debounce must be between 1m and 24h"
type AgentTaskTrigger struct {
	// Type selects what starts a run: a person, a schedule, a request to the
	// webhook path of the task, a forge event, an event of Varroa, or a build of
	// the tenant. The type pipeline has no effect until Varroa has the pipeline
	// step that starts a task.
	// +kubebuilder:validation:Enum=manual;cron;webhook;forge;platform;pipeline
	Type string `json:"type"`
	// Schedule is the five-field cron schedule of a cron trigger, such as
	// 0 6 * * 1.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=256
	// +optional
	Schedule string `json:"schedule,omitempty"`
	// TimeZone is the IANA time zone of Schedule. An empty value means UTC.
	// +kubebuilder:validation:MaxLength=64
	// +optional
	TimeZone string `json:"timeZone,omitempty"`
	// Events lists the event names of a forge or a platform trigger. The forge
	// events are pull_request.opened, pull_request.synchronize,
	// pull_request.reopened, issue_comment.created, and push. The platform events
	// are run.failed, run.interrupted, cron.missed, signature.refused,
	// scan.failed, lock.held, and placement.moved.
	// +listType=set
	// +kubebuilder:validation:MaxItems=16
	// +kubebuilder:validation:items:MaxLength=64
	// +optional
	Events []string `json:"events,omitempty"`
	// Repository is the https URL of the repository of a forge trigger.
	// +kubebuilder:validation:Pattern=`^https://`
	// +kubebuilder:validation:MaxLength=2048
	// +optional
	Repository string `json:"repository,omitempty"`
	// Debounce is the minimum gap between two runs for one item of a platform
	// trigger, such as 30m. An absent value means 10m.
	// +optional
	Debounce *metav1.Duration `json:"debounce,omitempty"`
	// Jobs lists the job paths of the tenant that a pipeline trigger allows, such
	// as app/main. An entry that ends with /* matches each job below that folder.
	// An empty list matches each job of the tenant.
	// +kubebuilder:validation:MaxItems=32
	// +kubebuilder:validation:items:MinLength=1
	// +optional
	Jobs []string `json:"jobs,omitempty"`
}

// AgentTaskWorkspace names the repository of a run.
type AgentTaskWorkspace struct {
	// Repository is the repository URL. Only https is accepted.
	// +kubebuilder:validation:Pattern=`^https://`
	// +kubebuilder:validation:MaxLength=2048
	Repository string `json:"repository"`
	// Ref is the branch, the tag, or the commit to check out. An empty value
	// means the default branch.
	// +kubebuilder:validation:MaxLength=255
	// +optional
	Ref string `json:"ref,omitempty"`
}

// AgentTaskReach names one host that a run may connect to.
// +kubebuilder:validation:XValidation:rule="!has(self.passthrough) || !self.passthrough || !has(self.credential)",message="a passthrough reach entry must not hold a credential"
type AgentTaskReach struct {
	// Host is a DNS name. A leading *. matches one label.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	// +kubebuilder:validation:Pattern=`^(\*\.)?[A-Za-z0-9]([A-Za-z0-9-]{0,61}[A-Za-z0-9])?(\.[A-Za-z0-9]([A-Za-z0-9-]{0,61}[A-Za-z0-9])?)*$`
	Host string `json:"host"`
	// Port is the port of the host. The default is the same for http.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=65535
	// +kubebuilder:default=443
	// +optional
	Port int32 `json:"port,omitempty"`
	// Scheme is https, or http for a host that the administrator allows.
	// +kubebuilder:validation:Enum=https;http
	// +kubebuilder:default=https
	// +optional
	Scheme string `json:"scheme,omitempty"`
	// Passthrough sends the TLS connection of the run to the host unchanged.
	// +optional
	Passthrough bool `json:"passthrough,omitempty"`
	// Env names a variable that gets a placeholder value, for a program that
	// needs a key variable.
	// +kubebuilder:validation:MaxLength=256
	// +kubebuilder:validation:Pattern=`^[A-Za-z_][A-Za-z0-9_]*$`
	// +kubebuilder:validation:XValidation:rule="!self.startsWith('VARROA_')",message="a reach env name must not start with VARROA_"
	// +optional
	Env string `json:"env,omitempty"`
	// AllowForks keeps the credential in a run of a fork pull request.
	// +optional
	AllowForks bool `json:"allowForks,omitempty"`
	// Credential names the value that the egress gateway puts in a request
	// header. The sandbox never holds the value.
	// +optional
	Credential *AgentTaskReachCredential `json:"credential,omitempty"`
}

// AgentTaskReachCredential names a credential and the header that carries it.
// +kubebuilder:validation:XValidation:rule="has(self.secretRef) != has(self.engineCredential)",message="a reach credential needs exactly one of secretRef and engineCredential"
type AgentTaskReachCredential struct {
	// SecretRef names a Secret key in the agent namespace of the Tenant. The
	// annotation varroa.dev/allowed-hosts of the Secret must name the host.
	// +optional
	SecretRef *AgentTaskSecretRef `json:"secretRef,omitempty"`
	// EngineCredential is the id of a declaration in spec.pipelines.secrets of the
	// Tenant. The declaration needs the use agentTask, the kind secretText, and the
	// host in its allowedHosts.
	// +kubebuilder:validation:MaxLength=128
	// +kubebuilder:validation:Pattern=`^[A-Za-z0-9._-]{1,128}$`
	// +optional
	EngineCredential string `json:"engineCredential,omitempty"`
	// Header is the request header that carries the value.
	// +kubebuilder:validation:MaxLength=128
	// +kubebuilder:validation:Pattern=`^[A-Za-z0-9_-]+$`
	// +kubebuilder:default=Authorization
	// +optional
	Header string `json:"header,omitempty"`
	// Prefix goes before the value in the header. An empty string means no
	// prefix.
	// ---
	// The field is a pointer, so a client can send the empty string.
	// +kubebuilder:validation:MaxLength=64
	// +kubebuilder:default="Bearer "
	// +optional
	Prefix *string `json:"prefix,omitempty"`
}

// AgentTaskSecretRef names one key of a Secret.
type AgentTaskSecretRef struct {
	// Name is the name of the Secret.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	Name string `json:"name"`
	// Key is the key in the Secret.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	Key string `json:"key"`
}

// AgentTaskOutputs turns on the outputs of a task.
type AgentTaskOutputs struct {
	// Notes allows a run to write notes on builds and jobs.
	// +optional
	Notes bool `json:"notes,omitempty"`
	// Issues allows a run to open issues on a forge.
	// +optional
	Issues *AgentTaskIssues `json:"issues,omitempty"`
	// Webhook allows a run to send a message to the tenant webhook.
	// +optional
	Webhook bool `json:"webhook,omitempty"`
	// Review allows a run to review the pull request that started it.
	// +optional
	Review bool `json:"review,omitempty"`
	// PullRequest lets Varroa open a pull request from the commits of a run.
	// It needs a workspace.
	// +optional
	PullRequest *AgentTaskPullRequest `json:"pullRequest,omitempty"`
}

// AgentTaskIssues names the repository and the forge of issues.
type AgentTaskIssues struct {
	// Repo is the repository URL. Only https is accepted.
	// +kubebuilder:validation:Pattern=`^https://`
	// +kubebuilder:validation:MaxLength=2048
	Repo string `json:"repo"`
	// Forge selects the forge kind of Repo.
	// +kubebuilder:validation:Enum=github;gitea
	Forge string `json:"forge"`
	// Labels lists the labels of each issue.
	// +kubebuilder:validation:MaxItems=16
	// +kubebuilder:validation:items:MaxLength=50
	// +optional
	Labels []string `json:"labels,omitempty"`
}

// AgentTaskPullRequest configures the pull request of a run.
type AgentTaskPullRequest struct {
	// Base is the target branch. An empty value means the default branch.
	// +kubebuilder:validation:MaxLength=255
	// +optional
	Base string `json:"base,omitempty"`
	// FollowUps lets events start more runs for the pull request of this task.
	// +optional
	FollowUps *AgentTaskFollowUps `json:"followUps,omitempty"`
}

// AgentTaskFollowUps lists the events that start a run for an open pull request of the
// task with no person.
type AgentTaskFollowUps struct {
	// Causes are the events. The cause pipeline has no effect until Varroa has the
	// pipeline step that starts a task.
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:items:Enum=build_failed;changes_requested;conflict;pipeline
	// +listType=set
	Causes []string `json:"causes"`
}

// AgentTaskLimits bounds the runs of a task.
// +kubebuilder:validation:XValidation:rule="!has(self.timeout) || duration(self.timeout) > duration('0s')",message="limits.timeout must be more than 0s"
type AgentTaskLimits struct {
	// Timeout ends a run after this time, such as 45m or 2h. An absent value
	// means 30m.
	// +optional
	Timeout *metav1.Duration `json:"timeout,omitempty"`
	// CPU is the processor limit of a run, such as 500m or 2. An absent value
	// means 1.
	// +optional
	CPU resource.Quantity `json:"cpu,omitzero"`
	// Memory is the memory limit of a run, such as 512Mi or 2Gi. An absent value
	// means 1Gi.
	// +optional
	Memory resource.Quantity `json:"memory,omitzero"`
	// Concurrency is the number of runs in the state running at one time.
	// ---
	// The maximum equals agent.MaxRunningSessions.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=3
	// +kubebuilder:default=1
	// +optional
	Concurrency int32 `json:"concurrency,omitempty"`
	// RunsPerDay is the number of runs in one UTC day.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:default=50
	// +optional
	RunsPerDay int32 `json:"runsPerDay,omitempty"`
	// ConcurrencyPolicy selects what a start does at the concurrency limit. Skip
	// starts no run, and Replace cancels the oldest run.
	// +kubebuilder:validation:Enum=Skip;Replace
	// +kubebuilder:default=Skip
	// +optional
	ConcurrencyPolicy string `json:"concurrencyPolicy,omitempty"`
}

// AgentTaskStatus reports the state of one agent task. The status ticker of the
// agent runner is its one writer.
type AgentTaskStatus struct {
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty"`
	// LastRun names the most recent run.
	// +optional
	LastRun *AgentTaskLastRun `json:"lastRun,omitempty"`
	// NextFire is the next fire time of the cron triggers.
	// +optional
	NextFire *metav1.Time `json:"nextFire,omitempty"`
	// BoundTenant names the Tenant object that the task belongs to.
	// +optional
	BoundTenant *AgentTaskBoundTenant `json:"boundTenant,omitempty"`
	// ObservedGeneration is the metadata.generation the last pass saw.
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`
}

// AgentTaskLastRun names the most recent run of an agent task.
type AgentTaskLastRun struct {
	ID      string      `json:"id"`
	Trigger string      `json:"trigger"`
	State   string      `json:"state"`
	At      metav1.Time `json:"at"`
}

// AgentTaskBoundTenant names one Tenant object by its name and its UID.
type AgentTaskBoundTenant struct {
	Name string    `json:"name"`
	UID  types.UID `json:"uid"`
}

// AgentTaskList contains a list of AgentTask objects.
type AgentTaskList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []AgentTask `json:"items"`
}
