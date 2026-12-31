package mite

import (
	"context"
	"crypto/ed25519"
	"crypto/tls"
	"encoding/pem"
	"fmt"
	"io"
	"log/slog"
	"os"
	"sync"
	"time"

	"go.opentelemetry.io/contrib/instrumentation/google.golang.org/grpc/otelgrpc"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/keepalive"
	"google.golang.org/grpc/peer"
	"google.golang.org/grpc/status"

	"github.com/varroaci/varroa-jenkins/internal/ca"
	mitev1 "github.com/varroaci/varroa-jenkins/internal/mite/proto/mitev1"
	"github.com/varroaci/varroa-jenkins/internal/telemetry"
)

// Server is the gRPC server that implements the Mite service. It accepts
// connections from mite sidecars, verifies their TLS certificates, and
// provides command-and-control over a bidirectional stream.
type Server struct {
	ca            *ca.CA
	tokens        *TokenSigner
	consumed      ConsumedTokenStore // single-use enforcement for bootstrap tokens
	grpcServer    *grpc.Server
	streamHandler StreamHandler // receives every CommandStream event; never nil

	// ServerEndpoint is the endpoint returned in RegisterResponse so mites
	// know where to connect their CommandStream. Defaults to the legacy
	// hardcoded value if not set.
	ServerEndpoint string

	Logger *slog.Logger

	// sendStallAfter overrides streamSendStallAfter in a test.
	sendStallAfter time.Duration
}

// sendStallBound returns the bound of one Send on a mite stream.
func (s *Server) sendStallBound() time.Duration {
	if s.sendStallAfter > 0 {
		return s.sendStallAfter
	}
	return streamSendStallAfter
}

// NewServer creates a new Mite gRPC server with TLS credentials issued by
// the given CA. handler receives every CommandStream event. NewServer panics
// when handler is nil, because a server without a handler drops every mite
// message. Additional DNS SANs (e.g. the operator service hostname) are
// included in the server certificate so clients can verify the hostname.
// It registers the Mite service and installs the mTLS auth interceptor.
func NewServer(certAuth *ca.CA, tokenSigner *TokenSigner, handler StreamHandler, extraSANs ...string) *Server {
	if handler == nil {
		panic("mite.NewServer: a StreamHandler is required")
	}
	s := &Server{
		ca:            certAuth,
		tokens:        tokenSigner,
		consumed:      newInMemoryConsumedStore(),
		streamHandler: handler,
	}

	serverCert, err := certAuth.IssueServerCert(extraSANs...)
	if err != nil {
		slog.Error("failed to issue server certificate", "error", err)
		os.Exit(1)
	}

	tlsCfg := &tls.Config{
		Certificates: []tls.Certificate{serverCert},
		ClientAuth:   tls.VerifyClientCertIfGiven,
		ClientCAs:    certAuth.CertPool(),
		MinVersion:   tls.VersionTLS13,
	}

	opts := []grpc.ServerOption{
		grpc.Creds(credentials.NewTLS(tlsCfg)),
		mitev1.ServerCodec(),
		grpc.UnaryInterceptor(AuthInterceptor(certAuth)),
		grpc.KeepaliveEnforcementPolicy(keepalive.EnforcementPolicy{
			MinTime:             15 * time.Second,
			PermitWithoutStream: true,
		}),
		grpc.KeepaliveParams(keepalive.ServerParameters{
			Time:    30 * time.Second,
			Timeout: 10 * time.Second,
		}),
	}
	if !telemetry.Disabled() {
		opts = append(opts, grpc.StatsHandler(otelgrpc.NewServerHandler()))
	}

	s.grpcServer = grpc.NewServer(opts...)

	mitev1.RegisterMiteServer(s.grpcServer, s)

	return s
}

// GRPCServer returns the underlying gRPC server.
func (s *Server) GRPCServer() *grpc.Server {
	return s.grpcServer
}

// TokenSigner returns the bootstrap token signer.
func (s *Server) TokenSigner() *TokenSigner {
	return s.tokens
}

