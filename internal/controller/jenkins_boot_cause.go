package controller

import (
	"context"
	"io"
	"regexp"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/overlay"
)

const (
	// bootCauseTailLines bounds the log lines read from the previous
	// container. A boot failure leaves its SEVERE record above the shutdown
	// trace, so the read must reach past the trace.
	bootCauseTailLines = 400
	// bootCauseLimitBytes bounds the bytes read from the previous container.
	bootCauseLimitBytes = 256 << 10
	// bootCauseMaxBytes bounds the cause text, ellipsis included.
	bootCauseMaxBytes = 512
	// bootCauseReadTimeout bounds one previous-container read. The read runs
	// on the reconcile path, so it must not hold a tick.
	bootCauseReadTimeout = 5 * time.Second
)

// bootCauseEntry caches the cause of one container restart. A read happens
// once per pod UID and restart count, so a later tick reads nothing.
type bootCauseEntry struct {
	podUID   types.UID
	restarts int32
	cause    string
}

// bootRecordHeader matches the first tab-separated field of a Jenkins log
// record: a timestamp, a sequence id, and nothing else.
var bootRecordHeader = regexp.MustCompile(`^\d{4}-\d{2}-\d{2} \d{2}:\d{2}:\d{2}\.\d{3}[+-]\d{4} \[id=\d+\]$`)

// bootRecord is one parsed Jenkins log record header.
type bootRecord struct {
	index  int // line index of the header
	level  string
	source string
	msg    string
}

// parseBootRecord returns the record a header line opens, if the line is one.
func parseBootRecord(line string) (bootRecord, bool) {
	parts := strings.Split(line, "\t")
	if len(parts) < 3 || !bootRecordHeader.MatchString(parts[0]) {
		return bootRecord{}, false
	}
	source, msg, _ := strings.Cut(strings.Join(parts[2:], "\t"), ": ")
	return bootRecord{level: parts[1], source: source, msg: msg}, true
}

// jenkinsBootCause returns the first failure line of the last boot, read from
// a previous-container Jenkins log. It returns "" when the log holds no SEVERE
// record. The result is an error line, not log text: it names the failing
// step and the first physical line of the exception, plus at most two plugin
// dependency lines. It never takes a JCasC argument dump, a stack frame, or a
// Caused line.
func jenkinsBootCause(log string) string {
	lines := strings.Split(log, "\n")
	for i := range lines {
		lines[i] = strings.TrimSuffix(lines[i], "\r")
	}

	// The pick order is: the first onTaskFailed record, then the first
	// BootFailure record, then the first SEVERE record.
	var onTask, bootFailure, anySevere *bootRecord
	for i, line := range lines {
		rec, ok := parseBootRecord(line)
		if !ok || rec.level != "SEVERE" {
			continue
		}
		rec.index = i
		switch {
		case rec.source == "jenkins.InitReactorRunner$1#onTaskFailed" && onTask == nil:
			onTask = &rec
		case rec.source == "hudson.util.BootFailure#publish" && bootFailure == nil:
			bootFailure = &rec
		}
		if anySevere == nil {
			anySevere = &rec
		}
	}
	chosen := onTask
	if chosen == nil {
		chosen = bootFailure
	}
	if chosen == nil {
		chosen = anySevere
	}
	if chosen == nil {
		return ""
	}

	// Only a record that names a boot failure carries its exception and its
	// dependency lines. The first SEVERE record of any logger gives its message.
	cause := chosen.msg
	next := chosen.index + 1
	namesBootFailure := chosen == onTask || chosen == bootFailure
	if namesBootFailure && next < len(lines) && isBootExceptionLine(lines[next]) {
		exception := lines[next]
		if cause == "" {
			cause = exception
		} else {
			cause += ": " + exception
		}
		for j := next + 1; j < len(lines) && j < next+3; j++ {
			detail, ok := bootDependencyLine(lines[j])
			if !ok {
				break
			}
			cause += " " + detail
		}
	}

	cause = strings.Join(strings.Fields(strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return ' '
		}
		return r
	}, cause)), " ")
	return boundBootCause(redactURLUserInfo(cause))
}

// urlUserInfo matches the user-info part of a URL: a scheme, then the text up
// to the at sign. The text holds a user name, a password, or a token.
var urlUserInfo = regexp.MustCompile(`([A-Za-z][A-Za-z0-9+.\-]*://)[^/\s@]+@`)

// redactURLUserInfo replaces the user-info part of every URL with ***, so a
// credential in a plugin URL never reaches a condition message.
func redactURLUserInfo(s string) string {
	return urlUserInfo.ReplaceAllString(s, "${1}***@")
}

