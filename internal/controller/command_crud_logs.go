package controller

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/bus"
	"github.com/varroaci/varroa-jenkins/internal/crdstore"
	"github.com/varroaci/varroa-jenkins/internal/overlay"
)

// controllerLogReadTimeout bounds one controllers.logs read. The BFF waits
// broodLogsTimeout (10 s), so the reply must come first.
const controllerLogReadTimeout = 5 * time.Second

// HandleLogs handles operator.<cluster>.controllers.logs. It reads one bounded
// window of one container log of a Controller pod on this cluster. The request
// carries no caller: the bus ACL is the trust boundary, and the core BFF checks
// the caller before it sends. The read names only the jenkins or mite
// container of the pod of a Controller that this cluster holds.
func (c *CommandCRUD) HandleLogs(data []byte) []byte {
	var req bus.ControllersLogsRequest
	if err := json.Unmarshal(data, &req); err != nil {
		return c.crudReply(bus.ControllersLogsResponse{Error: "invalid request", Code: bus.CodeInvalid})
	}
	if msg := validateLogsRequest(req); msg != "" {
		return c.crudReply(bus.ControllersLogsResponse{Error: msg, Code: bus.CodeInvalid})
	}
	var since *metav1.Time
	if req.SinceTime != "" {
		t, _ := time.Parse(time.RFC3339Nano, req.SinceTime) // validated above
		since = &metav1.Time{Time: t}
	}
	ctx, cancel := context.WithTimeout(context.Background(), controllerLogReadTimeout)
	defer cancel()
	cr, err := crdstore.Get[v1alpha1.Controller](ctx, c.Store, req.Name, req.Namespace)
	if err != nil {
		if k8serrors.IsNotFound(err) {
			return c.crudReply(bus.ControllersLogsResponse{Error: "controller not found", Code: bus.CodeNotFound})
		}
		return c.crudReply(bus.ControllersLogsResponse{Error: err.Error(), Code: bus.CodeInternal})
	}
	tail := req.Tail
	limit := int64(bus.ControllerLogReadBytes)
	rc, err := c.Client.StreamPodLogs(ctx, req.Namespace, PodName(cr, 0), corev1.PodLogOptions{
		Container: req.Container, Previous: req.Previous, TailLines: &tail,
		SinceTime: since, Timestamps: true, LimitBytes: &limit,
	})
	if err != nil {
		// The BFF local read uses the same rule: no previous instance, and no
		// pod (a hibernated controller has none), is an empty log. The
		// controller itself was found above, so the answer carries no code.
		if req.Previous && strings.Contains(err.Error(), "previous terminated container") {
			return c.crudReply(bus.ControllersLogsResponse{})
		}
		if k8serrors.IsNotFound(err) {
			return c.crudReply(bus.ControllersLogsResponse{})
		}
		return c.crudReply(bus.ControllersLogsResponse{Error: "read log: " + err.Error(), Code: k8sErrToCode(err)})
	}
	if rc == nil {
		return c.crudReply(bus.ControllersLogsResponse{})
	}
	defer func() { _ = rc.Close() }()
	raw, err := io.ReadAll(io.LimitReader(rc, bus.ControllerLogReadBytes))
	if err != nil {
		return c.crudReply(bus.ControllersLogsResponse{Error: "read log: " + err.Error(), Code: bus.CodeInternal})
	}
	return c.crudReply(bus.ControllersLogsResponse{
		Log: newestLogLines(raw, bus.ControllerLogReplyBytes, len(raw) >= bus.ControllerLogReadBytes),
	})
}

// validateLogsRequest returns the refusal text of a bad request, or "".
func validateLogsRequest(req bus.ControllersLogsRequest) string {
	switch {
	case req.Namespace == "" || req.Name == "":
		return "namespace and name are required"
	case req.Container != overlay.JenkinsContainerName && req.Container != overlay.MiteContainerName:
		return "container must be jenkins or mite"
	case req.Tail < 1 || req.Tail > bus.ControllerLogMaxTail:
		return "tail must be an integer from 1 to 500"
	case req.Previous && req.Container != overlay.JenkinsContainerName:
		return "previous reads only the jenkins container"
	case req.Previous && req.SinceTime != "":
		return "previous takes no sinceTime"
	case req.SinceTime != "":
		if _, err := time.Parse(time.RFC3339Nano, req.SinceTime); err != nil {
			return "sinceTime must be an RFC 3339 time"
		}
	}
	return ""
}

// controllerLogClipMarker ends a line that newestLogLines clips. The marker
// holds a newline, so the BFF reads the clipped line as one whole line.
const controllerLogClipMarker = " [truncated]\n"

// newestLogLines keeps the newest whole lines of data that fit in limit bytes.
// full is true when the read stopped at its byte limit; the last line can then
// be cut, so it is dropped. When the window holds no line start, the newest
// line is longer than limit. That line keeps its start, which holds the kubelet
// timestamp, and its end is clipped and marked.
func newestLogLines(data []byte, limit int, full bool) []byte {
	if full {
		if i := bytes.LastIndexByte(data, '\n'); i >= 0 {
			data = data[:i+1]
		}
	}
	if len(data) <= limit {
		return data
	}
	window := data[len(data)-limit:]
	if i := bytes.IndexByte(window, '\n'); i >= 0 && i+1 < len(window) {
		return window[i+1:]
	}
	end := len(data)
	if data[end-1] == '\n' {
		end--
	}
	start := bytes.LastIndexByte(data[:end], '\n') + 1
	line := data[start:end]
	keep := max(limit-len(controllerLogClipMarker), 0)
	out := make([]byte, 0, limit)
	out = append(out, line[:min(keep, len(line))]...)
	return append(out, controllerLogClipMarker...)
}