// SetConsumedTokenStore substitutes the bootstrap-token single-use backend (e.g. a
// shared store for cross-replica enforcement). It must be called before serving; it
// stops the default in-memory sweeper it replaces.
func (s *Server) SetConsumedTokenStore(store ConsumedTokenStore) {
	if c, ok := s.consumed.(interface{ stop() }); ok {
		c.stop()
	}
	s.consumed = store
}

// Register handles the mite registration RPC. It validates the bootstrap
// token (first-time registration) or the existing client certificate
// (renewal) and issues a new client certificate.
func (s *Server) Register(ctx context.Context, req *mitev1.RegisterRequest) (*mitev1.RegisterResponse, error) {
	if req.ControllerName == "" || req.Namespace == "" {
		return nil, status.Error(codes.InvalidArgument, "controller_name and namespace are required")
	}

	if req.BootstrapToken != "" {
		// First-time registration with a bootstrap token.
		tokenCtrl, tokenNS, err := ParseTokenIdentity(req.BootstrapToken)
		if err != nil {
			return nil, status.Error(codes.Unauthenticated, "malformed bootstrap token")
		}
		if tokenCtrl != req.ControllerName || tokenNS != req.Namespace {
			return nil, status.Error(codes.PermissionDenied, "bootstrap token does not match requested identity")
		}
		claims, err := s.tokens.ValidateToken(req.BootstrapToken, req.ControllerName, req.Namespace)
		if err != nil {
			return nil, status.Error(codes.Unauthenticated, "invalid or expired bootstrap token")
		}
		// Single-use: reject replay of an already-consumed jti.
		if !s.consumed.Consume(claims.JTI, time.Unix(claims.Expiry, 0)) {
			return nil, status.Error(codes.PermissionDenied, "bootstrap token already used")
		}
	} else {
		// Certificate renewal: verify the existing client certificate.
		p, ok := peer.FromContext(ctx)
		if !ok {
			return nil, status.Error(codes.Unauthenticated, "no peer info")
		}
		tlsInfo, ok := p.AuthInfo.(credentials.TLSInfo)
		if !ok || len(tlsInfo.State.PeerCertificates) == 0 {
			return nil, status.Error(codes.Unauthenticated, "client certificate required for renewal")
		}
		cn := tlsInfo.State.PeerCertificates[0].Subject.CommonName
		expectedCN := fmt.Sprintf("%s.%s", req.ControllerName, req.Namespace)
		if cn != expectedCN {
			return nil, status.Error(codes.PermissionDenied, "certificate CN does not match requested identity")
		}
	}

	pubkey := ed25519.PublicKey(req.PublicKey)
	cert, err := s.ca.IssueMiteCert(req.ControllerName, req.Namespace, pubkey, req.CellInstance)
	if err != nil {
		if s.Logger != nil {
			s.Logger.Error("issue mite cert failed", "controller", req.ControllerName, "namespace", req.Namespace, "error", err)
		}
		return nil, status.Errorf(codes.Internal, "issue certificate: %v", err)
	}

	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cert.Raw})

	// Warm the same-replica cache with the mite's pod unique identifier.
	// The certificate just issued carries the same value in its URI SAN
	// (IssueMiteCert above), which is the authoritative source every
	// gateway replica reads at CommandStream open — this registration and
	// that later stream need not land on the same replica. This cache only
	// helps a stream that opens on this replica before it presents that
	// certificate.
	if req.CellInstance != "" {
		if rec, ok := s.streamHandler.(cellInstanceRecorder); ok {
			rec.RecordCellInstance(req.ControllerName, req.Namespace, req.CellInstance)
		}
	}

	endpoint := s.ServerEndpoint
	if endpoint == "" {
		endpoint = "varroa-varroa-gateway.varroa-system.svc.cluster.local:9090"
	}

	return &mitev1.RegisterResponse{
		CertificatePem: string(certPEM),
		CaPem:          string(s.ca.CAPEM()),
		ServerEndpoint: endpoint,
	}, nil
}

