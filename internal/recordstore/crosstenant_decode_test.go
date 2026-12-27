package recordstore

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"strings"
	"testing"
	"time"
)

const malformedCrossTenantRequest = "malformed cross-tenant request"

// relayedCrossTenantRequest answers the bytes that the gateway sends for req.
func relayedCrossTenantRequest(t *testing.T, req CrossTenantRequest) string {
	t.Helper()
	data, err := json.Marshal(req)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func answerCrossTenant(t *testing.T, deps CrossTenantDeps, body string) CrossTenantResponse {
	t.Helper()
	var resp CrossTenantResponse
	if err := json.Unmarshal(handleCrossTenantBytes(slog.New(slog.DiscardHandler), deps, []byte(body)), &resp); err != nil {
		t.Fatal(err)
	}
	return resp
}

// The dependencies are empty, so a request that passes the decode panics on its
// first database read.
func TestCrossTenantResponder_RefusesASecondSpellingOfAField(t *testing.T) {
	t.Parallel()

	valid := relayedCrossTenantRequest(t, CrossTenantRequest{
		Cluster: testCluster, Namespace: "ns-alpha", Cell: "cell-alpha", CallerTenant: "alpha",
		Kind: CrossTenantKindStatus, RunID: "r1", RequestedAt: time.Now().UTC(),
	})
	for name, member := range map[string]string{
		"cluster in upper case":     `"CLUSTER":"x"`,
		"cluster with a long s":     `"clu` + "\u017f" + `ter":"x"`,
		"namespace with a long s":   `"name` + "\u017f" + `pace":"x"`,
		"requested_at with long s":  `"reque` + "\u017f" + `ted_at":"2001-01-01T00:00:00Z"`,
		"kind with a kelvin sign":   `"` + "\u212a" + `ind":"build"`,
		"caller_tenant in one case": `"Caller_Tenant":"x"`,
		"run_id of the cell":        `"RUN_ID":"x"`,
		"repeated cluster":          `"cluster":"x"`,
		"repeated kind":             `"kind":"build"`,
	} {
		for position, body := range map[string]string{
			"last":  valid[:len(valid)-1] + "," + member + "}",
			"first": "{" + member + "," + valid[1:],
		} {
			resp := answerCrossTenant(t, CrossTenantDeps{}, body)
			if resp.Code != CodeInternal || resp.Error != malformedCrossTenantRequest {
				t.Errorf("%s, %s: code %q, error %q, want a malformed request", name, position, resp.Code, resp.Error)
			}
		}
	}
}

// The decoder error of a malformed time holds the text of the cell.
func TestCrossTenantResponder_LogsNoTextOfAMalformedRequest(t *testing.T) {
	t.Parallel()

	const marker = "7919"
	var logs bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logs, nil))
	out := handleCrossTenantBytes(logger, CrossTenantDeps{}, []byte(`{"kind":"lock_acquire","waiting_since":"`+marker+`"}`))
	if !strings.Contains(string(out), malformedCrossTenantRequest) || strings.Contains(string(out), marker) {
		t.Errorf("reply = %s, want the fixed text", out)
	}
	if !strings.Contains(logs.String(), "cross-tenant request decode failed") || strings.Contains(logs.String(), marker) {
		t.Errorf("log = %s, want one line with no text of the request", logs.String())
	}
}

// Each request passes the strict decode and reaches the handler of its kind. The
// store holds no placement and no run, so each handler gives an answer of its own.
func TestCrossTenantResponder_AcceptsEachKind(t *testing.T) {
	t.Parallel()

	deps, _ := statusTestDeps(t)
	now := time.Now().UTC()
	runID := newTestUUIDv7String()
	notPlaced := CrossTenantResponse{ReasonCode: ReasonCrossTenant}
	notFound := CrossTenantResponse{Code: CodeNotFound}
	for name, tc := range map[string]struct {
		req  CrossTenantRequest
		want CrossTenantResponse
	}{
		"build": {CrossTenantRequest{
			Kind: CrossTenantKindBuild, CallerRunID: runID, Seq: "s1", TargetTenant: "beta", JobPath: "release",
			Params: json.RawMessage(`{"CLUSTER":"a","kind":"b"}`),
		}, notPlaced},
		"status of a run": {CrossTenantRequest{Kind: CrossTenantKindStatus, RunID: runID}, notFound},
		"status of a key": {CrossTenantRequest{
			Kind: CrossTenantKindStatus, IntentKey: "upstream:" + runID + ":s1",
		}, CrossTenantResponse{State: CrossTenantStatePending}},
		"last_successful": {CrossTenantRequest{
			Kind: CrossTenantKindLastSuccessful, TargetTenant: "beta", JobPath: "release",
		}, notPlaced},
		"artifact_list": {CrossTenantRequest{Kind: CrossTenantKindArtifactList, RunID: runID}, notFound},
		"artifact_url":  {CrossTenantRequest{Kind: CrossTenantKindArtifactURL, RunID: runID, Path: "a/b.txt"}, notFound},
		"lock_acquire": {CrossTenantRequest{
			Kind: CrossTenantKindLockAcquire, Name: "db", RunID: runID, LeaseSeconds: 60, WaitingSince: &now,
		}, notPlaced},
		"lock_renew": {CrossTenantRequest{
			Kind: CrossTenantKindLockRenew, Name: "db", RunID: runID, LeaseSeconds: 60,
		}, notPlaced},
		"lock_release": {CrossTenantRequest{
			Kind: CrossTenantKindLockRelease, Name: "db", RunID: runID,
		}, CrossTenantResponse{State: FleetLockStateReleased}},
	} {
		req := tc.req
		req.Cluster, req.Namespace, req.Cell, req.CallerTenant = testCluster, "ns-alpha", "cell-alpha", "alpha"
		req.PlacementGeneration, req.RequestedAt, req.CallerJobPath = 1, now, "alpha/build"
		body := relayedCrossTenantRequest(t, req)
		// The gateway passes a key that no field has.
		got := answerCrossTenant(t, deps, body[:len(body)-1]+`,"other":1}`)
		if got.Kind != req.Kind || got.Code != tc.want.Code || got.ReasonCode != tc.want.ReasonCode || got.State != tc.want.State {
			t.Errorf("%s: answer = %+v, want the kind %s with %+v", name, got, req.Kind, tc.want)
		}
	}
}
