package main

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"

	"github.com/varroaci/varroa-jenkins/internal/ca"
	mitev1 "github.com/varroaci/varroa-jenkins/internal/mite/proto/mitev1"
	"github.com/varroaci/varroa-jenkins/internal/secrets"
	"github.com/varroaci/varroa-jenkins/internal/secrets/identity"
)

const (
	// memoryTestDir is the variable that turns TestMiteProcess into a mite.
	memoryTestDir = "MITE_MEMORY_TEST_DIR"
	// memoryTestLimit is the most memory that the process allocates, and
	// memoryTestContainer is the memory limit of the container.
	memoryTestLimit     = 110 << 20
	memoryTestContainer = 128 << 20
	memoryTestName      = "mine"
	memoryTestPaths     = 4
	memoryTestChunk     = 256 << 10
)

// TestMiteProcess is the mite of TestMiteMemoryWithLargestReads. It runs the
// agent with the paths of the test.
func TestMiteProcess(t *testing.T) {
	dir := os.Getenv(memoryTestDir)
	if dir == "" {
		t.Skip("this is the process of another test")
	}
	agent := mustNewAgent(t, Config{
		VarroaEndpoint: os.Getenv("VARROA_ENDPOINT"), JenkinsURL: os.Getenv("JENKINS_URL"), CAPEM: os.Getenv("VARROA_CA_PEM"),
		ControllerName: memoryTestName, Namespace: "ns", BootstrapFile: filepath.Join(dir, "bootstrap"), CellInstance: "pod-1",
	})
	agent.Logger = slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelWarn}))
	agent.miteDir, agent.jenkinsHomeDir = filepath.Join(dir, "mite"), filepath.Join(dir, "home")
	agent.loopbackTokenDir, agent.drainMarkerPath = dir, filepath.Join(dir, "drain")
	port, err := strconv.Atoi(os.Getenv("MITE_LOOPBACK_PORT"))
	if err != nil {
		t.Fatal(err)
	}
	agent.loopbackPort = port
	_ = agent.Run(context.Background())
}

// memoryGateway is the gateway of the test. It sends a SecretsState first, signs
// each identity request, and stores each log chunk.
type memoryGateway struct {
	ca       *ca.CA
	state    *mitev1.SecretsState
	logBytes atomic.Int64
}

func (g *memoryGateway) Register(_ context.Context, req *mitev1.RegisterRequest) (*mitev1.RegisterResponse, error) {
	cert, err := g.ca.IssueMiteCert(req.ControllerName, req.Namespace, req.PublicKey, req.CellInstance)
	if err != nil {
		return nil, err
	}
	return &mitev1.RegisterResponse{
		CertificatePem: string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cert.Raw})), CaPem: string(g.ca.CAPEM()),
	}, nil
}

func (g *memoryGateway) CommandStream(stream mitev1.Mite_CommandStreamServer) error {
	if err := stream.Send(&mitev1.OperatorMessage{Message: &mitev1.OperatorMessage_SecretsState{SecretsState: g.state}}); err != nil {
		return err
	}
	for {
		msg, err := stream.Recv()
		if err != nil {
			return err
		}
		var answer *mitev1.OperatorMessage
		if req := msg.GetIdentityRequest(); req != nil {
			answer = &mitev1.OperatorMessage{Message: &mitev1.OperatorMessage_IdentityReply{IdentityReply: &mitev1.IdentityReply{
				RequestId: req.RequestId, Token: "signed", ExpiresAtUnix: time.Now().Add(identity.Life).Unix()}}}
		}
		if chunk := msg.GetLogChunk(); chunk != nil {
			g.logBytes.Add(int64(len(chunk.Data)))
			answer = &mitev1.OperatorMessage{Message: &mitev1.OperatorMessage_LogAck{LogAck: &mitev1.LogAck{
				RunId: chunk.RunId, AckSeq: chunk.Seq, Status: ackStatusStored}}}
		}
		if answer != nil {
			if err := stream.Send(answer); err != nil {
				return err
			}
		}
	}
}