// CommandStream handles the bidirectional streaming RPC for mite
// command-and-control. Mites send heartbeats, state snapshots, and command
// results; the server sends desired-state commands.
func (s *Server) CommandStream(stream mitev1.Mite_CommandStreamServer) error {
	// The first message from the mite must be a hello.
	firstMsg, err := stream.Recv()
	if err != nil {
		return status.Errorf(codes.Internal, "recv hello: %v", err)
	}

	hello := firstMsg.GetHello()
	if hello == nil {
		return status.Error(codes.InvalidArgument, "first message must be hello")
	}

	// Extract client certificate from TLS peer info.
	p, ok := peer.FromContext(stream.Context())
	if !ok {
		return status.Error(codes.Unauthenticated, "no peer info")
	}

	tlsInfo, ok := p.AuthInfo.(credentials.TLSInfo)
	if !ok || len(tlsInfo.State.PeerCertificates) == 0 {
		return status.Error(codes.Unauthenticated, "no client certificate")
	}

	// Defense-in-depth: explicitly verify the presented chain against our CA rather
	// than trusting PeerCertificates[0] (ClientAuth is VerifyClientCertIfGiven), and
	// read the CN from the VERIFIED leaf.
	rawCerts := make([][]byte, len(tlsInfo.State.PeerCertificates))
	for i, cert := range tlsInfo.State.PeerCertificates {
		rawCerts[i] = cert.Raw
	}
	leaf, err := s.ca.VerifyClientCert(rawCerts)
	if err != nil {
		return status.Errorf(codes.Unauthenticated, "verify client certificate: %v", err)
	}
	cn := leaf.Subject.CommonName

	// Parse "controllerName.namespace" from the certificate CN.
	controllerName, namespace, err := parseCN(cn)
	if err != nil {
		return status.Errorf(codes.Unauthenticated, "invalid certificate CN: %v", err)
	}

	if s.Logger != nil {
		s.Logger.Info("mite stream connected", "controller", controllerName, "namespace", namespace, "version", hello.Version)
	}

	handler := s.streamHandler

	// The mite's cell instance travels on the verified leaf's URI SAN
	// (IssueMiteCert stamps it there), not only in the same-replica cache
	// Register warms — the mite can register on one gateway replica and
	// open this stream on another, which never saw that Register call.
	// Read it from the cert every time a stream opens, before any build
	// event on this stream gets mapped to an ingest envelope.
	cellInstance := ca.CellInstanceFromCert(leaf)
	if cellInstance != "" {
		if rec, ok := handler.(cellInstanceRecorder); ok {
			rec.RecordCellInstance(controllerName, namespace, cellInstance)
		}
	}
	// A build event, a run-state chunk, a command result, a claim, and an
	// identity request take this stream's own instance, never the map entry above. Another pod of
	// the same controller can overwrite that entry while this stream is
	// still the current one.
	streamEvents, _ := handler.(streamBuildEventHandler)
	streamInstance, _ := handler.(streamInstanceHandler)
	streamIdentity, _ := handler.(streamIdentityHandler)
	streamCrossTenant, _ := handler.(streamCrossTenantHandler)

	// Every send of this stream, the read loop's own acks included, goes
	// through one writer goroutine and has a bound (streamSender).
	stallAfter := s.sendStallBound()
	sender := newStreamSender(func(msg *mitev1.OperatorMessage) error {
		if ds := msg.GetDesiredState(); ds != nil {
			span := trace.SpanFromContext(stream.Context())
			span.AddEvent("desiredState.push", trace.WithAttributes(attribute.String("command_id", ds.CommandId)))
		}
		return stream.Send(msg)
	}, stream.Context().Done(), stallAfter, func(kind string) {
		if s.Logger != nil {
			s.Logger.Warn("mite stream stalled: a send made no progress, ending the stream",
				"controller", controllerName, "namespace", namespace, "message", kind, "stallAfter", stallAfter)
		}
	})
	defer sender.end()
	send := sender.Send

	connToken := handler.OnConnect(controllerName, namespace, hello.Version, leaf.NotAfter, send)
	defer handler.OnDisconnect(controllerName, namespace, connToken)

	// The presence timer stops before OnDisconnect runs, because deferred
	// calls run in reverse order. Its writes then never follow the
	// disconnect delete.
	loop := &readLoopState{}
	loop.set(readLoopRecv)
	stopPresence := keepPresence(stream.Context(), handler, controllerName, namespace, connToken, loop)
	defer stopPresence()

	// A stalled send ends the stream. Only the end of the stream releases
	// the Send that flow control holds. The mite then connects again and
	// replays what it retains.
	stalled := func() error {
		return status.Errorf(codes.Unavailable, "mite stream stalled: a send made no progress for %s", stallAfter)
	}

	// Recv runs on its own goroutine, so the loop waits for the next message
	// and for a stalled send at once. A mite that neither reads nor sends
	// otherwise keeps the loop in Recv, and the writer in Send, until the
	// transport ends.
	recvDone := make(chan struct{})
	defer close(recvDone)
	recvs := receiveStream(stream, recvDone)

	// Read loop: process incoming messages from the mite.
	for {
		if sender.isStalled() {
			return stalled()
		}
		loop.set(readLoopRecv)
		var r streamRecv
		select {
		case r = <-recvs:
		case <-sender.stalledCh():
			return stalled()
		}
		msg, err := r.msg, r.err
		if err != nil {
			if err == io.EOF {
				return nil
			}
			return status.Errorf(codes.Internal, "recv: %v", err)
		}
		if sender.isStalled() {
			return stalled()
		}

		// The mite may have reconnected while this stream was still open. Its
		// watch goroutines were already cancelled by the replacement's
		// OnConnect, but the read loop keeps dispatching, so a late heartbeat,
		// snapshot, plugin inventory or command result from here writes stale
		// data into state the replacement now owns — a Connected controller
		// reporting a dead connection's version or health, with nothing marking
		// it as stale. Gate once, centrally: end the stream instead of
		// dispatching. A superseded stream that then goes silent still holds
		// its transport until the peer closes it or the transport fails —
		// keepalive only reaps a peer that stops answering pings, so a
		// duplicate client that keeps the connection healthy but says nothing
		// lingers. It writes nothing, which is the part that mattered. The
		// deferred OnDisconnect is
		// token-guarded and correctly no-ops for a superseded stream.
		//
		// This is a check, not a reservation: a supersede landing between the
		// check and the handler's write still lets this one message through.
		// Closing that window means holding a per-controller lock across the
		// handler's NATS publish and KV Put, which AGENTS.md rules out for the
		// presence path — one slow JetStream write would stall every
		// controller's heartbeat. Nor is it the real bound: a message already
		// in flight when the replacement connects is equally stale and no gate
		// can see it. What this removes is the unbounded case, a superseded
		// stream dispatching for the life of the gateway pod; what remains is
		// at most one message and self-heals on the live mite's next heartbeat
		// (15s).
		if !handler.IsCurrentConnection(controllerName, namespace, connToken) {
			if s.Logger != nil {
				s.Logger.Info("closing superseded mite stream",
					"controller", controllerName, "namespace", namespace, "token", connToken)
			}
			return status.Error(codes.Aborted, "stream superseded by a newer connection")
		}

		loop.set(miteMessageKind(msg))
		switch m := msg.Message.(type) {
		case *mitev1.MiteMessage_Heartbeat:
			handler.OnHeartbeat(controllerName, namespace, m.Heartbeat)

		case *mitev1.MiteMessage_StateSnapshot:
			handler.OnSnapshot(controllerName, namespace, m.StateSnapshot)

		case *mitev1.MiteMessage_CommandResult:
			// The operator compares this value with status.cell.instance, so
			// it comes from the certificate of this stream, never from the
			// payload. A value that the mite sent is replaced.
			if ds := m.CommandResult.GetDesiredState(); ds != nil {
				ds.CellInstance = cellInstance
			}
			if streamInstance != nil {
				streamInstance.OnStreamCommandResult(controllerName, namespace, cellInstance, m.CommandResult)
			} else {
				handler.OnCommandResult(controllerName, namespace, m.CommandResult)
			}

		case *mitev1.MiteMessage_TokenRefreshRequest:
			// The operator answers the request with a TokenGrant on the
			// desired-state request. The server must not mint a token itself.
			handler.OnTokenRefreshRequest(controllerName, namespace, m.TokenRefreshRequest)

		case *mitev1.MiteMessage_ObservabilityReport:
			handler.OnObservabilityReport(controllerName, namespace, m.ObservabilityReport)

		case *mitev1.MiteMessage_ContentResponse:
			if cr := m.ContentResponse; cr != nil {
				handler.OnContentResponse(cr.RequestId, cr)
			}

		case *mitev1.MiteMessage_JenkinsActivity:
			if ja := m.JenkinsActivity; ja != nil {
				handler.OnJenkinsActivity(controllerName, namespace, ja)
			}

		case *mitev1.MiteMessage_PluginInventory:
			if pi := m.PluginInventory; pi != nil {
				handler.OnPluginInventory(controllerName, namespace, pi)
			}

		case *mitev1.MiteMessage_BuildEvent:
			if be := m.BuildEvent; be != nil {
				var err error
				if streamEvents != nil {
					err = streamEvents.OnStreamBuildEvent(controllerName, namespace, cellInstance, connToken, be)
				} else {
					err = handler.OnBuildEvent(controllerName, namespace, connToken, be)
				}
				if err != nil {
					if s.Logger != nil {
						s.Logger.Warn("build event handling failed, closing stream",
							"controller", controllerName, "namespace", namespace, "error", err)
					}
					return status.Errorf(codes.ResourceExhausted, "build event: %v", err)
				}
			}

		case *mitev1.MiteMessage_ClaimRequest:
			if cr := m.ClaimRequest; cr != nil {
				// The ledger records this value as the owner of the run,
				// so a non-empty certificate instance replaces the payload
				// value. An empty certificate keeps the payload value.
				if cellInstance != "" {
					cr.CellInstance = cellInstance
				}
				handler.OnClaimRequest(controllerName, namespace, connToken, cr, send)
			}

		case *mitev1.MiteMessage_LogChunk:
			if lc := m.LogChunk; lc != nil {
				handler.OnLogChunk(controllerName, namespace, lc)
			}

		case *mitev1.MiteMessage_TailAck:
			if ta := m.TailAck; ta != nil {
				handler.OnTailAck(controllerName, namespace, ta)
			}

		case *mitev1.MiteMessage_CrossTenantRequest:
			if ctr := m.CrossTenantRequest; ctr != nil {
				if streamCrossTenant != nil {
					streamCrossTenant.OnStreamCrossTenantRequest(controllerName, namespace, cellInstance, connToken, ctr, send)
				} else {
					handler.OnCrossTenantRequest(controllerName, namespace, connToken, ctr, send)
				}
			}

		case *mitev1.MiteMessage_IdentityRequest:
			if ir := m.IdentityRequest; ir != nil {
				if streamIdentity != nil {
					streamIdentity.OnStreamIdentityRequest(controllerName, namespace, cellInstance, connToken, ir, send)
				} else {
					handler.OnIdentityRequest(controllerName, namespace, connToken, ir, send)
				}
			}

		case *mitev1.MiteMessage_SecretEvent:
			if se := m.SecretEvent; se != nil {
				handler.OnSecretEvent(controllerName, namespace, se)
			}

		case *mitev1.MiteMessage_RunStateChunk:
			if rsc := m.RunStateChunk; rsc != nil {
				if streamInstance != nil {
					streamInstance.OnStreamRunStateChunk(controllerName, namespace, cellInstance, rsc)
				} else {
					handler.OnRunStateChunk(controllerName, namespace, rsc)
				}
			}

		case *mitev1.MiteMessage_RunStateRequest:
			if rsr := m.RunStateRequest; rsr != nil {
				handler.OnRunStateRequest(controllerName, namespace, rsr, send)
			}
		}
	}
}

