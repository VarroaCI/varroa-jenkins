package api

import (
	"bytes"
	"context"
	"encoding/base64"
	"fmt"
	"io"
	"log/slog"
	"sort"
	"strconv"
	"strings"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/recordstore"
	"github.com/varroaci/varroa-jenkins/internal/recordstore/blob"
)

// --- fakeRecordReader: a minimal, in-memory recordstore.Reader ---
//
// Embedding recordstore.Reader (nil) means an unconfigured method panics
// on use, which catches a test depending on a method this fake does not
// yet model.
type fakeRecordReader struct {
	recordstore.Reader

	schemaTooOld bool

	// placements answers ListAllTenantPlacements. placementsErr, when set,
	// answers it instead.
	placements    []recordstore.TenantPlacement
	placementsErr error
	// acrossQueries records each ListRunsAcross query in call order.
	// acrossPages answers the calls in order; a call past the end answers an empty page.
	acrossQueries []recordstore.RunsAcrossQuery
	acrossPages   []recordstore.RunPage
	acrossErr     error
	// overviewScopes is keyed by tenantKey. RunsOverview copies each queried
	// scope's counts from it, in the query's scope order.
	overviewScopes  map[string]recordstore.ScopeOverview
	overviewTotals  recordstore.RunsOverviewTotals
	overviewErr     error
	overviewQueries []recordstore.RunsOverviewQuery
	// hourly answers RunsOverview's buckets. Nil answers none, and the BFF fills zeros.
	hourly []recordstore.HourCount

	// failingJobs and failingMore answer FailingJobs. failingQueries records each call.
	failingJobs    []recordstore.FailingJob
	failingMore    bool
	failingErr     error
	failingQueries []recordstore.FailingJobsQuery
	// nextCron answers NextCronRun when nextCronOK is set.
	nextCron    recordstore.ScheduledRun
	nextCronOK  bool
	nextCronErr error
	// groupsPage answers RunGroups. groupsQueries records each call.
	groupsPage    recordstore.RunGroupsPage
	groupsErr     error
	groupsQueries []recordstore.RunGroupsQuery

	// jobInventory is keyed by tenantKey, "<cluster>/<tenant>".
	jobInventory    map[string]recordstore.JobInventory
	jobInventoryErr error

	// jobBranches is keyed by branchTestKey, "<cluster>/<tenant>/<job path>".
	jobBranches map[string]recordstore.JobBranchProject
	// runWaits is keyed by run id; jobWaits is keyed by the tenant-qualified job path.
	runWaits map[string]recordstore.RunWait
	jobWaits map[string][]recordstore.RunWait

	// jobSummaries is keyed by "<cluster>/<tenant>".
	jobSummaries map[string][]recordstore.JobSummary
	// runsByTenant is keyed by "<cluster>/<tenant>"; ListRuns filters and
	// pages this slice the way the real reader's SQL query does.
	runsByTenant map[string][]recordstore.Run
	// runs is keyed by run id, for GetRun/ListArtifacts/ListTests.
	// quality is keyed by run id, for RunQuality and JobQualityTrend.
	quality    map[string]recordstore.RunQuality
	qualityErr error
	// trendCalls records the run ids each JobQualityTrend call received.
	trendCalls [][]string
	runs       map[string]recordstore.Run
	stages     map[string][]recordstore.Stage
	artifacts  map[string][]recordstore.Artifact
	tests      map[string][]recordstore.TestSuite
	intents    map[string]recordstore.Intent

	// windowStats is keyed by "<cluster>/<tenant>/<jobPath>", for
	// JobWindowStats.
	windowStats    map[string]recordstore.JobWindowStats
	windowStatsErr error

	// retention is keyed by "<cluster>/<tenant>", for TenantRetention.
	retention map[string]recordstore.TenantRetentionPolicy

	// jobDependencies is keyed by "<cluster>/<tenant>/<jobPath>", for
	// JobDependencies. An unset key answers the zero value: two empty,
	// non-nil edge lists.
	jobDependencies map[string]recordstore.JobDependencies

	// jobHomes is keyed by "<cluster>/<tenant>/<jobPath>" and answers the
	// member that holds that job's home slot. An unset key answers
	// ok=false, which leaves the caller's own coordinate unchanged.
	jobHomes map[string]jobHomeAnswer
	// jobHomeErr makes every JobHome call fail, for the read-error case.
	jobHomeErr error

	// parameterDefinitions is keyed by "<cluster>/<tenant>/<jobPath>", for
	// JobParameterDefinitions. parameterFences records the notBefore bound
	// of each call.
	parameterDefinitions map[string][]recordstore.StoredRunInputParameter
	parameterErr         error
	parameterFences      []time.Time

	// locksByTenant is keyed by "<cluster>/<tenant>", for
	// ListFleetLocks. It is seeded whole, so a test decides exactly
	// which rows one tenant's read answers.
	locksByTenant map[string][]recordstore.FleetLock
	// allLocks answers ListAllFleetLocks: every seeded row of every
	// cluster, in the seeded order.
	allLocks []recordstore.FleetLock
	// locksErr makes both lock reads fail.
	locksErr error

	// testCases is keyed by run id, for ListTestCases. It answers the
	// seeded order unchanged, so a test seeds the reader's own order.
	testCases map[string][]recordstore.TestCase
	// testCasesErr makes every ListTestCases call fail.
	testCasesErr error
	// caseHistory is keyed by caseHistoryKey, for ListTestCaseHistory.
	// Each slice is seeded newest first, the reader's own order.
	caseHistory map[string][]recordstore.TestCaseOutcome
	// historyQueries records every ListTestCaseHistory query in call
	// order.
	historyQueries []recordstore.TestCaseHistoryQuery

	// agentTasks is keyed by run id, for ListRunAgentTasks. It answers the seeded
	// order, and agentTaskReads counts the calls.
	agentTasks     map[string][]recordstore.RunAgentTask
	agentTasksErr  error
	agentTaskReads int

	// downstream is keyed by the upstream run id, for ListDownstreamRuns.
	// Each slice is seeded newest first, the reader's own order. The cursor
	// is the index of the next item.
	downstream map[string][]recordstore.Run
}

