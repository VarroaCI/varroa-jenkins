package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log/slog"
	"path"
	"slices"
	"sort"
	"time"

	mitev1 "github.com/varroaci/varroa-jenkins/internal/mite/proto/mitev1"
)

// jobBranchesPath is the plugin route the mite polls for the multibranch
// inventory.
const jobBranchesPath = "/varroa-activity/branches"

// jobBranchHeadRow is one head of a multibranch project in the plugin's
// branch-inventory response.
type jobBranchHeadRow struct {
	Name          string                     `json:"name"`
	JobPath       string                     `json:"jobPath"`
	Kind          string                     `json:"kind"`
	Orphaned      bool                       `json:"orphaned"`
	Revision      string                     `json:"revision"`
	ChangeRequest *jobBranchChangeRequestRow `json:"changeRequest,omitempty"`
	// Primary is true for the default branch of the repository.
	Primary bool `json:"primary"`
}

// jobBranchChangeRequestRow is the change request of a head.
type jobBranchChangeRequestRow struct {
	ID           string `json:"id"`
	Title        string `json:"title"`
	SourceBranch string `json:"sourceBranch"`
	TargetBranch string `json:"targetBranch"`
	URL          string `json:"url"`
}

// branchScanFastWindow is how long the poller uses its minimum interval
// after a scan is accepted. A scan result reaches the export within one
// minimum interval inside this window.
const branchScanFastWindow = 15 * time.Minute

// jobBranchScanRow is the last scan of a multibranch project in the
// plugin's branch-inventory response. The plugin sends lastScan as null
// until a scan is requested.
type jobBranchScanRow struct {
	ScanID           string             `json:"scanId"`
	State            string             `json:"state"`
	Actor            string             `json:"actor"`
	RequestedAt      string             `json:"requestedAt"`
	EndedAt          string             `json:"endedAt"`
	Result           string             `json:"result"`
	NewHeadRefs      []jobBranchHeadRef `json:"newHeadRefs"`
	ChangedHeadRefs  []jobBranchHeadRef `json:"changedHeadRefs"`
	OrphanedHeadRefs []jobBranchHeadRef `json:"orphanedHeadRefs"`
	Message          string             `json:"message"`
}

// jobBranchHeadRef names one head of a scan and the job that holds it.
type jobBranchHeadRef struct {
	Name    string `json:"name"`
	JobPath string `json:"jobPath"`
}

// scanHeadsProto converts the heads of one scan list.
func scanHeadsProto(refs []jobBranchHeadRef) []*mitev1.BranchScanHead {
	out := make([]*mitev1.BranchScanHead, 0, len(refs))
	for _, ref := range refs {
		out = append(out, &mitev1.BranchScanHead{Name: ref.Name, JobPath: ref.JobPath})
	}
	return out
}

// jobBranchProjectRow is one multibranch project of the plugin's
// branch-inventory response.
type jobBranchProjectRow struct {
	JobPath        string             `json:"jobPath"`
	IndexedAt      string             `json:"indexedAt"`
	IndexResult    string             `json:"indexResult"`
	Heads          []jobBranchHeadRow `json:"heads"`
	HeadsTruncated bool               `json:"headsTruncated"`
	LastScan       *jobBranchScanRow  `json:"lastScan"`
	SourceURL      string             `json:"sourceUrl"`
}

// wakeSchedulePoller wakes the schedule poller at once. A wake that finds
// the channel full changes nothing, because one pending wake already polls.
func (a *Agent) wakeSchedulePoller() {
	select {
	case a.jobSchedulePollNow <- struct{}{}:
	default:
	}
}

// openBranchScanWindow starts the fast-poll window after a scan is
// accepted and wakes the poller, so the first poll of the window runs now.
func (a *Agent) openBranchScanWindow(now time.Time) {
	a.jobScheduleMu.Lock()
	a.branchScanFastUntil = now.Add(branchScanFastWindow)
	a.jobScheduleMu.Unlock()
	a.wakeSchedulePoller()
}

// branchScanFast reports whether now falls inside the fast-poll window.
func (a *Agent) branchScanFast(now time.Time) bool {
	a.jobScheduleMu.Lock()
	defer a.jobScheduleMu.Unlock()
	return now.Before(a.branchScanFastUntil)
}

