package api

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/varroaci/varroa-jenkins/internal/api/activity"
	"github.com/varroaci/varroa-jenkins/internal/auth"
	"github.com/varroaci/varroa-jenkins/internal/crdstore"
	"github.com/varroaci/varroa-jenkins/internal/recordstore"
)

// fakeMemberClock answers a fixed creation time for each tenant it names.
type fakeMemberClock map[string]time.Time

func (f fakeMemberClock) MemberTenantCreatedAt(tenant string) (time.Time, bool) {
	created, ok := f[tenant]
	return created, ok
}

// memberFencedAuthorizer answers fencedTenantAuthorizer with no local Tenant
// object payments, and a member clock that answers created for payments. A
// zero created answers no value.
func memberFencedAuthorizer(created time.Time) *Authorizer {
	a := fencedTenantAuthorizer(time.Time{})
	clock := fakeMemberClock{}
	if !created.IsZero() {
		clock["payments"] = created
	}
	a.SetMemberTenantClock(clock)
	return a
}

// TestCanReadRun_MemberPlacedTenantTakesTheFenceFromItsPlacement asserts the
// run fence of a Tenant with no local object comes from the member clock. A
// binding scoped to payments reads no run before the end of the creation
// second, and a binding with no scope reads every run.
func TestCanReadRun_MemberPlacedTenantTakesTheFenceFromItsPlacement(t *testing.T) {
	a := memberFencedAuthorizer(fenceCreated)
	runs := map[string]time.Time{
		"old":    fenceCreated.Add(-time.Hour),
		"inside": fenceCreated.Add(100 * time.Millisecond),
		"fresh":  fenceCreated.Add(time.Second),
	}
	want := map[string]map[string]bool{
		"scoped": {"old": false, "inside": false, "fresh": true},
		"admin":  {"old": true, "inside": true, "fresh": true},
	}
	for subject, rows := range want {
		claims := &auth.Claims{Subject: subject}
		for name, createdAt := range runs {
			row := RunTenantRow{Tenant: "payments", JobPath: "payments/app", CreatedAt: createdAt}
			if got := a.CanReadRun(claims, row); got != rows[name] {
				t.Errorf("%s reads the %s run = %v, want %v", subject, name, got, rows[name])
			}
		}
	}
	if got := a.runReadFence(&auth.Claims{Subject: "scoped"}, "payments"); !got.Equal(fenceCreated.Add(time.Second)) {
		t.Errorf("runReadFence(scoped) = %v, want %v", got, fenceCreated.Add(time.Second))
	}
	if got := a.runReadFence(&auth.Claims{Subject: "admin"}, "payments"); !got.IsZero() {
		t.Errorf("runReadFence(admin) = %v, want the zero time", got)
	}
}

// TestCanReadRun_MemberPlacedTenantWithNoCreationTimeKeepsItsRuns asserts a
// placement row with no creation time, such as a row from before the upgrade,
// applies no fence.
func TestCanReadRun_MemberPlacedTenantWithNoCreationTimeKeepsItsRuns(t *testing.T) {
	a := memberFencedAuthorizer(time.Time{})
	row := RunTenantRow{Tenant: "payments", JobPath: "payments/app", CreatedAt: fenceCreated.Add(-time.Hour)}
	if !a.CanReadRun(&auth.Claims{Subject: "scoped"}, row) {
		t.Error("a member-placed Tenant with no creation time hides a run")
	}
}

// TestTenantCreatedAt_LocalObjectWins asserts a local Tenant object decides
// the fence, whatever the member clock answers.
func TestTenantCreatedAt_LocalObjectWins(t *testing.T) {
	a := fencedTenantAuthorizer(fenceCreated)
	a.SetMemberTenantClock(fakeMemberClock{"payments": fenceCreated.Add(time.Hour)})
	if got := a.runReadFence(&auth.Claims{Subject: "scoped"}, "payments"); !got.Equal(fenceCreated.Add(time.Second)) {
		t.Errorf("runReadFence = %v, want the fence of the local object %v", got, fenceCreated.Add(time.Second))
	}
}