// streamRecv is the result of one Recv of a mite stream.
type streamRecv struct {
	msg *mitev1.MiteMessage
	err error
}

// receiveStream calls Recv of stream on one goroutine and gives each result
// to the returned channel. After the hello, no other caller may call Recv,
// because gRPC does not allow two concurrent Recv calls on one stream. The
// goroutine holds at most one message that the read loop did not take. It
// returns after the first error, or when done closes. gRPC ends the stream
// context when the CommandStream handler returns, which ends a Recv that
// waits.
func receiveStream(stream mitev1.Mite_CommandStreamServer, done <-chan struct{}) <-chan streamRecv {
	out := make(chan streamRecv)
	go func() {
		for {
			msg, err := stream.Recv()
			select {
			case out <- streamRecv{msg: msg, err: err}:
			case <-done:
				return
			}
			if err != nil {
				return
			}
		}
	}()
	return out
}

// readLoopState records what the read loop of one stream does: it waits for
// a mite message, or it runs the handler of one message kind. The presence
// timer reads it from another goroutine.
type readLoopState struct {
	mu    sync.Mutex
	state string
	since time.Time
}

// set records state as the current state of the loop, from now.
func (l *readLoopState) set(state string) {
	now := time.Now()
	l.mu.Lock()
	l.state, l.since = state, now
	l.mu.Unlock()
}

