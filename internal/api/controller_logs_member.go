package api

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"sort"
	"time"

	corev1 "k8s.io/api/core/v1"

	"github.com/varroaci/varroa-jenkins/internal/api/logbuffer"
	"github.com/varroaci/varroa-jenkins/internal/bus"
	"github.com/varroaci/varroa-jenkins/internal/overlay"
)

// memberLogLines asks the operator of cluster for one bounded read of one
// container log. Each line keeps its kubelet time prefix.
func (s *Server) memberLogLines(ctx context.Context, cluster string, req bus.ControllersLogsRequest) ([]string, error) {
	resp, err := s.deps.Brood.ControllerLog(ctx, cluster, req)
	if err != nil {
		return nil, err
	}
	lines := []string{}
	err = podLogLines(bytes.NewReader(resp.Log), func(line string) bool {
		lines = append(lines, line)
		return true
	})
	return lines, err
}

// fetchMemberLogsOneShot reads the jenkins and mite logs of a member
// controller once. A request that no operator answers fails the read. When
// the operator answers not_found for every container, the read fails with that
// answer. Any other failure of one container is logged and skipped, as
// fetchPodLogsOneShot does.
func (s *Server) fetchMemberLogsOneShot(ctx context.Context, cluster, namespace, name string, tail int64) ([]logbuffer.LogEntry, error) {
	var (
		entries  []logbuffer.LogEntry
		answered int
		notFound error
		lastErr  error
	)
	for _, container := range []string{overlay.JenkinsContainerName, overlay.MiteContainerName} {
		lines, err := s.memberLogLines(ctx, cluster, bus.ControllersLogsRequest{Namespace: namespace, Name: name, Container: container, Tail: tail})
		if err != nil {
			var unreachable *ErrClusterUnreachable
			var refused *BroodError
			switch {
			case errors.As(err, &unreachable):
				return nil, err
			case errors.As(err, &refused) && refused.Code == bus.CodeNotFound:
				notFound = err
				continue
			}
			if lastErr == nil {
				lastErr = err
			}
			s.deps.Logger.Warn("member log read failed", "cluster", cluster, "namespace", namespace, "controller", name, "container", container, "error", err)
			continue
		}
		answered++
		for _, line := range lines {
			entry, _ := podLogEntry(container, line)
			entries = append(entries, entry)
		}
	}
	if answered == 0 {
		if notFound != nil {
			return nil, notFound
		}
		if lastErr != nil {
			return nil, lastErr
		}
	}
	if entries == nil {
		return []logbuffer.LogEntry{}, nil
	}
	sort.SliceStable(entries, func(i, j int) bool { return entries[i].Timestamp.Before(entries[j].Timestamp) })
	return entries, nil
}

// fetchMemberPreviousJenkinsLog reads the previous jenkins container of a
// member controller. No previous instance gives an empty list.
func (s *Server) fetchMemberPreviousJenkinsLog(ctx context.Context, cluster, namespace, name string, tail int64) ([]logbuffer.LogEntry, error) {
	lines, err := s.memberLogLines(ctx, cluster, bus.ControllersLogsRequest{Namespace: namespace, Name: name, Container: overlay.JenkinsContainerName, Tail: tail, Previous: true})
	if err != nil {
		return nil, err
	}
	entries := make([]logbuffer.LogEntry, 0, len(lines))
	for _, line := range lines {
		entry, _ := podLogEntry(overlay.JenkinsContainerName, line)
		entries = append(entries, entry)
	}
	return entries, nil
}

// logStatus is the payload of a status frame (SSE event "status"). It reports a
// change of the read state of one container of a member follow stream. State
// is "error" while the operator of the member does not answer, with Message
// the text of the failure, and "ok" once a read succeeds again.
type logStatus struct {
	Container string `json:"container"`
	State     string `json:"state"`
	Message   string `json:"message,omitempty"`
}

