package substrate

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"maps"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/varroaci/varroa-jenkins/internal/agent/sandbox/substrate/ateapi"
)

const (
	testAtespace   = "varroa"
	testServerName = "api.substrate.test"
	// maxArg is the largest command item that the API accepts, in bytes.
	maxArg = 4096
)

// fakeAPI holds the objects of the Agent Substrate API in maps. It applies the
// admission rules of the real API that the adapter can break.
type fakeAPI struct {
	ateapi.UnimplementedControlServer

	mu        sync.Mutex
	token     string
	atespaces map[string]bool
	templates map[string]*ateapi.ActorTemplate
	actors    map[string]*ateapi.Actor
	policies  map[string]*ateapi.EgressPolicy
	// pages is the answer of ListWorkers. The page token is the page index.
	pages [][]*ateapi.Worker
	// fail holds the error of a method by its short name.
	fail map[string]error
	// hang names a method that never answers.
	hang string
	// calls holds the short name of each call in order.
	calls []string
	// resumes counts the resumes that started an actor.
	resumes int
}

func newFakeAPI(token string) *fakeAPI {
	return &fakeAPI{
		token:     token,
		atespaces: map[string]bool{testAtespace: true},
		templates: map[string]*ateapi.ActorTemplate{},
		actors:    map[string]*ateapi.Actor{},
		policies:  map[string]*ateapi.EgressPolicy{},
		pages:     [][]*ateapi.Worker{{worker(ateapi.WorkerState_WORKER_STATE_ACTIVE, map[string]string{"pool": "varroa", "zone": "a"})}},
		fail:      map[string]error{},
	}
}

func worker(state ateapi.WorkerState, labels map[string]string) *ateapi.Worker {
	return &ateapi.Worker{Labels: labels, Status: &ateapi.WorkerStatus{State: state}}
}

// intercept checks the bearer token, records the call, applies a set failure,
// and holds the lock for the handler.
func (f *fakeAPI) intercept(ctx context.Context, req any, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
	method := info.FullMethod[strings.LastIndex(info.FullMethod, "/")+1:]
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.hang == method {
		f.mu.Unlock()
		<-ctx.Done()
		f.mu.Lock()
		return nil, ctx.Err()
	}
	md, _ := metadata.FromIncomingContext(ctx)
	if !slices.Equal(md.Get("authorization"), []string{"Bearer " + f.token}) {
		return nil, status.Error(codes.Unauthenticated, "bad token")
	}
	f.calls = append(f.calls, method)
	if err := f.fail[method]; err != nil {
		return nil, err
	}
	return handler(ctx, req)
}

func invalid(msg string) error { return status.Error(codes.InvalidArgument, msg) }

func (f *fakeAPI) GetAtespace(_ context.Context, req *ateapi.GetAtespaceRequest) (*ateapi.Atespace, error) {
	name := req.GetAtespace().GetName()
	if req.GetAtespace().GetAtespace() != "" || name == "" {
		return nil, invalid("an atespace has a name and no atespace")
	}
	if !f.atespaces[name] {
		return nil, status.Error(codes.NotFound, "no atespace")
	}
	return &ateapi.Atespace{Metadata: &ateapi.ResourceMetadata{Name: name}}, nil
}

func (f *fakeAPI) ListWorkers(_ context.Context, req *ateapi.ListWorkersRequest) (*ateapi.ListWorkersResponse, error) {
	i := 0
	if tok := req.GetOptions().GetPageToken(); tok != "" {
		var err error
		if i, err = strconv.Atoi(tok); err != nil {
			return nil, invalid("page token")
		}
	}
	if i >= len(f.pages) {
		return &ateapi.ListWorkersResponse{}, nil
	}
	resp := &ateapi.ListWorkersResponse{Workers: f.pages[i]}
	if i+1 < len(f.pages) {
		resp.NextPageToken = strconv.Itoa(i + 1)
	}
	return resp, nil
}

func (f *fakeAPI) CreateActorTemplate(_ context.Context, req *ateapi.CreateActorTemplateRequest) (*ateapi.ActorTemplate, error) {
	tmpl := req.GetActorTemplate()
	if err := admitTemplate(tmpl); err != nil {
		return nil, err
	}
	if !f.atespaces[tmpl.GetMetadata().GetAtespace()] {
		return nil, status.Error(codes.FailedPrecondition, "no atespace")
	}
	name := tmpl.GetMetadata().GetName()
	if f.templates[name] != nil {
		return nil, status.Error(codes.AlreadyExists, "template exists")
	}
	stored := proto.CloneOf(tmpl)
	stamp(stored.Metadata)
	stored.Status = &ateapi.ActorTemplateStatus{}
	f.templates[name] = stored
	return stored, nil
}

// stamp sets the metadata that the server owns.
func stamp(m *ateapi.ResourceMetadata) {
	m.Uid, m.Version, m.CreateTime = "0198f3c2-0000-7000-8000-000000000000", 1, timestamppb.Now()
}

