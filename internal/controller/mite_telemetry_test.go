package controller

import (
	"context"
	"log/slog"
	"reflect"
	"testing"

	corev1 "k8s.io/api/core/v1"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
)

// TestStatefulSetCarriesTheMiteTelemetryEnv checks that the telemetry
// variables of the operator reach the mite container alone, and that an
// operator with none changes no container.
func TestStatefulSetCarriesTheMiteTelemetryEnv(t *testing.T) {
	want := map[string]string{"OTEL_EXPORTER_OTLP_ENDPOINT": "otel.example.com:4317", "OTEL_LOGS_ENABLED": "true"}
	rec := newTestReconciler(newTestClient())
	cr := testController("ci", "ns1", v1alpha1.ControllerPhasePending)

	for _, on := range []bool{false, true} {
		if on {
			rec.SetMiteTelemetryEnv([]corev1.EnvVar{
				{Name: "OTEL_EXPORTER_OTLP_ENDPOINT", Value: "otel.example.com:4317"},
				{Name: "OTEL_LOGS_ENABLED", Value: "true"},
			})
		}
		sts := buildStatefulSet(rec.buildStatefulSetSpec(cr, nil, nil, nil, stsBuildInputs{}))
		mite, jenkins := builtContainerEnv(t, sts, "mite"), builtContainerEnv(t, sts, "jenkins")
		for name, value := range want {
			if got, set := mite[name]; set != on || (on && got != value) {
				t.Errorf("telemetry %v: mite %s = %q (set %v), want %q", on, name, got, set, value)
			}
			if _, set := jenkins[name]; set {
				t.Errorf("telemetry %v: the Jenkins container has %s", on, name)
			}
		}
	}
}

// TestCellNetworkPolicyTelemetryEgress checks the complete path of the chart
// value: the operator reads it, and the policy of a cell gets one rule. An
// empty list gives no rule.
func TestCellNetworkPolicyTelemetryEgress(t *testing.T) {
	clearCellsEnv(t)
	t.Setenv("VARROA_NETWORKPOLICY_ENABLED", "true")
	t.Setenv("VARROA_CELL_ISOLATION", `{"enabled":true}`)
	for _, tc := range []struct {
		name, env string
		wantRule  bool
	}{
		{name: "set", env: `{"cidrs":["10.1.2.3/32","10.1.2.4/32"],"ports":[4317]}`, wantRule: true},
		{name: "absent", env: ""},
		{name: "no cidrs", env: `{"cidrs":[],"ports":[4317]}`},
		{name: "no ports", env: `{"cidrs":["10.1.2.3/32"],"ports":[]}`},
		{name: "not JSON", env: "10.1.2.3/32"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("VARROA_NETWORKPOLICY_TELEMETRY_EGRESS", tc.env)
			client := newTestClient()
			rec := newTestReconciler(client)
			rec.SetCellsConfig(ParseCellsConfigFromEnv(slog.New(slog.DiscardHandler)))
			cr := testController("test", "ns1", v1alpha1.ControllerPhaseConnected)
			cr.Spec.Cell = &v1alpha1.CellSpec{Enabled: true}
			if err := rec.reconcileCellNetworkPolicy(context.Background(), cr, mustRunnerContribution(t, rec, cr)); err != nil {
				t.Fatalf("reconcileCellNetworkPolicy: %v", err)
			}

			// The four fixed rules come first.
			extra := buildCellNetworkPolicy(client.createdCellNetworkPolicies[0]).Spec.Egress[4:]
			if !tc.wantRule {
				if len(extra) != 0 {
					t.Errorf("egress rules after the fixed four = %+v, want none", extra)
				}
				return
			}
			if len(extra) != 1 {
				t.Fatalf("egress rules after the fixed four = %+v, want one", extra)
			}
			var cidrs []string
			for _, peer := range extra[0].To {
				cidrs = append(cidrs, peer.IPBlock.CIDR)
			}
			if want := []string{"10.1.2.3/32", "10.1.2.4/32"}; !reflect.DeepEqual(cidrs, want) {
				t.Errorf("collector addresses = %v, want %v", cidrs, want)
			}
			if len(extra[0].Ports) != 1 || extra[0].Ports[0].Port.IntValue() != 4317 {
				t.Errorf("collector ports = %+v, want 4317", extra[0].Ports)
			}
		})
	}
}
