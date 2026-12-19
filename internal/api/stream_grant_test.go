package api

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/cache"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/agent"
	"github.com/varroaci/varroa-jenkins/internal/agent/store"
	"github.com/varroaci/varroa-jenkins/internal/api/logbuffer"
	"github.com/varroaci/varroa-jenkins/internal/api/sse"
	"github.com/varroaci/varroa-jenkins/internal/auth"
	"github.com/varroaci/varroa-jenkins/internal/bus"
	"github.com/varroaci/varroa-jenkins/internal/overlay"
	"github.com/varroaci/varroa-jenkins/internal/rbac"
	"github.com/varroaci/varroa-jenkins/internal/recordstore"
)

// failAfter is the bound of every wait in this file for an event that must
// happen. No test waits for an event that must not happen.
const failAfter = 2 * time.Second

// quietLogger drops every log line.
func quietLogger() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

// grantCache is the watch cache of a revocable authorizer. A test deletes or
// updates an object in it, as an informer does after a write.
type grantCache struct {
	roles    cache.Indexer
	bindings cache.Indexer
}

// revocableAuthorizer answers an Authorizer over roles and bindings, and the
// watch cache that it reads.
func revocableAuthorizer(roles []*v1alpha1.VarroaRole, bindings []*v1alpha1.VarroaRoleBinding) (*Authorizer, grantCache) {
	roleIdx := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
	for _, r := range roles {
		_ = roleIdx.Add(r)
	}
	bindingIdx := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{rbac.BySubjectIndex: rbac.SubjectIndexFunc})
	for _, b := range bindings {
		_ = bindingIdx.Add(b)
	}
	empty := func(indexers cache.Indexers) *fakeInformer {
		return &fakeInformer{indexer: cache.NewIndexer(cache.MetaNamespaceKeyFunc, indexers)}
	}
	resolver := rbac.NewResolver(
		&fakeInformer{indexer: roleIdx},
		&fakeInformer{indexer: bindingIdx},
		empty(cache.Indexers{}),
		empty(cache.Indexers{rbac.JenkinsBySubjectIndex: rbac.JenkinsSubjectIndexFunc}),
		empty(cache.Indexers{}),
		nil, false, []string{"sub", "preferred_username"},
	)
	return NewAuthorizer(resolver, false), grantCache{roles: roleIdx, bindings: bindingIdx}
}

// deleteBinding removes b from the watch cache.
func (g grantCache) deleteBinding(t *testing.T, b *v1alpha1.VarroaRoleBinding) {
	t.Helper()
	if err := g.bindings.Delete(b); err != nil {
		t.Fatalf("delete binding %s: %v", b.Name, err)
	}
}

// updateBinding replaces b in the watch cache.
func (g grantCache) updateBinding(t *testing.T, b *v1alpha1.VarroaRoleBinding) {
	t.Helper()
	if err := g.bindings.Update(b); err != nil {
		t.Fatalf("update binding %s: %v", b.Name, err)
	}
}

// controllerReader answers a role with controllers read and a binding of it
// for user-a. A nil namespaces list gives a binding with no scope.
func controllerReader(namespaces ...string) (*v1alpha1.VarroaRole, *v1alpha1.VarroaRoleBinding) {
	role := &v1alpha1.VarroaRole{
		ObjectMeta: metav1.ObjectMeta{Name: "ctrl-reader"},
		Spec: v1alpha1.VarroaRoleSpec{
			APIRules: []v1alpha1.APIRule{{Resources: []string{"controllers"}, Verbs: []string{"read"}}},
		},
	}
	binding := &v1alpha1.VarroaRoleBinding{
		ObjectMeta: metav1.ObjectMeta{Name: "ctrl-reader-binding"},
		Spec: v1alpha1.VarroaRoleBindingSpec{
			Subjects: []v1alpha1.SubjectRef{{Kind: "User", Name: "user-a"}},
			RoleRef:  "ctrl-reader",
		},
	}
	if len(namespaces) > 0 {
		binding.Spec.Scope = &v1alpha1.VarroaRoleBindingScope{Namespaces: namespaces}
	}
	return role, binding
}

// selectorReader answers the controllers read role and a binding of it for
// user-a that matches the controllers with the label tier=gold.
func selectorReader() (*v1alpha1.VarroaRole, *v1alpha1.VarroaRoleBinding) {
	role, binding := controllerReader()
	binding.Spec.Scope = &v1alpha1.VarroaRoleBindingScope{
		ControllerSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"tier": "gold"}},
	}
	return role, binding
}

// labelBrood is a brood whose member cluster member-b answers each
// controller read with labels or with an error. A test changes the answer
// while a stream is open, so a mutex guards it.
type labelBrood struct {
	Brood
	mu     sync.Mutex
	labels map[string]string
	err    error
}

func (b *labelBrood) LocalCluster() string { return "core" }

func (b *labelBrood) IsKnown(_ context.Context, cluster string) bool {
	return cluster == "core" || cluster == "member-b"
}

func (b *labelBrood) Get(ctx context.Context, cluster, ns, name string) (*v1alpha1.Controller, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.err != nil {
		return nil, b.err
	}
	return &v1alpha1.Controller{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns, Labels: b.labels}}, nil
}

// answer sets the answer of each later read.
func (b *labelBrood) answer(labels map[string]string, err error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.labels, b.err = labels, err
}

// manualTicker replaces the grant ticker of a server. Each send waits until
// a check loop takes the tick, so a second tick proves that the check of the
// first one finished. stopped closes when a check loop ends.
type manualTicker struct {
	ticks   chan time.Time
	stopped chan struct{}
	once    sync.Once
}

func useManualTicker(srv *Server) *manualTicker {
	m := &manualTicker{ticks: make(chan time.Time), stopped: make(chan struct{})}
	srv.grantTicker = func() (<-chan time.Time, func()) {
		return m.ticks, func() { m.once.Do(func() { close(m.stopped) }) }
	}
	return m
}