// noteStartedJob brings the next poll forward when a build of jobPath starts
// and the last polled set lacks a live head for that job: a new branch, a new
// change request, or a reopened one. The tenant door finds a job only through
// the inventory. The poll waits until the minimum interval after the last poll
// ends, so any number of new heads causes one poll in each interval.
func (a *Agent) noteStartedJob(jobPath string, now time.Time) {
	minInterval := a.jobScheduleMinInterval
	if minInterval <= 0 {
		minInterval = jobScheduleMinPollInterval
	}

	a.jobScheduleMu.Lock()
	defer a.jobScheduleMu.Unlock()
	if a.jobBranchWakePending || !lacksLiveHead(a.jobBranchSet, jobPath) {
		return
	}
	a.jobBranchWakePending = true
	time.AfterFunc(a.jobBranchPolledAt.Add(minInterval).Sub(now), a.wakeSchedulePoller)
}

// lacksLiveHead reports whether set misses a live head for the job jobPath of
// a multibranch project. A job outside a multibranch project answers false. A
// project that set does not hold counts when set holds the organization folder
// above it. A truncated list proves no absence, so it answers false.
func lacksLiveHead(set *mitev1.JobBranchSet, jobPath string) bool {
	if set == nil {
		return false
	}
	project := path.Dir(jobPath)
	folder := path.Dir(project)
	newProject := false
	for _, p := range set.Items {
		switch p.JobPath {
		case project:
			return !p.HeadsTruncated && !slices.ContainsFunc(p.Heads, func(h *mitev1.JobBranchHead) bool {
				return h.JobPath == jobPath && !h.Orphaned
			})
		case folder:
			newProject = !p.HeadsTruncated && !set.Truncated
		}
	}
	return newProject
}

// lastScanProto converts the plugin's last scan. A nil row answers nil,
// which the set carries as an absent scan.
func lastScanProto(row *jobBranchScanRow) *mitev1.BranchScanResult {
	if row == nil {
		return nil
	}
	return &mitev1.BranchScanResult{
		ScanId:           row.ScanID,
		State:            row.State,
		Actor:            row.Actor,
		RequestedAt:      row.RequestedAt,
		EndedAt:          row.EndedAt,
		Result:           row.Result,
		NewHeadRefs:      scanHeadsProto(row.NewHeadRefs),
		ChangedHeadRefs:  scanHeadsProto(row.ChangedHeadRefs),
		OrphanedHeadRefs: scanHeadsProto(row.OrphanedHeadRefs),
		Message:          row.Message,
	}
}

// jobBranchResponse is the JSON envelope the branches endpoint returns.
type jobBranchResponse struct {
	Projects  []jobBranchProjectRow `json:"projects"`
	Total     int                   `json:"total"`
	Truncated bool                  `json:"truncated"`
}

// pollJobBranchesOnce performs one branch-inventory poll and replaces the
// cached set on success. A failed poll logs and keeps the last set. It
// never fails the schedule poll that calls it.
func (a *Agent) pollJobBranchesOnce(ctx context.Context, logger *slog.Logger) {
	// This poll serves a pending wake. The flag clears before the request, so
	// a build that starts during the request can ask for the next poll.
	a.jobScheduleMu.Lock()
	a.jobBranchPolledAt = time.Now()
	a.jobBranchWakePending = false
	a.jobScheduleMu.Unlock()

	set, err := a.pollJobBranches(ctx)
	if err != nil {
		logger.Warn("job-branch poll failed, keeping last known set", "error", err)
		return
	}
	a.jobScheduleMu.Lock()
	a.jobBranchSet = set
	a.jobScheduleMu.Unlock()
}

