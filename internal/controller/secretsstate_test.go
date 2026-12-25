package controller

import (
	"bytes"
	"context"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nats-io/nats.go"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/event"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/bus"
	"github.com/varroaci/varroa-jenkins/internal/bus/bustest"
	"github.com/varroaci/varroa-jenkins/internal/crdstore"
	mitev1 "github.com/varroaci/varroa-jenkins/internal/mite/proto/mitev1"
	"github.com/varroaci/varroa-jenkins/internal/secrets/providers"
	"github.com/varroaci/varroa-jenkins/internal/transport"
)

// offerTransport records each SecretsState. answer decides the result of an
// offer. Nil confirms it at once. hold keeps each done for a later call.
type offerTransport struct {
	epoch  func() int64
	answer func() error
	hold   bool

	mu    sync.Mutex
	got   []*mitev1.SecretsState
	dones []func(error)
}

func (o *offerTransport) ConnEpoch(string, string) (int64, bool) {
	if o.epoch == nil {
		return 0, false
	}
	return o.epoch(), true
}

func (o *offerTransport) OfferSecretsState(_, _ string, state *mitev1.SecretsState, done func(error)) {
	o.mu.Lock()
	o.got = append(o.got, state)
	o.dones = append(o.dones, done)
	o.mu.Unlock()
	switch {
	case o.hold:
	case o.answer != nil:
		done(o.answer())
	default:
		done(nil)
	}
}

func (o *offerTransport) count() int {
	o.mu.Lock()
	defer o.mu.Unlock()
	return len(o.got)
}

func testEngine(address string) *v1alpha1.SecretsEngine {
	return &v1alpha1.SecretsEngine{ObjectMeta: metav1.ObjectMeta{Name: "main"}, Spec: engineSpec(address)}
}

func testCell(phase v1alpha1.ControllerPhase) *v1alpha1.Controller {
	cr := testController("mine", "ns", phase)
	cr.Spec.Cell = &v1alpha1.CellSpec{Enabled: true}
	return cr
}

// TestSecretsStateSender pins when a cell gets a command, and that only a
// confirmed command counts.
func TestSecretsStateSender(t *testing.T) {
	now := time.Unix(1_900_000_000, 0)
	epoch := int64(1)
	store := crdstore.NewFake()
	crdstore.MustSeed(store, testEngine("https://engine.example.test"))
	tr := &offerTransport{epoch: func() int64 { return epoch }}
	s := &SecretsStateSender{Store: store, Transport: tr, Now: func() time.Time { return now }, Logger: testLogger()}
	cr := testCell(v1alpha1.ControllerPhaseConnected)
	offer := func(step string, want int) {
		t.Helper()
		if err := s.Offer(t.Context(), cr); err != nil {
			t.Fatalf("%s: %v", step, err)
		}
		if tr.count() != want {
			t.Fatalf("%s: %d commands, want %d", step, tr.count(), want)
		}
	}
	offer("a first connection", 1)
	offer("nothing new", 1)
	epoch = 2
	offer("a new connection", 2)
	crdstore.MustSeed(store, testEngine("https://engine-b.example.test"))
	offer("a new address", 3)
	if a, b := tr.got[1], tr.got[2]; a.Revision == b.Revision || a.Revision != tr.got[0].Revision {
		t.Fatalf("revisions %q, %q, %q", tr.got[0].Revision, a.Revision, b.Revision)
	}
	now = now.Add(secretsStateRepeat - time.Second)
	offer("before five minutes", 3)
	now = now.Add(time.Second)
	offer("after five minutes", 4)
	s.Forget(cr.Namespace, cr.Name)
	offer("a new owner", 5)

	// No answer: the command goes out again at the next pass.
	tr.answer = func() error { return transport.ErrMiteUnreachable }
	epoch = 3
	offer("a gateway with no answer", 6)
	offer("the next pass", 7)

	// The late answer of an old command does not confirm the new one.
	tr.hold = true
	offer("a command that waits", 8)
	offer("the same command still waits", 8)
	epoch = 4
	offer("a new connection during the wait", 9)
	tr.dones[7](nil)
	offer("the old answer", 9)
	tr.dones[8](errors.New("no answer"))
	offer("the new command failed", 10)

	epoch = 0
	tr.epoch = nil
	offer("no connection", 10)
	tr.epoch = func() int64 { return 5 }
	cr.Spec.Cell = nil
	offer("not a cell", 10)
}

