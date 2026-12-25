package recordstore

import (
	"encoding/json"
	"fmt"
	"time"

	"github.com/varroaci/varroa-jenkins/internal/bus"
)

// Ledger-action kinds. trigger_run has two producers: the cross-tenant
// responder's build kind (a step call) and the upstream fan-out.
const (
	LedgerActionCancelRun  = "cancel_run"
	LedgerActionRetryRun   = "retry_run"
	LedgerActionWakeCell   = "wake_cell"
	LedgerActionTriggerRun = "trigger_run"
	LedgerActionResumeRun  = "resume_run"
	// LedgerActionReleaseAgents asks the operator to delete the agent pods
	// of a run the recorder ended. The pods can hold nodes that only that
	// run's resume could adopt, so they wait for the run's terminal mark.
	LedgerActionReleaseAgents = "release_agents"
	// LedgerActionReleaseInstanceAgents asks the operator to delete the idle
	// agent pods of a cell instance that the operator confirmed gone. The
	// action names the nodes a resume can still adopt, and those pods stay.
	LedgerActionReleaseInstanceAgents = "release_instance_agents"
	// LedgerActionEndCommitStatus asks the operator to end the pending
	// commit statuses of a build that no branch-source plugin ends. The
	// recorder publishes it for a run it ended, and for a completed run
	// whose branch job lost its source.
	LedgerActionEndCommitStatus = "end_commit_status"
	// LedgerActionRestoreCommitStatus asks the operator to put the result
	// of the newest run of a job and a revision back on the commit. Two runs
	// of one job and one revision share each forge status context, and an
	// older run can write its result last.
	LedgerActionRestoreCommitStatus = "restore_commit_status"
)

// LedgerActionRecorder is the literal actor value the recorder sets when
// it publishes an action on its own decision, with no requesting
// principal behind it.
const LedgerActionRecorder = "varroa-recorder"

// LedgerAction is the envelope the recorder publishes on
// bus.LedgerActionSubject. Kind, Cluster, Namespace, Controller, and
// Actor are common to every kind. The extra fields below apply only to
// the kind that names them; a field an action's kind does not use stays
// at its zero value and is omitted from the JSON.
type LedgerAction struct {
	Kind       string `json:"kind"`
	Cluster    string `json:"cluster"`
	Namespace  string `json:"namespace"`
	Controller string `json:"controller"`
	Actor      string `json:"actor"`

	// RunID, JobPath, and BuildNumber apply to cancel_run.
	RunID       string `json:"run_id,omitempty"`
	JobPath     string `json:"job_path,omitempty"`
	BuildNumber *int64 `json:"build_number,omitempty"`

	// IntentKey and Parameters apply to retry_run and trigger_run,
	// alongside RunID and JobPath above.
	IntentKey  string          `json:"intent_key,omitempty"`
	Parameters json.RawMessage `json:"parameters,omitempty"`

	// ParameterDefinitions applies to retry_run and trigger_run. It holds
	// the recorded definition of each name in Parameters. A new cell pod
	// does not know the parameters of a Jenkinsfile before the first build
	// of the job, and without a definition it drops the value.
	ParameterDefinitions []StoredRunInputParameter `json:"parameter_definitions,omitempty"`

	// Instance, Files, and Deadline apply to resume_run alone. Instance
	// names the cell instance that must adopt the run. Instance also names
	// the gone cell instance of release_instance_agents, for the log only.
	// Files lists the
	// run's stored state files, because the operator holds no database
	// connection and cannot read them itself.
	//
	// Deadline is the moment the resume stops being useful, which is
	// the run's own stored deadline. It travels with the action because
	// a command can wait in a queue: a command that arrives after this
	// moment must restore nothing, and the target has no other way to
	// know that the recorder already gave up.
	Instance string       `json:"instance,omitempty"`
	Files    []ResumeFile `json:"files,omitempty"`
	Deadline *time.Time   `json:"deadline,omitempty"`

	// LogNextSeq applies to resume_run alone. It is the next console
	// log sequence that the gateway accepts for the run, read from the
	// stored log. The target has no local copy of the log, so without
	// this value it starts again at 0, and the gateway drops every chunk
	// at or below the sequence it already stored. 0 sends no value.
	LogNextSeq int64 `json:"log_next_seq,omitempty"`

	// Tenant, AgentNamespace, and AgentPods apply to release_agents
	// alone. AgentPods names the Jenkins agent node names of the run,
	// which equal the agent pod names. The operator deletes only the
	// pods of Tenant in AgentNamespace whose names it finds in AgentPods.
	Tenant         string   `json:"tenant,omitempty"`
	AgentNamespace string   `json:"agent_namespace,omitempty"`
	AgentPods      []string `json:"agent_pods,omitempty"`

	// KeepPods and RefreshedBefore apply to release_instance_agents, along
	// with Tenant, AgentNamespace, and Instance above. KeepPods names every
	// agent node that a RUNNING or heartbeat-lost run of Tenant stores, so
	// a resume can still adopt it. RefreshedBefore is the instance's
	// ConfirmedGoneAt. The operator deletes only a pod of Tenant in
	// AgentNamespace that is not in KeepPods, whose last refresh is at or
	// before RefreshedBefore, and that no live JVM refreshed for three
	// minutes.
	KeepPods        []string   `json:"keep_pods,omitempty"`
	RefreshedBefore *time.Time `json:"refreshed_before,omitempty"`

	// Repo, Revision, Reason, and Result apply to end_commit_status,
	// along with RunID, JobPath, BuildNumber, and Tenant above. Repo is the
	// repository URL of the run and Revision its commit SHA. Reason is the
	// synthetic end reason of a run the recorder ended. Result is the
	// Jenkins result of a completed run whose branch job lost its branch
	// source. An end_commit_status action sets exactly one of Reason and
	// Result.
	//
	// restore_commit_status uses RunID, JobPath, BuildNumber, Tenant, Repo,
	// Revision, and Result of the newest run, plus SupersededBuilds. The
	// operator writes only a context whose latest status names one of the
	// SupersededBuilds.
	Repo             string  `json:"repo,omitempty"`
	Revision         string  `json:"revision,omitempty"`
	Reason           string  `json:"reason,omitempty"`
	Result           string  `json:"result,omitempty"`
	SupersededBuilds []int64 `json:"superseded_builds,omitempty"`
}

// ResumeFile is one stored state file of a resume action: the path under
// the Jenkins home, and the epoch and generation of the object that
// holds it. The run-state object key carries both numbers, so a path
// alone names no object.
type ResumeFile struct {
	RelPath  string `json:"relpath"`
	Epoch    int64  `json:"epoch"`
	StateGen int64  `json:"state_gen"`
}

// PublishLedgerAction marshals action and publishes it on
// bus.LedgerActionSubject(action.Cluster) as core NATS, at most once.
// action.Cluster must name the cluster of the target cell, because only
// that cluster's operator subscribes to the subject. A publish with no
// operator leader subscribing is lost; the recorder never republishes it.
// A publish the server denies returns no error here. The bus counts it on
// varroa.bus.permission_violations.
func PublishLedgerAction(conn *bus.Conn, action LedgerAction) error {
	if action.Cluster == "" {
		return fmt.Errorf("publish ledger action %s: empty cluster", action.Kind)
	}
	data, err := json.Marshal(action)
	if err != nil {
		return fmt.Errorf("marshal ledger action: %w", err)
	}
	if err := conn.Publish(bus.LedgerActionSubject(action.Cluster), data); err != nil {
		return fmt.Errorf("publish ledger action: %w", err)
	}
	return nil
}