// TestActivity_MemberPlacedTenantTakesTheFenceFromItsPlacement asserts the
// activity tenant rule and the activity scope read the same member fence.
func TestActivity_MemberPlacedTenantTakesTheFenceFromItsPlacement(t *testing.T) {
	a := memberFencedAuthorizer(fenceCreated)
	claims := &auth.Claims{Subject: "scoped"}
	event := func(at time.Time) activity.Event {
		return activity.Event{Timestamp: at, Tenant: "payments", ItemPath: "payments/app", Cluster: "member-b"}
	}
	if a.CanReadActivityEvent(claims, event(fenceCreated.Add(-time.Hour)), "core") {
		t.Error("the scoped reader reads an event of the earlier Tenant object")
	}
	if !a.CanReadActivityEvent(claims, event(fenceCreated.Add(time.Minute)), "core") {
		t.Error("the scoped reader lost an event of the present Tenant object")
	}
	scope := a.ActivityScope(claims)
	if len(scope.Since) != 1 || scope.Since[0].Tenant != "payments" || !scope.Since[0].At.Equal(fenceCreated.Add(time.Second)) {
		t.Errorf("scope.Since = %+v, want payments at %v", scope.Since, fenceCreated.Add(time.Second))
	}
}

// TestJobBadge_MemberPlacedHidesARunOfAnEarlierTenantObject asserts the
// anonymous badge of a member-placed Tenant reads no run created before the
// fence that its placement row holds.
func TestJobBadge_MemberPlacedHidesARunOfAnEarlierTenantObject(t *testing.T) {
	reader := memberBadgeReaderWith([]recordstore.TenantPlacement{eastRow(3)}, badgeTestToken)
	badge := func(clock MemberTenantClock) string {
		a := NewAuthorizer(testResolverWithTenants(nil, nil, nil), false)
		a.SetMemberTenantClock(clock)
		srv := NewServer(&Dependencies{Store: crdstore.NewFake(), RecordStore: reader, Authorizer: a, Logger: slog.Default()})
		mux := http.NewServeMux()
		mux.HandleFunc(JobBadgePattern, srv.HandleJobBadge)
		rec := badgeGet(mux, "/badges/payments/"+badgeTestToken+"/checkout-api.svg")
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
		}
		return rec.Body.String()
	}
	if body := badge(fakeMemberClock{}); !strings.Contains(body, ">failing<") {
		t.Errorf("badge with no creation time does not show the run: %s", body)
	}
	if body := badge(fakeMemberClock{"payments": time.Now().UTC().Add(time.Minute)}); !strings.Contains(body, ">no runs<") {
		t.Errorf("badge shows a run of the earlier Tenant object: %s", body)
	}
}

// fakeCreatedAtReader answers LiveTenantCreatedAt from a queue of answers,
// records each call, and sends the call number on calls when it is set. A
// call past the end of the queue repeats the last answer.
type fakeCreatedAtReader struct {
	mu      sync.Mutex
	answers []map[string]time.Time
	errs    []error
	n       int
	except  []string
	calls   chan int
}

func (f *fakeCreatedAtReader) LiveTenantCreatedAt(_ context.Context, exceptCluster string) (map[string]time.Time, error) {
	f.mu.Lock()
	i := f.n
	f.n++
	f.except = append(f.except, exceptCluster)
	var (
		answer map[string]time.Time
		err    error
	)
	if i < len(f.errs) {
		err = f.errs[i]
	}
	if err == nil && len(f.answers) > 0 {
		answer = f.answers[min(i, len(f.answers)-1)]
	}
	f.mu.Unlock()
	if f.calls != nil {
		f.calls <- i + 1
	}
	if err != nil {
		return nil, err
	}
	if answer == nil {
		answer = map[string]time.Time{}
	}
	return answer, nil
}

// TestPlacementClock_ReadReplacesTheMapAndKeepsItOnAFailure asserts a good
// read replaces the map, a failed read keeps the last map, no fence applies
// before the first good read, and every read skips the local cluster.
func TestPlacementClock_ReadReplacesTheMapAndKeepsItOnAFailure(t *testing.T) {
	boom := errors.New("column tenant_created_at does not exist")
	second := fenceCreated.Add(time.Hour)
	reader := &fakeCreatedAtReader{
		errs:    []error{boom, nil, boom, nil},
		answers: []map[string]time.Time{nil, {"payments": fenceCreated}, nil, {"payments": second}},
	}
	clock := newPlacementClock(reader, "core", nil)
	ctx := context.Background()

	if clock.read(ctx) {
		t.Fatal("a failed read reports success")
	}
	if _, ok := clock.MemberTenantCreatedAt("payments"); ok {
		t.Fatal("the clock answers a value before its first good read")
	}
	if !clock.read(ctx) {
		t.Fatal("a good read reports a failure")
	}
	if got, ok := clock.MemberTenantCreatedAt("payments"); !ok || !got.Equal(fenceCreated) {
		t.Fatalf("answer after a good read = %v, %v; want %v", got, ok, fenceCreated)
	}
	clock.read(ctx)
	if got, ok := clock.MemberTenantCreatedAt("payments"); !ok || !got.Equal(fenceCreated) {
		t.Fatalf("answer after a failed read = %v, %v; want the last answer %v", got, ok, fenceCreated)
	}
	clock.read(ctx)
	if got, _ := clock.MemberTenantCreatedAt("payments"); !got.Equal(second) {
		t.Fatalf("answer after the next good read = %v, want %v", got, second)
	}
	if _, ok := clock.MemberTenantCreatedAt("other"); ok {
		t.Error("the clock answers a tenant with no placement row")
	}
	for _, except := range reader.except {
		if except != "core" {
			t.Errorf("read excepts cluster %q, want core", except)
		}
	}
}