// tick sends one tick.
func (m *manualTicker) tick(t *testing.T) {
	t.Helper()
	select {
	case m.ticks <- time.Now():
	case <-time.After(failAfter):
		t.Fatal("no grant check loop took the tick")
	}
}

// checkOnce sends two ticks, so the check of the first tick has finished
// when it returns.
func (m *manualTicker) checkOnce(t *testing.T) {
	t.Helper()
	m.tick(t)
	m.tick(t)
}

// tickToClose sends a tick unless the check loop has ended. The check of an
// earlier tick can run after the change of the test and close the stream
// first.
func (m *manualTicker) tickToClose(t *testing.T) {
	t.Helper()
	select {
	case m.ticks <- time.Now():
	case <-m.stopped:
	case <-time.After(failAfter):
		t.Fatal("no grant check loop took the tick")
	}
}

// waitStopped waits until the check loop ends.
func (m *manualTicker) waitStopped(t *testing.T) {
	t.Helper()
	select {
	case <-m.stopped:
	case <-time.After(failAfter):
		t.Fatal("the grant check loop did not end")
	}
}

// startStream runs serve on its own goroutine with claims in the request
// context. It answers the recorder, a channel that closes when serve
// returns, and a function that ends the request and waits for serve.
func startStream(t *testing.T, claims *auth.Claims, target string, serve func(http.ResponseWriter, *http.Request)) (*sseRecorder, <-chan struct{}, func()) {
	t.Helper()
	rec := newSSERecorder()
	done, stop := startStreamOn(t, rec, claims, target, serve)
	return rec, done, stop
}

// startStreamOn is startStream over the writer w.
func startStreamOn(t *testing.T, w http.ResponseWriter, claims *auth.Claims, target string, serve func(http.ResponseWriter, *http.Request)) (<-chan struct{}, func()) {
	t.Helper()
	ctx, cancel := context.WithCancel(auth.ContextWithClaims(context.Background(), claims))
	req := httptest.NewRequest(http.MethodGet, target, nil).WithContext(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		serve(w, req)
	}()
	stop := func() {
		cancel()
		select {
		case <-done:
		case <-time.After(failAfter):
			t.Error("the stream handler did not return after the client left")
		}
	}
	return done, stop
}

// waitClosed fails when done does not close.
func waitClosed(t *testing.T, done <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-done:
	case <-time.After(failAfter):
		t.Fatalf("%s: the stream stayed open after the reader lost the grant", what)
	}
}

// assertOpen fails when done is closed.
func assertOpen(t *testing.T, done <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-done:
		t.Fatalf("%s: the stream closed", what)
	default:
	}
}

// holdWriter is an SSE writer that holds the first write that holds the
// text hold. A test holds the write of one frame, queues more frames, ends
// the stream, and releases the write.
type holdWriter struct {
	mu      sync.Mutex
	header  http.Header
	buf     bytes.Buffer
	hold    string
	entered chan struct{}
	release chan struct{}
}

func newHoldWriter(hold string) *holdWriter {
	return &holdWriter{header: http.Header{}, hold: hold, entered: make(chan struct{}), release: make(chan struct{})}
}

func (h *holdWriter) Header() http.Header { return h.header }
func (h *holdWriter) WriteHeader(int)     {}
func (h *holdWriter) Flush()              {}

func (h *holdWriter) Write(p []byte) (int, error) {
	h.mu.Lock()
	held := h.hold != "" && bytes.Contains(p, []byte(h.hold))
	if held {
		h.hold = ""
	}
	h.mu.Unlock()
	if held {
		close(h.entered)
		<-h.release
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.buf.Write(p)
}

// waitEntered waits until the held write starts.
func (h *holdWriter) waitEntered(t *testing.T) {
	t.Helper()
	select {
	case <-h.entered:
	case <-time.After(failAfter):
		t.Fatal("the handler did not write the held frame")
	}
}

func (h *holdWriter) body() string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.buf.String()
}

// recordSource is an sse.EventSource with one subscription channel, which
// the test fills.
type recordSource struct {
	ch         chan sse.Record
	subscribed chan struct{}
	once       sync.Once
}

func newRecordSource() *recordSource {
	return &recordSource{ch: make(chan sse.Record, 16), subscribed: make(chan struct{})}
}

func (s *recordSource) Subscribe(string) <-chan sse.Record {
	s.once.Do(func() { close(s.subscribed) })
	return s.ch
}
func (s *recordSource) SubscribeAll() <-chan sse.Record       { return s.Subscribe("*") }
func (s *recordSource) Unsubscribe(string, <-chan sse.Record) {}

// waitSubscribed waits until the handler subscribes.
func (s *recordSource) waitSubscribed(t *testing.T) {
	t.Helper()
	select {
	case <-s.subscribed:
	case <-time.After(failAfter):
		t.Fatal("the handler did not subscribe")
	}
}

// captureHandler counts the records of each level.
type captureHandler struct {
	mu    sync.Mutex
	warns int
}

func (h *captureHandler) Enabled(context.Context, slog.Level) bool { return true }
func (h *captureHandler) Handle(_ context.Context, r slog.Record) error {
	if r.Level == slog.LevelWarn {
		h.mu.Lock()
		h.warns++
		h.mu.Unlock()
	}
	return nil
}
func (h *captureHandler) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h *captureHandler) WithGroup(string) slog.Handler      { return h }

func (h *captureHandler) warnCount() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.warns
}

