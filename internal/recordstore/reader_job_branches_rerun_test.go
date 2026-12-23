package recordstore

import (
	"context"
	"slices"
	"testing"
	"time"
)

const rerunTestSHA = "0123456789abcdef0123456789abcdef01234567"

// applyRerunInventory stores one cell snapshot that holds a live change
// request, an orphaned change request, a branch head, and a second tenant
// that holds the same pull-request URL. One envelope carries the whole cell,
// because a later envelope replaces the cell's inventory.
func applyRerunInventory(t *testing.T, g *Ingester) {
	t.Helper()
	if _, err := g.Apply(context.Background(), newJobBranchesEnvelope(t, jsTestCell, time.Now().UTC(), JobBranchesPayload{
		Hash: "h1",
		Projects: []JobBranchProjectInput{
			{
				Tenant:              "acme",
				PlacementGeneration: 1,
				JobPath:             "acme/app",
				IndexedAt:           "2026-10-25T10:00:00Z",
				IndexResult:         "SUCCESS",
				Heads: []JobBranchHeadInput{
					{Name: "PR-7", JobPath: "acme/app/PR-7", Kind: "changeRequest",
						ChangeRequest: &ChangeRequestBranchInput{ID: "7", URL: "https://github.com/Acme/App/pull/7"}},
					{Name: "PR-8", JobPath: "acme/app/PR-8", Kind: "changeRequest", Orphaned: true,
						ChangeRequest: &ChangeRequestBranchInput{ID: "8", URL: "https://github.com/acme/app/pull/8"}},
					{Name: "main", JobPath: "acme/app/main", Kind: "branch", Revision: rerunTestSHA},
				},
			},
			{
				Tenant:              "beta",
				PlacementGeneration: 1,
				JobPath:             "beta/app",
				IndexedAt:           "2026-10-25T10:00:00Z",
				IndexResult:         "SUCCESS",
				Heads: []JobBranchHeadInput{
					{Name: "PR-7", JobPath: "beta/app/PR-7", Kind: "changeRequest",
						ChangeRequest: &ChangeRequestBranchInput{ID: "7", URL: "https://github.com/acme/app/pull/7"}},
				},
			},
		},
	})); err != nil {
		t.Fatalf("apply cell inventory: %v", err)
	}
}

func TestChangeRequestJobs_MatchesURLCaseInsensitiveAndSkipsOrphaned(t *testing.T) {
	t.Parallel()

	pool, _ := setupLedgerPool(t)
	g := NewIngester(pool, nil, nil)
	reader := NewReader(pool)
	ctx := context.Background()
	applyRerunInventory(t, g)

	got, err := reader.ChangeRequestJobs(ctx, jsTestCluster, "acme", "https://github.com/acme/app/pull/7")
	if err != nil {
		t.Fatalf("change request jobs: %v", err)
	}
	if !slices.Equal(got, []string{"acme/app/PR-7"}) {
		t.Fatalf("jobs = %v, want the live PR-7 head", got)
	}

	got, err = reader.ChangeRequestJobs(ctx, jsTestCluster, "acme", "https://github.com/acme/app/pull/8")
	if err != nil {
		t.Fatalf("orphaned change request jobs: %v", err)
	}
	if len(got) != 0 {
		t.Fatalf("jobs = %v, want none for an orphaned head", got)
	}
}

func TestChangeRequestJobs_OtherTenantNotMatched(t *testing.T) {
	t.Parallel()

	pool, _ := setupLedgerPool(t)
	g := NewIngester(pool, nil, nil)
	reader := NewReader(pool)
	ctx := context.Background()
	applyRerunInventory(t, g)

	got, err := reader.ChangeRequestJobs(ctx, jsTestCluster, "acme", "https://github.com/acme/app/pull/7")
	if err != nil {
		t.Fatalf("change request jobs: %v", err)
	}
	if slices.Contains(got, "beta/app/PR-7") {
		t.Fatalf("jobs = %v, the tenant beta head leaked into tenant acme", got)
	}
}

func TestRevisionJobs_MatchesBranchHeadOnly(t *testing.T) {
	t.Parallel()

	pool, _ := setupLedgerPool(t)
	g := NewIngester(pool, nil, nil)
	reader := NewReader(pool)
	ctx := context.Background()
	applyRerunInventory(t, g)

	got, err := reader.RevisionJobs(ctx, jsTestCluster, "acme", rerunTestSHA)
	if err != nil {
		t.Fatalf("revision jobs: %v", err)
	}
	if !slices.Equal(got, []string{"acme/app/main"}) {
		t.Fatalf("jobs = %v, want the branch head only", got)
	}
}