// TestPlacementClock_RunReadsAgainUntilTheContextEnds asserts the loop reads
// at once, reads again after a failure and after a success, and stops when
// its context ends.
func TestPlacementClock_RunReadsAgainUntilTheContextEnds(t *testing.T) {
	reader := &fakeCreatedAtReader{
		errs:    []error{errors.New("unreachable")},
		answers: []map[string]time.Time{nil, {"payments": fenceCreated}},
		calls:   make(chan int, 16),
	}
	clock := newPlacementClock(reader, "core", nil)
	ctx, cancel := context.WithCancel(context.Background())
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		clock.run(ctx, time.Millisecond, time.Millisecond)
	}()
	for want := 1; want <= 3; want++ {
		select {
		case got := <-reader.calls:
			if got != want {
				t.Fatalf("read %d, want read %d", got, want)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("read %d never came", want)
		}
	}
	if got, ok := clock.MemberTenantCreatedAt("payments"); !ok || !got.Equal(fenceCreated) {
		t.Fatalf("answer after the loop read = %v, %v; want %v", got, ok, fenceCreated)
	}
	cancel()
	for {
		select {
		case <-reader.calls:
			continue
		case <-stopped:
		case <-time.After(5 * time.Second):
			t.Fatal("the loop did not stop after its context ended")
		}
		break
	}
}

// TestRunPaths_HideTheRunsOfAnEarlierMemberPlacedTenantObject asserts the run
// record of a member-placed Tenant answers 404 for a run before the fence of
// its placement row, through a binding scoped to payments.
func TestRunPaths_HideTheRunsOfAnEarlierMemberPlacedTenantObject(t *testing.T) {
	created := time.Now().UTC().Add(-time.Minute).Truncate(time.Second)
	client := newFakeResourceClient()
	reader := newFakeRecordReader()
	for _, run := range []recordstore.Run{
		{RunID: "r-old", CreatedAt: created.Add(-time.Hour), Cluster: "member-b", Namespace: "varroa-cells", Cell: "cell-b",
			Tenant: "payments", JobPath: "payments/app", Status: "COMPLETED"},
		{RunID: "r-new", CreatedAt: created.Add(30 * time.Second), Cluster: "member-b", Namespace: "varroa-cells", Cell: "cell-b",
			Tenant: "payments", JobPath: "payments/app", Status: "COMPLETED"},
	} {
		reader.addRun(run)
	}
	authz := memberFencedAuthorizer(created)
	store := storeFromFake(client)
	brood := newFakeBrood(client)
	srv := NewServer(&Dependencies{
		Store: store, Client: client, Brood: brood, Authorizer: authz, RecordStore: reader,
		TenantResolver: NewTenantTenantResolver(store, brood, authz), Logger: slog.Default(),
		OperatorNamespace: "test-ns",
	})

	if rec := fencedRequest(srv.handleGetRun, "scoped", "/runs/r-old", map[string]string{"run": "r-old"}); rec.Code != http.StatusNotFound {
		t.Errorf("scoped GET /runs/r-old = %d, want 404", rec.Code)
	}
	if rec := fencedRequest(srv.handleGetRun, "scoped", "/runs/r-new", map[string]string{"run": "r-new"}); rec.Code != http.StatusOK {
		t.Errorf("scoped GET /runs/r-new = %d, body %s, want 200", rec.Code, rec.Body.String())
	}
	if rec := fencedRequest(srv.handleGetRun, "admin", "/runs/r-old", map[string]string{"run": "r-old"}); rec.Code != http.StatusOK {
		t.Errorf("admin GET /runs/r-old = %d, body %s, want 200", rec.Code, rec.Body.String())
	}
}