// TestWatchGrant_RefusalEndsTheContextAndDropsLaterWrites proves a refusal
// ends the request context, and the returned writer then writes nothing.
func TestWatchGrant_RefusalEndsTheContextAndDropsLaterWrites(t *testing.T) {
	srv := NewServer(&Dependencies{Logger: quietLogger()})
	ticker := useManualTicker(srv)
	rec := newSSERecorder()
	decision := make(chan grantDecision, 1)
	w, r, stop := srv.watchGrant(rec, httptest.NewRequest(http.MethodGet, "/x", nil), "test", func(context.Context) grantDecision {
		return <-decision
	})
	defer stop()

	decision <- grantAllowed
	ticker.tick(t)
	decision <- grantRefused
	ticker.tick(t)
	ticker.waitStopped(t)
	if r.Context().Err() == nil {
		t.Fatal("the context stayed live after the check refused")
	}
	if _, err := w.Write([]byte("data: late\n\n")); err == nil {
		t.Error("a write after the refusal answered no error")
	}
	w.(http.Flusher).Flush()
	if strings.Contains(rec.body(), "late") {
		t.Fatalf("the writer sent a frame after the refusal: %q", rec.body())
	}
}

// TestWatchGrant_UnknownKeepsTheStreamAndWarnsOnce proves a check that
// cannot decide keeps the stream open, and logs one Warn line until a check
// decides again.
func TestWatchGrant_UnknownKeepsTheStreamAndWarnsOnce(t *testing.T) {
	logs := &captureHandler{}
	srv := NewServer(&Dependencies{Logger: slog.New(logs)})
	ticker := useManualTicker(srv)
	answers := make(chan grantDecision, 8)
	for _, d := range []grantDecision{grantUnknown, grantUnknown, grantUnknown, grantAllowed, grantUnknown, grantAllowed} {
		answers <- d
	}
	_, r, stop := srv.watchGrant(newSSERecorder(), httptest.NewRequest(http.MethodGet, "/x", nil), "test", func(context.Context) grantDecision {
		return <-answers
	})
	defer stop()

	for range 6 {
		ticker.tick(t)
	}
	answers <- grantAllowed
	ticker.tick(t)
	if r.Context().Err() != nil {
		t.Fatal("a check that could not decide closed the stream")
	}
	if got := logs.warnCount(); got != 2 {
		t.Fatalf("Warn lines = %d, want 2: one for each run of checks that could not decide", got)
	}
}

// TestWatchGrant_CheckTimeoutIsShorterThanTheInterval proves each check gets
// a deadline of grantCheckTimeout, which is shorter than the interval.
func TestWatchGrant_CheckTimeoutIsShorterThanTheInterval(t *testing.T) {
	if grantCheckTimeout >= grantRecheckInterval {
		t.Fatalf("grantCheckTimeout %s is not shorter than grantRecheckInterval %s", grantCheckTimeout, grantRecheckInterval)
	}
	srv := NewServer(&Dependencies{Logger: quietLogger()})
	ticker := useManualTicker(srv)
	left := make(chan time.Duration, 1)
	_, _, stop := srv.watchGrant(newSSERecorder(), httptest.NewRequest(http.MethodGet, "/x", nil), "test", func(ctx context.Context) grantDecision {
		deadline, ok := ctx.Deadline()
		if !ok {
			left <- -1
		} else {
			left <- time.Until(deadline)
		}
		return grantAllowed
	})
	defer stop()

	ticker.tick(t)
	got := <-left
	if got <= 0 || got > grantCheckTimeout {
		t.Fatalf("the check has %s left, want a deadline within %s", got, grantCheckTimeout)
	}
}

// TestWatchGrant_KeepsTheFlusherOfTheWriter proves the returned writer is an
// http.Flusher exactly when the wrapped writer is one.
func TestWatchGrant_KeepsTheFlusherOfTheWriter(t *testing.T) {
	srv := NewServer(&Dependencies{Logger: quietLogger()})
	useManualTicker(srv)
	w, _, stop := srv.watchGrant(newSSERecorder(), httptest.NewRequest(http.MethodGet, "/x", nil), "test", func(context.Context) grantDecision { return grantAllowed })
	stop()
	if _, ok := w.(http.Flusher); !ok {
		t.Error("the writer over a flusher is not a flusher")
	}
	plain := struct{ http.ResponseWriter }{newSSERecorder()}
	w, _, stop = srv.watchGrant(plain, httptest.NewRequest(http.MethodGet, "/x", nil), "test", func(context.Context) grantDecision { return grantAllowed })
	stop()
	if _, ok := w.(http.Flusher); ok {
		t.Error("the writer over a writer with no Flush is a flusher")
	}
}

// TestControllerStreamDecision proves the three answers of the controller
// gate. Only a decision that the reader holds no grant refuses.
func TestControllerStreamDecision(t *testing.T) {
	unreachable := &ErrClusterUnreachable{Cluster: "member-b", Err: errors.New("no responders")}
	cases := []struct {
		name     string
		binding  func() (*v1alpha1.VarroaRole, *v1alpha1.VarroaRoleBinding)
		deleted  bool
		cluster  string
		labels   map[string]string
		getErr   error
		expired  bool
		want     grantDecision
		wantName string
	}{
		{name: "a namespace binding allows", binding: func() (*v1alpha1.VarroaRole, *v1alpha1.VarroaRoleBinding) { return controllerReader("ns-a") }, cluster: "core", want: grantAllowed},
		{name: "a binding of another namespace refuses", binding: func() (*v1alpha1.VarroaRole, *v1alpha1.VarroaRoleBinding) { return controllerReader("ns-b") }, cluster: "core", want: grantRefused},
		{name: "a matching member label allows", binding: selectorReader, cluster: "member-b", labels: map[string]string{"tier": "gold"}, want: grantAllowed},
		{name: "a member label that does not match refuses", binding: selectorReader, cluster: "member-b", labels: map[string]string{"tier": "lead"}, want: grantRefused},
		{name: "a member operator that does not answer cannot decide", binding: selectorReader, cluster: "member-b", getErr: unreachable, want: grantUnknown},
		{name: "a member read past its deadline cannot decide", binding: selectorReader, cluster: "member-b", labels: map[string]string{"tier": "gold"}, expired: true, want: grantUnknown},
		{name: "a member answer of no such controller refuses", binding: selectorReader, cluster: "member-b", getErr: &BroodError{Code: bus.CodeNotFound, Msg: "not found"}, want: grantRefused},
		{name: "a local controller absent from the watch cache refuses", binding: selectorReader, cluster: "core", want: grantRefused},
		{name: "a deleted binding refuses while the label read fails", binding: selectorReader, deleted: true, cluster: "member-b", getErr: unreachable, want: grantRefused},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			role, binding := tc.binding()
			authz, grants := revocableAuthorizer([]*v1alpha1.VarroaRole{role}, []*v1alpha1.VarroaRoleBinding{binding})
			if tc.deleted {
				grants.deleteBinding(t, binding)
			}
			brood := &labelBrood{}
			brood.answer(tc.labels, tc.getErr)
			srv := NewServer(&Dependencies{Authorizer: authz, Brood: brood, Logger: quietLogger()})
			ctx := context.Background()
			if tc.expired {
				var cancel context.CancelFunc
				ctx, cancel = context.WithTimeout(ctx, -time.Second)
				defer cancel()
			}
			if got := srv.controllerStreamDecision(ctx, userAClaims(), tc.cluster, "ns-a", "ctrl1"); got != tc.want {
				t.Fatalf("decision = %d, want %d", got, tc.want)
			}
		})
	}
}

