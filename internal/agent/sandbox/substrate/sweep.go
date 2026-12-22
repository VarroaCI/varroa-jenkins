package substrate

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/varroaci/varroa-jenkins/internal/agent/sandbox/substrate/ateapi"
)

// sweepGrace is the time after the deadline of a run in which the agent runner
// stops the sandbox itself.
const sweepGrace = 2 * time.Minute

const templatePageSize = 1000

// Sweep stops each run that is more than sweepGrace past its deadline, and
// returns the run ids that it stopped. It is the bound of a sandbox that no
// agent runner stops. A run that fails does not stop the others. A template
// with no readable deadline is an error, and its run stays.
func (r *Runtime) Sweep(ctx context.Context, now time.Time) (stopped []string, err error) {
	// Collect the runs first, because a delete during the list can move an
	// entry to a page that the list passed.
	var late []string
	var errs []error
	opts := &ateapi.ListOptions{PageSize: templatePageSize}
	for {
		page, err := r.client.api.ListActorTemplates(ctx, &ateapi.ListActorTemplatesRequest{Atespace: r.cfg.Atespace, Options: opts})
		if err != nil {
			errs = append(errs, fmt.Errorf("substrate: list templates: %w", err))
			break
		}
		for _, tmpl := range page.GetActorTemplates() {
			runID := tmpl.GetMetadata().GetName()
			deadline, err := time.Parse(time.RFC3339, templateEnv(tmpl, envRunDeadline))
			if err != nil {
				errs = append(errs, fmt.Errorf("substrate: deadline of run %s: %w", runID, err))
				continue
			}
			if now.Sub(deadline) > sweepGrace {
				late = append(late, runID)
			}
		}
		if page.GetNextPageToken() == "" {
			break
		}
		opts.PageToken = page.GetNextPageToken()
	}
	for _, runID := range late {
		if err := r.Stop(ctx, runID); err != nil {
			errs = append(errs, err)
			continue
		}
		stopped = append(stopped, runID)
	}
	return stopped, errors.Join(errs...)
}