// caseHistoryKey is caseHistory's key for one tenant, job, and case.
func caseHistoryKey(cluster, tenant, jobPath, className, name string) string {
	return cluster + "/" + tenant + "/" + jobPath + "/" + className + "/" + name
}

// ListTestCases answers the seeded case rows of one run.
func (f *fakeRecordReader) ListTestCases(_ context.Context, runID string) ([]recordstore.TestCase, error) {
	if f.schemaTooOld {
		return nil, recordstore.ErrSchemaTooOld
	}
	if f.testCasesErr != nil {
		return nil, f.testCasesErr
	}
	return f.testCases[runID], nil
}

// ListTestCaseHistory answers the seeded outcomes of one case, cut to the
// query's limit.
func (f *fakeRecordReader) ListTestCaseHistory(_ context.Context, q recordstore.TestCaseHistoryQuery) ([]recordstore.TestCaseOutcome, error) {
	if f.schemaTooOld {
		return nil, recordstore.ErrSchemaTooOld
	}
	f.historyQueries = append(f.historyQueries, q)
	rows := f.caseHistory[caseHistoryKey(q.Cluster, q.Tenant, q.JobPath, q.ClassName, q.Name)]
	if len(rows) > q.Limit {
		rows = rows[:q.Limit]
	}
	return rows, nil
}

// jobHomeAnswer is one fake JobHome result.
type jobHomeAnswer struct {
	namespace string
	cell      string
}

// JobHome answers the seeded home member for a tenant and a job path. An
// unset key answers Placed false, which is a tenant with no placement row.
func (f *fakeRecordReader) JobHome(_ context.Context, cluster, tenant, jobPath string) (recordstore.JobHome, error) {
	if f.jobHomeErr != nil {
		return recordstore.JobHome{}, f.jobHomeErr
	}
	home, ok := f.jobHomes[cluster+"/"+tenant+"/"+jobPath]
	if !ok {
		return recordstore.JobHome{}, nil
	}
	return recordstore.JobHome{Placed: true, Namespace: home.namespace, Cell: home.cell}, nil
}