// controllerStreamServer wires a server for the controller streams over a
// revocable authorizer and a manual grant ticker.
func controllerStreamServer(authz *Authorizer, src sse.EventSource, lb *logbuffer.LogBuffer, brood Brood) (*Server, *manualTicker) {
	if brood == nil {
		brood = newStoreBrood(nil)
	}
	srv := NewServer(&Dependencies{
		Authorizer:  authz,
		Broadcaster: src,
		LogBuffer:   lb,
		Brood:       brood,
		Logger:      quietLogger(),
	})
	return srv, useManualTicker(srv)
}

// TestHandleControllerEvents_ClosesAfterTheBindingIsDeleted proves an open
// controller event stream closes at the first check after the binding of
// its reader is deleted.
func TestHandleControllerEvents_ClosesAfterTheBindingIsDeleted(t *testing.T) {
	role, binding := controllerReader("ns-a")
	authz, grants := revocableAuthorizer([]*v1alpha1.VarroaRole{role}, []*v1alpha1.VarroaRoleBinding{binding})
	src := newRecordSource()
	srv, ticker := controllerStreamServer(authz, src, nil, nil)

	rec, done, stop := startStream(t, userAClaims(), "/clusters/core/controllers/ns-a/ctrl1/events", func(w http.ResponseWriter, r *http.Request) {
		srv.handleControllerEvents(w, r, "core", "ns-a", "ctrl1")
	})
	defer stop()
	src.waitSubscribed(t)
	src.ch <- sse.Record{Event: "build", Data: map[string]string{"marker": "before"}}
	rec.waitForFrame(t, "before")

	grants.deleteBinding(t, binding)
	ticker.tickToClose(t)
	waitClosed(t, done, "controller events")
}

// TestHandleControllerEvents_KeepsTheStreamWhileTheGrantStays proves a reader
// who keeps the grant keeps the stream across checks.
func TestHandleControllerEvents_KeepsTheStreamWhileTheGrantStays(t *testing.T) {
	role, binding := controllerReader("ns-a")
	authz, _ := revocableAuthorizer([]*v1alpha1.VarroaRole{role}, []*v1alpha1.VarroaRoleBinding{binding})
	src := newRecordSource()
	srv, ticker := controllerStreamServer(authz, src, nil, nil)

	rec, done, stop := startStream(t, userAClaims(), "/clusters/core/controllers/ns-a/ctrl1/events", func(w http.ResponseWriter, r *http.Request) {
		srv.handleControllerEvents(w, r, "core", "ns-a", "ctrl1")
	})
	defer stop()
	src.waitSubscribed(t)
	for range 3 {
		ticker.checkOnce(t)
	}
	assertOpen(t, done, "controller events")
	src.ch <- sse.Record{Event: "build", Data: map[string]string{"marker": "still-open"}}
	rec.waitForFrame(t, "still-open")
}

// TestHandleControllerEvents_ClosesAfterTheRoleLosesTheVerb proves a role
// edit that removes the read verb closes the stream too.
func TestHandleControllerEvents_ClosesAfterTheRoleLosesTheVerb(t *testing.T) {
	role, binding := controllerReader("ns-a")
	authz, grants := revocableAuthorizer([]*v1alpha1.VarroaRole{role}, []*v1alpha1.VarroaRoleBinding{binding})
	src := newRecordSource()
	srv, ticker := controllerStreamServer(authz, src, nil, nil)

	_, done, stop := startStream(t, userAClaims(), "/clusters/core/controllers/ns-a/ctrl1/events", func(w http.ResponseWriter, r *http.Request) {
		srv.handleControllerEvents(w, r, "core", "ns-a", "ctrl1")
	})
	defer stop()
	src.waitSubscribed(t)

	edited := role.DeepCopy()
	edited.Spec.APIRules = []v1alpha1.APIRule{{Resources: []string{"catalogitems"}, Verbs: []string{"read"}}}
	if err := grants.roles.Update(edited); err != nil {
		t.Fatalf("update role: %v", err)
	}
	ticker.tickToClose(t)
	waitClosed(t, done, "controller events")
}