func (f *fakeAPI) GetActorTemplate(_ context.Context, req *ateapi.GetActorTemplateRequest) (*ateapi.ActorTemplate, error) {
	tmpl := f.templates[req.GetActorTemplate().GetName()]
	if tmpl == nil {
		return nil, status.Error(codes.NotFound, "no template")
	}
	return tmpl, nil
}

// ListActorTemplates returns pages of two templates in the order of the names.
// The page token is the index of the first template of the page.
func (f *fakeAPI) ListActorTemplates(_ context.Context, req *ateapi.ListActorTemplatesRequest) (*ateapi.ListActorTemplatesResponse, error) {
	if !f.atespaces[req.GetAtespace()] {
		return nil, status.Error(codes.PermissionDenied, "no role in the atespace")
	}
	first := 0
	if tok := req.GetOptions().GetPageToken(); tok != "" {
		var err error
		if first, err = strconv.Atoi(tok); err != nil {
			return nil, invalid("page token")
		}
	}
	names := slices.Sorted(maps.Keys(f.templates))
	resp := &ateapi.ListActorTemplatesResponse{}
	for i := first; i < len(names) && i < first+2; i++ {
		resp.ActorTemplates = append(resp.ActorTemplates, f.templates[names[i]])
	}
	if first+2 < len(names) {
		resp.NextPageToken = strconv.Itoa(first + 2)
	}
	return resp, nil
}

func admitTemplate(tmpl *ateapi.ActorTemplate) error {
	limits := tmpl.GetResources().GetLimits()
	if tmpl.GetMetadata().GetName() == "" || limits.GetCpuMillicores() <= 0 || limits.GetMemoryBytes() <= 0 {
		return invalid("name and limits are required")
	}
	if sel := tmpl.GetWorkerSelector(); sel != nil && len(sel.GetMatchLabels()) == 0 {
		return invalid("selector has no label")
	}
	volumes := map[string]bool{}
	for _, v := range tmpl.GetVolumes() {
		if v.GetImage() != nil && !strings.Contains(v.GetImage().GetReference(), "@sha256:") {
			return invalid("image volume has no digest")
		}
		volumes[v.GetName()] = true
	}
	for _, c := range tmpl.GetContainers() {
		if !strings.Contains(c.GetImage(), "@sha256:") {
			return invalid("image has no digest")
		}
		for _, arg := range c.GetCommand() {
			if len(arg) > maxArg {
				return invalid("command: Too long")
			}
		}
		for i, m := range c.GetVolumeMounts() {
			if !volumes[m.GetName()] {
				return invalid("mount names no volume")
			}
			for j, other := range c.GetVolumeMounts() {
				if i != j && strings.HasPrefix(m.GetMountPath()+"/", other.GetMountPath()+"/") {
					return invalid("mounts nest")
				}
			}
		}
	}
	return nil
}

func (f *fakeAPI) DeleteActorTemplate(_ context.Context, req *ateapi.DeleteActorTemplateRequest) (*ateapi.ActorTemplate, error) {
	name := req.GetActorTemplate().GetName()
	tmpl := f.templates[name]
	if tmpl == nil {
		return nil, status.Error(codes.NotFound, "no template")
	}
	delete(f.templates, name)
	return tmpl, nil
}

func (f *fakeAPI) CreateActor(_ context.Context, req *ateapi.CreateActorRequest) (*ateapi.Actor, error) {
	actor := proto.CloneOf(req.GetActor())
	name := actor.GetMetadata().GetName()
	if f.actors[name] != nil {
		return nil, status.Error(codes.AlreadyExists, "actor exists")
	}
	if f.templates[actor.GetActorTemplate().GetName()] == nil {
		return nil, status.Error(codes.FailedPrecondition, "actor template not found")
	}
	actor.Status = &ateapi.ActorStatus{State: ateapi.ActorState_ACTOR_STATE_SUSPENDED}
	f.actors[name] = actor
	return actor, nil
}

func (f *fakeAPI) GetActor(_ context.Context, req *ateapi.GetActorRequest) (*ateapi.Actor, error) {
	actor := f.actors[req.GetActor().GetName()]
	if actor == nil {
		return nil, status.Error(codes.NotFound, "no actor")
	}
	return actor, nil
}

func (f *fakeAPI) ResumeActor(_ context.Context, req *ateapi.ResumeActorRequest) (*ateapi.ResumeActorResponse, error) {
	actor := f.actors[req.GetActor().GetName()]
	if actor == nil {
		return nil, status.Error(codes.NotFound, "no actor")
	}
	switch actor.GetStatus().GetState() {
	case ateapi.ActorState_ACTOR_STATE_RUNNING:
		return &ateapi.ResumeActorResponse{Actor: actor}, nil
	case ateapi.ActorState_ACTOR_STATE_SUSPENDED:
		actor.Status.State = ateapi.ActorState_ACTOR_STATE_RUNNING
		f.resumes++
		return &ateapi.ResumeActorResponse{Actor: actor, Resumed: true}, nil
	default:
		return nil, status.Error(codes.FailedPrecondition, "actor is not suspended")
	}
}