// memoryEngine answers each secret with a body of the largest size. It holds the
// last byte of each body until all slots of the mite read, so all bodies are in
// the memory at the same time.
func memoryEngine(t *testing.T) *httptest.Server {
	t.Helper()
	field := strings.Repeat("v", secrets.MaxFieldBytes)
	head := `{"data":{"data":{"value":"` + field + `","other":"`
	tail := `"}}}`
	body := head + strings.Repeat("x", secrets.MaxEngineBody-len(head)-len(tail)) + tail

	var mu sync.Mutex
	waiting, full := 0, make(chan struct{})
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/login"):
			_, _ = fmt.Fprint(w, `{"auth":{"client_token":"session"}}`)
		case r.Method == http.MethodGet:
			_, _ = fmt.Fprint(w, body[:len(body)-1])
			_ = http.NewResponseController(w).Flush()
			mu.Lock()
			waiting++
			round := full
			if waiting == miteReadSlots {
				waiting, full = 0, make(chan struct{})
				close(round)
			}
			mu.Unlock()
			select {
			case <-round:
			case <-r.Context().Done():
			}
			_, _ = fmt.Fprint(w, body[len(body)-1:])
		}
	}))
	srv.Config.ErrorLog = slog.NewLogLogger(slog.DiscardHandler, slog.LevelError)
	srv.StartTLS()
	t.Cleanup(srv.Close)
	return srv
}