// TestHandleControllerEvents_KeepsTheStreamWhenTheLabelReadFails proves a
// member label read that fails keeps the stream of a selector-scoped reader,
// and a deleted binding still closes it while the read fails.
func TestHandleControllerEvents_KeepsTheStreamWhenTheLabelReadFails(t *testing.T) {
	role, binding := selectorReader()
	authz, grants := revocableAuthorizer([]*v1alpha1.VarroaRole{role}, []*v1alpha1.VarroaRoleBinding{binding})
	brood := &labelBrood{}
	brood.answer(map[string]string{"tier": "gold"}, nil)
	src := newRecordSource()
	srv, ticker := controllerStreamServer(authz, src, nil, brood)

	_, done, stop := startStream(t, userAClaims(), "/clusters/member-b/controllers/ns-a/ctrl1/events", func(w http.ResponseWriter, r *http.Request) {
		srv.handleControllerEvents(w, r, "member-b", "ns-a", "ctrl1")
	})
	defer stop()
	src.waitSubscribed(t)

	brood.answer(nil, &ErrClusterUnreachable{Cluster: "member-b", Err: errors.New("no responders")})
	for range 3 {
		ticker.checkOnce(t)
	}
	assertOpen(t, done, "controller events")

	grants.deleteBinding(t, binding)
	ticker.tickToClose(t)
	waitClosed(t, done, "controller events")
}

// TestHandleControllerEvents_WritesNoQueuedFrameAfterTheGrantIsLost proves
// a frame that waits in the channel when the check refuses is not sent. The
// write in progress completes. The select of the loop picks a ready case at
// random, so the test runs the sequence many times.
func TestHandleControllerEvents_WritesNoQueuedFrameAfterTheGrantIsLost(t *testing.T) {
	for range 16 {
		role, binding := controllerReader("ns-a")
		authz, grants := revocableAuthorizer([]*v1alpha1.VarroaRole{role}, []*v1alpha1.VarroaRoleBinding{binding})
		src := newRecordSource()
		srv, ticker := controllerStreamServer(authz, src, nil, nil)
		w := newHoldWriter("held")

		done, stop := startStreamOn(t, w, userAClaims(), "/clusters/core/controllers/ns-a/ctrl1/events", func(w http.ResponseWriter, r *http.Request) {
			srv.handleControllerEvents(w, r, "core", "ns-a", "ctrl1")
		})
		src.waitSubscribed(t)
		src.ch <- sse.Record{Event: "build", Data: map[string]string{"marker": "held"}}
		w.waitEntered(t)
		src.ch <- sse.Record{Event: "build", Data: map[string]string{"marker": "queued-1"}}
		src.ch <- sse.Record{Event: "build", Data: map[string]string{"marker": "queued-2"}}

		grants.deleteBinding(t, binding)
		ticker.tickToClose(t)
		ticker.waitStopped(t)
		close(w.release)
		waitClosed(t, done, "controller events")
		stop()

		body := w.body()
		if !strings.Contains(body, "held") {
			t.Fatalf("the write in progress did not complete: %q", body)
		}
		if strings.Contains(body, "queued") {
			t.Fatalf("the stream sent a queued frame after the reader lost the grant: %q", body)
		}
	}
}

// TestHandleMiteStreamSSE_ClosesAfterTheBindingIsDeleted proves the mite
// stream follows the same rule.
func TestHandleMiteStreamSSE_ClosesAfterTheBindingIsDeleted(t *testing.T) {
	role, binding := controllerReader("ns-a")
	authz, grants := revocableAuthorizer([]*v1alpha1.VarroaRole{role}, []*v1alpha1.VarroaRoleBinding{binding})
	src := newRecordSource()
	srv, ticker := controllerStreamServer(authz, src, nil, nil)

	rec, done, stop := startStream(t, userAClaims(), "/clusters/core/controllers/ns-a/ctrl1/mite/stream", func(w http.ResponseWriter, r *http.Request) {
		srv.handleMiteStreamSSE(w, r, "core", "ns-a", "ctrl1")
	})
	defer stop()
	rec.waitForFrame(t, "event: init")
	ticker.checkOnce(t)
	assertOpen(t, done, "mite stream")

	grants.deleteBinding(t, binding)
	ticker.tickToClose(t)
	waitClosed(t, done, "mite stream")
}

// TestHandleControllerLogs_FollowWritesNoLineAfterTheGrantIsLost proves a
// log line that waits to be written when the check refuses is not sent. The
// controller page holds this stream open.
func TestHandleControllerLogs_FollowWritesNoLineAfterTheGrantIsLost(t *testing.T) {
	role, binding := controllerReader("ns-a")
	authz, grants := revocableAuthorizer([]*v1alpha1.VarroaRole{role}, []*v1alpha1.VarroaRoleBinding{binding})
	lb := logbuffer.New(100)
	srv, ticker := controllerStreamServer(authz, newRecordSource(), lb, nil)
	now := time.Now()
	lb.Append("ns-a/ctrl1", logbuffer.LogEntry{Timestamp: now, Source: "jenkins", Message: "first-line"})
	lb.Append("ns-a/ctrl1", logbuffer.LogEntry{Timestamp: now.Add(time.Second), Source: "jenkins", Message: "second-line"})
	w := newHoldWriter("first-line")

	done, stop := startStreamOn(t, w, userAClaims(), "/clusters/core/controllers/ns-a/ctrl1/logs?follow=true", func(w http.ResponseWriter, r *http.Request) {
		srv.handleControllerLogs(w, r, "core", "ns-a", "ctrl1")
	})
	defer stop()
	w.waitEntered(t)

	grants.deleteBinding(t, binding)
	ticker.tickToClose(t)
	ticker.waitStopped(t)
	close(w.release)
	waitClosed(t, done, "controller logs")

	body := w.body()
	if !strings.Contains(body, "first-line") {
		t.Fatalf("the write in progress did not complete: %q", body)
	}
	if strings.Contains(body, "second-line") {
		t.Fatalf("the stream sent a log line after the reader lost the grant: %q", body)
	}
}