// TestOldestEngineCounts pins one rule for each part that takes one object of two:
// the oldest counts, not the first by name.
func TestOldestEngineCounts(t *testing.T) {
	now := time.Unix(1_900_000_000, 0)
	engine := func(name string, made time.Time, cidr string) *v1alpha1.SecretsEngine {
		return &v1alpha1.SecretsEngine{
			ObjectMeta: metav1.ObjectMeta{Name: name, CreationTimestamp: metav1.NewTime(made),
				Annotations: map[string]string{v1alpha1.AnnotationRotateIdentityKey: "value-of-" + name}},
			Spec: engineSpec("https://"+name+".example.test", cidr),
		}
	}
	old, young := engine("main", now, "192.0.2.0/24"), engine("a-new-one", now.Add(time.Hour), "198.51.100.0/24")
	store := crdstore.NewFake()
	crdstore.MustSeed(store, old)
	crdstore.MustSeed(store, young)

	tr := &offerTransport{epoch: func() int64 { return 1 }}
	sender := &SecretsStateSender{Store: store, Transport: tr, Now: func() time.Time { return now }, Logger: testLogger()}
	if err := sender.Offer(t.Context(), testCell(v1alpha1.ControllerPhaseConnected)); err != nil {
		t.Fatal(err)
	}
	if len(tr.got) != 1 || tr.got[0].EngineName != "main" {
		t.Errorf("commands %+v, want the engine main", tr.got)
	}
	rec := &Reconciler{store: store}
	rec.SetSecretsState(sender, NewEngineEgress(networkWith(), func() time.Time { return now }))
	rules, known, err := rec.cellEngineRules(t.Context())
	if err != nil || !known || len(rules) != 1 || rules[0].To[0].IPBlock.CIDR != "192.0.2.0/24" {
		t.Errorf("rules %+v, %v, %v, want the range of main alone", rules, known, err)
	}
	if got := rotationRequest([]*v1alpha1.SecretsEngine{young, old}); got != "value-of-main" {
		t.Errorf("the rotation value is %q", got)
	}

	young.CreationTimestamp = old.CreationTimestamp
	if got := v1alpha1.OldestSecretsEngine([]*v1alpha1.SecretsEngine{old, young}); got != young {
		t.Errorf("%s counts, want the first by name for one time", got.Name)
	}
	if got := v1alpha1.OldestSecretsEngine(nil); got != nil {
		t.Errorf("an empty list gives %v", got)
	}
}

// TestSecretsStatePassesTenantReadFault pins that a failed read of a Tenant holds
// the desired state and the NetworkPolicy of a cell, and not its SecretsState. The
// policy of the next clean pass has the engine and each agent namespace.
func TestSecretsStatePassesTenantReadFault(t *testing.T) {
	c := newTenantCell(t)
	crdstore.MustSeed(c.client.store, testEngine(testEngineAddress))
	offers := &offerTransport{epoch: func() int64 { return c.tr.epoch }}
	network := networkWith(engineServiceObject(nil))
	c.rec.SetSecretsState(&SecretsStateSender{Store: c.client.store, Transport: offers, Now: time.Now, Logger: testLogger()},
		NewEngineEgress(network, time.Now))

	fault := c.failRead(everyCall)
	c.tr.epoch++
	c.tick()
	if fault.calls == 0 || offers.count() != 1 {
		t.Fatalf("%d failed reads and %d commands, want a command in the held pass", fault.calls, offers.count())
	}
	if c.tr.lastDesired != nil || len(c.client.createdCellNetworkPolicies) != 0 || len(c.client.deletedCellNetworkPolicies) != 0 {
		t.Fatalf("the held pass pushed %v and wrote %d policies", c.pushedTenants(), len(c.client.createdCellNetworkPolicies))
	}

	c.failRead(0)
	c.tick()
	if got := c.pushedTenants(); !slices.Equal(got, []string{"payments", "search"}) {
		t.Errorf("pushed folders = %v, want both tenants", got)
	}
	if offers.count() != 1 {
		t.Errorf("%d commands, want no second one for the same state", offers.count())
	}
	policies := c.client.createdCellNetworkPolicies
	if len(policies) == 0 || len(policies[0].EngineRules) != 1 ||
		!slices.Equal(policies[0].AgentNamespaces, []string{"payments-ns", "search-ns"}) {
		t.Errorf("policies %+v, want the engine and both agent namespaces", policies)
	}

	// A Service that cannot be read holds the policy and not the push.
	c.reset()
	c.rec.engineEgress = NewEngineEgress(unreadableServices{}, time.Now)
	c.tr.epoch++
	c.tick()
	if len(c.client.createdCellNetworkPolicies) != 0 || !slices.Equal(c.pushedTenants(), []string{"payments", "search"}) {
		t.Errorf("%d policies and the folders %v, want no policy and both tenants", len(c.client.createdCellNetworkPolicies), c.pushedTenants())
	}
}

