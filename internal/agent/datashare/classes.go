package datashare

// DataClass is the data class of one read tool. The class decides the level
// that the tool's result needs.
type DataClass string

// The data classes.
const (
	ClassMetadata         DataClass = "metadata"
	ClassLogs             DataClass = "logs"
	ClassMetadataFiltered DataClass = "metadata-filtered"
)

// classes maps every live read tool to its data class. A read tool that is
// missing here is treated as unclassified and needs the logs level.
var classes = map[string]DataClass{
	"get_run_log":                  ClassLogs,
	"get_tenant_cell":              ClassMetadata,
	"list_tenant_secrets":          ClassMetadata,
	"list_agent_tasks":             ClassMetadata,
	"get_agent_task":               ClassMetadata,
	"list_agent_task_runs":         ClassMetadata,
	"get_agent_task_run":           ClassMetadataFiltered,
	"lint_jenkinsfile":             ClassMetadata,
	"read_repo_file":               ClassMetadata,
	"get_controller_logs":          ClassLogs,
	"get_run":                      ClassMetadataFiltered,
	"list_controllers":             ClassMetadata,
	"get_controller":               ClassMetadata,
	"list_varroa_roles":            ClassMetadata,
	"get_varroa_role":              ClassMetadata,
	"list_varroa_role_bindings":    ClassMetadata,
	"get_varroa_role_binding":      ClassMetadata,
	"list_jenkins_roles":           ClassMetadata,
	"get_jenkins_role":             ClassMetadata,
	"list_jenkins_role_bindings":   ClassMetadata,
	"get_jenkins_role_binding":     ClassMetadata,
	"list_catalog_sources":         ClassMetadata,
	"get_catalog_source":           ClassMetadata,
	"get_catalog_source_webhook":   ClassLogs,
	"list_catalog_items":           ClassMetadata,
	"get_catalog_item":             ClassMetadata,
	"list_composed_bundles":        ClassMetadata,
	"get_composed_bundle":          ClassMetadata,
	"validate_composed_bundle":     ClassMetadata,
	"preview_composed_bundle":      ClassMetadata,
	"get_provisioning_defaults":    ClassMetadata,
	"get_assistant_config":         ClassMetadata,
	"list_jenkins_version_profile": ClassMetadata,
	"get_jenkins_version_profile":  ClassMetadata,
	"list_version_candidates":      ClassMetadata,
	"get_version_candidate":        ClassMetadata,
	"list_users":                   ClassMetadata,
	"get_user":                     ClassMetadata,
	"list_groups":                  ClassMetadata,
	"list_activity":                ClassMetadata,
	"search":                       ClassMetadata,
	"get_me":                       ClassMetadata,
	"get_my_permissions":           ClassMetadata,
	"list_jenkins_controllers":     ClassMetadata,
	"list_runs":                    ClassMetadata,
	"get_pipelines_overview":       ClassMetadata,
	"list_job_branches":            ClassMetadata,
	"get_job_health":               ClassMetadata,
	"list_fleet_locks":             ClassMetadata,
	"list_cell_pools":              ClassMetadata,
	"get_cell_pool":                ClassMetadata,
	"get_cell_usage":               ClassMetadata,
}

// withheld names the fields that a ClassMetadataFiltered result loses below the
// logs level. A path names a key at each depth. A key with [] at its end holds a list,
// and the rest of the path applies to each of its objects.
var withheld = map[string][][]string{
	// The program in the sandbox writes the result of a linked task run.
	"get_run": {{"digest", "logTail"}, {"agentTasks[]", "result"}},
	// The program in the sandbox writes each of these texts.
	"get_agent_task_run": {{"transcript"}, {"result"}, {"usage"}, {"approval", "body"}},
}

// ClassOf returns the data class of a read tool, and false when the tool
// has no class.
func ClassOf(tool string) (DataClass, bool) {
	c, ok := classes[tool]
	return c, ok
}