// TestStreamLogFrames_WritesNoEntryAfterTheContextEnds proves the log write
// loop stops at the end of its context, also when entries wait in its
// channel.
func TestStreamLogFrames_WritesNoEntryAfterTheContextEnds(t *testing.T) {
	srv := NewServer(&Dependencies{Logger: quietLogger()})
	w := newHoldWriter("held")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	queued := make(chan struct{})
	follow := func(ctx context.Context, ctr string, out chan<- logbuffer.LogEntry, _ chan<- logStatus) {
		if ctr != overlay.JenkinsContainerName {
			<-ctx.Done()
			return
		}
		for _, msg := range []string{"held", "queued-1", "queued-2"} {
			select {
			case out <- logbuffer.LogEntry{Source: ctr, Message: msg}:
			case <-ctx.Done():
				return
			}
		}
		close(queued)
		<-ctx.Done()
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		srv.streamLogFrames(w, httptest.NewRequest(http.MethodGet, "/x", nil).WithContext(ctx), w, follow)
	}()
	w.waitEntered(t)
	select {
	case <-queued:
	case <-time.After(failAfter):
		t.Fatal("the follow did not queue its entries")
	}
	cancel()
	close(w.release)
	waitClosed(t, done, "log frames")
	if strings.Contains(w.body(), "queued") {
		t.Fatalf("the loop wrote a queued entry after the context ended: %q", w.body())
	}
}

// TestHandleBroodStreamSSE_ClosesAfterTheBindingIsDeleted proves the brood
// stream closes when the reader loses the cluster-wide read grant.
func TestHandleBroodStreamSSE_ClosesAfterTheBindingIsDeleted(t *testing.T) {
	role, binding := controllerReader()
	authz, grants := revocableAuthorizer([]*v1alpha1.VarroaRole{role}, []*v1alpha1.VarroaRoleBinding{binding})
	src := newRecordSource()
	srv, ticker := controllerStreamServer(authz, src, nil, nil)

	_, done, stop := startStream(t, userAClaims(), "/stream/brood", srv.handleBroodStreamSSE)
	defer stop()
	src.waitSubscribed(t)
	ticker.checkOnce(t)
	assertOpen(t, done, "brood stream")

	grants.deleteBinding(t, binding)
	ticker.tickToClose(t)
	waitClosed(t, done, "brood stream")
}

// ctxBroodOps answers the error of an ended context, as the brood fan-out
// does.
type ctxBroodOps struct{ *stubBroodOps }

func (c ctxBroodOps) Get(ctx context.Context, ns, name string) ([]ClusterBroodOp, []ClusterFanoutStatus, error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	return c.stubBroodOps.Get(ctx, ns, name)
}

// runningBroodOp answers a brood operation that is not terminal.
func runningBroodOp() []ClusterBroodOp {
	return []ClusterBroodOp{{
		Cluster: "core",
		Op: &v1alpha1.BroodOperation{
			ObjectMeta: metav1.ObjectMeta{Name: "test-op", Namespace: "ns", ResourceVersion: "1"},
			Spec:       v1alpha1.BroodOperationSpec{Action: v1alpha1.BroodAction{Verb: v1alpha1.BroodVerbReconcile}},
			Status: v1alpha1.BroodOperationStatus{
				Phase:   v1alpha1.BroodOperationPhaseRunning,
				Summary: v1alpha1.BroodSummary{Total: 1},
			},
		},
	}}
}

// TestHandleBroodStream_ClosesWithoutAClosedEventAfterTheGrantIsLost proves
// a brood operation stream closes when the reader loses the namespace read
// grant. It sends no closed event, because the operation did not end.
func TestHandleBroodStream_ClosesWithoutAClosedEventAfterTheGrantIsLost(t *testing.T) {
	srv := newBroodStreamTestServer(ctxBroodOps{&stubBroodOps{getFunc: runningBroodOp}})
	role, binding := controllerReader("ns")
	authz, grants := revocableAuthorizer([]*v1alpha1.VarroaRole{role}, []*v1alpha1.VarroaRoleBinding{binding})
	srv.deps.Authorizer = authz
	srv.deps.Logger = quietLogger()
	ticker := useManualTicker(srv)

	rec, done, stop := startStream(t, userAClaims(), "/brood-operations/ns/test-op/stream", func(w http.ResponseWriter, r *http.Request) {
		srv.handleBroodStreamWithPoll(w, r, "ns", "test-op", time.Millisecond, time.Minute)
	})
	defer stop()
	rec.waitForFrame(t, "event: status")
	ticker.checkOnce(t)
	assertOpen(t, done, "brood operation stream")

	grants.deleteBinding(t, binding)
	ticker.tickToClose(t)
	waitClosed(t, done, "brood operation stream")
	if strings.Contains(rec.body(), "event: closed") {
		t.Fatalf("the stream sent a closed event for a lost grant: %q", rec.body())
	}
}

// TestHandleStreamRunLog_ClosesAfterTheGrantIsLost proves the log stream of
// a running build closes when the reader loses the run read grant.
func TestHandleStreamRunLog_ClosesAfterTheGrantIsLost(t *testing.T) {
	blobs := newRunLogTestStore(t)
	const runID = "run-grant-1"
	putRunLogConsole(t, blobs, runID, []byte("alpha\n"))
	putRunLogIndex(t, blobs, runID, []runLogIndexEntry{{Seq: 0, Offset: 0, Len: 6}})
	reader := newFakeRecordReader()
	reader.addRun(recordstore.Run{RunID: runID, Tenant: "test-ns/ctrl-a", JobPath: "svc/main", Status: recordstore.StatusRunning})

	role := &v1alpha1.VarroaRole{
		ObjectMeta: metav1.ObjectMeta{Name: "pl"},
		Spec:       v1alpha1.VarroaRoleSpec{APIRules: []v1alpha1.APIRule{{Resources: []string{"pipelines"}, Verbs: []string{"read"}}}},
	}
	binding := &v1alpha1.VarroaRoleBinding{
		ObjectMeta: metav1.ObjectMeta{Name: "ns-binding"},
		Spec: v1alpha1.VarroaRoleBindingSpec{
			Subjects: []v1alpha1.SubjectRef{{Kind: "User", Name: "u"}},
			RoleRef:  "pl",
			Scope:    &v1alpha1.VarroaRoleBindingScope{Namespaces: []string{"test-ns"}},
		},
	}
	authz, grants := revocableAuthorizer([]*v1alpha1.VarroaRole{role}, []*v1alpha1.VarroaRoleBinding{binding})
	srv := pipelinesTestServer(newFakeResourceClient(), authz, reader, blobs)
	srv.deps.Logger = quietLogger()
	ticker := useManualTicker(srv)

	rec, done, stop := startStream(t, testClaims(), "/runs/"+runID+"/log", func(w http.ResponseWriter, r *http.Request) {
		r.SetPathValue("run", runID)
		srv.handleStreamRunLog(w, r)
	})
	defer stop()
	rec.waitForFrame(t, "event: live")
	ticker.checkOnce(t)
	assertOpen(t, done, "run log")

	grants.deleteBinding(t, binding)
	ticker.tickToClose(t)
	waitClosed(t, done, "run log")
}