// newCellStart answers a Connected cell that runs bundle version-1.
func newCellStart(t *testing.T, mode v1alpha1.ReconciliationMode) *approvedStart {
	t.Helper()
	s := newRolloutStart(t, v1alpha1.ReconciliationModeAutomatic)
	// A cell gets no pod without the record store and external storage.
	s.client.existingSecrets = map[string]map[string][]byte{
		"abase-mine": {"access-key-id": []byte("a"), "secret-access-key": []byte("b")},
	}
	s.rec.SetClaimGate("1")
	s.rec.SetArtifactSecretBase("abase")
	s.rec.SetBlobstoreURL("s3://my-bucket?region=us-east-1")
	pinnedProfile(s.client, s.get())
	seedClientCRDs(s.client)
	s.updateBundle(func(cb *v1alpha1.ComposedBundle) { cb.Status.ResolvedHash = "version-1" })
	s.update(func(cr *v1alpha1.Controller) { cr.Spec.Cell = &v1alpha1.CellSpec{Enabled: true} })
	s.toConnected()
	s.apply()
	s.update(func(cr *v1alpha1.Controller) { cr.Spec.ReconciliationPolicy.Mode = mode })
	s.tick()
	if got := s.get().Status.Phase; got != v1alpha1.ControllerPhaseConnected {
		t.Fatalf("phase = %s, want Connected", got)
	}
	return s
}

// TestSecretsStatePassesGates holds a change of a cell at each gate, and then
// opens a new connection and changes the engine. The cell gets SecretsState two
// times, and the held change gets no push.
func TestSecretsStatePassesGates(t *testing.T) {
	gates := map[string]struct {
		mode v1alpha1.ReconciliationMode
		shut func(*approvedStart)
	}{
		"manual mode": {v1alpha1.ReconciliationModeManual, func(s *approvedStart) { s.publish("version-2", "waiting") }},
		"a paused rollout": {v1alpha1.ReconciliationModeAutomatic, func(s *approvedStart) {
			rolloutGates["pause"].shut(s)
			s.publish("version-2", "waiting")
		}},
		"a wave": {v1alpha1.ReconciliationModeAutomatic, func(s *approvedStart) {
			rolloutGates["wave"].shut(s)
			s.publish("version-2", "waiting")
		}},
		"a bundle that cannot be read": {v1alpha1.ReconciliationModeAutomatic, func(s *approvedStart) {
			s.updateBundle(func(cb *v1alpha1.ComposedBundle) { cb.Status.ContentRef = "absent" })
		}},
	}
	for name, gate := range gates {
		t.Run(name, func(t *testing.T) {
			s := newCellStart(t, gate.mode)
			crdstore.MustSeed(s.client.store, testEngine("https://engine.example.test"))
			offers := &offerTransport{epoch: func() int64 { return s.tr.epoch }}
			s.rec.SetSecretsState(&SecretsStateSender{Store: s.client.store, Transport: offers, Now: time.Now, Logger: testLogger()},
				NewEngineEgress(networkWith(), time.Now))
			gate.shut(s)
			s.tick()
			if offers.count() != 1 {
				t.Fatalf("%d commands at the first pass, want 1", offers.count())
			}
			// The mite connects again. It gets the delivered content or nothing,
			// and never the held change.
			s.tr.epoch++
			s.tick()
			if offers.count() != 2 {
				t.Fatalf("%d commands after a new connection, want 2", offers.count())
			}
			crdstore.MustSeed(s.client.store, testEngine("https://engine-b.example.test"))
			s.tick()
			if offers.count() != 3 || !strings.Contains(offers.got[2].EngineJson, "engine-b") {
				t.Fatalf("%d commands after a changed engine, want 3", offers.count())
			}
			if strings.Contains(s.tr.lastDesired.JcascYaml, "waiting") {
				t.Fatal("the held change left the operator")
			}
			if got := s.get().Status.Phase; got != v1alpha1.ControllerPhaseConnected {
				t.Fatalf("phase = %s, want Connected with a held change", got)
			}
		})
	}

	for _, phase := range []v1alpha1.ControllerPhase{
		v1alpha1.ControllerPhaseProvisioning, v1alpha1.ControllerPhaseRunning, v1alpha1.ControllerPhaseConnected, v1alpha1.ControllerPhaseFailed,
	} {
		t.Run(string(phase), func(t *testing.T) {
			client := newTestClientWithBundle()
			crdstore.MustSeed(client.store, testEngine("https://engine.example.test"))
			rec := newTestReconciler(client)
			rec.miteTransport = &captureTransport{}
			offers := &offerTransport{epoch: func() int64 { return 1 }}
			rec.SetSecretsState(&SecretsStateSender{Store: client.store, Transport: offers, Now: time.Now, Logger: testLogger()},
				NewEngineEgress(networkWith(), time.Now))
			// The result of the phase is not under test.
			_ = rec.reconcileController(context.Background(), testCell(phase))
			if offers.count() != 1 {
				t.Errorf("%d commands, want 1", offers.count())
			}
		})
	}
}