// TestMiteMemoryWithLargestReads starts a mite in its own process. It sends 16
// reads at the same time, each with the largest bodies and the largest answer,
// while a build writes its log. The process stays inside its
// limits.
func TestMiteMemoryWithLargestReads(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("the test reads /proc")
	}
	dir := t.TempDir()
	// The race detector uses many times the memory, so the process has its own
	// binary.
	binary := filepath.Join(dir, "mite.test")
	if out, err := exec.Command("go", "test", "-c", "-o", binary, ".").CombinedOutput(); err != nil {
		t.Fatalf("build the mite: %v\n%s", err, out)
	}

	authority, err := ca.NewCA()
	if err != nil {
		t.Fatal(err)
	}
	cert, err := authority.IssueServerCert("localhost")
	if err != nil {
		t.Fatal(err)
	}
	engine := memoryEngine(t)
	settings, err := json.Marshal(map[string]any{"openbao": map[string]any{
		"address":  engine.URL,
		"caBundle": string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: engine.Certificate().Raw})),
		"kvMounts": []map[string]any{{"path": "kv", "version": 2}},
	}})
	if err != nil {
		t.Fatal(err)
	}
	gateway := &memoryGateway{ca: authority, state: &mitev1.SecretsState{Revision: "r1", EngineName: "main", EngineJson: string(settings)}}
	server := grpc.NewServer(grpc.Creds(credentials.NewServerTLSFromCert(&cert)), mitev1.ServerCodec())
	mitev1.RegisterMiteServer(server, gateway)
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(server.Stop)
	free, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := tcpPort(t, free)
	_ = free.Close()
	jenkins := httptest.NewServer(http.NotFoundHandler())
	t.Cleanup(jenkins.Close)
	if err := os.WriteFile(filepath.Join(dir, "bootstrap"), []byte("bootstrap"), 0o600); err != nil {
		t.Fatal(err)
	}

	var log syncBuffer
	mite := exec.Command(binary, "-test.run=^TestMiteProcess$", "-test.timeout=5m")
	mite.Env = append(os.Environ(), memoryTestDir+"="+dir, "VARROA_ENDPOINT=localhost:"+strconv.Itoa(tcpPort(t, listener)),
		"VARROA_CA_PEM="+string(authority.CAPEM()), "JENKINS_URL="+jenkins.URL, "MITE_LOOPBACK_PORT="+strconv.Itoa(port))
	mite.Stdout, mite.Stderr = &log, &log
	if err := mite.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = mite.Process.Kill()
		_ = mite.Wait()
		if t.Failed() {
			t.Logf("log of the mite:\n%s", log.String())
		}
	})

	base := fmt.Sprintf("http://127.0.0.1:%d", port)
	client := &http.Client{Timeout: time.Minute, Transport: &http.Transport{MaxIdleConnsPerHost: miteReadSlots + 1}}
	call := func(method, route string, header map[string]string, body []byte) (*http.Response, error) {
		token, err := os.ReadFile(filepath.Join(dir, loopbackTokenFileName)) //nolint:gosec // The test made the directory.
		if err != nil {
			return nil, err
		}
		req, err := http.NewRequest(method, base+route, bytes.NewReader(body))
		if err != nil {
			return nil, err
		}
		req.Header.Set("Authorization", "Bearer "+string(token))
		for k, v := range header {
			req.Header.Set(k, v)
		}
		return client.Do(req)
	}
	waitFor(t, "the mite has no SecretsState", func() bool {
		resp, err := call(http.MethodGet, "/v1/secrets/declarations", nil, nil)
		if err != nil {
			return false
		}
		_ = resp.Body.Close()
		return resp.StatusCode == http.StatusOK
	})

	// One build writes its log until the reads end.
	stop, logDone := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(logDone)
		chunk := bytes.Repeat([]byte("a line of a build log\n"), memoryTestChunk/22)
		for seq := 0; ; seq++ {
			select {
			case <-stop:
				return
			default:
			}
			resp, err := call(http.MethodPost, "/v1/log", map[string]string{hdrLogRunID: "run-log", hdrLogJobPath: "a%2Fjob",
				hdrLogBuildNumber: "1", hdrLogSeq: strconv.Itoa(seq), hdrLogFinal: "false"}, chunk)
			if err != nil {
				t.Errorf("a log chunk: %v", err)
				return
			}
			_ = resp.Body.Close()
		}
	}()
	waitFor(t, "no log arrives at the gateway", func() bool { return gateway.logBytes.Load() > 16*memoryTestChunk })

	refs := make([]secretsReadRef, memoryTestPaths)
	for i := range refs {
		refs[i] = secretsReadRef{Path: "kv/app-" + strconv.Itoa(i), Fields: []string{"value"}}
	}
	for range 3 {
		var reads sync.WaitGroup
		for i := range miteReadSlots {
			reads.Go(func() {
				body := readBody(func(b *secretsReadBody) {
					b.ItemPath = fmt.Sprintf("tenant-%d/deploy", i/miteTenantReadSlots)
					b.Refs = refs
				})
				resp, err := call(http.MethodPost, "/v1/secrets/read", nil, []byte(body))
				if err != nil {
					t.Errorf("a read: %v", err)
					return
				}
				defer func() { _ = resp.Body.Close() }()
				var answer secretsReadAnswer
				if err := json.NewDecoder(resp.Body).Decode(&answer); err != nil || len(answer.Values) != memoryTestPaths {
					t.Errorf("a read got %d values and the reason %q, %v", len(answer.Values), answer.Reason, err)
				}
			})
		}
		reads.Wait()
	}
	close(stop)
	<-logDone

	status, err := os.ReadFile(fmt.Sprintf("/proc/%d/status", mite.Process.Pid))
	if err != nil {
		t.Fatal(err)
	}
	kib := func(name string) int64 {
		m := regexp.MustCompile(name + `:\s+(\d+) kB`).FindSubmatch(status)
		if m == nil {
			t.Fatalf("the process has no %s", name)
		}
		n, err := strconv.ParseInt(string(m[1]), 10, 64)
		if err != nil {
			t.Fatal(err)
		}
		return n << 10
	}
	peak := kib("VmHWM")
	// The kernel drops the pages of the binary when the container needs memory.
	own := peak - kib("RssFile")
	t.Logf("the mite used %d MiB at most, %d MiB with no page of the binary, with %d MiB of log", peak>>20, own>>20, gateway.logBytes.Load()>>20)
	if own > memoryTestLimit || peak > memoryTestContainer {
		t.Errorf("the mite used %d MiB and %d MiB with no page of the binary, want at most %d and %d MiB",
			peak>>20, own>>20, memoryTestContainer>>20, memoryTestLimit>>20)
	}
}

func waitFor(t *testing.T, failure string, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(time.Minute)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatal(failure)
		}
		time.Sleep(10 * time.Millisecond)
	}
}
