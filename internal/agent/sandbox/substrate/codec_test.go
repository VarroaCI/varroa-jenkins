package substrate

import (
	"context"
	"testing"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/health"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"

	// The operator binary links the mite protocol package too.
	_ "github.com/varroaci/varroa-jenkins/internal/mite/proto/mitev1"
)

// TestCallsAreProtobufWithTheMitePackage checks that a call of the client
// reaches a server that accepts only protobuf, in a binary that links the mite
// protocol package. A client with no forced codec reaches it too, which proves
// that the mite codec stays on the mite connections.
func TestCallsAreProtobufWithTheMitePackage(t *testing.T) {
	t.Parallel()

	const service = "x"
	cfg := serve(t, newTestCA(t), "t", func(s *grpc.Server) {
		h := health.NewServer()
		h.SetServingStatus(service, healthpb.HealthCheckResponse_SERVING)
		healthpb.RegisterHealthServer(s, h)
	})
	plain, err := grpc.NewClient(cfg.APIAddr, grpc.WithTransportCredentials(credentials.NewTLS(TLSConfig(cfg.ServerName, cfg.RootsPath))))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = plain.Close() })

	for name, conn := range map[string]*grpc.ClientConn{"client": dial(t, cfg).conn, "client with no forced codec": plain} {
		resp, err := healthpb.NewHealthClient(conn).Check(context.Background(), &healthpb.HealthCheckRequest{Service: service})
		if err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		if resp.GetStatus() != healthpb.HealthCheckResponse_SERVING {
			t.Errorf("%s: status = %v, want SERVING", name, resp.GetStatus())
		}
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
