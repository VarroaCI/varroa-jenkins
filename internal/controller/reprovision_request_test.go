package controller

import (
	"context"
	"errors"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	mitev1 "github.com/varroaci/varroa-jenkins/internal/mite/proto/mitev1"
	"github.com/varroaci/varroa-jenkins/internal/transport"
)

func (s *approvedStart) reprovision() {
	s.t.Helper()
	if err := s.rec.ReprovisionAction(context.Background(), "ns", "mine"); err != nil {
		s.t.Fatalf("reprovision: %v", err)
	}
}

// restartOperator drops what a new operator process does not have.
func (s *approvedStart) restartOperator() {
	s.rec.lastMiteEpoch = map[string]int64{}
	s.rec.sentReprovision = map[string]string{}
}

var reconciliationModes = []v1alpha1.ReconciliationMode{
	v1alpha1.ReconciliationModeAutomatic, v1alpha1.ReconciliationModeIdle, v1alpha1.ReconciliationModeManual,
}

// TestReconcile_ReprovisionSendsTheUnchangedContent pins that a request makes
// one push with a new request value in each mode, and that a push before the
// first request carries none. The hash does not change, because the request is
// no content.
func TestReconcile_ReprovisionSendsTheUnchangedContent(t *testing.T) {
	for _, mode := range reconciliationModes {
		t.Run(string(mode), func(t *testing.T) {
			s := newApprovedStart(t, mode)
			if got := s.tr.lastDesired.ReprovisionRequest; got != "" {
				t.Fatalf("request = %q before a reprovision, want none", got)
			}
			hash := s.tr.lastDesired.DesiredStateHash
			seen := map[string]bool{"": true}
			for range 2 {
				sends := s.tr.sends
				s.reprovision()
				s.tick()
				if s.tr.sends != sends+1 {
					t.Fatalf("sends = %d after a reprovision, want %d", s.tr.sends, sends+1)
				}
				last := s.tr.lastDesired
				if seen[last.ReprovisionRequest] || last.DesiredStateHash != hash {
					t.Errorf("request = %q, hash = %q, want a new request and the hash %q", last.ReprovisionRequest, last.DesiredStateHash, hash)
				}
				seen[last.ReprovisionRequest] = true
				s.apply()
				s.toConnected()
				if s.tr.sends != sends+1 {
					t.Errorf("sends = %d after the provisioning pass, want %d", s.tr.sends, sends+1)
				}
			}
		})
	}
}

// TestReconcile_HeldChangeKeepsTheReprovisionRequest pins that a request sends
// no change that waits for an approval. The push that ends the wait carries
// the request: the approval, or the unchanged content after the change is
// taken back.
func TestReconcile_HeldChangeKeepsTheReprovisionRequest(t *testing.T) {
	for name, end := range map[string]func(s *approvedStart){
		"approval": func(s *approvedStart) { s.approve("approve") },
		"change taken back": func(s *approvedStart) {
			s.setBundle("approved", "")
			s.tick()
		},
	} {
		t.Run(name, func(t *testing.T) {
			s := newApprovedStart(t, v1alpha1.ReconciliationModeManual)
			s.setBundle("waiting", "")
			s.tick()
			sends := s.tr.sends
			s.reprovision()
			s.tick()
			s.toConnected()
			if s.tr.sends != sends {
				t.Fatalf("sends = %d, want %d: the change waits for an approval", s.tr.sends, sends)
			}
			end(s)
			if s.tr.sends != sends+1 || s.tr.lastDesired.ReprovisionRequest == "" {
				t.Fatalf("sends = %d with request %q, want %d and the request", s.tr.sends, s.tr.lastDesired.ReprovisionRequest, sends+1)
			}
			s.apply()
			s.tick()
			if s.tr.sends != sends+1 {
				t.Errorf("sends = %d after the delivered request, want %d", s.tr.sends, sends+1)
			}
		})
	}
}

