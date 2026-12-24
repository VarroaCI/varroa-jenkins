package recordstore

import (
	"encoding/json"
	"strings"
	"time"

	"github.com/google/uuid"
)

// Run is one row of varroa.runs, in the shape a reader returns it.
type Run struct {
	RunID                   string
	CreatedAt               time.Time
	Cluster                 string
	Namespace               string
	Cell                    string
	Tenant                  string
	JobPath                 string
	BuildNumber             *int64
	Branch                  *string
	SCMRevision             *string
	Status                  string
	Result                  *string
	QueuedAt                *time.Time
	StartedAt               *time.Time
	EndedAt                 *time.Time
	LastHeartbeatAt         *time.Time
	InterruptedSupersededAt *time.Time
	DurationMs              *int64
	Actor                   *string
	Cause                   json.RawMessage
	Params                  json.RawMessage
	Changes                 json.RawMessage
	Source                  json.RawMessage
	Inputs                  json.RawMessage
	Summary                 *string
	// TestReportKey is the blob key of the archived test report. It is
	// nil when no report reached the store, or when the controller stores
	// its artifacts locally.
	TestReportKey *string
	TestsTotal    *int32
	TestsFailed   *int32
	TestsSkipped  *int32
	Payload       json.RawMessage
	// ReplayOf names the run a replayed build copied its script from. It
	// is nil for a build that is not a replay.
	ReplayOf *uuid.UUID
	// RestartOf names the run a restarted build reran from, and
	// RestartStage names the stage the restart began at. Both are nil for a
	// build that is not a restart.
	RestartOf    *uuid.UUID
	RestartStage *string
	// UpstreamRunID, UpstreamTenant, UpstreamJob, and UpstreamNumber name
	// the run that started this run, when another run did. UpstreamJob is
	// the tenant-qualified job path. UpstreamRunID is nil when no upstream
	// run matched, and the tenant and job keep their values.
	UpstreamRunID  *uuid.UUID
	UpstreamTenant *string
	UpstreamJob    *string
	UpstreamNumber *int64
	// DismissedBy and DismissedAt name the person who dismissed this failed
	// run from the Needs attention list, and when. Both are nil for a run
	// that no person dismissed.
	DismissedBy *string
	DismissedAt *time.Time
	// CancelledBy names the actor of the Varroa cancel that stopped this
	// run. It is nil for a run that no Varroa cancel stopped.
	CancelledBy *string
}

// DownstreamRunQuery pages the runs that one upstream run started. Limit
// is capped by the reader. Cursor is the keyset cursor of an earlier page.
type DownstreamRunQuery struct {
	UpstreamRunID string
	Limit         int
	Cursor        string
}

// RunLinkRow is one run as a dependency edge's last-run link shows it.
// Status and Result are empty when the caller needs only the identity.
type RunLinkRow struct {
	RunID       string
	Tenant      string
	JobPath     string
	BuildNumber *int64
	Status      string
	Result      string
}

// Stage is one row of varroa.run_stages.
type Stage struct {
	RunID      string
	StageID    string
	CreatedAt  time.Time
	ParentID   *string
	Name       string
	NodeType   string
	Status     string
	StartedAt  *time.Time
	EndedAt    *time.Time
	DurationMs *int64
	Error      *string
	Payload    json.RawMessage
}

// InternalArtifactPrefix is the path prefix of every file the plugin
// archives for its own use. An artifact list never shows such a file.
const InternalArtifactPrefix = ".varroa/"

// IsInternalArtifactPath reports whether path is an internal key: a file
// the plugin archives for its own use, not a user artifact.
func IsInternalArtifactPath(path string) bool {
	return strings.HasPrefix(path, InternalArtifactPrefix)
}

// Artifact is one row of varroa.run_artifacts.
type Artifact struct {
	RunID       string
	Path        string
	CreatedAt   time.Time
	SizeBytes   int64
	Digest      *string
	ContentType *string
	BlobKey     string
}

// TestSuite is one row of varroa.run_tests: one suite's counts for one
// run.
type TestSuite struct {
	RunID      string
	Suite      string
	CreatedAt  time.Time
	Total      int32
	Failed     int32
	Skipped    int32
	DurationMs *int64
}

// TestCase is one row of varroa.run_test_cases, in the shape the run's
// case read returns it.
type TestCase struct {
	Suite        string
	ClassName    string
	Name         string
	Status       string
	DurationMs   *int64
	ErrorDetails string
}

// TestCaseOutcome is one row of the case history read: one run's outcome
// for one class and test name. BuildNumber and Result come from the
// run's own runs row.
type TestCaseOutcome struct {
	RunID        string
	BuildNumber  *int64
	Suite        string
	Status       string
	DurationMs   *int64
	ErrorDetails string
	CreatedAt    time.Time
	Result       *string
}

