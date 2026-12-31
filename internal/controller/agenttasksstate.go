package controller

import (
	"log/slog"
	"strconv"
	"time"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
)

// agentTasksStateRepeat is the shortest time between two confirmed messages with one
// value on one connection. No timer sends them: the first reconcile after this time
// does. A message that the mite lost is then sent again.
const agentTasksStateRepeat = 5 * time.Minute

// AgentTasksStateTransport is the part of the bus transport that an
// AgentTasksStateSender needs.
type AgentTasksStateTransport interface {
	// ConnEpoch answers the epoch of the mite connection, and false with no
	// connection.
	ConnEpoch(ns, name string) (int64, bool)
	// OfferAgentTasksState publishes the message and returns with no wait for the
	// answer. done gets nil after the gateway forwarded the message.
	OfferAgentTasksState(ns, name string, enabled bool, done func(error))
}

// AgentTasksStateSender tells each cell if the agent tasks feature is on. It exists
// with the feature on and off, because a cell keeps the last value that it got. It
// is safe for parallel use.
type AgentTasksStateSender struct {
	// Enabled is the signal of this operator. An operator of a member cluster
	// has no signal, so its cells get false.
	Enabled   bool
	Transport AgentTasksStateTransport
	Now       func() time.Time
	Logger    *slog.Logger

	sent sentStates
}

// Offer sends AgentTasksState to the cell cr on each new connection, and at the first
// call after five minutes from the last confirmed message. It sends nothing to a Controller that
// is no cell and to a cell with no connection. It does not wait for the gateway. A
// message with no answer goes out again at the next pass.
func (s *AgentTasksStateSender) Offer(cr *v1alpha1.Controller) {
	if !v1alpha1.IsCell(cr) {
		return
	}
	epoch, connected := s.Transport.ConnEpoch(cr.Namespace, cr.Name)
	if !connected {
		return
	}
	key := cr.Namespace + "/" + cr.Name
	message := &sentState{epoch: epoch, revision: strconv.FormatBool(s.Enabled), waiting: true}
	if !s.sent.start(key, message, s.Now(), agentTasksStateRepeat) {
		return
	}
	s.Transport.OfferAgentTasksState(cr.Namespace, cr.Name, s.Enabled, func(err error) {
		if s.sent.finish(key, message, s.Now(), err) && err != nil {
			s.Logger.Info("agent tasks state not delivered; the next pass sends it again", "controller", key, "error", err)
		}
	})
}

// Forget drops the entry of one controller.
func (s *AgentTasksStateSender) Forget(ns, name string) { s.sent.forget(ns + "/" + name) }

// SetAgentTasksState gives the reconciler the sender of the feature state. With no
// call, no cell gets a message.
func (r *Reconciler) SetAgentTasksState(sender *AgentTasksStateSender) { r.agentTasksState = sender }

// offerAgentTasksState needs only the live Controller. Reconcile calls it before each
// step that can fail or wait, so none of them holds the feature state of a cell. It
// changes no part of the desired state.
func (r *Reconciler) offerAgentTasksState(cr *v1alpha1.Controller) {
	if r.agentTasksState != nil {
		r.agentTasksState.Offer(cr)
	}
}