func TestRevisionJobs_RejectsNonHexRevision(t *testing.T) {
	t.Parallel()

	pool, _ := setupLedgerPool(t)
	reader := NewReader(pool)
	for _, revision := range []string{"", "main", "0123", rerunTestSHA + "0"} {
		if _, err := reader.RevisionJobs(context.Background(), jsTestCluster, "acme", revision); err == nil {
			t.Fatalf("revision %q: want an error", revision)
		}
	}
}

const rerunForkSHA = "89abcdef0123456789abcdef0123456789abcdef"

// changeRequestHead builds one live change-request head of the project acme/app
// that holds revision.
func changeRequestHead(name, id, revision string) JobBranchHeadInput {
	return JobBranchHeadInput{
		Name: name, JobPath: "acme/app/" + name, Kind: "changeRequest", Revision: revision,
		ChangeRequest: &ChangeRequestBranchInput{ID: id, URL: "https://github.com/acme/app/pull/" + id},
	}
}

func TestRevisionJobs_MatchesChangeRequestHeadThatNoBranchHolds(t *testing.T) {
	t.Parallel()

	pool, _ := setupLedgerPool(t)
	g := NewIngester(pool, nil, nil)
	reader := NewReader(pool)
	orphaned := changeRequestHead("PR-6", "6", rerunForkSHA)
	orphaned.Orphaned = true
	if _, err := g.Apply(context.Background(), newJobBranchesEnvelope(t, jsTestCell, time.Now().UTC(), JobBranchesPayload{
		Hash: "h1",
		Projects: []JobBranchProjectInput{
			{Tenant: "acme", PlacementGeneration: 1, JobPath: "acme/app", Heads: []JobBranchHeadInput{
				// One source can build a pull request twice: its head and its merge result.
				changeRequestHead("PR-7-merge", "7", rerunForkSHA),
				changeRequestHead("PR-7-head", "7", rerunForkSHA),
				changeRequestHead("PR-8", "8", rerunTestSHA),
				orphaned,
				{Name: "main", JobPath: "acme/app/main", Kind: "branch", Revision: rerunTestSHA},
				{Name: "gone", JobPath: "acme/app/gone", Kind: "branch", Orphaned: true, Revision: rerunForkSHA},
				{Name: "v1", JobPath: "acme/app/v1", Kind: "tag", Revision: rerunForkSHA},
			}},
			{Tenant: "beta", PlacementGeneration: 1, JobPath: "beta/app", Heads: []JobBranchHeadInput{
				{Name: "topic", JobPath: "beta/app/topic", Kind: "branch", Revision: rerunForkSHA},
			}},
		},
	})); err != nil {
		t.Fatalf("apply cell inventory: %v", err)
	}

	got, err := reader.RevisionJobs(context.Background(), jsTestCluster, "acme", rerunForkSHA)
	if err != nil {
		t.Fatalf("revision jobs: %v", err)
	}
	if want := []string{"acme/app/PR-7-head", "acme/app/PR-7-merge"}; !slices.Equal(got, want) {
		t.Fatalf("jobs = %v, want the live pull-request jobs %v", got, want)
	}
}

func TestRevisionJobs_BranchHeadExcludesChangeRequestHead(t *testing.T) {
	t.Parallel()

	pool, _ := setupLedgerPool(t)
	g := NewIngester(pool, nil, nil)
	reader := NewReader(pool)
	if _, err := g.Apply(context.Background(), newJobBranchesEnvelope(t, jsTestCell, time.Now().UTC(), JobBranchesPayload{
		Hash: "h1",
		Projects: []JobBranchProjectInput{
			{Tenant: "acme", PlacementGeneration: 1, JobPath: "acme/app", Heads: []JobBranchHeadInput{
				changeRequestHead("PR-7", "7", rerunTestSHA),
				{Name: "main", JobPath: "acme/app/main", Kind: "branch", Revision: rerunTestSHA},
				changeRequestHead("PR-9", "9", rerunForkSHA),
			}},
			// The branch of another project of the tenant counts too.
			{Tenant: "acme", PlacementGeneration: 1, JobPath: "acme/copy", Heads: []JobBranchHeadInput{
				{Name: "topic", JobPath: "acme/copy/topic", Kind: "branch", Revision: rerunForkSHA},
			}},
		},
	})); err != nil {
		t.Fatalf("apply cell inventory: %v", err)
	}

	for revision, want := range map[string]string{rerunTestSHA: "acme/app/main", rerunForkSHA: "acme/copy/topic"} {
		got, err := reader.RevisionJobs(context.Background(), jsTestCluster, "acme", revision)
		if err != nil {
			t.Fatalf("revision jobs: %v", err)
		}
		if !slices.Equal(got, []string{want}) {
			t.Fatalf("jobs of %s = %v, want the branch job %s only", revision, got, want)
		}
	}
}