// TestReconcile_ReprovisionRequestOutlivesAFault pins that the request waits
// for a delivered push through a fault of the pass that consumes it.
func TestReconcile_ReprovisionRequestOutlivesAFault(t *testing.T) {
	for _, mode := range reconciliationModes {
		for name, fault := range map[string]func(s *approvedStart) (repair func()){
			"no gateway holds the stream": func(s *approvedStart) func() {
				s.tr.sendErr = transport.ErrMiteUnreachable
				return func() { s.tr.sendErr = nil }
			},
			"bundle not readable": func(s *approvedStart) func() {
				content := s.client.configMapData["test-bundle-content"]
				delete(s.client.configMapData, "test-bundle-content")
				return func() { s.client.configMapData["test-bundle-content"] = content }
			},
			"operator restart before the push": func(s *approvedStart) func() {
				s.tr.sendErr = errors.New("connection lost")
				return func() { s.tr.sendErr = nil; s.restartOperator() }
			},
		} {
			t.Run(string(mode)+"/"+name, func(t *testing.T) {
				s := newApprovedStart(t, mode)
				repair := fault(s)
				s.reprovision()
				_, _ = s.rec.Reconcile(context.Background(), mineRequest)
				if s.get().Annotations[annotationForceReprovision] != "" {
					t.Fatal("the pass did not consume the request")
				}
				repair()
				sends := s.tr.sends
				s.toConnected()
				if s.tr.sends != sends+1 || s.tr.lastDesired.ReprovisionRequest == "" {
					t.Errorf("sends = %d with request %q, want %d and the request", s.tr.sends, s.tr.lastDesired.ReprovisionRequest, sends+1)
				}
			})
		}
	}
}

// TestReconcile_FailedApprovalKeepsTheReprovisionRequest pins that a request
// does not send approved content that failed to apply. That content waits for a
// new approval, whose push carries the request.
func TestReconcile_FailedApprovalKeepsTheReprovisionRequest(t *testing.T) {
	s := newApprovedStart(t, v1alpha1.ReconciliationModeManual)
	s.setBundle("waiting", "")
	s.tick()
	s.approve("approve")
	// A stored time holds whole seconds only.
	s.update(func(cr *v1alpha1.Controller) {
		past := metav1.NewTime(time.Now().Add(-time.Minute))
		cr.Status.LastDesiredPushAt = &past
	})
	s.tr.drainResults = []*mitev1.CommandResult{
		mkDSR(false, true, true, true, "refused", "", "", "", s.tr.lastDesired.DesiredStateHash)}
	s.tick()
	s.tr.drainResults = nil
	if s.get().Status.PendingRestart == nil {
		t.Fatal("no pending restart after the failed apply")
	}

	sends := s.tr.sends
	s.reprovision()
	s.tick()
	s.toConnected()
	if s.tr.sends != sends {
		t.Fatalf("sends = %d, want %d: the content waits for an approval", s.tr.sends, sends)
	}
	s.approve("approve")
	if s.tr.sends != sends+1 || s.tr.lastDesired.ReprovisionRequest == "" {
		t.Errorf("sends = %d with request %q, want %d and the request", s.tr.sends, s.tr.lastDesired.ReprovisionRequest, sends+1)
	}
}

// TestReconcile_ReprovisionRequestIsLaterThanTheLast pins that each request
// has its own time, also after the clock steps back. A text that is no
// canonical time is no request and does not reach the mite.
func TestReconcile_ReprovisionRequestIsLaterThanTheLast(t *testing.T) {
	s := newApprovedStart(t, v1alpha1.ReconciliationModeManual)
	stored := time.Now().Add(time.Hour).UTC()
	for _, tc := range []struct{ stored, want string }{
		{stored.Format(time.RFC3339Nano), stored.Add(time.Nanosecond).Format(time.RFC3339Nano)},
		{"not a time", ""},
	} {
		s.update(func(cr *v1alpha1.Controller) {
			cr.Annotations = map[string]string{annotationReprovisionRequest: tc.stored}
		})
		s.tr.epoch++
		s.tick()
		if got := s.tr.lastDesired.ReprovisionRequest; got == "not a time" {
			t.Error("the command carries a text that is no time")
		}
		s.apply()
		s.reprovision()
		s.tick()
		got := s.tr.lastDesired.ReprovisionRequest
		if _, err := time.Parse(time.RFC3339Nano, got); err != nil || (tc.want != "" && got != tc.want) {
			t.Errorf("request = %q after %q, want a time, and %q when set", got, tc.stored, tc.want)
		}
		s.apply()
		s.toConnected()
	}
}
