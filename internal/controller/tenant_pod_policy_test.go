package controller

import (
	"bytes"
	"context"
	"os"
	"reflect"
	"strings"
	"testing"
	"text/template"

	admregv1 "k8s.io/api/admissionregistration/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/version"
	"k8s.io/apiserver/pkg/admission"
	plugincel "k8s.io/apiserver/pkg/admission/plugin/cel"
	"k8s.io/apiserver/pkg/admission/plugin/policy/validating"
	matchconditions "k8s.io/apiserver/pkg/admission/plugin/webhook/matchconditions"
	celconfig "k8s.io/apiserver/pkg/apis/cel"
	"k8s.io/apiserver/pkg/authentication/user"
	"k8s.io/apiserver/pkg/authorization/authorizer"
	"k8s.io/apiserver/pkg/cel/environment"
	"sigs.k8s.io/yaml"
)

// useAuthorizer grants "use" on the ServiceAccounts named by its keys, in the
// form "<namespace>/<name>". It stands for the Role that the operator writes.
type useAuthorizer map[string]bool

func (u useAuthorizer) Authorize(_ context.Context, a authorizer.Attributes) (authorizer.Decision, string, error) {
	if a.GetVerb() == "use" && a.GetResource() == "serviceaccounts" && a.GetAPIGroup() == "" &&
		u[a.GetNamespace()+"/"+a.GetName()] {
		return authorizer.DecisionAllow, "", nil
	}
	return authorizer.DecisionNoOpinion, "", nil
}

// ppNoError fails the test when err is not nil.
func ppNoError(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

// ppEqual fails the test when got and want differ.
func ppEqual(t *testing.T, got, want any) {
	t.Helper()
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %#v, want %#v", got, want)
	}
}

// renderTenantPodPolicy renders the policy template with the release namespace
// and returns the ValidatingAdmissionPolicy of the render.
func renderTenantPodPolicy(t *testing.T, releaseNamespace string) *admregv1.ValidatingAdmissionPolicy {
	t.Helper()
	src, err := os.ReadFile("../../charts/varroa/templates/operator/tenant-pod-identity.yaml")
	ppNoError(t, err)
	funcs := template.FuncMap{
		"dict": func(kv ...any) map[string]any {
			d := map[string]any{}
			for i := 0; i+1 < len(kv); i += 2 {
				d[kv[i].(string)] = kv[i+1]
			}
			return d
		},
		"include": func(name string, data any) string {
			if name == "varroa.labels" {
				return "app.kubernetes.io/name: varroa"
			}
			return "rel-" + data.(map[string]any)["name"].(string)
		},
		"nindent": func(n int, s string) string {
			return "\n" + strings.Repeat(" ", n) + s
		},
	}
	tpl, err := template.New("tenant-pod-identity").Funcs(funcs).Parse(string(src))
	ppNoError(t, err)
	var buf bytes.Buffer
	ppNoError(t, tpl.Execute(&buf, map[string]any{
		"Values":  map[string]any{"operator": map[string]any{"enabled": true}},
		"Release": map[string]any{"Name": "rel", "Namespace": releaseNamespace},
		"Chart":   map[string]any{"Name": "varroa", "AppVersion": "0.0.0"},
	}))
	for _, doc := range strings.Split(buf.String(), "\n---\n") {
		var p admregv1.ValidatingAdmissionPolicy
		if err := yaml.UnmarshalStrict([]byte(doc), &p); err != nil || p.Kind != "ValidatingAdmissionPolicy" {
			continue
		}
		return &p
	}
	t.Fatal("the render holds no ValidatingAdmissionPolicy")
	return nil
}