// tenantRunGrant answers a role with pipelines read and a binding of it for
// user u on the tenant alpha, narrowed by jobs when jobs is not nil.
func tenantRunGrant(jobs []string) (*v1alpha1.VarroaRole, *v1alpha1.VarroaRoleBinding) {
	role := &v1alpha1.VarroaRole{
		ObjectMeta: metav1.ObjectMeta{Name: "pl"},
		Spec:       v1alpha1.VarroaRoleSpec{APIRules: []v1alpha1.APIRule{{Resources: []string{"pipelines"}, Verbs: []string{"read"}}}},
	}
	binding := &v1alpha1.VarroaRoleBinding{
		ObjectMeta: metav1.ObjectMeta{Name: "alpha-binding"},
		Spec: v1alpha1.VarroaRoleBindingSpec{
			Subjects: []v1alpha1.SubjectRef{{Kind: "User", Name: "u"}},
			RoleRef:  "pl",
			Scope:    &v1alpha1.VarroaRoleBindingScope{Tenants: []v1alpha1.TenantScope{{Name: "alpha", Jobs: jobs}}},
		},
	}
	return role, binding
}

// filterOf answers the live filter of the stub.
func filterOf(stub *runFanoutStub) func(recordstore.RunNotification) bool {
	stub.mu.Lock()
	defer stub.mu.Unlock()
	return stub.filter
}

// alphaStreamServer wires a tenant run stream of alpha over grants.
func alphaStreamServer(authz *Authorizer, stub *runFanoutStub) (*Server, *manualTicker) {
	srv := streamTestServer(fixedTenantResolver{refs: []TenantRef{{Cluster: "core", Tenant: "alpha", Folder: "alpha"}}}, authz, stub)
	srv.deps.Logger = quietLogger()
	return srv, useManualTicker(srv)
}

// TestHandleTenantRunStream_DropsFramesAfterTheGrantIsLost proves an open
// tenant run stream sends no notification of a tenant after the first check
// that follows the loss of the read grant on it.
func TestHandleTenantRunStream_DropsFramesAfterTheGrantIsLost(t *testing.T) {
	role, binding := tenantRunGrant(nil)
	authz, grants := revocableAuthorizer([]*v1alpha1.VarroaRole{role}, []*v1alpha1.VarroaRoleBinding{binding})
	stub := &runFanoutStub{}
	srv, ticker := alphaStreamServer(authz, stub)

	rec, stop := startTenantRunStream(t, srv, "alpha")
	defer stop()
	stub.waitForSubscription(t)
	if !stub.deliver(notification("run", "alpha", "alpha/app")) {
		t.Fatal("the stream refused a notification of a granted tenant")
	}
	rec.waitForFrame(t, `"job_path":"alpha/app"`)

	grants.deleteBinding(t, binding)
	ticker.checkOnce(t)
	late := notification("run", "alpha", "alpha/late")
	if filterOf(stub)(late) {
		t.Fatal("the filter admits a notification after the check that follows the loss")
	}
	if stub.deliver(late) {
		t.Fatal("the stream passed a notification after the reader lost the grant")
	}
}

// TestHandleTenantRunStream_DropsBufferedFramesAfterTheGrantIsLost proves a
// record that passed the filter before the grant loss, and waits in the
// channel buffer, is not written after the loss.
func TestHandleTenantRunStream_DropsBufferedFramesAfterTheGrantIsLost(t *testing.T) {
	role, binding := tenantRunGrant(nil)
	authz, grants := revocableAuthorizer([]*v1alpha1.VarroaRole{role}, []*v1alpha1.VarroaRoleBinding{binding})
	stub := &runFanoutStub{}
	srv, ticker := alphaStreamServer(authz, stub)

	rec, stop := startTenantRunStream(t, srv, "alpha")
	defer stop()
	stub.waitForSubscription(t)

	grants.deleteBinding(t, binding)
	ticker.checkOnce(t)

	// The record bypasses the filter, as a record queued before the loss does.
	stub.mu.Lock()
	ch := stub.ch
	stub.mu.Unlock()
	buffered := notification("run", "alpha", "alpha/buffered")
	ch <- sse.Record{Event: buffered.Kind, Data: buffered}
	// The loop takes the record from the channel. The next tick waits until
	// the loop has decided about the record.
	deadline := time.Now().Add(failAfter)
	for len(ch) > 0 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if len(ch) > 0 {
		t.Fatal("the stream loop did not take the buffered record")
	}
	ticker.tickToClose(t)
	if strings.Contains(rec.body(), "alpha/buffered") {
		t.Fatalf("the stream wrote a buffered record after the grant loss: %q", rec.body())
	}
}

