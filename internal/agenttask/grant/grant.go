// Package grant decides which unattended writes of an AgentTask have effect. An
// administrator grants a list for one reviewed task, so a grant names the UID of
// the object and a hash. The hash covers the fields that the administrator saw
// and the Tenant object that the task worked for.
package grant

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"slices"

	"k8s.io/apimachinery/pkg/types"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/agent"
)

// hashed holds each field that a grant covers. They decide what a run does,
// what starts it, what it reads, and what it reaches. limits and enabled are
// not here, so a change of them keeps a grant. An empty list and an absent list
// give one hash.
type hashed struct {
	TenantUID   types.UID                    `json:"tenantUID"`
	Image       string                       `json:"image"`
	Command     []string                     `json:"command,omitempty"`
	Env         []v1alpha1.AgentTaskEnv      `json:"env,omitempty"`
	Goal        string                       `json:"goal"`
	Model       string                       `json:"model"`
	Workspace   *v1alpha1.AgentTaskWorkspace `json:"workspace"`
	Triggers    []v1alpha1.AgentTaskTrigger  `json:"triggers,omitempty"`
	Reach       []v1alpha1.AgentTaskReach    `json:"reach,omitempty"`
	Outputs     v1alpha1.AgentTaskOutputs    `json:"outputs"`
	DataSharing string                       `json:"dataSharing"`
	Unattended  []string                     `json:"unattended,omitempty"`
}

// Hash returns the hex SHA-256 of the fields that a grant covers. tenantUID is
// the UID of the present Tenant object, so a new Tenant of the same name gives
// another hash.
func Hash(spec *v1alpha1.AgentTaskSpec, tenantUID types.UID) string {
	raw, err := json.Marshal(hashed{
		TenantUID: tenantUID,
		Image:     spec.Image, Command: spec.Command, Env: spec.Env, Goal: spec.Goal, Model: spec.Model,
		Workspace: spec.Workspace, Triggers: spec.Triggers, Reach: spec.Reach, Outputs: spec.Outputs,
		DataSharing: spec.DataSharing, Unattended: spec.Unattended,
	})
	if err != nil {
		// No field has a type that can fail to encode.
		panic(fmt.Sprintf("encode the hashed fields of a task: %v", err))
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

// Key returns the settings key of the grant of a task: namespace/name.
func Key(t *v1alpha1.AgentTask) string { return t.Namespace + "/" + t.Name }

// Effective returns the unattended values that have effect for a task, in the
// order of its request, and the condition reason. A grant of another UID or
// another hash has no effect. An empty tenantUID means that the Tenant is
// absent, and then no grant has effect.
func Effective(t *v1alpha1.AgentTask, tenantUID types.UID, s agent.Settings) (granted []string, reason string) {
	if len(t.Spec.Unattended) == 0 {
		return nil, v1alpha1.AgentTaskReasonNotRequested
	}
	g, ok := s.AgentTaskUnattended[Key(t)]
	if !ok || tenantUID == "" {
		return nil, v1alpha1.AgentTaskReasonNotGranted
	}
	if g.UID != string(t.UID) || g.Hash != Hash(&t.Spec, tenantUID) {
		return nil, v1alpha1.AgentTaskReasonSpecChanged
	}
	for _, v := range t.Spec.Unattended {
		if slices.Contains(g.Tools, v) {
			granted = append(granted, v)
		}
	}
	switch len(granted) {
	case 0:
		return nil, v1alpha1.AgentTaskReasonNotGranted
	case len(t.Spec.Unattended):
		return granted, v1alpha1.AgentTaskReasonGranted
	}
	return granted, v1alpha1.AgentTaskReasonPartiallyGranted
}
