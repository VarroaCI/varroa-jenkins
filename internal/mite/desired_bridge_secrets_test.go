package mite

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/varroaci/varroa-jenkins/internal/bus"
	mitev1 "github.com/varroaci/varroa-jenkins/internal/mite/proto/mitev1"
)

// TestSecretsStateThroughBridge sends a SecretsState through the real desired
// bridge and a real stream. It arrives with each field, and the operator gets an
// answer. A gateway that does not know the command gives no answer, which
// TestServeDesiredStateDropsOtherMessages covers.
func TestSecretsStateThroughBridge(t *testing.T) {
	natsSrv := startNATS(t)
	busConn, lis, certAuth := startGatewayWithCA(t, natsSrv.ClientURL())
	gconn := dialWithMiteCert(t, lis.Addr().String(), certAuth, "cell", "ns")
	stream := openTestStream(t, gconn, "cell", "ns")

	want := &mitev1.SecretsState{
		Revision:   "r1",
		EngineName: "main",
		EngineJson: `{"audience":"varroa"}`,
		Tenants:    []*mitev1.TenantSecrets{{Tenant: "payments", CredentialsJson: `[{"id":"npm"}]`}},
	}
	data, err := json.Marshal(&mitev1.OperatorMessage{Message: &mitev1.OperatorMessage_SecretsState{SecretsState: want}})
	if err != nil {
		t.Fatal(err)
	}
	subject := bus.MiteDesiredSubject(bus.DefaultCluster, "ns", "cell")
	waitFor(t, func() bool {
		_, err := busConn.Request(subject, data, 5*time.Second)
		return err == nil
	}, 10*time.Second, "the bridge gave no answer to the operator")

	got := recvOperator(t, stream)
	if state := got.GetSecretsState(); !reflect.DeepEqual(state, want) {
		t.Fatalf("the mite got %+v, want %+v", state, want)
	}
}

// TestDesiredStateWithoutSecretsEngineKeepsItsBytes proves that the new field
// changes no byte of a command that does not set it.
func TestDesiredStateWithoutSecretsEngineKeepsItsBytes(t *testing.T) {
	data, err := json.Marshal(&mitev1.OperatorMessage{Message: &mitev1.OperatorMessage_DesiredState{
		DesiredState: &mitev1.DesiredStateCommand{CommandId: "c", Cell: true}}})
	if err != nil {
		t.Fatal(err)
	}
	if want := `{"desired_state":{"command_id":"c","cell":true}}`; string(data) != want {
		t.Fatalf("bytes = %s, want %s", data, want)
	}
}

// TestAgentTasksStateThroughBridge sends both values of an AgentTasksState through
// the real desired bridge and a real stream. The mite gets a message for false too,
// and the desired state gets no field for the feature.
func TestAgentTasksStateThroughBridge(t *testing.T) {
	busConn, lis, certAuth := startGatewayWithCA(t, startNATS(t).ClientURL())
	stream := openTestStream(t, dialWithMiteCert(t, lis.Addr().String(), certAuth, "cell", "ns"), "cell", "ns")
	for _, enabled := range []bool{true, false} {
		offerToMite(t, busConn, "ns", "cell", &mitev1.OperatorMessage{Message: &mitev1.OperatorMessage_AgentTasksState{
			AgentTasksState: &mitev1.AgentTasksState{Enabled: enabled}}})
		if state := recvOperator(t, stream).GetAgentTasksState(); state == nil || state.Enabled != enabled {
			t.Fatalf("the mite got %+v, want the value %v", state, enabled)
		}
	}
	command := reflect.TypeOf(mitev1.DesiredStateCommand{})
	for i := range command.NumField() {
		if name := command.Field(i).Name; strings.Contains(name, "AgentTask") {
			t.Errorf("the desired state has the field %s", name)
		}
	}
}

// offerToMite sends msg as the operator does, until the gateway confirms it.
func offerToMite(t *testing.T, conn *bus.Conn, ns, name string, msg *mitev1.OperatorMessage) {
	t.Helper()
	data, err := json.Marshal(msg)
	if err != nil {
		t.Fatal(err)
	}
	waitFor(t, func() bool {
		_, err := conn.Request(bus.MiteDesiredSubject(bus.DefaultCluster, ns, name), data, 5*time.Second)
		return err == nil
	}, 10*time.Second, "the bridge gave no answer to the operator")
}
