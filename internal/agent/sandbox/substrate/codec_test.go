package substrate

import (
	"context"
	"testing"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/health"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"

	// The import registers the JSON codec of the mite stream under the name
	// "proto", as the operator binary does.
	_ "github.com/varroaci/varroa-jenkins/internal/mite/proto/mitev1"
)

// TestCallIsProtobufWithTheMiteCodec checks that a call of the client reaches a
// server that accepts only protobuf, in a binary that links the mite package.
// The same call with no forced codec fails, which proves that the mite codec is
// active in this binary and that Dial registers no codec.
func TestCallIsProtobufWithTheMiteCodec(t *testing.T) {
	t.Parallel()

	cfg := serve(t, newTestCA(t), "t", func(s *grpc.Server) { healthpb.RegisterHealthServer(s, health.NewServer()) })

	resp, err := healthpb.NewHealthClient(dial(t, cfg).conn).Check(context.Background(), &healthpb.HealthCheckRequest{})
	if err != nil {
		t.Fatalf("call with the forced codec: %v", err)
	}
	if resp.GetStatus() != healthpb.HealthCheckResponse_SERVING {
		t.Fatalf("status = %v, want SERVING", resp.GetStatus())
	}

	plain, err := grpc.NewClient(cfg.APIAddr, grpc.WithTransportCredentials(credentials.NewTLS(tlsConfig(cfg.ServerName, cfg.RootsPath))))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = plain.Close() }()
	// The service name makes the JSON body different from an empty message.
	if _, err := healthpb.NewHealthClient(plain).Check(context.Background(), &healthpb.HealthCheckRequest{Service: "x"}); err == nil {
		t.Fatal("a call with no forced codec succeeded")
	}
}

// TestCodecRefusesOtherTypes checks that the codec refuses a value that is not
// a protobuf message.
func TestCodecRefusesOtherTypes(t *testing.T) {
	t.Parallel()

	if _, err := (protoCodec{}).Marshal("x"); err == nil {
		t.Error("Marshal of a string succeeded")
	}
	if err := (protoCodec{}).Unmarshal(nil, new(string)); err == nil {
		t.Error("Unmarshal into a string succeeded")
	}
}