// TestSecretsStateHoldsNoValue fills the status and the metadata of the engine,
// and pins that the command holds the spec alone.
func TestSecretsStateHoldsNoValue(t *testing.T) {
	const marker = "do-not-send-4d1c"
	engine := testEngine("https://engine.example.test")
	engine.Annotations = map[string]string{"note": marker}
	engine.Status.Conditions = []metav1.Condition{{Type: v1alpha1.SecretsEngineCondReady, Message: marker}}
	state, err := buildSecretsState(engine, nil)
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]json.RawMessage
	raw, err := json.Marshal(&mitev1.OperatorMessage{Message: &mitev1.OperatorMessage_SecretsState{SecretsState: state}})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), marker) {
		t.Errorf("the command holds more than the spec: %s", raw)
	}
	if raw, err = json.Marshal(state); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(raw, &fields); err != nil {
		t.Fatal(err)
	}
	for name := range fields {
		switch name {
		case "revision", "engine_name", "engine_json":
		default:
			t.Errorf("the command has the field %q", name)
		}
	}
	var spec v1alpha1.SecretsEngineSpec
	if err := json.Unmarshal([]byte(state.EngineJson), &spec); err != nil || spec.OpenBao.Address != "https://engine.example.test" {
		t.Errorf("spec %+v, %v", spec, err)
	}
}

// TestPrivateKeyStaysInOperator puts a certificate and its private key into the CA
// bundle. No byte of the key is in the command, the condition, or the log.
func TestPrivateKeyStaysInOperator(t *testing.T) {
	server := httptest.NewTLSServer(http.NotFoundHandler())
	defer server.Close()
	der, err := x509.MarshalPKCS8PrivateKey(server.TLS.Certificates[0].PrivateKey)
	if err != nil {
		t.Fatal(err)
	}
	certificate := string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw}))
	key := string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}))
	send := func(bundle string) (*mitev1.SecretsState, []byte) {
		t.Helper()
		engine := testEngine("https://engine.example.test")
		engine.Spec.OpenBao.CABundle = bundle
		store := crdstore.NewFake()
		crdstore.MustSeed(store, engine)
		tr := &offerTransport{epoch: func() int64 { return 1 }}
		s := &SecretsStateSender{Store: store, Transport: tr, Now: time.Now, Logger: testLogger()}
		if err := s.Offer(t.Context(), testCell(v1alpha1.ControllerPhaseConnected)); err != nil || tr.count() != 1 {
			t.Fatalf("%d commands, %v", tr.count(), err)
		}
		raw, err := json.Marshal(&mitev1.OperatorMessage{Message: &mitev1.OperatorMessage_SecretsState{SecretsState: tr.got[0]}})
		if err != nil {
			t.Fatal(err)
		}
		return tr.got[0], raw
	}
	good, _ := send("a comment\n" + certificate)
	var spec v1alpha1.SecretsEngineSpec
	if err := json.Unmarshal([]byte(good.EngineJson), &spec); err != nil || spec.OpenBao.CABundle != certificate {
		t.Fatalf("the cell gets not the certificate alone: %v", err)
	}
	for name, bundle := range map[string]string{"after": certificate + key, "before": key + certificate, "cut": certificate + key[:len(key)-10]} {
		state, raw := send(bundle)
		// The first line has only the head that each key of this kind has.
		for _, line := range strings.Split(key, "\n")[2:6] {
			if len(line) < 32 || bytes.Contains(raw, []byte(line)) {
				t.Fatalf("%s: the command holds a line of the key", name)
			}
		}
		var sent v1alpha1.SecretsEngineSpec
		if err := json.Unmarshal([]byte(state.EngineJson), &sent); err != nil || state.EngineName != "main" || sent.OpenBao != nil {
			t.Errorf("%s: the command has settings of a refused object", name)
		}
	}
	_, err = providers.Open(v1alpha1.SecretsEngineSpec{OpenBao: &v1alpha1.OpenBaoSpec{Address: "https://engine.example.test", CABundle: certificate + key}})
	if err == nil || !strings.HasSuffix(err.Error(), "PEM block PRIVATE KEY, and only CERTIFICATE is allowed") {
		t.Errorf("the text of the condition: %v", err)
	}
}

