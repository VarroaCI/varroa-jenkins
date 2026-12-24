package mitev1

import (
	"context"
	"encoding/json"
	"net"
	"strings"
	"testing"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
)

func TestTokenRefreshRequestRoundTrip(t *testing.T) {
	req := &TokenRefreshRequest{}
	data, err := json.Marshal(req)
	if err != nil {
		t.Fatalf("marshal TokenRefreshRequest: %v", err)
	}
	var req2 TokenRefreshRequest
	if err := json.Unmarshal(data, &req2); err != nil {
		t.Fatalf("unmarshal TokenRefreshRequest: %v", err)
	}
}

func TestTokenGrantRoundTrip(t *testing.T) {
	grant := &TokenGrant{
		MiteJenkinsToken:    "eyJhbGciOiJSUzI1NiJ9.token",
		MiteJenkinsTokenExp: 1234567890,
	}
	data, err := json.Marshal(grant)
	if err != nil {
		t.Fatalf("marshal TokenGrant: %v", err)
	}
	var grant2 TokenGrant
	if err := json.Unmarshal(data, &grant2); err != nil {
		t.Fatalf("unmarshal TokenGrant: %v", err)
	}
	if grant2.MiteJenkinsToken != grant.MiteJenkinsToken {
		t.Errorf("token mismatch: got %q, want %q", grant2.MiteJenkinsToken, grant.MiteJenkinsToken)
	}
	if grant2.MiteJenkinsTokenExp != grant.MiteJenkinsTokenExp {
		t.Errorf("exp mismatch: got %d, want %d", grant2.MiteJenkinsTokenExp, grant.MiteJenkinsTokenExp)
	}
}

func TestMiteMessageTokenRefreshRequestRoundTrip(t *testing.T) {
	mm := &MiteMessage{
		Message: &MiteMessage_TokenRefreshRequest{
			TokenRefreshRequest: &TokenRefreshRequest{},
		},
	}
	data, err := json.Marshal(mm)
	if err != nil {
		t.Fatalf("marshal MiteMessage with TokenRefreshRequest: %v", err)
	}
	var mm2 MiteMessage
	if err := json.Unmarshal(data, &mm2); err != nil {
		t.Fatalf("unmarshal MiteMessage with TokenRefreshRequest: %v", err)
	}
	if mm2.GetTokenRefreshRequest() == nil {
		t.Error("GetTokenRefreshRequest returned nil after round trip")
	}
}

func TestOperatorMessageTokenGrantRoundTrip(t *testing.T) {
	om := &OperatorMessage{
		Message: &OperatorMessage_TokenGrant{
			TokenGrant: &TokenGrant{
				MiteJenkinsToken:    "fresh-token",
				MiteJenkinsTokenExp: 9876543210,
			},
		},
	}
	data, err := json.Marshal(om)
	if err != nil {
		t.Fatalf("marshal OperatorMessage with TokenGrant: %v", err)
	}

	// Verify JSON structure.
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		t.Fatalf("unmarshal raw: %v", err)
	}
	if _, ok := raw["token_grant"]; !ok {
		t.Error("missing token_grant key in JSON")
	}

	var om2 OperatorMessage
	if err := json.Unmarshal(data, &om2); err != nil {
		t.Fatalf("unmarshal OperatorMessage with TokenGrant: %v", err)
	}
	grant := om2.GetTokenGrant()
	if grant == nil {
		t.Fatal("GetTokenGrant returned nil after round trip")
	}
	if grant.MiteJenkinsToken != "fresh-token" {
		t.Errorf("token mismatch: got %q, want %q", grant.MiteJenkinsToken, "fresh-token")
	}
	if grant.MiteJenkinsTokenExp != 9876543210 {
		t.Errorf("exp mismatch: got %d, want %d", grant.MiteJenkinsTokenExp, 9876543210)
	}
}

// TestBuildEventTemplateFieldsRoundTrip proves the four template-resolution
// fields (38-41) survive a marshal/unmarshal round trip at their own field
// numbers, distinct from delivery_id (42).
func TestBuildEventTemplateFieldsRoundTrip(t *testing.T) {
	evt := &BuildEvent{
		Phase:           "STARTED",
		RunId:           "run-1",
		TemplateName:    "go-service",
		TemplateVersion: "2.1.4",
		MarkerPath:      ".varroa/pipeline.yaml",
		MarkerRevision:  "abc123",
		DeliveryId:      "github:delivery-1",
	}
	data, err := json.Marshal(evt)
	if err != nil {
		t.Fatalf("marshal BuildEvent: %v", err)
	}

	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		t.Fatalf("unmarshal raw: %v", err)
	}
	for _, key := range []string{"template_name", "template_version", "marker_path", "marker_revision", "delivery_id"} {
		if _, ok := raw[key]; !ok {
			t.Errorf("missing %q key in JSON", key)
		}
	}

	var evt2 BuildEvent
	if err := json.Unmarshal(data, &evt2); err != nil {
		t.Fatalf("unmarshal BuildEvent: %v", err)
	}
	if evt2.TemplateName != evt.TemplateName {
		t.Errorf("TemplateName = %q, want %q", evt2.TemplateName, evt.TemplateName)
	}
	if evt2.TemplateVersion != evt.TemplateVersion {
		t.Errorf("TemplateVersion = %q, want %q", evt2.TemplateVersion, evt.TemplateVersion)
	}
	if evt2.MarkerPath != evt.MarkerPath {
		t.Errorf("MarkerPath = %q, want %q", evt2.MarkerPath, evt.MarkerPath)
	}
	if evt2.MarkerRevision != evt.MarkerRevision {
		t.Errorf("MarkerRevision = %q, want %q", evt2.MarkerRevision, evt.MarkerRevision)
	}
	if evt2.DeliveryId != evt.DeliveryId {
		t.Errorf("DeliveryId = %q, want %q", evt2.DeliveryId, evt.DeliveryId)
	}
}

