package api

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"time"

	"github.com/google/uuid"

	"github.com/varroaci/varroa-jenkins/internal/agent"
	"github.com/varroaci/varroa-jenkins/internal/agent/store"
	"github.com/varroaci/varroa-jenkins/internal/agenttask/snapshot"
)

// taskBundleTimeout bounds the upload of one bundle. A sender that stops must
// not hold the mark of the run for ever.
const taskBundleTimeout = 5 * time.Minute

// AgentTaskBundles keeps the git bundles of the runs. The name of an object is
// the run id.
type AgentTaskBundles interface {
	Put(ctx context.Context, name string, r io.Reader) error
	Delete(name string) error
	// Names returns the name of each object.
	Names(ctx context.Context) ([]string, error)
}

// handleTaskBundle serves PUT /task-runs/{run}/bundle. The body goes to the
// bucket as a stream, so no replica holds a whole bundle in memory.
func (s *Server) handleTaskBundle(w http.ResponseWriter, r *http.Request) {
	st, id, ok := s.taskReporter(w, r)
	if !ok {
		return
	}
	limit := s.deps.AgentTaskMaxBundleBytes
	if s.deps.AgentTaskBundles == nil || limit <= 0 {
		s.writeJSONError(w, http.StatusServiceUnavailable, "the bundle store is not configured")
		return
	}
	if !s.taskReport(w, r, st, id) {
		return
	}
	sess, err := st.GetSession(r.Context(), id)
	if err != nil {
		s.writeServiceError(w, s.assistantStoreFault(err))
		return
	}
	snap, err := snapshot.Read(sess)
	switch {
	case err != nil:
		s.deps.Logger.Error("task bundle", "run", id, "error", err)
		s.writeJSONError(w, http.StatusInternalServerError, "read the run failed")
		return
	case snap.Probe || snap.Outputs.PullRequest == nil:
		s.writeJSONError(w, http.StatusConflict, "the run makes no pull request")
		return
	case snap.Fork:
		s.writeJSONError(w, http.StatusConflict, "a run for a fork opens no pull request")
		return
	case sess.ExitCode != nil:
		s.writeJSONError(w, http.StatusConflict, "the run has an exit code")
		return
	case r.ContentLength > limit:
		s.writeJSONError(w, http.StatusRequestEntityTooLarge, "the bundle is too large")
		return
	}
	first, err := st.MarkOnce(r.Context(), id, agent.ReportBundle)
	if !s.taskReportOK(w, err) {
		return
	}
	if !first {
		s.refuseBundle(w, r, st, id)
		return
	}
	sum, size, err := s.putBundle(w, r, id, limit)
	if err != nil {
		s.dropBundle(r.Context(), st, id)
		s.bundleFault(w, id, err)
		return
	}
	ev, err := agent.NewEvent(agent.EventResult, agent.BundlePayload{Size: size, SHA256: sum})
	if err == nil {
		_, err = st.MarkOnce(r.Context(), id, agent.ReportBundleStored, ev)
	}
	if err != nil {
		// Also a run that ended during the upload takes this path.
		s.dropBundle(r.Context(), st, id)
		s.taskReportOK(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// refuseBundle answers an upload that finds the mark of another one. The other
// upload can still fail, so only a stored bundle is a final answer.
func (s *Server) refuseBundle(w http.ResponseWriter, r *http.Request, st store.Store, id uuid.UUID) {
	sess, err := st.GetSession(r.Context(), id)
	switch {
	case err != nil:
		s.writeServiceError(w, s.assistantStoreFault(err))
	case sess.TaskReport().BundleStored:
		s.writeJSONError(w, http.StatusConflict, "the run has a bundle")
	default:
		s.writeJSONError(w, http.StatusServiceUnavailable, "another upload of the bundle is in progress")
	}
}

func (s *Server) putBundle(w http.ResponseWriter, r *http.Request, id uuid.UUID, limit int64) (sum string, size int64, err error) {
	ctx, cancel := context.WithTimeout(r.Context(), taskBundleTimeout)
	defer cancel()
	// The deadline also ends a read of the body that gets no data.
	rc := http.NewResponseController(w)
	_ = rc.SetReadDeadline(time.Now().Add(taskBundleTimeout))
	defer func() { _ = rc.SetReadDeadline(time.Time{}) }()
	hash := sha256.New()
	count := &countWriter{}
	body := io.TeeReader(http.MaxBytesReader(w, r.Body, limit), io.MultiWriter(hash, count))
	if err := s.deps.AgentTaskBundles.Put(ctx, id.String(), body); err != nil {
		return "", 0, err
	}
	return hex.EncodeToString(hash.Sum(nil)), count.n, nil
}

type countWriter struct{ n int64 }

func (c *countWriter) Write(p []byte) (int, error) {
	c.n += int64(len(p))
	return len(p), nil
}

// dropBundle removes the object and then the mark, so the run can send its
// bundle again. The order keeps a new upload from the delete.
func (s *Server) dropBundle(ctx context.Context, st store.Store, id uuid.UUID) {
	s.deleteBundle(id)
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), taskMarkTimeout)
	defer cancel()
	if err := st.SetTaskContext(ctx, id, []string{agent.CtxReport, agent.ReportBundle}, nil); err != nil {
		s.deps.Logger.Warn("task bundle: the mark stays set", "run", id, "error", err)
	}
}

// deleteBundle removes the object of a run. The lifetime of the bucket removes
// an object that stays after an error.
func (s *Server) deleteBundle(id uuid.UUID) {
	if s.deps.AgentTaskBundles == nil {
		return
	}
	if err := s.deps.AgentTaskBundles.Delete(id.String()); err != nil {
		s.deps.Logger.Warn("task bundle: the object stays until its lifetime ends", "run", id, "error", err)
	}
}

// DeleteExpiredBundle returns the function that removes the bundle of a task run
// whose approval expired.
func DeleteExpiredBundle(deps *Dependencies) func(store.SweptSession) {
	return func(swept store.SweptSession) {
		if swept.Kind == agent.KindAgentTask {
			(&Server{deps: deps}).deleteBundle(swept.ID)
		}
	}
}

// SweepTaskBundles removes each object whose run ended or does not exist. It covers
// each end that no route of the BFF writes: a deny by the agent runner, a cancel or a
// failure after the upload, and a push with a grant.
func SweepTaskBundles(ctx context.Context, bundles AgentTaskBundles, st store.Store) error {
	names, err := bundles.Names(ctx)
	if err != nil {
		return err
	}
	var errs []error
	for _, name := range names {
		if id, err := uuid.Parse(name); err == nil {
			sess, err := st.GetSession(ctx, id)
			if err != nil && !errors.Is(err, store.ErrNotFound) {
				return errors.Join(append(errs, err)...)
			}
			if err == nil && !sess.State.Terminal() {
				continue
			}
		}
		errs = append(errs, bundles.Delete(name))
	}
	return errors.Join(errs...)
}

func (s *Server) bundleFault(w http.ResponseWriter, id uuid.UUID, err error) {
	var tooLarge *http.MaxBytesError
	if errors.As(err, &tooLarge) {
		s.writeJSONError(w, http.StatusRequestEntityTooLarge, "the bundle is too large")
		return
	}
	s.deps.Logger.Warn("task bundle", "run", id, "error", err)
	s.writeJSONError(w, http.StatusServiceUnavailable, "the bundle is not stored")
}