// TestDeletedEngineReachesCell deletes the only engine. The cell gets one command
// that names no engine.
func TestDeletedEngineReachesCell(t *testing.T) {
	store := crdstore.NewFake()
	crdstore.MustSeed(store, testEngine("https://engine.example.test"))
	tr := &offerTransport{epoch: func() int64 { return 1 }}
	s := &SecretsStateSender{Store: store, Transport: tr, Now: time.Now, Logger: testLogger()}
	cr := testCell(v1alpha1.ControllerPhaseConnected)
	offer := func() {
		t.Helper()
		if err := s.Offer(t.Context(), cr); err != nil {
			t.Fatal(err)
		}
	}
	offer()
	if err := crdstore.Delete[v1alpha1.SecretsEngine](t.Context(), store, "main", ""); err != nil {
		t.Fatal(err)
	}
	offer()
	offer()
	if tr.count() != 2 {
		t.Fatalf("%d commands, want one for the engine and one for its end", tr.count())
	}
	if last := tr.got[1]; last.EngineName != "" || last.EngineJson != "" || last.Revision == "" || last.Revision == tr.got[0].Revision {
		t.Errorf("the command after the delete: %+v", last)
	}
}

// TestLiveScriptNamesPod runs the function own_pod of the live check script with a
// false cluster, and compares the name with the one of the operator.
func TestLiveScriptNamesPod(t *testing.T) {
	if _, err := exec.LookPath("jq"); err != nil {
		t.Skip("jq is not on PATH")
	}
	script, err := os.ReadFile("../../hack/secrets-engine-live.sh")
	if err != nil {
		t.Fatal(err)
	}
	_, rest, _ := strings.Cut(string(script), "\nown_pod() {\n")
	body, _, ok := strings.Cut(rest, "\n}\n")
	if !ok {
		t.Fatal("the script has no own_pod")
	}
	for _, name := range []string{"cell-1", "7cells", strings.Repeat("x", 250)} {
		cr := &v1alpha1.Controller{ObjectMeta: metav1.ObjectMeta{Name: name, UID: "0f3c9a12-5b6d-4e7f-8a9b-0c1d2e3f4a5b"}}
		raw, err := json.Marshal(cr)
		if err != nil {
			t.Fatal(err)
		}
		run := exec.Command("bash", "-c", "set -euo pipefail\nrelease=r\nown_cell() { echo cell; }\nk() { cat; }\nown_pod() {\n"+body+"\n}\nown_pod")
		run.Stdin = bytes.NewReader(raw)
		out, err := run.Output()
		if want := controllerPrefix(cr) + "-0"; err != nil || strings.TrimSpace(string(out)) != want {
			t.Errorf("pod %q, %v, want %q", strings.TrimSpace(string(out)), err, want)
		}
	}
}