// TestCaseHistoryQuery selects one test case of one job for the case
// history read. Limit caps the answered rows.
type TestCaseHistoryQuery struct {
	Cluster   string
	Tenant    string
	JobPath   string
	ClassName string
	Name      string
	Limit     int
	// Since, when not zero, keeps only the outcomes of runs created at or
	// after it. The BFF sets it to the run fence of the tenant.
	Since time.Time
}

// FleetLock is one row of varroa.fleet_locks, in the shape both lock
// reads return it. It carries no queue position: a position is a count
// over other tenants' rows of one lock name, and neither read path
// computes one.
type FleetLock struct {
	Name    string `json:"name"`
	RunID   string `json:"runId"`
	Cluster string `json:"cluster"`
	Tenant  string `json:"tenant"`
	JobPath string `json:"jobPath"`
	State   string `json:"state"`
	// FenceToken stays zero on a waiting row, because the promotion
	// stamps it.
	FenceToken int64 `json:"fenceToken,omitempty"`
	// WaitingSince carries no omitempty. The first insert sets the
	// column on every row, and nothing clears it.
	WaitingSince time.Time  `json:"waitingSince"`
	AcquiredAt   *time.Time `json:"acquiredAt,omitempty"`
	ExpiresAt    time.Time  `json:"expiresAt"`
}

// JobSchedule is one row of varroa.job_schedules, in the shape a reader
// returns it: the job path, the trigger type, the trigger specification,
// the time zone, the disabled state, the exported occurrences in order,
// and the observation time. It describes the complete job inventory of
// a reporting cell, including a job that has never run and carries no
// trigger.
type JobSchedule struct {
	JobPath       string
	TriggerType   string
	Spec          string
	Timezone      string
	Disabled      bool
	NextFireTimes []time.Time
	ObservedAt    time.Time
	// Namespace and Cell name the job's home cell. The backstop cron
	// scheduler skips a row whose Namespace and Cell are not the job's
	// resolved home, and addresses a tenant with no placement row to them.
	Namespace string
	Cell      string
	// PlacementGeneration is the row's own placement_generation. The
	// tenant purge deletes a row at or below its own generation, so the
	// value fences a delayed purge. The backstop does not read it.
	PlacementGeneration int64
	// UpstreamTenant, UpstreamJob, and UpstreamResult carry a
	// varroa-upstream row's subscription, design.md D9. Every other
	// row carries the three fields empty.
	UpstreamTenant string
	UpstreamJob    string
	UpstreamResult string
}

// Intent is the subset of a varroa.run_intents row GetIntentByKey
// returns. Tenant and JobPath name the job that holds the key. A cell names
// the key of its own claim, so a key alone proves neither.
type Intent struct {
	IntentKey string
	RunID     string
	Tenant    string
	JobPath   string
	State     string
	CreatedAt time.Time
}

// jobSummaryTrendSize bounds how many of a job's most recent runs
// JobSummary.LastRun and DurationTrendMs draw from.
const jobSummaryTrendSize = 10

// JobHealthWindow is how many of a job's most recent finished build
// runs JobSummary.RecentRuns holds. The API computes a job's health
// from exactly this window.
const JobHealthWindow = 10

// HealthRun is one finished history run of a job, as the health window
// and the job trend read it. A nil pointer field means the run did not
// record that value.
type HealthRun struct {
	RunID        string
	BuildNumber  *int64
	Result       string
	DurationMs   *int64
	TestsTotal   *int32
	TestsFailed  *int32
	TestsSkipped *int32
}

// JobSummary is one job's run-history summary, derived only from record
// data: no job definition, no trigger state, and no job that has never
// run. The pipelines API joins the catalog for those. Every field reads
// only history runs (historyRunSQL). LastRun is the newest history run
// regardless of status. DurationTrendMs holds the most
// recent runs' duration_ms, newest first, for at most
// jobSummaryTrendSize runs, skipping a run with no duration yet.
// RecentRuns holds the job's most recent JobHealthWindow finished
// history runs, newest first; a run with no result yet (QUEUED or
// RUNNING) is not finished and never appears here.
// MedianQueueWaitMs is nil when the tenant's job has no run in the
// window with both queued_at and started_at set. ListJobSummaries
// alone sets it; GetJobSummary leaves it nil, because the job detail
// page reads its own queue wait from JobWindowStats.
type JobSummary struct {
	JobPath           string
	LastRun           *Run
	DurationTrendMs   []int64
	RecentRuns        []HealthRun
	MedianQueueWaitMs *int64
}

// RunQuery is ListRuns' filter and paging input. Cluster and Tenant are
// required; every other field is optional. JobPath empty lists across
// every job in Tenant. Cause filters by run_intents.cause, the plain
// text classification a claim request carries, because runs.cause holds
// the free-form Jenkins Cause object instead.
type RunQuery struct {
	Cluster string
	Tenant  string
	JobPath string
	Branch  string
	Result  string
	Actor   string
	Cause   string
	Status  string
	// BuildNumber, when above zero, keeps only the run with that build number.
	BuildNumber int64
	// Namespace and Cell, when set, keep only the runs of one controller.
	Namespace string
	Cell      string
	// Since, when not zero, keeps only the runs created at or after it. The
	// BFF sets it to the run fence of the tenant.
	Since  time.Time
	Limit  int
	Cursor string
}

