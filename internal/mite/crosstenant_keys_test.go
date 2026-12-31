package mite

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/nats-io/nats.go"

	mitev1 "github.com/varroaci/varroa-jenkins/internal/mite/proto/mitev1"
	"github.com/varroaci/varroa-jenkins/internal/recordstore"
	"github.com/varroaci/varroa-jenkins/internal/strictjson"
)

// rawCrossTenantLedger keeps the bytes that the gateway sends to the recorder.
type rawCrossTenantLedger struct{ sent [][]byte }

func (l *rawCrossTenantLedger) RequestWithContext(_ context.Context, _ string, data []byte, _ time.Duration) (*nats.Msg, error) {
	l.sent = append(l.sent, data)
	return &nats.Msg{Data: []byte(`{}`)}, nil
}

// relayInstance is the instance of the stream in relayCrossTenant.
const relayInstance = "pod-of-the-stream"

// relayCrossTenant runs one request of the cell ci in the namespace
// cells and answers the forwarded bytes, the reply payload, and the log text.
func relayCrossTenant(t *testing.T, kind, payload string) (sent [][]byte, reply, logs string) {
	t.Helper()
	ledger := &rawCrossTenantLedger{}
	h := newClaimTestHandler(ledger)
	var log bytes.Buffer
	h.Logger = slog.New(slog.NewTextHandler(&log, nil))
	h.tenantResolver = stubJobTenantResolver{byJobPath: map[string]stubTenantEntry{
		"tenant-a/build": {tenant: "tenant-a", generation: 7},
	}}
	sender := &fakeSender{}
	h.handleCrossTenantRequest("ci", "cells", relayInstance, &mitev1.CrossTenantRequest{
		RequestId: crossTenantRequestID(1), Kind: kind, PayloadJson: payload,
	}, sender.send)
	if sender.count() != 1 {
		t.Fatalf("replies = %d, want 1", sender.count())
	}
	return ledger.sent, sender.first().GetCrossTenantResponse().PayloadJson, log.String()
}

// foldedSpellings answers each other spelling of field that encoding/json can give
// to the same struct field.
func foldedSpellings(field string) []string {
	out := []string{strings.ToUpper(field), strings.ToUpper(field[:1]) + field[1:]}
	for letter, other := range map[string]string{"s": "\u017f", "k": "\u212a"} {
		if strings.Contains(field, letter) {
			out = append(out, strings.Replace(field, letter, other, 1))
		}
	}
	return out
}

// The recorder must read only the values that the gateway verified, whatever
// spelling of a field the cell sends. A request with such a key never reaches it.
func TestCrossTenantRelay_NoSpellingOfAFieldReplacesAGatewayValue(t *testing.T) {
	const evil = "2001-01-01T00:00:00Z"
	for _, field := range []string{
		"cluster", "namespace", "cell", "caller_tenant", "placement_generation",
		"kind", "requested_at", "caller_job_path", "caller_instance",
	} {
		for _, key := range foldedSpellings(field) {
			t.Run(field+"/"+key, func(t *testing.T) {
				value := any(evil)
				if field == "placement_generation" {
					value = 999
				}
				payload, err := json.Marshal(map[string]any{"caller_job_path": "tenant-a/build", key: value})
				if err != nil {
					t.Fatal(err)
				}
				sent, reply, logs := relayCrossTenant(t, "status", string(payload))
				for _, data := range sent {
					var got recordstore.CrossTenantRequest
					if err := json.Unmarshal(data, &got); err != nil {
						t.Fatal(err)
					}
					if got.Cluster != "cluster1" || got.Namespace != "cells" || got.Cell != "ci" ||
						got.CallerTenant != "tenant-a" || got.PlacementGeneration != 7 || got.Kind != "status" ||
						got.CallerJobPath != "tenant-a/build" || got.CallerInstance != relayInstance || time.Since(got.RequestedAt) > time.Hour {
						t.Errorf("the recorder reads a value of the cell: %+v", got)
					}
				}
				if len(sent) != 0 {
					t.Errorf("the gateway sent %d requests, want 0", len(sent))
				}
				want := `{"kind":"status","error":"` + crossTenantKeysMessage + `","code":"INTERNAL"}`
				if reply != want {
					t.Errorf("reply = %s, want %s", reply, want)
				}
				if strings.Contains(logs, key) || strings.Contains(logs, evil) {
					t.Errorf("the log holds text of the cell: %s", logs)
				}
			})
		}
	}
}

func TestCrossTenantRelay_RefusesARepeatedKeyAndAPayloadThatIsNoObject(t *testing.T) {
	for _, payload := range []string{
		`{"caller_job_path":"tenant-a/build","caller_job_path":"tenant-a/build"}`,
		`{"caller_job_path":"tenant-a/build","kind":"status","kind":"build"}`,
		`null`,
	} {
		sent, reply, _ := relayCrossTenant(t, "status", payload)
		if len(sent) != 0 || !strings.Contains(reply, crossTenantKeysMessage) {
			t.Errorf("payload %s: sent %d, reply %s, want a refusal", payload, len(sent), reply)
		}
	}
}

