package substrate

import (
	"maps"
	"slices"
	"time"

	"github.com/varroaci/varroa-jenkins/internal/agent/sandbox/substrate/ateapi"
	v2 "github.com/varroaci/varroa-jenkins/internal/agent/sandbox/v2"
)

const (
	containerName = "main"
	shimPath      = "/varroa/bin/varroa-task-shim"

	// policyName is the only name that the API accepts for an egress policy.
	policyName = "default"

	// SubjectAudience is the audience of the actor token that the gateway
	// sends to the token endpoint of Varroa.
	SubjectAudience = "varroa-agent-tasks"
	// subjectSeconds is the shortest life that the API accepts.
	subjectSeconds = 300

	envRunID       = "VARROA_RUN_ID"
	envAPIURL      = "VARROA_API_URL"
	envBaseCommit  = "VARROA_BASE_COMMIT"
	envRunDeadline = "VARROA_RUN_DEADLINE"
)

// templateFor returns the actor template of one run. No mount path is under
// another mount path, because the API refuses such a template. Each writable
// path is its own volume, because a user that is not root cannot write in the
// directory /varroa.
func templateFor(spec v2.Spec, cfg RuntimeConfig) *ateapi.ActorTemplate {
	volumes := []struct {
		path   string
		volume *ateapi.Volume
	}{
		{"/varroa/bin", &ateapi.Volume{Name: "shim", Image: &ateapi.ImageVolumeSource{Reference: cfg.ShimImage}}},
		{"/workspace", &ateapi.Volume{Name: "workspace", DurableDir: &ateapi.DurableDirVolumeSource{}}},
		{"/varroa/in", &ateapi.Volume{Name: "in", DurableDir: &ateapi.DurableDirVolumeSource{}}},
		{"/varroa/out", &ateapi.Volume{Name: "out", DurableDir: &ateapi.DurableDirVolumeSource{}}},
		{"/varroa/run", &ateapi.Volume{Name: "run", SystemInfo: systemInfo()}},
	}
	tmpl := &ateapi.ActorTemplate{
		Metadata:       &ateapi.ResourceMetadata{Atespace: cfg.Atespace, Name: spec.RunID},
		WorkerSelector: workerSelector(cfg.WorkerSelector),
		SnapshotConfig: &ateapi.SnapshotConfig{
			PreferredFidelity: ateapi.SnapshotFidelity_SNAPSHOT_FIDELITY_MEMORY,
			// A golden snapshot would run the command one more time.
			GoldenSnapshotConfig: &ateapi.GoldenSnapshotConfig{Mode: ateapi.GoldenSnapshotMode_GOLDEN_SNAPSHOT_MODE_DISABLED},
		},
		Resources: &ateapi.ResourceRequirements{Limits: &ateapi.Resources{
			CpuMillicores: spec.Limits.CPUMillis,
			MemoryBytes:   spec.Limits.MemoryBytes,
		}},
	}
	main := &ateapi.Container{
		Name:    containerName,
		Image:   spec.Image,
		Command: append([]string{shimPath, "--"}, spec.Command...),
		Env:     envFor(spec, cfg),
	}
	for _, v := range volumes {
		tmpl.Volumes = append(tmpl.Volumes, v.volume)
		main.VolumeMounts = append(main.VolumeMounts, &ateapi.VolumeMount{Name: v.volume.Name, MountPath: v.path})
	}
	tmpl.Containers = []*ateapi.Container{main}
	return tmpl
}

// systemInfo projects the actor name and one CA file. The file holds the CA of
// the gateway for an intercepted connection and the public roots for a
// passthrough connection, because a tool of the image reads only one CA file.
func systemInfo() *ateapi.SystemInfoVolumeSource {
	return &ateapi.SystemInfoVolumeSource{DataSources: []*ateapi.SystemInfoDataSource{
		{ActorMetadata: &ateapi.ActorMetadataDataSource{Items: []*ateapi.ActorMetadataItem{
			{Field: ateapi.ActorMetadataField_ACTOR_METADATA_FIELD_NAME, Path: "actor-name"},
		}}},
		{TrustBundle: &ateapi.TrustBundleDataSource{
			Names: []string{"egress-mitm.ate.dev", "system-roots.ate.dev"},
			Path:  "trust-bundle.pem",
		}},
	}}
}