// read returns the current state of the loop and when it started.
func (l *readLoopState) read() (string, time.Time) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.state, l.since
}

// miteMessageKind returns the oneof field name of msg, for example
// "log_chunk". A kind with no case here returns its Go type name.
func miteMessageKind(msg *mitev1.MiteMessage) string {
	switch msg.Message.(type) {
	case *mitev1.MiteMessage_Hello:
		return "hello"
	case *mitev1.MiteMessage_Heartbeat:
		return "heartbeat"
	case *mitev1.MiteMessage_StateSnapshot:
		return "state_snapshot"
	case *mitev1.MiteMessage_CommandResult:
		return "command_result"
	case *mitev1.MiteMessage_TokenRefreshRequest:
		return "token_refresh_request"
	case *mitev1.MiteMessage_ObservabilityReport:
		return "observability_report"
	case *mitev1.MiteMessage_ContentResponse:
		return "content_response"
	case *mitev1.MiteMessage_JenkinsActivity:
		return "jenkins_activity"
	case *mitev1.MiteMessage_PluginInventory:
		return "plugin_inventory"
	case *mitev1.MiteMessage_BuildEvent:
		return "build_event"
	case *mitev1.MiteMessage_ClaimRequest:
		return "claim_request"
	case *mitev1.MiteMessage_LogChunk:
		return "log_chunk"
	case *mitev1.MiteMessage_TailAck:
		return "tail_ack"
	case *mitev1.MiteMessage_CrossTenantRequest:
		return "cross_tenant_request"
	case *mitev1.MiteMessage_RunStateChunk:
		return "run_state_chunk"
	case *mitev1.MiteMessage_RunStateRequest:
		return "run_state_request"
	case *mitev1.MiteMessage_IdentityRequest:
		return "identity_request"
	case *mitev1.MiteMessage_SecretEvent:
		return "secret_event"
	case nil:
		return "empty"
	default:
		return fmt.Sprintf("%T", msg.Message)
	}
}

// keepPresence starts the presence timer of one stream when handler has
// one. The returned stop ends the timer and waits for it. The timer also
// ends with ctx, the stream context, which gRPC ends when the peer goes
// away, also while a handler blocks the read loop.
func keepPresence(ctx context.Context, handler StreamHandler, name, ns string, token int64, loop *readLoopState) func() {
	keeper, ok := handler.(presenceKeeper)
	if !ok {
		return func() {}
	}
	ctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		keeper.KeepPresence(ctx, name, ns, token, loop.read)
	}()
	return func() {
		cancel()
		<-done
	}
}

// Ensure Server implements the MiteServer interface.
var _ mitev1.MiteServer = (*Server)(nil)
