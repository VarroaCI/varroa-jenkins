// Package triggerwait holds the time budgets of one TRIGGER_BUILD command.
// The mite applies them. varroactl and the run_pipeline tool text derive
// the wait for a new run record from them, so the values cannot drift
// apart. A change to a value also changes docs/varroactl.md and
// docs/operations/build-records.md.
package triggerwait

import "time"

const (
	// ReadyWait bounds the wait of one trigger for a ready Jenkins that
	// holds the items of the job's tenant. A wait that ends makes no call,
	// and the gateway records TRIGGER_UNREACHABLE.
	ReadyWait = 5 * time.Minute

	// NotFoundWait bounds the repeat of a trigger that Jenkins answers
	// with 404. The last 404 records JOB_NOT_FOUND.
	NotFoundWait = 90 * time.Second

	// replySlack covers the last trigger call, which NotFoundWait does not
	// cut, and the relay of the result to the record store.
	replySlack = time.Minute

	// RecordBound is the longest time from the take of a TRIGGER_BUILD
	// command by the mite worker to the run record, when no other command
	// holds the worker. A controller whose mite is not connected takes no
	// command, so its record can come later.
	RecordBound = ReadyWait + NotFoundWait + replySlack
)