// ListFleetLocks answers the seeded rows for one tenant.
func (f *fakeRecordReader) ListFleetLocks(_ context.Context, cluster, tenant string) ([]recordstore.FleetLock, error) {
	if f.locksErr != nil {
		return nil, f.locksErr
	}
	return f.locksByTenant[f.tenantKey(cluster, tenant)], nil
}

// ListAllFleetLocks answers every seeded row of every cluster.
func (f *fakeRecordReader) ListAllFleetLocks(_ context.Context) ([]recordstore.FleetLock, error) {
	if f.locksErr != nil {
		return nil, f.locksErr
	}
	return f.allLocks, nil
}

func newFakeRecordReader() *fakeRecordReader {
	return &fakeRecordReader{
		jobSummaries:    map[string][]recordstore.JobSummary{},
		runsByTenant:    map[string][]recordstore.Run{},
		runs:            map[string]recordstore.Run{},
		stages:          map[string][]recordstore.Stage{},
		artifacts:       map[string][]recordstore.Artifact{},
		tests:           map[string][]recordstore.TestSuite{},
		jobHomes:        map[string]jobHomeAnswer{},
		intents:         map[string]recordstore.Intent{},
		windowStats:     map[string]recordstore.JobWindowStats{},
		jobDependencies: map[string]recordstore.JobDependencies{},
		locksByTenant:   map[string][]recordstore.FleetLock{},
		testCases:       map[string][]recordstore.TestCase{},
		retention:       map[string]recordstore.TenantRetentionPolicy{},
		caseHistory:     map[string][]recordstore.TestCaseOutcome{},
		downstream:      map[string][]recordstore.Run{},
	}
}

// ListDownstreamRuns pages the seeded runs of one upstream run. The cursor
// is the decimal index of the first item of the next page.
func (f *fakeRecordReader) ListDownstreamRuns(_ context.Context, q recordstore.DownstreamRunQuery) (recordstore.RunPage, error) {
	if f.schemaTooOld {
		return recordstore.RunPage{}, recordstore.ErrSchemaTooOld
	}
	start := 0
	if q.Cursor != "" {
		n, err := strconv.Atoi(q.Cursor)
		if err != nil {
			return recordstore.RunPage{}, fmt.Errorf("%w: %v", recordstore.ErrInvalidRunCursor, err)
		}
		start = n
	}
	all := f.downstream[q.UpstreamRunID]
	limit := q.Limit
	if limit <= 0 {
		limit = 50
	}
	start = min(start, len(all))
	end := min(start+limit, len(all))
	page := recordstore.RunPage{Runs: append([]recordstore.Run{}, all[start:end]...)}
	if end < len(all) {
		page.NextCursor = strconv.Itoa(end)
	}
	return page, nil
}

func (f *fakeRecordReader) tenantKey(cluster, tenant string) string { return cluster + "/" + tenant }

// addRun seeds one run under both runsByTenant (for ListRuns) and runs
// (for GetRun and its sub-resources).
func (f *fakeRecordReader) addRun(run recordstore.Run) {
	key := f.tenantKey(run.Cluster, run.Tenant)
	f.runsByTenant[key] = append(f.runsByTenant[key], run)
	f.runs[run.RunID] = run
}

func (f *fakeRecordReader) ListJobSummaries(_ context.Context, cluster, tenant string, _, _ time.Time) ([]recordstore.JobSummary, error) {
	if f.schemaTooOld {
		return nil, recordstore.ErrSchemaTooOld
	}
	return f.jobSummaries[f.tenantKey(cluster, tenant)], nil
}

func (f *fakeRecordReader) GetJobSummary(_ context.Context, cluster, tenant, jobPath string, _ time.Time) (recordstore.JobSummary, error) {
	if f.schemaTooOld {
		return recordstore.JobSummary{}, recordstore.ErrSchemaTooOld
	}
	for _, js := range f.jobSummaries[f.tenantKey(cluster, tenant)] {
		if js.JobPath == jobPath {
			return js, nil
		}
	}
	return recordstore.JobSummary{JobPath: jobPath}, nil
}