// TestHandleTenantRunStream_AppliesANarrowedGlobToAnOpenStream proves a
// binding edit that narrows the job globs applies to an open stream, and
// the stream stays open for the jobs the globs still cover.
func TestHandleTenantRunStream_AppliesANarrowedGlobToAnOpenStream(t *testing.T) {
	role, binding := tenantRunGrant(nil)
	authz, grants := revocableAuthorizer([]*v1alpha1.VarroaRole{role}, []*v1alpha1.VarroaRoleBinding{binding})
	stub := &runFanoutStub{}
	srv, ticker := alphaStreamServer(authz, stub)

	rec, stop := startTenantRunStream(t, srv, "alpha")
	defer stop()
	stub.waitForSubscription(t)

	_, narrowed := tenantRunGrant([]string{"release/*"})
	grants.updateBinding(t, narrowed)
	ticker.checkOnce(t)
	if filterOf(stub)(notification("run", "alpha", "alpha/build/nightly")) {
		t.Fatal("the narrowed grant still admits a job outside its globs")
	}
	if !stub.deliver(notification("stage", "alpha", "alpha/release/app")) {
		t.Fatal("the narrowed grant refused a job its globs cover")
	}
	rec.waitForFrame(t, `"job_path":"alpha/release/app"`)
	if got := stub.subscriptions(); got != 1 {
		t.Fatalf("the stream subscribed %d times, want 1: a narrowed grant must not close it", got)
	}
}

// TestAssistantEvents_ClosesAfterTheAssistantGrantIsLost proves an open
// transcript stream closes when the owner loses assistant:use. A user event
// after the done event keeps the stream open, as a new message does.
func TestAssistantEvents_ClosesAfterTheAssistantGrantIsLost(t *testing.T) {
	f := newAssistantFixture(t, assistantTextTurn("first answer"))
	f.deps.Broadcaster = sse.NewBroadcaster()
	created := f.do(t, f.viewer, http.MethodPost, "/assistant/sessions", map[string]any{"message": "hello"})
	var sess assistantSessionJSON
	decodeBody(t, created, &sess)
	f.rt.Wait()
	if _, err := f.mem.AppendEvent(context.Background(), mustUUID(t, sess.ID), store.Guard{},
		agent.EventInput{Type: agent.EventUser, Payload: []byte(`{"text":"follow-up"}`)}); err != nil {
		t.Fatalf("append a user event: %v", err)
	}

	role := &v1alpha1.VarroaRole{
		ObjectMeta: metav1.ObjectMeta{Name: "viewer"},
		Spec:       v1alpha1.VarroaRoleSpec{APIRules: []v1alpha1.APIRule{{Resources: []string{"assistant"}, Verbs: []string{"use"}}}},
	}
	binding := &v1alpha1.VarroaRoleBinding{
		ObjectMeta: metav1.ObjectMeta{Name: "viewer-b"},
		Spec: v1alpha1.VarroaRoleBindingSpec{
			Subjects: []v1alpha1.SubjectRef{{Kind: "User", Name: "viewer-user"}},
			RoleRef:  "viewer",
		},
	}
	authz, grants := revocableAuthorizer([]*v1alpha1.VarroaRole{role}, []*v1alpha1.VarroaRoleBinding{binding})
	f.deps.Authorizer = authz
	srv := NewServer(f.deps)
	ticker := useManualTicker(srv)

	rec, done, stop := startStream(t, f.viewer, "/assistant/sessions/"+sess.ID+"/events", func(w http.ResponseWriter, r *http.Request) {
		r.SetPathValue("id", sess.ID)
		srv.handleStreamAssistantEvents(w, r)
	})
	defer stop()
	rec.waitForFrame(t, "follow-up")
	ticker.checkOnce(t)
	assertOpen(t, done, "assistant events")

	grants.deleteBinding(t, binding)
	ticker.tickToClose(t)
	waitClosed(t, done, "assistant events")
}

// failingTenantResolver answers each Resolve with err.
type failingTenantResolver struct{ err error }

func (f failingTenantResolver) Resolve(context.Context, *auth.Claims, string) ([]TenantRef, error) {
	return nil, f.err
}

func (f failingTenantResolver) ResolveRun(context.Context, *auth.Claims, recordstore.Run) (TenantRef, error) {
	return TenantRef{}, nil
}

// TestTenantAgentTenantDecision_ResolveFailureCannotDecide proves a resolve
// error with a 5xx status cannot decide, and a 404 refuses.
func TestTenantAgentTenantDecision_ResolveFailureCannotDecide(t *testing.T) {
	sess := agent.Session{Kind: agent.KindTenantAgent, Tenant: "alpha", Principal: "agent:ns/alpha/bot"}
	cases := []struct {
		name string
		err  error
		want grantDecision
	}{
		{name: "an unreachable record store", err: recordstore.ErrUnavailable, want: grantUnknown},
		{name: "a failed resolve", err: errors.New("brood list failed"), want: grantUnknown},
		{name: "no readable tenant", err: &ServiceError{Status: http.StatusNotFound, Message: "tenant not found"}, want: grantRefused},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := NewServer(&Dependencies{TenantResolver: failingTenantResolver{err: tc.err}, Logger: quietLogger()})
			if got := srv.tenantAgentTenantDecision(context.Background(), testClaims(), sess, sessionView); got != tc.want {
				t.Fatalf("decision = %d, want %d", got, tc.want)
			}
		})
	}
}

// TestRunStreamAccess_AllowReadsTheLatestStore proves allow reads the
// decisions of the latest store, and refuses before the first store.
func TestRunStreamAccess_AllowReadsTheLatestStore(t *testing.T) {
	n := notification("run", "alpha", "alpha/app")
	access := &runStreamAccess{}
	if access.allow(n) {
		t.Fatal("an empty access admitted a notification")
	}
	granted := map[string]runStreamTenant{"core/alpha": {
		folder:  "alpha",
		granted: true,
		grants:  []rbac.TenantGrant{{Capabilities: rbac.APICapabilitySet{"pipelines": {"read": true}}}},
	}}
	access.store(granted)
	if !access.allow(n) {
		t.Fatal("the stored grant refused a notification")
	}
	access.store(map[string]runStreamTenant{})
	if access.allow(n) {
		t.Fatal("the latest store did not replace the earlier one")
	}
}
