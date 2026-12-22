package validate

import (
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/robfig/cron/v3"
)

// parser accepts exactly five fields and no descriptor such as @every.
var parser = cron.NewParser(cron.Minute | cron.Hour | cron.Dom | cron.Month | cron.Dow)

// Cron parses a five-field schedule in an IANA time zone. An empty zone is UTC.
// Next of the returned schedule reads the fields in that zone for a time in any
// location. Cron refuses a schedule with no fire time in the next five years. Each
// reader of a stored task takes its schedule from Cron and skips the trigger on
// an error, because kubectl can store a schedule that no write route checked.
func Cron(schedule, zone string) (cron.Schedule, *time.Location, error) {
	// The zone Local is the zone of the process, so two components can differ.
	if zone == "Local" {
		return nil, nil, errors.New("the time zone Local is refused")
	}
	loc, err := time.LoadLocation(zone)
	if err != nil {
		return nil, nil, fmt.Errorf("the time zone %q is not valid", zone)
	}
	// The parser reads a zone prefix, which would replace timeZone. It panics on
	// a prefix with no space after it.
	if strings.HasPrefix(schedule, "TZ=") || strings.HasPrefix(schedule, "CRON_TZ=") {
		return nil, nil, errors.New("a time zone in the schedule is refused; set timeZone")
	}
	sched, err := parser.Parse(schedule)
	if err != nil {
		return nil, nil, fmt.Errorf("the schedule %q is not valid: %w", schedule, err)
	}
	if s, ok := sched.(*cron.SpecSchedule); ok {
		s.Location = loc
	}
	// Next searches five years and then returns the zero time, for example for
	// 30 February. A caller that walks the fire times would not end.
	if sched.Next(time.Now()).IsZero() {
		return nil, nil, fmt.Errorf("the schedule %q has no fire time in the next five years", schedule)
	}
	return sched, loc, nil
}