func (f *fakeRecordReader) JobParameterDefinitions(_ context.Context, cluster, tenant, jobPath string, notBefore time.Time) ([]recordstore.StoredRunInputParameter, error) {
	f.parameterFences = append(f.parameterFences, notBefore)
	if f.parameterErr != nil {
		return nil, f.parameterErr
	}
	return f.parameterDefinitions[f.tenantKey(cluster, tenant)+"/"+jobPath], nil
}

// fakeCursorDecode/fakeCursorEncode use the exact format
// handlers_pipelines.go's runResumeCursor produces, so a cursor this
// fake issues and a cursor the handler builds from a partially consumed
// batch both decode here the same way — matching the real reader's
// encodeRunCursor/decodeRunCursor contract.
func fakeCursorDecode(s string) (time.Time, string, bool) {
	if s == "" {
		return time.Time{}, "", false
	}
	b, err := base64.URLEncoding.DecodeString(s)
	if err != nil {
		return time.Time{}, "", false
	}
	parts := strings.SplitN(string(b), "|", 2)
	if len(parts) != 2 {
		return time.Time{}, "", false
	}
	ts, err := time.Parse(time.RFC3339Nano, parts[0])
	if err != nil {
		return time.Time{}, "", false
	}
	return ts, parts[1], true
}

func fakeCursorEncode(ts time.Time, runID string) string {
	raw := ts.UTC().Format(time.RFC3339Nano) + "|" + runID
	return base64.URLEncoding.EncodeToString([]byte(raw))
}

func (f *fakeRecordReader) ListRuns(_ context.Context, q recordstore.RunQuery) (recordstore.RunPage, error) {
	if f.schemaTooOld {
		return recordstore.RunPage{}, recordstore.ErrSchemaTooOld
	}
	all := append([]recordstore.Run(nil), f.runsByTenant[f.tenantKey(q.Cluster, q.Tenant)]...)
	var filtered []recordstore.Run
	for _, r := range all {
		if q.JobPath != "" && r.JobPath != q.JobPath {
			continue
		}
		if q.Branch != "" && (r.Branch == nil || *r.Branch != q.Branch) {
			continue
		}
		if q.Result != "" && (r.Result == nil || *r.Result != q.Result) {
			continue
		}
		if q.Actor != "" && (r.Actor == nil || *r.Actor != q.Actor) {
			continue
		}
		if q.Status != "" && r.Status != q.Status {
			continue
		}
		if q.BuildNumber > 0 && (r.BuildNumber == nil || *r.BuildNumber != q.BuildNumber) {
			continue
		}
		if q.Namespace != "" && r.Namespace != q.Namespace {
			continue
		}
		if q.Cell != "" && r.Cell != q.Cell {
			continue
		}
		if !q.Since.IsZero() && r.CreatedAt.Before(q.Since) {
			continue
		}
		filtered = append(filtered, r)
	}
	sort.Slice(filtered, func(i, j int) bool { return runAfter(filtered[i], filtered[j]) })

	start := 0
	if q.Cursor != "" {
		if ts, id, ok := fakeCursorDecode(q.Cursor); ok {
			start = len(filtered)
			for i, r := range filtered {
				if r.CreatedAt.Before(ts) || (r.CreatedAt.Equal(ts) && r.RunID < id) {
					start = i
					break
				}
			}
		}
	}
	limit := q.Limit
	if limit <= 0 {
		limit = 50
	}
	var page recordstore.RunPage
	end := start + limit
	if end >= len(filtered) {
		if start < len(filtered) {
			page.Runs = filtered[start:]
		}
	} else {
		page.Runs = filtered[start:end]
		last := filtered[end-1]
		page.NextCursor = fakeCursorEncode(last.CreatedAt, last.RunID)
	}
	return page, nil
}