// envFor returns the env in the order of the names. A name that Varroa sets
// wins over the same name in the spec.
func envFor(spec v2.Spec, cfg RuntimeConfig) []*ateapi.EnvVar {
	env := map[string]string{}
	maps.Copy(env, spec.Env)
	env[envRunID] = spec.RunID
	env[envAPIURL] = cfg.APIURL
	env[envRunDeadline] = spec.Deadline.UTC().Format(time.RFC3339)
	delete(env, envBaseCommit)
	if spec.Workspace != nil {
		env[envBaseCommit] = spec.Workspace.BaseCommit
	}
	out := make([]*ateapi.EnvVar, 0, len(env))
	for _, name := range slices.Sorted(maps.Keys(env)) {
		out = append(out, &ateapi.EnvVar{Name: name, Value: env[name]})
	}
	return out
}

// templateEnv returns one variable of the run container. It is empty for a name
// that the container does not have.
func templateEnv(tmpl *ateapi.ActorTemplate, name string) string {
	for _, c := range tmpl.GetContainers() {
		if c.GetName() != containerName {
			continue
		}
		for _, e := range c.GetEnv() {
			if e.GetName() == name {
				return e.GetValue()
			}
		}
	}
	return ""
}

// workerSelector returns nil for an empty selector, because the API refuses a
// selector with no label. Nil selects each worker.
func workerSelector(labels map[string]string) *ateapi.Selector {
	if len(labels) == 0 {
		return nil
	}
	return &ateapi.Selector{MatchLabels: maps.Clone(labels)}
}

// actorFor returns the actor of one run.
func actorFor(runID string, cfg RuntimeConfig) *ateapi.Actor {
	return &ateapi.Actor{
		Metadata:      &ateapi.ResourceMetadata{Atespace: cfg.Atespace, Name: runID},
		ActorTemplate: &ateapi.ObjectRef{Atespace: cfg.Atespace, Name: runID},
	}
}

// policyFor returns the egress policy of one run, with one rule for each rule
// of the spec. The API denies each destination that no rule matches.
func policyFor(spec v2.Spec, cfg RuntimeConfig) *ateapi.EgressPolicy {
	policy := &ateapi.EgressPolicy{Metadata: &ateapi.ResourceMetadata{Atespace: cfg.Atespace, Name: policyName}}
	for _, r := range spec.Rules {
		policy.Rules = append(policy.Rules, egressRule(r, cfg.TokenURL))
	}
	return policy
}

func egressRule(r v2.Rule, tokenURL string) *ateapi.EgressRule {
	hosts := []string{r.Host}
	port := r.Port
	if port == 0 {
		port = 443
		if r.Scheme == "http" && !r.Passthrough {
			port = 80
		}
	}
	ports := &ateapi.Ports{Numbers: []int32{int32(port)}} //nolint:gosec // Start calls Spec.Validate first, which bounds the port to 65535.
	switch {
	case r.Passthrough:
		return &ateapi.EgressRule{TlsPassthrough: &ateapi.TlsPassthroughRule{Hostnames: hosts, Ports: ports}}
	case r.Scheme == "http":
		return &ateapi.EgressRule{Http: &ateapi.HttpRule{Hostnames: hosts, Ports: ports, Effects: effects(r.Inject, tokenURL)}}
	default:
		return &ateapi.EgressRule{Https: &ateapi.HttpsRule{Hostnames: hosts, Ports: ports, Effects: effects(r.Inject, tokenURL)}}
	}
}

// effects returns nil for a rule with no injection, because the API refuses an
// effects object with no effect.
func effects(in *v2.Injection, tokenURL string) *ateapi.HttpRuleEffects {
	if in == nil {
		return nil
	}
	return &ateapi.HttpRuleEffects{ReplaceHeaders: []*ateapi.CredentialHeader{{
		Header: in.Header,
		Prefix: in.Prefix,
		TokenExchange: &ateapi.TokenExchangeSource{
			TokenUrl:        tokenURL,
			SubjectActorJwt: &ateapi.ActorJwtSource{Audiences: []string{SubjectAudience}, ExpirationSeconds: subjectSeconds},
			Audiences:       []string{in.Audience},
		},
	}}}
}
