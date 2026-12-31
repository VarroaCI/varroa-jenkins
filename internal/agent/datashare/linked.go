package datashare

import (
	"encoding/json"
	"strings"

	"github.com/varroaci/varroa-jenkins/internal/agent"
	"github.com/varroaci/varroa-jenkins/internal/agenttask/pipeapi"
)

// runActorKeys are the keys whose value is a person or a run.
var runActorKeys = []string{"cancelledBy", "requestedBy", "resolvedBy"}

// FilterLinked cuts the content that links to another tenant from the result of a
// tool. A build can start a task of another tenant, so one answer can hold facts of two
// tenants, and Check knows only the tenant of the call. outer is the level of the call.
// levelOf gives the present level of a tenant, and none for a tenant that it cannot
// resolve. The level of each linked tenant is the lower of the two, so the function
// never raises a level.
//
// The handlers of Varroa write each tenant that the function reads, never a task. A
// result that is no JSON object becomes an empty object, so call the function only for a
// result that is no error. A result of another tool comes back unchanged.
func FilterLinked(tool string, outer agent.DataSharing, levelOf func(tenant string) agent.DataSharing, content string) string {
	cut := linkedCut{outer: outer, levelOf: levelOf}
	var filter func(obj map[string]json.RawMessage)
	switch tool {
	case "get_run":
		filter = func(obj map[string]json.RawMessage) { cut.list(obj, "agentTasks", cut.taskEntry) }
	case "get_agent_task_run":
		filter = cut.build
	case "list_agent_task_runs":
		filter = func(obj map[string]json.RawMessage) { cut.list(obj, "items", cut.build) }
	default:
		return content
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal([]byte(content), &obj); err != nil || obj == nil {
		return "{}"
	}
	filter(obj)
	// Each value of obj comes from valid JSON, so the marshal cannot fail.
	out, _ := json.Marshal(obj)
	return string(out)
}

// PresentLevels gives the levelOf of FilterLinked for one result. A tenant with no
// Tenant object is at none, because nobody can set or confirm its level. A tenant that
// exists and has no entry in levels has the default of TenantLevel.
func PresentLevels(levels map[string]agent.DataSharing, exists func(tenant string) bool) func(string) agent.DataSharing {
	known := map[string]bool{}
	return func(tenant string) agent.DataSharing {
		found, asked := known[tenant]
		if !asked {
			found = exists(tenant)
			known[tenant] = found
		}
		if !found {
			return agent.DataNone
		}
		return TenantLevel(levels, tenant)
	}
}

type linkedCut struct {
	outer   agent.DataSharing
	levelOf func(tenant string) agent.DataSharing
}

func (c linkedCut) level(tenant string) agent.DataSharing {
	if tenant == "" {
		return agent.DataNone
	}
	return Min(c.outer, c.levelOf(tenant))
}

// list applies edit to each object of the list at key. A value that is no list, and an
// element that is no object, go away, because the filter cannot read them.
func (c linkedCut) list(obj map[string]json.RawMessage, key string, edit func(map[string]json.RawMessage)) {
	raw, ok := obj[key]
	if !ok {
		return
	}
	var elements []json.RawMessage
	if err := json.Unmarshal(raw, &elements); err != nil {
		delete(obj, key)
		return
	}
	kept := make([]map[string]json.RawMessage, 0, len(elements))
	for _, element := range elements {
		var entry map[string]json.RawMessage
		if err := json.Unmarshal(element, &entry); err != nil || entry == nil {
			continue
		}
		edit(entry)
		kept = append(kept, entry)
	}
	obj[key], _ = json.Marshal(kept)
}

// taskEntry cuts one task run of a build by the level of the tenant of the task.
func (c linkedCut) taskEntry(entry map[string]json.RawMessage) {
	switch Rank(c.level(textOf(entry["taskTenant"]))) {
	case 0:
		for key := range entry {
			if key != "task" && key != "state" {
				delete(entry, key)
			}
		}
	case 1:
		delete(entry, "result")
	}
	c.build(entry)
}

// build cuts the build that started a task run, and each run that acted on it, by the
// level of the tenant of that build.
func (c linkedCut) build(run map[string]json.RawMessage) {
	if raw, ok := run["startedBy"]; ok {
		if tenant := tenantOf(raw); tenant == "" {
			delete(run, "startedBy")
		} else if c.level(tenant) == agent.DataNone {
			run["startedBy"], _ = json.Marshal(map[string]string{"tenant": tenant})
		}
	}
	for _, key := range runActorKeys {
		raw, ok := run[key]
		if !ok {
			continue
		}
		tenant := tenantOf(raw)
		if name := textOf(raw); name != "" {
			if !strings.HasPrefix(name, pipeapi.ActorPrefix) || !strings.Contains(name, "/") {
				// The name of a person, or a run with no id.
				continue
			}
			tenant, _, _ = pipeapi.ParseActor(name)
		}
		if tenant == "" {
			delete(run, key)
		} else if c.level(tenant) == agent.DataNone {
			run[key], _ = json.Marshal(pipeapi.ActorPrefix + tenant)
		}
	}
}

// textOf returns the text of a JSON string, and an empty text for each other value.
func textOf(raw json.RawMessage) string {
	var text string
	if json.Unmarshal(raw, &text) != nil {
		return ""
	}
	return text
}

// tenantOf returns the tenant of the JSON object of a build, or an empty text.
func tenantOf(raw json.RawMessage) string {
	var build struct {
		Tenant string `json:"tenant"`
	}
	if json.Unmarshal(raw, &build) != nil {
		return ""
	}
	return build.Tenant
}