func (f *fakeRecordReader) GetRun(_ context.Context, runID string) (recordstore.Run, []recordstore.Stage, error) {
	if f.schemaTooOld {
		return recordstore.Run{}, nil, recordstore.ErrSchemaTooOld
	}
	run, ok := f.runs[runID]
	if !ok {
		return recordstore.Run{}, nil, recordstore.ErrRunNotFound
	}
	return run, f.stages[runID], nil
}

func (f *fakeRecordReader) GetRunRow(ctx context.Context, runID string) (recordstore.Run, error) {
	run, _, err := f.GetRun(ctx, runID)
	return run, err
}

func (f *fakeRecordReader) ListRunAgentTasks(_ context.Context, runID string, createdAt time.Time) ([]recordstore.RunAgentTask, error) {
	f.agentTaskReads++
	if f.agentTasksErr != nil {
		return nil, f.agentTasksErr
	}
	if !createdAt.Equal(f.runs[runID].CreatedAt) {
		return nil, fmt.Errorf("the creation time of the run is %v, want %v", createdAt, f.runs[runID].CreatedAt)
	}
	return f.agentTasks[runID], nil
}

func (f *fakeRecordReader) ListArtifacts(_ context.Context, runID string) ([]recordstore.Artifact, error) {
	if f.schemaTooOld {
		return nil, recordstore.ErrSchemaTooOld
	}
	// The fake applies the real reader's filter: no internal key.
	var out []recordstore.Artifact
	for _, a := range f.artifacts[runID] {
		if !recordstore.IsInternalArtifactPath(a.Path) {
			out = append(out, a)
		}
	}
	return out, nil
}

func (f *fakeRecordReader) GetArtifact(_ context.Context, runID, path string) (recordstore.Artifact, bool, error) {
	if f.schemaTooOld {
		return recordstore.Artifact{}, false, recordstore.ErrSchemaTooOld
	}
	for _, a := range f.artifacts[runID] {
		if a.Path == path {
			return a, true, nil
		}
	}
	return recordstore.Artifact{}, false, nil
}

func (f *fakeRecordReader) ListTests(_ context.Context, runID string) ([]recordstore.TestSuite, error) {
	if f.schemaTooOld {
		return nil, recordstore.ErrSchemaTooOld
	}
	return f.tests[runID], nil
}

// CurrentStages answers the top-level stage in progress for each run, read
// from the stages this fake holds. It applies the reader's own predicate:
// only a row that carries node_type "stage" and no parent competes, and
// the IN_PROGRESS stage with the latest startedAt then wins, with the
// latest createdAt breaking a tie. A run that holds no such stage carries
// no entry.
func (f *fakeRecordReader) CurrentStages(_ context.Context, runIDs []string) (map[string]string, error) {
	stages := map[string]string{}
	for _, runID := range runIDs {
		best := -1
		for i, s := range f.stages[runID] {
			if s.Status != "IN_PROGRESS" || s.NodeType != "stage" || s.ParentID != nil {
				continue
			}
			if best < 0 || laterStage(s, f.stages[runID][best]) {
				best = i
			}
		}
		if best >= 0 {
			stages[runID] = f.stages[runID][best].Name
		}
	}
	return stages, nil
}

// laterStage reports whether a is the newer of two stages in progress: a
// stage that has started beats one that has no startedAt yet, and the
// created time breaks a tie.
func laterStage(a, b recordstore.Stage) bool {
	if (a.StartedAt != nil) != (b.StartedAt != nil) {
		return a.StartedAt != nil
	}
	if a.StartedAt != nil && !a.StartedAt.Equal(*b.StartedAt) {
		return a.StartedAt.After(*b.StartedAt)
	}
	return a.CreatedAt.After(b.CreatedAt)
}

// setWindowStats seeds the JobWindowStats result for one cluster,
// tenant, and job path, for a test to assert the "Last 30 days" card.
func (f *fakeRecordReader) setWindowStats(cluster, tenant, jobPath string, stats recordstore.JobWindowStats) {
	f.windowStats[f.tenantKey(cluster, tenant)+"/"+jobPath] = stats
}

