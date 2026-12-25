package api

import (
	"context"
	"net/http"

	"github.com/varroaci/varroa-jenkins/internal/auth"
	"github.com/varroaci/varroa-jenkins/internal/mite/proto/mitev1"
	"github.com/varroaci/varroa-jenkins/internal/recordstore"
)

// The simple class names of the Jenkins parameter definitions that the run
// drawer knows. The plugin reports a definition with a sensitive value as
// parameterTypePassword, whatever its class is.
const (
	parameterTypeText     = "TextParameterDefinition"
	parameterTypeBoolean  = "BooleanParameterDefinition"
	parameterTypeChoice   = "ChoiceParameterDefinition"
	parameterTypePassword = "PasswordParameterDefinition"
	parameterTypeFile     = "FileParameterDefinition"
)

// recordedPipelineParameter converts one recorded definition into the form
// that the run drawer reads. A type outside the known set answers the kind
// string, so the drawer still names the parameter. A password never carries
// a default value, even when a record holds one.
func recordedPipelineParameter(d recordstore.StoredRunInputParameter) pipelineParameterJSON {
	p := pipelineParameterJSON{
		Name:         d.Name,
		Description:  d.Description,
		Kind:         "string",
		Schema:       map[string]any{"type": "string"},
		DefaultValue: d.DefaultValue,
	}
	switch d.Type {
	case parameterTypeText:
		p.Kind, p.UIWidget = "text", "textarea"
	case parameterTypeBoolean:
		p.Kind, p.Schema = "boolean", map[string]any{"type": "boolean"}
	case parameterTypeChoice:
		// A choice list that is empty would refuse every value.
		if len(d.Choices) > 0 {
			p.Kind, p.Schema = "choice", map[string]any{"type": "string", "enum": d.Choices}
		}
	case parameterTypePassword:
		p.Kind, p.UIWidget, p.DefaultValue = "password", "password", ""
	case parameterTypeFile:
		p.Kind, p.DefaultValue = "file", ""
	}
	return p
}

// addRecordedParameters answers declared plus each recorded definition whose
// name declared does not hold. The declaration of the item wins, because it
// is the present configuration and the record is as old as the last run.
func addRecordedParameters(declared []pipelineParameterJSON, recorded []recordstore.StoredRunInputParameter) []pipelineParameterJSON {
	seen := make(map[string]bool, len(declared)+len(recorded))
	for _, p := range declared {
		seen[p.Name] = true
	}
	out := declared
	for _, d := range recorded {
		if d.Name == "" || seen[d.Name] {
			continue
		}
		seen[d.Name] = true
		out = append(out, recordedPipelineParameter(d))
	}
	return out
}

// startParameterDefinitions answers the recorded definitions of the supplied
// parameters of a start command. A cell keeps its home in an emptyDir, so a
// new cell pod does not know the parameters of a Jenkinsfile before the first
// build. The plugin would then drop each supplied value and start the build
// with the default values. With the definition the plugin binds the value.
//
// The command carries the name, the type, and the choices alone. A failed
// read answers a retryable 503 and starts no build.
func (s *Server) startParameterDefinitions(
	ctx context.Context, claims *auth.Claims, ref TenantRef, jobPath string, supplied map[string]string,
) ([]*mitev1.BuildInputParameter, *ServiceError) {
	if len(supplied) == 0 {
		return nil, nil
	}
	recorded, err := s.deps.RecordStore.JobParameterDefinitions(ctx, ref.Cluster, ref.Tenant, jobPath,
		s.runReadFence(claims, ref.Tenant))
	if err != nil {
		s.deps.Logger.Error("read the job parameter definitions",
			"tenant", ref.Tenant, "job_path", jobPath, "error", err)
		return nil, &ServiceError{Status: http.StatusServiceUnavailable, Message: "read the job parameters failed"}
	}
	var out []*mitev1.BuildInputParameter
	for _, d := range recordstore.SuppliedParameterDefinitions(recorded, supplied) {
		out = append(out, &mitev1.BuildInputParameter{Name: d.Name, Type: d.Type, Choices: d.Choices})
	}
	return out, nil
}