// followMemberContainerLogs polls one container log of a member controller and
// sends each new line to out until ctx ends. The first read takes firstTail
// lines. A later read starts at the newest sent line, at most 500 lines and
// ControllerLogReplyBytes, so a burst larger than that between two reads loses
// its older lines.
//
// A failed read sends one "error" status frame and logs one Warn line. The
// reads go on every podLogRetryDelay, and nothing else is sent until the state
// changes. A read that succeeds after a failure sends one "ok" status frame.
func (s *Server) followMemberContainerLogs(ctx context.Context, cluster, namespace, name, container string, firstTail int64, out chan<- logbuffer.LogEntry, status chan<- logStatus) {
	var cur logCursor
	failing := false
	for ctx.Err() == nil {
		filter := resumeFilter{from: cur}
		req := bus.ControllersLogsRequest{Namespace: namespace, Name: name, Container: container, Tail: firstTail}
		if !cur.last.IsZero() {
			req.Tail = podLogOneShotTail
			req.SinceTime = cur.last.UTC().Format(time.RFC3339Nano)
		}
		lines, err := s.memberLogLines(ctx, cluster, req)
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			if !failing {
				failing = true
				s.deps.Logger.Warn("member log read failed", "cluster", cluster, "namespace", namespace,
					"controller", name, "container", container, "error", err)
				if !sendLogStatus(ctx, status, logStatus{Container: container, State: "error", Message: err.Error()}) {
					return
				}
			}
		} else if failing {
			failing = false
			s.deps.Logger.Info("member log read recovered", "cluster", cluster, "namespace", namespace,
				"controller", name, "container", container)
			if !sendLogStatus(ctx, status, logStatus{Container: container, State: "ok"}) {
				return
			}
		}
		for _, line := range lines {
			entry, stamped := podLogEntry(container, line)
			if stamped && filter.drop(entry.Timestamp) {
				continue
			}
			select {
			case out <- entry:
			case <-ctx.Done():
				return
			}
			if stamped {
				cur.sent(entry.Timestamp)
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(s.podLogRetryDelay()):
		}
	}
}

// sendLogStatus sends st to status. It reports false when ctx ends first.
func sendLogStatus(ctx context.Context, status chan<- logStatus, st logStatus) bool {
	select {
	case status <- st:
		return true
	case <-ctx.Done():
		return false
	}
}

// ControllerJenkinsLog reads the last tail lines of the jenkins container of a
// controller on cluster. The local cluster reads with the BFF client. A member
// goes through the operator of that member. MCP get_controller_logs calls it.
// It logs nothing on success, because an MCP server can run without a logger.
func (s *Server) ControllerJenkinsLog(ctx context.Context, cluster, namespace, name string, tail int64) ([]logbuffer.LogEntry, error) {
	if cluster != s.deps.Brood.LocalCluster() {
		lines, err := s.memberLogLines(ctx, cluster, bus.ControllersLogsRequest{Namespace: namespace, Name: name, Container: overlay.JenkinsContainerName, Tail: tail})
		if err != nil {
			return nil, err
		}
		entries := make([]logbuffer.LogEntry, 0, len(lines))
		for _, line := range lines {
			entry, _ := podLogEntry(overlay.JenkinsContainerName, line)
			entries = append(entries, entry)
		}
		return entries, nil
	}
	if s.deps.Client == nil {
		return nil, errors.New("kubernetes client not configured")
	}
	podName, err := s.controllerPodName(ctx, namespace, name)
	if err != nil {
		return nil, fmt.Errorf("controller not found: %w", err)
	}
	rc, err := s.deps.Client.StreamPodLogs(ctx, namespace, podName, corev1.PodLogOptions{
		Container:  overlay.JenkinsContainerName,
		TailLines:  &tail,
		Timestamps: true,
	})
	if err != nil {
		return nil, fmt.Errorf("failed to stream logs: %w", err)
	}
	entries := []logbuffer.LogEntry{}
	if rc == nil {
		return entries, nil
	}
	readErr := podLogLines(rc, func(line string) bool {
		entry, _ := podLogEntry(overlay.JenkinsContainerName, line)
		entries = append(entries, entry)
		return true
	})
	_ = rc.Close()
	if readErr != nil {
		return nil, fmt.Errorf("error reading logs: %w", readErr)
	}
	return entries, nil
}

// ControllerPreviousJenkinsLog reads the last tail lines of the previous
// instance of the jenkins container of a controller on cluster. It has the
// routing of ControllerJenkinsLog. MCP get_controller_logs calls it when
// previous is set.
func (s *Server) ControllerPreviousJenkinsLog(ctx context.Context, cluster, namespace, name string, tail int64) ([]logbuffer.LogEntry, error) {
	if cluster != s.deps.Brood.LocalCluster() {
		return s.fetchMemberPreviousJenkinsLog(ctx, cluster, namespace, name, tail)
	}
	if s.deps.Client == nil {
		return nil, errors.New("kubernetes client not configured")
	}
	return s.fetchPreviousJenkinsLog(ctx, namespace, name, tail)
}