func (f *fakeRecordReader) JobWindowStats(_ context.Context, cluster, tenant, jobPath string, _ time.Time) (recordstore.JobWindowStats, error) {
	if f.windowStatsErr != nil {
		return recordstore.JobWindowStats{}, f.windowStatsErr
	}
	return f.windowStats[f.tenantKey(cluster, tenant)+"/"+jobPath], nil
}

// setPaymentsReleaseDependencies seeds the JobDependencies result of the core cluster's payments/release job,
// for a test to assert the Triggers card's
// dependency edges.
func (f *fakeRecordReader) setPaymentsReleaseDependencies(deps recordstore.JobDependencies) {
	f.jobDependencies[f.tenantKey("core", "payments")+"/payments/release"] = deps
}

func (f *fakeRecordReader) JobDependencies(_ context.Context, cluster, tenant, jobPath string) (recordstore.JobDependencies, error) {
	if f.schemaTooOld {
		return recordstore.JobDependencies{}, recordstore.ErrSchemaTooOld
	}
	deps, ok := f.jobDependencies[f.tenantKey(cluster, tenant)+"/"+jobPath]
	if !ok {
		return recordstore.JobDependencies{Upstream: []recordstore.DependencyEdge{}, Downstream: []recordstore.DependencyEdge{}}, nil
	}
	return deps, nil
}

func (f *fakeRecordReader) GetIntentByKey(_ context.Context, cluster, tenant, key string) (recordstore.Intent, bool, error) {
	if f.schemaTooOld {
		return recordstore.Intent{}, false, recordstore.ErrSchemaTooOld
	}
	it, ok := f.intents[f.tenantKey(cluster, tenant)+"/"+key]
	return it, ok, nil
}

// --- fakeBlobStore: a minimal, in-memory blob.Store ---

// fakeBlobStore models the two object layouts the bucket store keeps
// apart. objects holds native objects, which an artifact writer stores at
// the bare key and NewObjectReader opens. parts holds objects Replace
// wrote, which the bucket store keeps as part 0 under the key: only
// NewRangeReader reads them, and NewObjectReader answers
// ErrObjectNotFound for them.
type fakeBlobStore struct {
	blob.Store
	objects map[string][]byte
	parts   map[string][]byte
	err     error
}

func newFakeBlobStore() *fakeBlobStore {
	return &fakeBlobStore{objects: map[string][]byte{}, parts: map[string][]byte{}}
}

// sliceBytes cuts data to [offset, offset+length), where a negative
// length reads to the end.
func sliceBytes(data []byte, offset, length int64) []byte {
	total := int64(len(data))
	if offset > total {
		offset = total
	}
	end := total
	if length >= 0 && offset+length < end {
		end = offset + length
	}
	return data[offset:end]
}

func (f *fakeBlobStore) NewObjectReader(_ context.Context, key string, offset, length int64) (io.ReadCloser, int64, error) {
	if f.err != nil {
		return nil, 0, f.err
	}
	data, ok := f.objects[key]
	if !ok {
		return nil, 0, blob.ErrObjectNotFound
	}
	return io.NopCloser(bytes.NewReader(sliceBytes(data, offset, length))), int64(len(data)), nil
}

// Replace stores the object in the part layout, the way the bucket store
// writes a run-state object.
func (f *fakeBlobStore) Replace(_ context.Context, key string, r io.Reader, _ blob.ObjectOptions) error {
	if f.err != nil {
		return f.err
	}
	data, err := io.ReadAll(r)
	if err != nil {
		return err
	}
	f.parts[key] = data
	return nil
}

// NewRangeReader reads an object Replace wrote. A native object is not a
// part, so it answers ErrObjectNotFound here.
func (f *fakeBlobStore) NewRangeReader(_ context.Context, key string, offset, length int64) (io.ReadCloser, error) {
	if f.err != nil {
		return nil, f.err
	}
	data, ok := f.parts[key]
	if !ok {
		return nil, blob.ErrObjectNotFound
	}
	return io.NopCloser(bytes.NewReader(sliceBytes(data, offset, length))), nil
}

// --- shared authorization fixture ---