// RunPage is one page of ListRuns. NextCursor is empty on the last page.
type RunPage struct {
	Runs       []Run
	NextCursor string
}

// CellUsageCounts holds the four load counts of one tenant on one cell,
// or the same four summed over the cell. RunningNow carries no time
// bound: a build can run longer than the window, and a long build must
// stay visible. RunsLast24h and FailedLast24h count inside the fixed
// 24-hour window. A DUPLICATE run counts in RunsLast24h, because its build
// ran on the cell. It does not count in FailedLast24h, because the recorder
// cancelled that build. Jobs counts distinct job paths, never job_schedules
// rows. A run whose result is TRIGGER_FAILED counts in no value.
type CellUsageCounts struct {
	RunningNow    int64
	RunsLast24h   int64
	FailedLast24h int64
	Jobs          int64
}

// CellJobUsage is one job's share of a tenant's load on a cell. Jobs is
// one when job_schedules holds the path, and zero otherwise, so the sum
// of a row set reports the same four counts the tenant-wide aggregate
// reports for the same jobs. A caller that may read only part of a
// tenant's jobs therefore sums the rows it may read.
type CellJobUsage struct {
	JobPath string
	CellUsageCounts
}

// CellTenantUsage names one tenant on a cell and holds that tenant's
// four counts.
type CellTenantUsage struct {
	Tenant string
	// Role is that tenant's role on this cell: "slot <n>" for an active
	// member and "standby" for a standby. A standby runs no build, so
	// its running count is zero.
	Role string
	// AgentNamespace is the namespace of the tenant's build agents, as
	// the tenant's own cluster last announced it. It is empty until an
	// announcement names one.
	AgentNamespace string
	// PlacementGeneration is the generation of the tenant's placement
	// row.
	PlacementGeneration int64
	CellUsageCounts
}

// CellUsage is one cell's load, tenant by tenant. Tenants comes from
// varroa.tenant_placements, ordered by tenant name, so a response is
// stable. A tenant that left the cell does not appear. WindowStart is
// the start of the fixed 24-hour window the counts used.
type CellUsage struct {
	Cluster     string
	Namespace   string
	Cell        string
	WindowStart time.Time
	Tenants     []CellTenantUsage
	Totals      CellUsageCounts
}

// RunWait is the live concurrency wait of one queued run. Kind is "tenant"
// when a tenant limit holds the run, named by Limit, and "cell" when the
// tenant cap of its cell holds it. Running is the count the cap saw.
type RunWait struct {
	RunID   string
	Cluster string
	Tenant  string
	JobPath string
	Cell    string
	Kind    string
	Limit   string
	Max     int32
	Running int32
	Since   time.Time
}

// CoverageCounter is one covered and total count of a coverage report.
type CoverageCounter struct {
	Covered int32
	Total   int32
}

// RunCoverage is one coverage report of one run. A nil counter means the
// report did not send that counter. Metrics holds the named counters of
// the report, keyed by metric name. Base is the previous run's row of the
// same report, and it is set only by RunQuality.
type RunCoverage struct {
	RunID         string
	ReportID      string
	Name          string
	Line          *CoverageCounter
	Branch        *CoverageCounter
	ModifiedLines *CoverageCounter
	Metrics       map[string]CoverageCounter
	GateStatus    *string
	Base          *CoverageBase
	// MetricsDropped counts the metrics of this report that the store
	// does not hold. Set only by RunQuality.
	MetricsDropped int32
}

// CoverageBase is the newest earlier run of the same job that holds a row
// of the same coverage report. BuildNumber is nil when that run holds no
// runs row.
type CoverageBase struct {
	RunID       string
	BuildNumber *int64
	Line        *CoverageCounter
	Branch      *CoverageCounter
}

// RunWarnings is one warnings report of one run. NewTotal and FixedTotal
// are nil when the plugin found no reference build. Base is the previous
// run's row of the same report, and it is set only by RunQuality.
type RunWarnings struct {
	RunID      string
	ReportID   string
	Name       string
	Total      int32
	Error      int32
	High       int32
	Normal     int32
	Low        int32
	NewTotal   *int32
	FixedTotal *int32
	GateStatus *string
	Base       *WarningsBase
}

// WarningsBase is the newest earlier run of the same job that holds a row
// of the same warnings report. BuildNumber is nil when that run holds no
// runs row.
type WarningsBase struct {
	RunID       string
	BuildNumber *int64
	Total       int32
}

// RunQuality holds the quality rows of one run, or of a window of runs.
// Each list is ordered by report id.
type RunQuality struct {
	Coverage []RunCoverage
	Warnings []RunWarnings
	// CoverageDropped and WarningsDropped count the reports of each kind
	// that the store does not hold. Set only by RunQuality.
	CoverageDropped int32
	WarningsDropped int32
}
