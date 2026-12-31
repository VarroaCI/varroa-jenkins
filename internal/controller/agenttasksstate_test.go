package controller

import (
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/crdstore"
	"github.com/varroaci/varroa-jenkins/internal/transport"
)

// taskOffers records each AgentTasksState. An offer is confirmed at once, except
// when answer is set.
type taskOffers struct {
	epoch  func() int64
	answer func(done func(error))
	got    []bool
}

func (o *taskOffers) ConnEpoch(string, string) (int64, bool) {
	if o.epoch == nil {
		return 0, false
	}
	return o.epoch(), true
}

func (o *taskOffers) OfferAgentTasksState(_, _ string, enabled bool, done func(error)) {
	o.got = append(o.got, enabled)
	if o.answer != nil {
		o.answer(done)
		return
	}
	done(nil)
}

func (o *taskOffers) want(t *testing.T, step string, want ...bool) {
	t.Helper()
	if !slices.Equal(o.got, want) {
		t.Fatalf("%s: the cell got %v, want %v", step, o.got, want)
	}
}

func taskSender(enabled bool, tr AgentTasksStateTransport, now func() time.Time) *AgentTasksStateSender {
	return &AgentTasksStateSender{Enabled: enabled, Transport: tr, Now: now, Logger: testLogger()}
}

func TestAgentTasksStateOffer(t *testing.T) {
	t.Run("A held cell gets the state", func(t *testing.T) {
		for name, gate := range heldCellGates {
			t.Run(name, func(t *testing.T) {
				s := newCellStart(t, gate.mode)
				offers := &taskOffers{epoch: func() int64 { return s.tr.epoch }}
				s.rec.SetAgentTasksState(taskSender(true, offers, time.Now))
				gate.shut(s)
				s.tick()
				offers.want(t, "the first pass", true)
				s.tr.epoch++
				s.tick()
				offers.want(t, "a new connection", true, true)
				if strings.Contains(s.tr.lastDesired.JcascYaml, "waiting") {
					t.Fatal("the held change left the operator")
				}
				checkUnreadBundle(t, s, name)
			})
		}
	})

	t.Run("A pass that fails before its first step sends the state", func(t *testing.T) {
		s := newCellStart(t, v1alpha1.ReconciliationModeAutomatic)
		offers := &taskOffers{epoch: func() int64 { return s.tr.epoch }}
		s.rec.SetAgentTasksState(taskSender(false, offers, time.Now))
		s.update(func(cr *v1alpha1.Controller) {
			cr.Annotations = map[string]string{annotationForceReprovision: "now"}
		})
		gvr, err := crdstore.GVRFor[v1alpha1.Controller]()
		if err != nil {
			t.Fatal(err)
		}
		s.client.store.FailNext("patchmeta", gvr, errors.New("apiserver down"))
		if _, err := s.rec.Reconcile(t.Context(), mineRequest); err == nil {
			t.Fatal("the pass does not fail")
		}
		offers.want(t, "the failed pass", false)
	})

	t.Run("A turn-off reaches a cell with an unchanged hash", func(t *testing.T) {
		s := newCellStart(t, v1alpha1.ReconciliationModeAutomatic)
		offers := &taskOffers{epoch: func() int64 { return s.tr.epoch }}
		s.rec.SetAgentTasksState(taskSender(true, offers, time.Now))
		s.tick()
		sends, hash := s.tr.sends, s.tr.lastDesired.DesiredStateHash
		// The signal changes only with a new operator process, which has a new sender.
		s.rec.SetAgentTasksState(taskSender(false, offers, time.Now))
		s.tick()
		offers.want(t, "after the turn-off", true, false)
		if s.tr.sends != sends || s.tr.lastDesired.DesiredStateHash != hash {
			t.Errorf("%d pushes of the desired state, want none", s.tr.sends-sends)
		}
	})

	t.Run("A lost message is sent again", func(t *testing.T) {
		now := time.Unix(1_900_000_000, 0)
		offers := &taskOffers{epoch: func() int64 { return 1 }}
		s := taskSender(true, offers, func() time.Time { return now })
		cr := testCell(v1alpha1.ControllerPhaseConnected)
		s.Offer(cr)
		s.Offer(cr)
		now = now.Add(5*time.Minute - time.Second)
		s.Offer(cr)
		offers.want(t, "before five minutes", true)
		now = now.Add(time.Second)
		s.Offer(cr)
		offers.want(t, "after five minutes", true, true)
	})
}

// TestAgentTasksStateNeedsACell pins who gets no message, and that a message with no
// answer goes out again at the next pass.
func TestAgentTasksStateNeedsACell(t *testing.T) {
	offers := &taskOffers{}
	s := taskSender(true, offers, time.Now)
	cr := testCell(v1alpha1.ControllerPhaseConnected)
	s.Offer(cr)
	offers.want(t, "no connection")

	offers.epoch = func() int64 { return 1 }
	plain := testController("mine", "ns", v1alpha1.ControllerPhaseConnected)
	s.Offer(plain)
	offers.want(t, "a Controller that is no cell")

	var waiting func(error)
	offers.answer = func(done func(error)) { waiting = done }
	s.Offer(cr)
	s.Offer(cr)
	offers.want(t, "a message that waits", true)
	waiting(transport.ErrMiteUnreachable)
	offers.answer = func(done func(error)) { done(errors.New("no answer")) }
	s.Offer(cr)
	s.Offer(cr)
	offers.want(t, "a message with no answer", true, true, true)

	offers.answer = nil
	s.Offer(cr)
	s.Forget(cr.Namespace, cr.Name)
	s.Offer(cr)
	offers.want(t, "after Forget", true, true, true, true, true)
}

var _ AgentTasksStateTransport = (*transport.BusTransport)(nil)