// isBootExceptionLine reports whether a line can serve as the exception line
// that follows a record header.
func isBootExceptionLine(line string) bool {
	if line == "" || strings.HasPrefix(line, "\t") || strings.HasPrefix(line, "[LF]>") || strings.HasPrefix(line, "Caused") {
		return false
	}
	_, isHeader := parseBootRecord(line)
	return !isHeader
}

// bootDependencyLine returns the trimmed text of a plugin-manager dependency
// line, which starts with "[LF]> - ".
func bootDependencyLine(line string) (string, bool) {
	rest, ok := strings.CutPrefix(line, "[LF]>")
	if !ok {
		return "", false
	}
	text := strings.TrimSpace(rest)
	if !strings.HasPrefix(text, "- ") {
		return "", false
	}
	return text, true
}

// boundBootCause limits the cause to bootCauseMaxBytes, ellipsis included. It
// cuts at a rune boundary.
func boundBootCause(s string) string {
	if len(s) <= bootCauseMaxBytes {
		return s
	}
	const ellipsis = "…"
	cut := bootCauseMaxBytes - len(ellipsis)
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut] + ellipsis
}

// jenkinsBootCauseFor returns the cause of the last Jenkins container restart.
// It reads the previous container log only when the container restarted and
// its last termination is on record. An image pull failure never reads. The
// result is cached per pod UID and restart count, so each restart costs one
// read, and a failed read is not retried before the next restart.
func (r *Reconciler) jenkinsBootCauseFor(ctx context.Context, cr *v1alpha1.Controller, pod *corev1.Pod) string {
	var status *corev1.ContainerStatus
	for i := range pod.Status.ContainerStatuses {
		if pod.Status.ContainerStatuses[i].Name == overlay.JenkinsContainerName {
			status = &pod.Status.ContainerStatuses[i]
			break
		}
	}
	if status == nil || status.RestartCount == 0 || status.LastTerminationState.Terminated == nil {
		return ""
	}
	if w := status.State.Waiting; w != nil && (w.Reason == "ImagePullBackOff" || w.Reason == "ErrImagePull") {
		return ""
	}

	key := cr.Namespace + "/" + cr.Name
	r.bootCauseMu.Lock()
	if e, ok := r.bootCauses[key]; ok && e.podUID == pod.UID && e.restarts == status.RestartCount {
		r.bootCauseMu.Unlock()
		return e.cause
	}
	r.bootCauseMu.Unlock()

	cause := r.readBootCause(ctx, cr, pod)

	r.bootCauseMu.Lock()
	defer r.bootCauseMu.Unlock()
	if r.bootCauses == nil {
		r.bootCauses = make(map[string]bootCauseEntry)
	}
	r.bootCauses[key] = bootCauseEntry{podUID: pod.UID, restarts: status.RestartCount, cause: cause}
	return cause
}

// readBootCause reads the previous Jenkins container log of pod. A read error
// or a nil stream counts as an empty log.
func (r *Reconciler) readBootCause(ctx context.Context, cr *v1alpha1.Controller, pod *corev1.Pod) string {
	readCtx, cancel := context.WithTimeout(ctx, bootCauseReadTimeout)
	defer cancel()
	tail := int64(bootCauseTailLines)
	limit := int64(bootCauseLimitBytes)
	rc, err := r.client.StreamPodLogs(readCtx, cr.Namespace, pod.Name, corev1.PodLogOptions{
		Container:  overlay.JenkinsContainerName,
		Previous:   true,
		TailLines:  &tail,
		LimitBytes: &limit,
	})
	if err != nil {
		r.Logger.Info("read previous jenkins log for boot cause failed", "controller", cr.Namespace+"/"+cr.Name, "error", err)
		return ""
	}
	if rc == nil {
		return ""
	}
	defer func() { _ = rc.Close() }()
	data, err := io.ReadAll(io.LimitReader(rc, bootCauseLimitBytes))
	if err != nil {
		r.Logger.Info("read previous jenkins log for boot cause failed", "controller", cr.Namespace+"/"+cr.Name, "error", err)
		return ""
	}
	cause := jenkinsBootCause(string(data))
	// A full window with no record may hide the record above the read. The
	// entry is cached anyway, so the warning is the only trace of that case.
	if cause == "" && (len(data) >= bootCauseLimitBytes || strings.Count(string(data), "\n") >= bootCauseTailLines) {
		r.Logger.Warn("previous jenkins log window is full and holds no SEVERE record", "controller", cr.Namespace+"/"+cr.Name)
	}
	return cause
}

// forgetBootCause drops the cached cause of key. It runs when the controller
// recovers and when it is deleted.
func (r *Reconciler) forgetBootCause(key string) {
	r.bootCauseMu.Lock()
	defer r.bootCauseMu.Unlock()
	delete(r.bootCauses, key)
}