// pipelineGrantAuthorizer grants verbs on "pipelines" for every tenant
// string listed, with no job-path glob restriction. A tenant with no "/"
// parses as a Tenant tenant and is granted through a Tenants-scoped
// binding; a tenant of the form "<namespace>/<controller>" parses as a
// controller tenant and is granted through a Namespaces-scoped binding,
// because rbac.Resolver.effectiveControllerTenantGrants reads only
// Namespaces and a nil scope for a controller tenant — never Tenants.
func pipelineGrantAuthorizer(verbs []string, tenants ...string) *Authorizer {
	role := &v1alpha1.VarroaRole{
		ObjectMeta: metav1.ObjectMeta{Name: "pl"},
		Spec: v1alpha1.VarroaRoleSpec{
			APIRules: []v1alpha1.APIRule{{Resources: []string{"pipelines"}, Verbs: verbs}},
		},
	}
	var bindings []*v1alpha1.VarroaRoleBinding
	var tenantScope v1alpha1.VarroaRoleBindingScope
	var namespaces []string
	for _, t := range tenants {
		if idx := strings.Index(t, "/"); idx >= 0 {
			namespaces = append(namespaces, t[:idx])
			continue
		}
		tenantScope.Tenants = append(tenantScope.Tenants, v1alpha1.TenantScope{Name: t})
	}
	if len(tenantScope.Tenants) > 0 {
		bindings = append(bindings, &v1alpha1.VarroaRoleBinding{
			ObjectMeta: metav1.ObjectMeta{Name: "tenant-binding"},
			Spec: v1alpha1.VarroaRoleBindingSpec{
				Subjects: []v1alpha1.SubjectRef{{Kind: "User", Name: "u"}},
				RoleRef:  "pl",
				Scope:    &tenantScope,
			},
		})
	}
	if len(namespaces) > 0 {
		bindings = append(bindings, &v1alpha1.VarroaRoleBinding{
			ObjectMeta: metav1.ObjectMeta{Name: "ns-binding"},
			Spec: v1alpha1.VarroaRoleBindingSpec{
				Subjects: []v1alpha1.SubjectRef{{Kind: "User", Name: "u"}},
				RoleRef:  "pl",
				Scope:    &v1alpha1.VarroaRoleBindingScope{Namespaces: namespaces},
			},
		})
	}
	return NewAuthorizer(testResolver([]*v1alpha1.VarroaRole{role}, bindings), false)
}

// pipelinesTestServer assembles a *Server wired for the pipelines read
// paths: a fakeResourceClient-backed crdstore.Backend and Brood, a
// TenantResolver built from them, and the caller's record store, blob
// store, and authorizer.
func pipelinesTestServer(client *fakeResourceClient, authorizer *Authorizer, reader recordstore.Reader, blobStore blob.Store) *Server {
	store := storeFromFake(client)
	brood := newFakeBrood(client)
	deps := &Dependencies{
		Store:             store,
		Client:            client,
		Brood:             brood,
		Authorizer:        authorizer,
		RecordStore:       reader,
		BlobStore:         blobStore,
		TenantResolver:    NewTenantTenantResolver(store, brood, authorizer),
		Logger:            slog.Default(),
		OperatorNamespace: "test-ns",
	}
	return NewServer(deps)
}

func (f *fakeRecordReader) GetRunWait(_ context.Context, runID string) (recordstore.RunWait, bool, error) {
	w, ok := f.runWaits[runID]
	return w, ok, nil
}

func (f *fakeRecordReader) ListJobRunWaits(_ context.Context, _, _, jobPath string) ([]recordstore.RunWait, error) {
	return f.jobWaits[jobPath], nil
}

// JobInventory answers the fake tenant's job inventory. The fake embeds a
// nil Reader, so every list and detail test needs this method.
func (f *fakeRecordReader) JobInventory(_ context.Context, cluster, tenant string) (recordstore.JobInventory, error) {
	if f.jobInventoryErr != nil {
		return recordstore.JobInventory{}, f.jobInventoryErr
	}
	return f.jobInventory[f.tenantKey(cluster, tenant)], nil
}