// evaluateTenantPodPolicy compiles the policy as the API server does and runs it
// on one pod create. It returns the decisions of the validation.
func evaluateTenantPodPolicy(t *testing.T, p *admregv1.ValidatingAdmissionPolicy,
	username, namespace, serviceAccount string, rights useAuthorizer) validating.ValidateResult {
	t.Helper()
	compiler, err := plugincel.NewCompositedCompiler(environment.MustBaseEnvSet(version.MajorMinor(1, 30)))
	ppNoError(t, err)
	decl := plugincel.OptionalVariableDeclarations{HasAuthorizer: true}
	for i := range p.Spec.Variables {
		v := &validating.Variable{Name: p.Spec.Variables[i].Name, Expression: p.Spec.Variables[i].Expression}
		res := compiler.CompileAndStoreVariable(v, decl, environment.NewExpressions)
		if res.Error != nil {
			t.Fatalf("variable %s: %v", v.Name, res.Error)
		}
	}

	match := make([]plugincel.ExpressionAccessor, 0, len(p.Spec.MatchConditions))
	for i := range p.Spec.MatchConditions {
		match = append(match, (*matchconditions.MatchCondition)(&p.Spec.MatchConditions[i]))
	}
	checks := make([]plugincel.ExpressionAccessor, 0, len(p.Spec.Validations))
	messages := make([]plugincel.ExpressionAccessor, 0, len(p.Spec.Validations))
	for i := range p.Spec.Validations {
		v := p.Spec.Validations[i]
		checks = append(checks, &validating.ValidationCondition{Expression: v.Expression})
		messages = append(messages, &validating.MessageExpressionCondition{MessageExpression: v.MessageExpression})
	}

	matchEval := compiler.CompileCondition(match, decl, environment.NewExpressions)
	checkEval := compiler.CompileCondition(checks, decl, environment.NewExpressions)
	messageEval := compiler.CompileCondition(messages, plugincel.OptionalVariableDeclarations{}, environment.NewExpressions)
	noAudit := compiler.CompileCondition(nil, decl, environment.NewExpressions)
	for _, ev := range []plugincel.ConditionEvaluator{matchEval, checkEval, messageEval, noAudit} {
		if n := len(ev.CompilationErrors()); n != 0 {
			t.Fatalf("compilation errors: %v", ev.CompilationErrors())
		}
	}

	matcher := matchconditions.NewMatcher(matchEval, p.Spec.FailurePolicy, "policy", "validate", p.Name)
	validator := validating.NewValidator(checkEval, matcher, noAudit, messageEval, p.Spec.FailurePolicy, nil)

	gvr := schema.GroupVersionResource{Version: "v1", Resource: "pods"}
	gvk := schema.GroupVersionKind{Version: "v1", Kind: "Pod"}
	pod := &corev1.Pod{
		Spec: corev1.PodSpec{ServiceAccountName: serviceAccount},
	}
	pod.Name = "build"
	pod.Namespace = namespace
	attrs := admission.NewAttributesRecord(pod, nil, gvk, namespace, "build", gvr, "",
		admission.Create, nil, false, &user.DefaultInfo{Name: username})
	nsObj := &corev1.Namespace{}
	nsObj.Name = namespace

	result := validator.Validate(context.Background(), gvr,
		&admission.VersionedAttributes{Attributes: attrs, VersionedObject: pod, VersionedKind: gvk},
		nil, nsObj, celconfig.RuntimeCELCostBudget, rights)
	for _, d := range result.Decisions {
		if d.Evaluation == validating.EvalError {
			t.Fatalf("evaluation error: %s", d.Message)
		}
	}
	return result
}

// deniedMessages returns the messages of the decisions that refuse the request.
func deniedMessages(result validating.ValidateResult) []string {
	var out []string
	for _, d := range result.Decisions {
		if d.Action == validating.ActionDeny {
			out = append(out, d.Message)
		}
	}
	return out
}

func TestTenantPodIdentityPolicy(t *testing.T) {
	const (
		release    = "varroa-system"
		agentNS    = "tenant-payments"
		cloudUser  = "system:serviceaccount:varroa-system:varroa-cloud-payments"
		listedSA   = "payments-ci"
		unlistedSA = "other"
		releaseMsg = `the agent namespace of the Tenant "payments" is the namespace of the Varroa release. ` +
			`Set spec.pipelines.agentNamespace to a different namespace.`
		listMsg = `the ServiceAccount "other" is not in spec.pipelines.serviceAccounts of the Tenant "payments".`
	)
	p := renderTenantPodPolicy(t, release)
	listed := useAuthorizer{agentNS + "/" + listedSA: true}

	t.Run("a listed name is allowed", func(t *testing.T) {
		r := evaluateTenantPodPolicy(t, p, cloudUser, agentNS, listedSA, listed)
		ppEqual(t, len(deniedMessages(r)), 0)
	})

	t.Run("an unlisted name is refused with the list message", func(t *testing.T) {
		r := evaluateTenantPodPolicy(t, p, cloudUser, agentNS, unlistedSA, listed)
		ppEqual(t, deniedMessages(r), []string{listMsg})
	})

	t.Run("a listed name in the release namespace is refused with the release message", func(t *testing.T) {
		rights := useAuthorizer{release + "/" + listedSA: true}
		r := evaluateTenantPodPolicy(t, p, cloudUser, release, listedSA, rights)
		ppEqual(t, deniedMessages(r), []string{releaseMsg})
	})

	t.Run("both rules refuse and the release message comes first", func(t *testing.T) {
		r := evaluateTenantPodPolicy(t, p, cloudUser, release, unlistedSA, listed)
		denied := deniedMessages(r)
		ppEqual(t, len(denied), 2)
		ppEqual(t, denied[0], releaseMsg)
		ppEqual(t, denied[1], listMsg)
	})

	t.Run("an administrator is not matched", func(t *testing.T) {
		r := evaluateTenantPodPolicy(t, p, "kubernetes-admin", agentNS, unlistedSA, listed)
		ppEqual(t, len(deniedMessages(r)), 0)
	})

	t.Run("the same ServiceAccount name in another namespace is not matched", func(t *testing.T) {
		r := evaluateTenantPodPolicy(t, p, "system:serviceaccount:other-ns:varroa-cloud-payments",
			agentNS, unlistedSA, listed)
		ppEqual(t, len(deniedMessages(r)), 0)
	})

	t.Run("the operator is not matched", func(t *testing.T) {
		r := evaluateTenantPodPolicy(t, p, "system:serviceaccount:varroa-system:varroa-operator",
			agentNS, unlistedSA, listed)
		ppEqual(t, len(deniedMessages(r)), 0)
	})
}
