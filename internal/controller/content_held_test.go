package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/transport"
)

// checkHeldNotices fails unless the new mite got a content-held notice. The
// message type has no content field, so a notice carries the drain timeout
// alone.
func (s *approvedStart) checkHeldNotices() {
	s.t.Helper()
	if len(s.tr.held) == 0 {
		s.t.Fatal("the new mite got no content-held notice, so no build starts until the approval")
	}
	for _, got := range s.tr.held {
		data, err := json.Marshal(got)
		if err != nil {
			s.t.Fatal(err)
		}
		want := fmt.Sprintf(`{"content_held":{"drain_timeout_sec":%d}}`, got.GetContentHeld().DrainTimeoutSec)
		if string(data) != want || got.GetContentHeld().DrainTimeoutSec == 0 {
			s.t.Fatalf("notice = %s, want the drain timeout alone", data)
		}
	}
}

// TestReconcile_ContentHeldNoticeRepeatsUntilTheApproval pins that each pass
// sends the notice to a new mite while the change waits, and that the
// approved push ends the notices.
func TestReconcile_ContentHeldNoticeRepeatsUntilTheApproval(t *testing.T) {
	s := newApprovedStart(t, v1alpha1.ReconciliationModeManual)
	s.sleepAndWake(func() { s.setBundle("waiting", "") })
	s.checkHeldNotices()

	// No gateway holds the stream for one pass. The pass does not fail.
	s.tr.sendErr = transport.ErrMiteUnreachable
	s.tick()
	s.tr.sendErr = nil
	before := len(s.tr.held)
	s.tick()
	if len(s.tr.held) != before+1 {
		t.Fatalf("notices = %d, want %d: a lost notice is sent again", len(s.tr.held), before+1)
	}

	s.approve("reload")
	s.apply()
	after := len(s.tr.held)
	s.tick()
	if len(s.tr.held) != after || s.get().Status.PendingRestart != nil {
		t.Fatalf("notices = %d, pendingRestart = %+v, want no notice after the approval",
			len(s.tr.held)-after, s.get().Status.PendingRestart)
	}
}

// TestReconcile_ContentHeldNoticeKeepsTheRedelivery pins that a change that
// is taken back after the notice still sends the full state to the new mite.
func TestReconcile_ContentHeldNoticeKeepsTheRedelivery(t *testing.T) {
	s := newApprovedStart(t, v1alpha1.ReconciliationModeManual)
	s.sleepAndWake(func() { s.setBundle("waiting", "") })
	s.checkHeldNotices()
	sends := s.tr.sends
	s.setBundle("approved", "")
	s.tick()
	if s.tr.sends != sends+1 {
		t.Fatalf("pushes = %d, want %d: the delivered state goes to the new mite", s.tr.sends, sends+1)
	}
}

// TestReconcile_NoContentHeldNoticeForAConnectedMite pins that a mite that
// already holds the delivered state gets no notice.
func TestReconcile_NoContentHeldNoticeForAConnectedMite(t *testing.T) {
	s := newApprovedStart(t, v1alpha1.ReconciliationModeManual)
	s.setBundle("waiting", "")
	s.tick()
	s.tick()
	if len(s.tr.held) != 0 || s.get().Status.PendingRestart == nil {
		t.Fatalf("notices = %d, pendingRestart = %+v, want a waiting change and no notice",
			len(s.tr.held), s.get().Status.PendingRestart)
	}
}

// TestSendContentHeld_Refusals pins the controllers that get no notice: a
// cell, whose new home holds no items, and a controller with no delivered
// state.
func TestSendContentHeld_Refusals(t *testing.T) {
	now := metav1Now()
	cell := testController("mine", "ns", v1alpha1.ControllerPhaseConnected)
	cell.Spec.Cell = &v1alpha1.CellSpec{Enabled: true}
	cell.Status.LastDesiredPushAt = &now
	for name, cr := range map[string]*v1alpha1.Controller{
		"cell":         cell,
		"no delivered": testController("mine", "ns", v1alpha1.ControllerPhaseConnected),
	} {
		t.Run(name, func(t *testing.T) {
			rec := newTestReconciler(newTestClientWithBundle())
			tr := &podTransport{captureTransport: &captureTransport{}}
			rec.miteTransport = tr
			rec.sendContentHeld(context.Background(), cr, v1alpha1.ReconciliationPolicy{}, rec.Logger)
			if len(tr.held) != 0 {
				t.Fatalf("notices = %d, want 0", len(tr.held))
			}
		})
	}
}