// TestSecretsStateTooLarge makes a command that NATS refuses. The pass goes on,
// and its end reports ReconcileBlocked until a smaller command goes out.
func TestSecretsStateTooLarge(t *testing.T) {
	s := newCellStart(t, v1alpha1.ReconciliationModeAutomatic)
	crdstore.MustSeed(s.client.store, testEngine("https://engine.example.test"))
	refused := errors.Join(nats.ErrMaxPayload)
	offers := &offerTransport{epoch: func() int64 { return s.tr.epoch }, answer: func() error { return refused }}
	s.rec.SetSecretsState(&SecretsStateSender{Store: s.client.store, Transport: offers, Now: time.Now, Logger: testLogger()},
		NewEngineEgress(networkWith(), time.Now))
	for range 2 {
		s.tick()
		c := findCondition(s.get().Status.Conditions, v1alpha1.ConditionReconcileBlocked)
		if c == nil || c.Status != metav1.ConditionTrue || c.Reason != v1alpha1.ReasonReconcileBlockedDesiredStatePushFailed ||
			!strings.Contains(c.Message, nats.ErrMaxPayload.Error()) {
			t.Fatalf("ReconcileBlocked = %+v, want DesiredStatePushFailed", c)
		}
	}
	if got := s.get().Status.Phase; got != v1alpha1.ControllerPhaseConnected {
		t.Fatalf("phase = %s, want Connected", got)
	}
	refused = nil
	s.tick()
	if s.conditionTrue(v1alpha1.ConditionReconcileBlocked) {
		t.Fatal("ReconcileBlocked stays after a delivered command")
	}
}

// TestSecretsStateNeedsNoAnswer runs a pass with a gateway that takes the
// command and never answers, over a real connection.
func TestSecretsStateNeedsNoAnswer(t *testing.T) {
	conn, err := bus.Connect(bustest.StartDenyServer(t).URL(), bus.Config{
		Username: bustest.ClientUser, Password: bustest.ClientPassword, InboxPrefix: "_INBOX_operator"})
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	arrived := make(chan struct{}, 1)
	if _, err := conn.Subscribe(bus.MiteDesiredSubject("core", "ns", "mine"), func(*nats.Msg) { arrived <- struct{}{} }); err != nil {
		t.Fatal(err)
	}
	client := newTestClientWithBundle()
	crdstore.MustSeed(client.store, testEngine("https://engine.example.test"))
	rec := newTestReconciler(client)
	rec.miteTransport = &captureTransport{}
	rec.SetSecretsState(&SecretsStateSender{Store: client.store, Transport: connectedBus{transport.NewBusTransport("core", conn, nil, nil)}, Now: time.Now, Logger: testLogger()},
		NewEngineEgress(networkWith(), time.Now))
	start := time.Now()
	_ = rec.reconcileController(t.Context(), testCell(v1alpha1.ControllerPhaseConnected))
	if d := time.Since(start); d >= time.Second {
		t.Errorf("the pass took %v, want less than a second", d)
	}
	select {
	case <-arrived:
	case <-time.After(15 * time.Second):
		t.Fatal("the command did not arrive")
	}
}

// connectedBus is a bus transport whose mite has a connection.
type connectedBus struct{ *transport.BusTransport }

func (connectedBus) ConnEpoch(string, string) (int64, bool) { return 1, true }

// TestNoWatchWithFeatureOff pins that SecretsEngine has a watch only with the
// feature on, that a status write starts no pass, and that the watch starts a
// pass for each cell only.
func TestNoWatchWithFeatureOff(t *testing.T) {
	client := newTestClient()
	rec := newTestReconciler(client)
	if n := len(rec.featureWatches()); n != 0 {
		t.Fatalf("%d watches with the feature off", n)
	}
	if err := rec.offerSecretsState(t.Context(), testCell(v1alpha1.ControllerPhaseConnected)); err != nil {
		t.Fatal(err)
	}
	rec.SetSecretsState(&SecretsStateSender{}, nil)
	watches := rec.featureWatches()
	if len(watches) != 1 {
		t.Fatalf("%d watches with the feature on, want 1", len(watches))
	}
	before, after := testEngine("https://engine.example.test"), testEngine("https://engine.example.test")
	if watches[0].filter.Update(event.UpdateEvent{ObjectOld: before, ObjectNew: after}) {
		t.Error("a status write starts a pass")
	}
	after.Generation++
	if !watches[0].filter.Update(event.UpdateEvent{ObjectOld: before, ObjectNew: after}) {
		t.Error("a changed spec starts no pass")
	}
	crdstore.MustSeed(client.store, testCell(v1alpha1.ControllerPhaseConnected))
	crdstore.MustSeed(client.store, testController("other", "ns", v1alpha1.ControllerPhaseConnected))
	if reqs := watches[0].enqueue(t.Context(), after); len(reqs) != 1 || reqs[0].Name != "mine" {
		t.Errorf("requests %v, want the cell", reqs)
	}
}

var _ SecretsStateTransport = (*transport.BusTransport)(nil)