// DeleteActor deletes the policy with the actor, as the real API does.
func (f *fakeAPI) DeleteActor(_ context.Context, req *ateapi.DeleteActorRequest) (*ateapi.Actor, error) {
	name := req.GetActor().GetName()
	actor := f.actors[name]
	if actor == nil {
		return nil, status.Error(codes.NotFound, "no actor")
	}
	delete(f.actors, name)
	delete(f.policies, name)
	return actor, nil
}

func (f *fakeAPI) CreateActorEgressPolicy(_ context.Context, req *ateapi.CreateActorEgressPolicyRequest) (*ateapi.EgressPolicy, error) {
	policy, name := req.GetEgressPolicy(), req.GetActor().GetName()
	if policy.GetMetadata().GetName() != "default" || policy.GetMetadata().GetAtespace() != req.GetActor().GetAtespace() {
		return nil, invalid("the policy name is default and its atespace is the atespace of the actor")
	}
	for _, r := range policy.GetRules() {
		for _, e := range []*ateapi.HttpRuleEffects{r.GetHttp().GetEffects(), r.GetHttps().GetEffects()} {
			if e != nil && len(e.GetReplaceHeaders()) == 0 {
				return nil, invalid("effects hold no effect")
			}
		}
	}
	if f.actors[name] == nil {
		return nil, status.Error(codes.FailedPrecondition, "parent Actor does not exist")
	}
	if f.policies[name] != nil {
		return nil, status.Error(codes.AlreadyExists, "policy exists")
	}
	stored := proto.CloneOf(policy)
	stamp(stored.Metadata)
	f.policies[name] = stored
	return stored, nil
}

func (f *fakeAPI) GetActorEgressPolicy(_ context.Context, req *ateapi.GetActorEgressPolicyRequest) (*ateapi.EgressPolicy, error) {
	if req.GetName() != "default" {
		return nil, invalid("the policy name is default")
	}
	policy := f.policies[req.GetActor().GetName()]
	if policy == nil {
		return nil, status.Error(codes.NotFound, "no policy")
	}
	return policy, nil
}

func (f *fakeAPI) DeleteActorEgressPolicy(_ context.Context, req *ateapi.DeleteActorEgressPolicyRequest) (*ateapi.EgressPolicy, error) {
	if req.GetName() != "default" {
		return nil, invalid("the policy name is default")
	}
	name := req.GetActor().GetName()
	policy := f.policies[name]
	if policy == nil {
		return nil, status.Error(codes.NotFound, "no policy")
	}
	delete(f.policies, name)
	return policy, nil
}

// testCA is a certificate authority of one test.
type testCA struct {
	cert *x509.Certificate
	key  *ecdsa.PrivateKey
	pem  []byte
}

func newTestCA(t *testing.T) *testCA {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "test CA"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, key.Public(), key)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	return &testCA{cert: cert, key: key, pem: pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})}
}

// serverCert issues a serving certificate for one DNS name.
func (ca *testCA) serverCert(t *testing.T, dnsName string) tls.Certificate {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(2),
		DNSNames:     []string{dnsName},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, ca.cert, key.Public(), ca.key)
	if err != nil {
		t.Fatal(err)
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
}

// writeFile writes a file in a new directory and returns its path.
func writeFile(t *testing.T, name string, data []byte) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// serve starts a TLS gRPC server on the loopback address and returns the
// client config that reaches it.
func serve(t *testing.T, ca *testCA, token string, register func(*grpc.Server), opts ...grpc.ServerOption) Config {
	t.Helper()
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	cert := ca.serverCert(t, testServerName)
	srv := grpc.NewServer(append(opts,
		grpc.Creds(credentials.NewServerTLSFromCert(&cert)),
		grpc.ForceServerCodecV2(protoCodec{}),
	)...)
	register(srv)
	go func() { _ = srv.Serve(lis) }()
	t.Cleanup(srv.Stop)
	return Config{
		APIAddr:    lis.Addr().String(),
		ServerName: testServerName,
		RootsPath:  writeFile(t, "ca.pem", ca.pem),
		TokenPath:  writeFile(t, "token", []byte(token+"\n")),
	}
}

func dial(t *testing.T, cfg Config) *Client {
	t.Helper()
	c, err := Dial(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c
}

// startFake serves a fresh fake and returns it with a client of it.
func startFake(t *testing.T) (*fakeAPI, *Client) {
	t.Helper()
	fake := newFakeAPI("projected-" + "token-value")
	cfg := serve(t, newTestCA(t), fake.token, func(s *grpc.Server) { ateapi.RegisterControlServer(s, fake) },
		grpc.UnaryInterceptor(fake.intercept))
	return fake, dial(t, cfg)
}