// TestBuildEventTemplateFieldsOmittedWhenEmpty proves a run with no
// template marshals none of the four fields, matching design.md D14: all
// four are empty for the default definition path.
func TestBuildEventTemplateFieldsOmittedWhenEmpty(t *testing.T) {
	evt := &BuildEvent{Phase: "STARTED", RunId: "run-1"}
	data, err := json.Marshal(evt)
	if err != nil {
		t.Fatalf("marshal BuildEvent: %v", err)
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		t.Fatalf("unmarshal raw: %v", err)
	}
	for _, key := range []string{"template_name", "template_version", "marker_path", "marker_revision"} {
		if _, ok := raw[key]; ok {
			t.Errorf("key %q present for a run with no template, want omitted", key)
		}
	}
}

// TestRunCommandActorRoundTrip proves the cancel payload's actor and the
// command result's actor survive a marshal/unmarshal round trip.
func TestRunCommandActorRoundTrip(t *testing.T) {
	cancel := &CancelBuildPayload{RunId: "run-1", JobPath: "team/app", BuildNumber: 3, Actor: "alice"}
	data, err := json.Marshal(cancel)
	if err != nil {
		t.Fatalf("marshal CancelBuildPayload: %v", err)
	}
	var cancel2 CancelBuildPayload
	if err := json.Unmarshal(data, &cancel2); err != nil {
		t.Fatalf("unmarshal CancelBuildPayload: %v", err)
	}
	if cancel2.Actor != "alice" {
		t.Errorf("CancelBuildPayload.Actor = %q, want alice (json %s)", cancel2.Actor, data)
	}

	res := &CommandResult{CommandId: "cancel-build-run-1", HttpStatus: 404, CommandType: CommandTypeCancelBuild, RunId: "run-1", Actor: "alice"}
	data, err = json.Marshal(&MiteMessage{Message: &MiteMessage_CommandResult{CommandResult: res}})
	if err != nil {
		t.Fatalf("marshal MiteMessage: %v", err)
	}
	var mm MiteMessage
	if err := json.Unmarshal(data, &mm); err != nil {
		t.Fatalf("unmarshal MiteMessage: %v", err)
	}
	got := mm.GetCommandResult()
	if got == nil || got.Actor != "alice" || got.HttpStatus != 404 {
		t.Errorf("CommandResult = %+v, want actor alice and status 404 (json %s)", got, data)
	}
}

// registerServer answers Register with the controller name of the request, and
// records the content type of the call.
type registerServer struct {
	UnimplementedMiteServer
	contentType chan string
}

func (s registerServer) Register(ctx context.Context, req *RegisterRequest) (*RegisterResponse, error) {
	md, _ := metadata.FromIncomingContext(ctx)
	s.contentType <- strings.Join(md.Get("content-type"), ",")
	return &RegisterResponse{ServerEndpoint: req.ControllerName}, nil
}

// earlierCodec is the codec of a mite of an earlier release. That mite forces
// no codec, so its calls name no content subtype.
type earlierCodec struct{ *jsonCodec }

func (earlierCodec) String() string { return "json" }

// TestMiteCallsBetweenReleases checks the content type of a call on both sides
// of a rolling upgrade. A gateway of an earlier release selects its codec by the
// subtype, and it has JSON under "proto". A mite of an earlier release sends no
// subtype.
func TestMiteCallsBetweenReleases(t *testing.T) {
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := grpc.NewServer(ServerCodec())
	contentType := make(chan string, 1)
	RegisterMiteServer(srv, registerServer{contentType: contentType})
	go func() { _ = srv.Serve(lis) }()
	t.Cleanup(srv.Stop)
	conn, err := grpc.NewClient(lis.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })

	req := &RegisterRequest{ControllerName: "main", Namespace: "ci"}
	for _, tc := range []struct {
		name, contentType string
		call              func(ctx context.Context) (*RegisterResponse, error)
	}{
		{
			name:        "mite of this release",
			contentType: "application/grpc+proto",
			call: func(ctx context.Context) (*RegisterResponse, error) {
				return NewMiteClient(conn).Register(ctx, req)
			},
		},
		{
			name:        "mite of an earlier release",
			contentType: "application/grpc",
			call: func(ctx context.Context) (*RegisterResponse, error) {
				resp := new(RegisterResponse)
				return resp, conn.Invoke(ctx, "/mitev1.Mite/Register", req, resp, grpc.CallCustomCodec(earlierCodec{}))
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resp, err := tc.call(context.Background())
			if err != nil {
				t.Fatalf("Register: %v", err)
			}
			if resp.ServerEndpoint != "main" {
				t.Errorf("the server read the controller name %q, want main", resp.ServerEndpoint)
			}
			if got := <-contentType; got != tc.contentType {
				t.Errorf("content type = %q, want %q", got, tc.contentType)
			}
		})
	}
}