func TestCrossTenantRelay_AMalformedPayloadGivesAFixedText(t *testing.T) {
	const marker = "7919"
	for _, payload := range []string{
		`{"caller_job_path":"tenant-a/build","lease_seconds":1e` + marker + `}`,
		`{"caller_job_path":"tenant-a/build","run_id":` + marker + `x}`,
	} {
		sent, reply, logs := relayCrossTenant(t, "status", payload)
		if want := `{"kind":"status","error":"malformed cross-tenant payload","code":"INTERNAL"}`; reply != want || len(sent) != 0 {
			t.Errorf("sent %d, reply %s, want %s", len(sent), reply, want)
		}
		if !strings.Contains(logs, "cross-tenant payload refused") || strings.Contains(logs, marker) {
			t.Errorf("log = %s, want one line with no text of the cell", logs)
		}
	}
}

// A build parameter can have any name. Only the top level holds gateway fields.
func TestCrossTenantRelay_KeepsTheKeysOfTheParameters(t *testing.T) {
	const params = `{"CLUSTER":"a","Kind":"b","name` + "\u017f" + `pace":"c"}`
	sent, _, _ := relayCrossTenant(t, "status", `{"caller_job_path":"tenant-a/build","kind":"status","params":`+params+`}`)
	if len(sent) != 1 {
		t.Fatalf("the gateway sent %d requests, want 1", len(sent))
	}
	var got recordstore.CrossTenantRequest
	var values, want map[string]string
	if err := json.Unmarshal(sent[0], &got); err != nil {
		t.Fatal(err)
	}
	if json.Unmarshal(got.Params, &values) != nil || json.Unmarshal([]byte(params), &want) != nil || !maps.Equal(values, want) {
		t.Fatalf("params = %s, want %s", got.Params, params)
	}
}

// crossTenantGatewayKeys must name each field that the gateway sets or reads. A
// field that it does not name has no check.
func TestCrossTenantGatewayKeysNameEachStampedField(t *testing.T) {
	sent, _, _ := relayCrossTenant(t, "status", `{"caller_job_path":"tenant-a/build"}`)
	if len(sent) != 1 {
		t.Fatalf("the gateway sent %d requests, want 1", len(sent))
	}
	var object map[string]any
	if err := json.Unmarshal(sent[0], &object); err != nil {
		t.Fatal(err)
	}
	got := slices.Sorted(maps.Keys(object))
	want := slices.Sorted(slices.Values(crossTenantGatewayKeys))
	if !slices.Equal(got, want) {
		t.Fatalf("the gateway sends the fields %v, and crossTenantGatewayKeys names %v", got, want)
	}
}

// Each body holds the keys that MiteLoopbackClient of the plugin sends for its kind.
// The strict decode of the recorder must accept each one after the relay.
func TestCrossTenantRelay_EachKindOfThePluginDecodesInTheRecorder(t *testing.T) {
	bodies := map[string]string{
		"build": `"caller_run_id":"r1","seq":"s1","target_tenant":"tenant-b","job_path":"release",` +
			`"params":{"KIND":"x"},"intent_key":"cron:a:1"`,
		"status":          `"run_id":"r1"`,
		"last_successful": `"target_tenant":"tenant-b","job_path":"release"`,
		"artifact_list":   `"run_id":"r1"`,
		"artifact_url":    `"run_id":"r1","path":"a/b.txt"`,
		"lock_acquire": `"target_tenant":"tenant-b","name":"db","run_id":"r1","lease_seconds":60,` +
			`"waiting_since":"2026-01-01T00:00:00Z"`,
		"lock_renew":   `"target_tenant":"tenant-b","name":"db","run_id":"r1","lease_seconds":60`,
		"lock_release": `"target_tenant":"tenant-b","name":"db","run_id":"r1"`,
		"task_start": `"caller_run_id":"r1","step_id":"s1","attempt":1,"state_epoch":1737000000001,` +
			`"state_generation":8,"task":"review","inputs":{"CLUSTER":"x"},"wait":true,"stage_id":"12"`,
		"task_status": `"caller_run_id":"r1","step_id":"s1","attempt":1`,
		"task_cancel": `"caller_run_id":"r1","step_id":"s1","attempt":1`,
	}
	product := slices.Concat(slices.Collect(maps.Keys(crossTenantKinds)), slices.Collect(maps.Keys(crossTenantTaskKinds)))
	slices.Sort(product)
	if want := slices.Sorted(slices.Values(allCrossTenantKinds())); !slices.Equal(product, want) {
		t.Errorf("the gateway knows the kinds %v, want %v", product, want)
	}
	for _, kind := range allCrossTenantKinds() {
		body, ok := bodies[kind]
		if !ok {
			t.Errorf("no body for the kind %s", kind)
			continue
		}
		sent, reply, _ := relayCrossTenant(t, kind, `{"kind":"`+kind+`","caller_job_path":"tenant-a/build",`+body+`}`)
		if len(sent) != 1 {
			t.Errorf("%s: the gateway sent %d requests, reply %s", kind, len(sent), reply)
			continue
		}
		var got recordstore.CrossTenantRequest
		if err := strictjson.Decode(sent[0], &got); err != nil || got.Kind != kind || got.CallerTenant != "tenant-a" {
			t.Errorf("%s: decode = %+v, %v", kind, got, err)
		}
		// The relay decodes a number to a float. The checkpoint must stay exact.
		if kind == "task_start" && (got.StateEpoch != 1737000000001 || got.StateGeneration != 8 || got.CallerInstance != relayInstance) {
			t.Errorf("the checkpoint is %d and %d, and the instance is %q", got.StateEpoch, got.StateGeneration, got.CallerInstance)
		}
	}
}