// RunQuality answers the quality rows seeded for one run, or an error when
// qualityErr is set.
func (f *fakeRecordReader) RunQuality(_ context.Context, runID string) (recordstore.RunQuality, error) {
	if f.qualityErr != nil {
		return recordstore.RunQuality{}, f.qualityErr
	}
	return f.quality[runID], nil
}

// JobQualityTrend records the run ids it is asked for and merges the
// seeded rows of each one.
func (f *fakeRecordReader) JobQualityTrend(_ context.Context, _, _, _ string, runIDs []string) (recordstore.RunQuality, error) {
	f.trendCalls = append(f.trendCalls, append([]string(nil), runIDs...))
	if f.qualityErr != nil {
		return recordstore.RunQuality{}, f.qualityErr
	}
	var out recordstore.RunQuality
	for _, id := range runIDs {
		q := f.quality[id]
		out.Coverage = append(out.Coverage, q.Coverage...)
		out.Warnings = append(out.Warnings, q.Warnings...)
	}
	return out, nil
}

// ListAllTenantPlacements answers the fake's placement rows.
func (f *fakeRecordReader) ListAllTenantPlacements(context.Context) ([]recordstore.TenantPlacement, error) {
	if f.placementsErr != nil {
		return nil, f.placementsErr
	}
	return f.placements, nil
}

// ListRunsAcross records the query and answers the next seeded page.
func (f *fakeRecordReader) ListRunsAcross(_ context.Context, q recordstore.RunsAcrossQuery) (recordstore.RunPage, error) {
	f.acrossQueries = append(f.acrossQueries, q)
	if f.acrossErr != nil {
		return recordstore.RunPage{}, f.acrossErr
	}
	if len(f.acrossPages) == 0 {
		return recordstore.RunPage{}, nil
	}
	page := f.acrossPages[0]
	f.acrossPages = f.acrossPages[1:]
	return page, nil
}

// RunsOverview records the query and answers the fake's overview counts.
func (f *fakeRecordReader) RunsOverview(_ context.Context, q recordstore.RunsOverviewQuery) (recordstore.RunsOverview, error) {
	f.overviewQueries = append(f.overviewQueries, q)
	if f.overviewErr != nil {
		return recordstore.RunsOverview{}, f.overviewErr
	}
	out := recordstore.RunsOverview{WindowStart: q.Now.Add(-24 * time.Hour), Totals: f.overviewTotals, Hourly: f.hourly}
	for _, scope := range q.Scopes {
		so := f.overviewScopes[f.tenantKey(scope.Cluster, scope.Tenant)]
		so.Cluster, so.Tenant = scope.Cluster, scope.Tenant
		out.Scopes = append(out.Scopes, so)
	}
	return out, nil
}

// FailingJobs answers the seeded failing jobs and records the query.
func (f *fakeRecordReader) FailingJobs(_ context.Context, q recordstore.FailingJobsQuery) (recordstore.FailingJobsPage, error) {
	f.failingQueries = append(f.failingQueries, q)
	if f.failingErr != nil {
		return recordstore.FailingJobsPage{}, f.failingErr
	}
	return recordstore.FailingJobsPage{Jobs: f.failingJobs, More: f.failingMore}, nil
}

// NextCronRun answers the seeded next cron run.
func (f *fakeRecordReader) NextCronRun(context.Context, []recordstore.RunScope, time.Time) (recordstore.ScheduledRun, bool, error) {
	if f.nextCronErr != nil {
		return recordstore.ScheduledRun{}, false, f.nextCronErr
	}
	return f.nextCron, f.nextCronOK, nil
}

// RunGroups answers the seeded groups and records the query.
func (f *fakeRecordReader) RunGroups(_ context.Context, q recordstore.RunGroupsQuery) (recordstore.RunGroupsPage, error) {
	f.groupsQueries = append(f.groupsQueries, q)
	if f.groupsErr != nil {
		return recordstore.RunGroupsPage{}, f.groupsErr
	}
	return f.groupsPage, nil
}
