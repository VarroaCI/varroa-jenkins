package recordstore

import (
	"testing"
	"time"

	"github.com/google/uuid"
)

func TestTaskCallerFence(t *testing.T) {
	t.Parallel()

	t.Run("A run of a deleted Tenant object reads nothing", func(t *testing.T) {
		fx := newTaskFixture(t)
		run := fx.newRun(t)
		step := fx.reserve(t, run)
		fx.link(t, run, step, taskSession{state: "completed", result: `{"ok":true}`})
		before := fx.rows(t, run)
		// The new Tenant object is younger than the run.
		fx.exec(t, `UPDATE varroa.tenant_placements SET tenant_created_at = $2 WHERE tenant = $1`, testTenant, time.Now().Add(time.Hour))
		for _, kind := range taskKinds {
			fx.wantRefusal(t, taskRequestOf(kind, run, step), ReasonNotFound)
			fx.wantRefusal(t, taskRequestOf(kind, run, uuid.NewString()), ReasonNotFound)
		}
		fx.wantSameRows(t, run, before)

		fx.exec(t, `UPDATE varroa.tenant_placements SET tenant_created_at = $2 WHERE tenant = $1`, testTenant, time.Now().Add(-time.Hour))
		fx.wantAdmission(t, taskRequestOf(CrossTenantKindTaskStatus, run, step), taskAdmissionAccepted)
	})

	t.Run("A stale placement starts no task", func(t *testing.T) {
		fx := newTaskFixture(t)
		run := fx.newRun(t)
		step := fx.reserve(t, run)
		before := fx.rows(t, run)
		check := func(reason string, edit func(*CrossTenantRequest)) {
			t.Helper()
			start := taskRequestOf(CrossTenantKindTaskStart, run, uuid.NewString())
			status := taskRequestOf(CrossTenantKindTaskStatus, run, step)
			if edit != nil {
				edit(&start)
				edit(&status)
			}
			fx.wantRefusal(t, start, reason)
			fx.wantSameRows(t, run, before)
			fx.wantAdmission(t, status, taskAdmissionPending)
		}
		check(ReasonNotReady, func(r *CrossTenantRequest) { r.PlacementGeneration = cellRunGeneration + 1 })
		fx.exec(t, `UPDATE varroa.tenant_placements SET cell = 'cell-b' WHERE tenant = $1`, testTenant)
		check(ReasonFenced, nil)
		fx.exec(t, `DELETE FROM varroa.tenant_placements WHERE tenant = $1`, testTenant)
		check(ReasonNotReady, nil)
	})
}