// pollJobBranches performs one GET /varroa-activity/branches request and
// converts the response into a JobBranchSet.
func (a *Agent) pollJobBranches(ctx context.Context) (*mitev1.JobBranchSet, error) {
	client := a.getJenkinsClient()

	// The time is read before the request. A run created before it names a
	// job that the plugin walk saw, so the time is a safe lower bound.
	takenAt := time.Now()
	httpResp, err := client.DoGet(ctx, jobBranchesPath)
	if err != nil {
		return nil, fmt.Errorf("do get: %w", err)
	}
	defer func() { _ = httpResp.Body.Close() }()

	if httpResp.StatusCode != 200 {
		return nil, fmt.Errorf("unexpected status %d", httpResp.StatusCode)
	}

	var resp jobBranchResponse
	if err := json.NewDecoder(httpResp.Body).Decode(&resp); err != nil {
		return nil, fmt.Errorf("decode response: %w", err)
	}

	projects := normalizeJobBranchProjects(resp.Projects)
	items := make([]*mitev1.JobBranchProject, 0, len(projects))
	for _, p := range projects {
		heads := make([]*mitev1.JobBranchHead, 0, len(p.Heads))
		for _, h := range p.Heads {
			head := &mitev1.JobBranchHead{
				Name:     h.Name,
				JobPath:  h.JobPath,
				Kind:     h.Kind,
				Orphaned: h.Orphaned,
				Revision: h.Revision,
				Primary:  h.Primary,
			}
			if h.ChangeRequest != nil {
				head.ChangeRequest = &mitev1.ChangeRequestInfo{
					Id:           h.ChangeRequest.ID,
					Title:        h.ChangeRequest.Title,
					SourceBranch: h.ChangeRequest.SourceBranch,
					TargetBranch: h.ChangeRequest.TargetBranch,
					URL:          h.ChangeRequest.URL,
				}
			}
			heads = append(heads, head)
		}
		items = append(items, &mitev1.JobBranchProject{
			JobPath:        p.JobPath,
			IndexedAt:      p.IndexedAt,
			IndexResult:    p.IndexResult,
			Heads:          heads,
			HeadsTruncated: p.HeadsTruncated,
			LastScan:       lastScanProto(p.LastScan),
			SourceUrl:      p.SourceURL,
		})
	}

	return &mitev1.JobBranchSet{
		Hash:          computeJobBranchHash(projects),
		Items:         items,
		Truncated:     resp.Truncated,
		Total:         resp.Total,
		TakenAtMillis: takenAt.UnixMilli(),
	}, nil
}

// normalizeJobBranchProjects returns a copy of the projects sorted by job
// path, with each project's heads sorted by job path then name. The hash
// and the set use this order, so a plugin that lists items in another
// order sends the same set.
func normalizeJobBranchProjects(in []jobBranchProjectRow) []jobBranchProjectRow {
	out := make([]jobBranchProjectRow, len(in))
	copy(out, in)
	for i := range out {
		heads := make([]jobBranchHeadRow, len(out[i].Heads))
		copy(heads, out[i].Heads)
		sort.Slice(heads, func(a, b int) bool {
			if heads[a].JobPath != heads[b].JobPath {
				return heads[a].JobPath < heads[b].JobPath
			}
			return heads[a].Name < heads[b].Name
		})
		out[i].Heads = heads
	}
	sort.Slice(out, func(i, j int) bool { return out[i].JobPath < out[j].JobPath })
	return out
}

// computeJobBranchHash hashes the normalized projects. The hash covers the
// whole row, so a changed head, revision, or change request changes it.
func computeJobBranchHash(projects []jobBranchProjectRow) string {
	h := sha256.New()
	for _, p := range normalizeJobBranchProjects(projects) {
		// A project row holds only strings, bools, and slices of those, so
		// json.Marshal cannot fail on it.
		b, _ := json.Marshal(p)
		h.Write(b)
		h.Write([]byte{'\n'})
	}
	return hex.EncodeToString(h.Sum(nil))
}

// maybeAttachJobBranches fills snap.JobBranches when the export gate is
// open and one of three conditions holds: the cached set's hash differs
// from the hash of the last set the mite sent, the stream reconnected
// since the last send, or the resend interval has passed since the last
// send. The set never contributes to any state hash.
func (a *Agent) maybeAttachJobBranches(snap *mitev1.StateSnapshot) {
	if !a.scheduleExportOpen() {
		return
	}

	a.jobScheduleMu.Lock()
	defer a.jobScheduleMu.Unlock()

	set := a.jobBranchSet
	if set == nil {
		return
	}

	resendAfter := a.jobScheduleResendAfter
	if resendAfter <= 0 {
		resendAfter = jobScheduleResendInterval
	}

	now := time.Now()
	changed := set.Hash != a.jobBranchLastSentHash
	stale := now.Sub(a.jobBranchLastSendTime) >= resendAfter
	if !changed && !a.jobBranchForceSend && !stale {
		return
	}

	snap.JobBranches = set
	a.jobBranchLastSentHash = set.Hash
	a.jobBranchLastSendTime = now
	a.jobBranchForceSend = false
}