// TestReconcile_ContentHeldNoticeInARolloutHold pins that a new mite gets the
// notice while a pause or an earlier wave holds a content change, also when a
// gate read fails, that nothing of the held version is delivered or stored as
// pushed, and that the opened gate still sends the version.
func TestReconcile_ContentHeldNoticeInARolloutHold(t *testing.T) {
	for name, gate := range rolloutGates {
		t.Run(name, func(t *testing.T) {
			s := newRolloutStart(t, v1alpha1.ReconciliationModeAutomatic)
			gate.shut(s)
			sends := s.tr.sends
			s.setBundle("waiting", "")
			s.updateBundle(func(cb *v1alpha1.ComposedBundle) { cb.Status.ResolvedHash = "version-2" })
			s.tick()
			if len(s.tr.held) != 0 {
				t.Fatalf("notices = %d, want 0 for a mite that holds the delivered state", len(s.tr.held))
			}

			s.sleepAndWake(func() {})
			s.checkHeldNotices()
			if s.tr.sends != sends || s.seedMessage() != "approved" {
				t.Fatalf("pushes = %d, seed = %q, want no push and the earlier content", s.tr.sends-sends, s.seedMessage())
			}
			for key, pushedKey := range cascPushedDocs {
				if _, ok := s.seed()[pushedKey]; ok {
					t.Errorf("the seed stores a pushed %s for a notice", key)
				}
			}

			if name == "wave" {
				fault := errors.New("the server is currently unable to handle the request")
				before, store := len(s.tr.held), s.rec.store
				s.rec.store = listFault{store, fault}
				if _, err := s.rec.Reconcile(context.Background(), mineRequest); !errors.Is(err, fault) {
					t.Fatalf("reconcile error = %v, want the read fault", err)
				}
				s.rec.store = store
				if len(s.tr.held) != before+1 {
					t.Fatalf("notices = %d, want %d: a failed gate read holds the push too", len(s.tr.held), before+1)
				}
			}

			gate.open(s)
			s.tick()
			held := len(s.tr.held)
			if s.tr.sends == sends {
				t.Fatal("the opened gate pushed no desired state")
			}
			s.apply()
			s.tick()
			if len(s.tr.held) != held {
				t.Fatalf("notices = %d after the push, want 0", len(s.tr.held)-held)
			}
		})
	}
}

// TestReconcile_ContentHeldNoticeForAReadFault pins that a new mite of a
// connected controller gets the notice while the operator cannot read the
// content, and gets its desired state after the read succeeds.
func TestReconcile_ContentHeldNoticeForAReadFault(t *testing.T) {
	for name, tt := range map[string]struct {
		fail, repair func(s *approvedStart)
		reported     func(s *approvedStart) bool
	}{
		"bundle": {
			fail: func(s *approvedStart) {
				s.updateBundle(func(cb *v1alpha1.ComposedBundle) { cb.Status.ContentRef = "" })
			},
			repair: func(s *approvedStart) {
				s.updateBundle(func(cb *v1alpha1.ComposedBundle) { cb.Status.ContentRef = "test-bundle-content" })
			},
			reported: func(s *approvedStart) bool { return s.conditionTrue(v1alpha1.ConditionBundleFailed) },
		},
		"artifact Secret": {
			fail: func(s *approvedStart) {
				s.rec.SetBlobstoreURL("s3://my-bucket?region=us-east-1")
				s.rec.SetArtifactSecretBase("abase")
				s.client.getSecretErrs = map[string]error{"abase-mine": errors.New("etcd unavailable")}
			},
			repair: func(s *approvedStart) { s.client.getSecretErrs = nil },
			reported: func(s *approvedStart) bool {
				c := findCondition(s.get().Status.Conditions, ConditionArtifactStorage)
				return c != nil && strings.Contains(c.Message, "read failed")
			},
		},
	} {
		t.Run(name, func(t *testing.T) {
			s := newApprovedStart(t, v1alpha1.ReconciliationModeAutomatic)
			tt.fail(s)
			sends := s.tr.sends
			s.tick()
			if !tt.reported(s) || len(s.tr.held) != 0 {
				t.Fatalf("notices = %d, conditions = %+v, want the fault and no notice for a mite that holds the state",
					len(s.tr.held), s.get().Status.Conditions)
			}

			s.tr.epoch++
			s.tick()
			s.checkHeldNotices()
			if s.tr.sends != sends {
				t.Fatalf("pushes = %d, want 0 while the content is not readable", s.tr.sends-sends)
			}

			tt.repair(s)
			s.tick()
			held := len(s.tr.held)
			s.tick()
			if s.tr.sends != sends+1 || len(s.tr.held) != held || held != 1 {
				t.Fatalf("pushes = %d, notices = %d, want one push and one notice", s.tr.sends-sends, len(s.tr.held))
			}
		})
	}
}

// TestReconcile_ReprovisionInAHoldSendsNoNotice pins that the first push
// after a reprovision request passes a rollout hold as a full desired state.
func TestReconcile_ReprovisionInAHoldSendsNoNotice(t *testing.T) {
	for name, gate := range rolloutGates {
		t.Run(name, func(t *testing.T) {
			s := newRolloutStart(t, v1alpha1.ReconciliationModeAutomatic)
			gate.shut(s)
			sends := s.tr.sends
			s.sleepAndWake(func() {
				s.publish("version-2", "waiting")
				if err := s.rec.ReprovisionAction(context.Background(), "ns", "mine"); err != nil {
					t.Fatalf("reprovision: %v", err)
				}
			})
			if s.tr.sends != sends+1 || len(s.tr.held) != 0 {
				t.Fatalf("pushes = %d, notices = %d, want one push and no notice", s.tr.sends-sends, len(s.tr.held))
			}
			if !strings.Contains(s.tr.lastDesired.JcascYaml, "waiting") {
				t.Errorf("jcasc = %q, want the version of the request", s.tr.lastDesired.JcascYaml)
			}
		})
	}
}
