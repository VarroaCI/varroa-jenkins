package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/varroaci/varroa-jenkins/internal/bus"
	"github.com/varroaci/varroa-jenkins/internal/controller"
)

// approveRequestTimeout limits the work of one approve request on the
// operator. It stays under the requester's 60-second timeout, and it limits
// how long an approve holds the controller lock that the tick also takes.
const approveRequestTimeout = 55 * time.Second

// approveConcurrency limits the approve requests that one replica runs at a
// time on one approve subject. An approve can wait 20 seconds for the
// controller lock. While a slot is free, an approve for another controller
// starts at once. When every slot is in use, the next approve waits for a
// free slot. The controller lock still serializes the approves for one
// controller.
const approveConcurrency = 16

// approveRestarter is the slice of *controller.Reconciler that the approve
// restart handler needs, kept as an interface so the handler is testable
// without a full Reconciler.
type approveRestarter interface {
	ApproveRestart(ctx context.Context, cluster, namespace, name, action, expectedContentHash string) error
}

// handleApproveRestart implements the operator.<cluster>.approverestart
// request-reply handler. Every replica receives each request. A replica that
// does not own the controller returns nil, so it sends no reply and the
// owner's reply is the only one. With no owner, the requester times out.
func handleApproveRestart(ctx context.Context, logger *slog.Logger, rec approveRestarter, cluster string, data []byte) []byte {
	var req bus.ApproveRestartRequest
	if err := json.Unmarshal(data, &req); err != nil {
		logger.Warn("approve restart request decode failed", "error", err)
		resp, _ := json.Marshal(bus.ApproveRestartResponse{Error: "invalid request"})
		return resp
	}
	ctx, cancel := context.WithTimeout(ctx, approveRequestTimeout)
	defer cancel()
	if err := rec.ApproveRestart(ctx, cluster, req.Namespace, req.Name, req.Action, req.ExpectedContentHash); err != nil {
		if errors.Is(err, controller.ErrNotShardOwner) {
			return nil
		}
		logger.Warn("approve restart failed",
			"controller", req.Namespace+"/"+req.Name,
			"action", req.Action, "error", err)
		resp, _ := json.Marshal(approveRestartRefusal(err))
		return resp
	}
	resp, _ := json.Marshal(bus.ApproveRestartResponse{})
	return resp
}

// approveRestartRefusal maps an approve error to its reply. Every refusal
// for the state of the pending restart or the pending plugin roll is a
// conflict, and a changed pending change also names its sections.
func approveRestartRefusal(err error) bus.ApproveRestartResponse {
	var changed *controller.PendingRestartChangedError
	switch {
	case errors.As(err, &changed):
		return bus.ApproveRestartResponse{Error: err.Error(), Code: bus.CodeConflict, Changes: changed.Changes}
	case errors.Is(err, controller.ErrCellPluginUnknown):
		return bus.ApproveRestartResponse{Error: controller.ErrCellPluginUnknown.Error(), Code: bus.CodeConflict}
	case errors.Is(err, controller.ErrNoPendingRestart),
		errors.Is(err, controller.ErrNoPendingPluginRoll),
		errors.Is(err, controller.ErrPluginRollChanged):
		return bus.ApproveRestartResponse{Error: err.Error(), Code: bus.CodeConflict}
	default:
		return bus.ApproveRestartResponse{Error: err.Error(), Code: bus.CodeInternal}
	}
}

// approveRestartRunner serves approve restart requests on every replica.
// It subscribes with no queue group, because only the shard owner of a
// controller may act on its approve, and a queue group would hand the
// request to one replica that is not always the owner.
type approveRestartRunner struct {
	busConn    *bus.Conn
	cluster    string
	reconciler approveRestarter
	logger     *slog.Logger
}

func (r *approveRestartRunner) NeedLeaderElection() bool { return false }

func (r *approveRestartRunner) Start(ctx context.Context) error {
	sub, err := r.busConn.ServeRequestsConcurrently(bus.OperatorApproveSubject(r.cluster), "", approveConcurrency, func(data []byte) []byte {
		return handleApproveRestart(ctx, r.logger, r.reconciler, r.cluster, data)
	})
	if err != nil {
		return fmt.Errorf("subscribe approve restart: %w", err)
	}
	<-ctx.Done()
	if err := sub.Unsubscribe(); err != nil {
		r.logger.Warn("unsubscribe approve restart failed", "error", err)
	}
	return nil
}
