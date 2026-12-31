package recordstore

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/varroaci/varroa-jenkins/internal/api/activity"
	"github.com/varroaci/varroa-jenkins/internal/bus"
)

const (
	// taskWorkerSlots is the most requests that one worker sends at one time.
	taskWorkerSlots = 8
	// taskWorkerTick is the longest time that a due row waits for a free worker.
	taskWorkerTick = 2 * time.Second
	// taskStoreTimeout bounds one piece of database work of a worker.
	taskStoreTimeout = 10 * time.Second
)

// TaskWorkerDeps is what the start worker and the cancel worker use.
type TaskWorkerDeps struct {
	Pool *pgxpool.Pool
	Conn *bus.Conn
	// Cluster is the cluster of the recorder. A worker takes only its rows.
	Cluster string
	// Runs publishes the task notifications. A nil value publishes nothing.
	Runs *RunNotifier
	// Activity publishes the audit event of a cancel after its commit. A nil value
	// writes the row and publishes nothing.
	Activity *activity.Publisher
	// Logger is slog.Default when it is nil.
	Logger *slog.Logger
}

func (d TaskWorkerDeps) logger() *slog.Logger {
	if d.Logger != nil {
		return d.Logger
	}
	return slog.Default()
}

// errTaskNoConn is the answer of a worker with no bus connection.
var errTaskNoConn = errors.New("no bus connection")

// taskRequester sends one request and waits for its answer for at most timeout.
type taskRequester func(ctx context.Context, subject string, data []byte, timeout time.Duration) ([]byte, error)

// requester sends on the bus connection.
func (d TaskWorkerDeps) requester() taskRequester {
	return func(ctx context.Context, subject string, data []byte, timeout time.Duration) ([]byte, error) {
		if d.Conn == nil {
			return nil, errTaskNoConn
		}
		msg, err := d.Conn.RequestWithContext(ctx, subject, data, timeout)
		if err != nil {
			return nil, err
		}
		return msg.Data, nil
	}
}

// taskJob is the work of one slot. It includes the wait for the agent runner.
type taskJob func(ctx context.Context)

// taskSlots gives each free slot the next job at once. A slow answer holds its own
// slot alone, so it never delays a job that another slot can do.
type taskSlots struct {
	// next takes one due job. It answers nil when no job is due. One goroutine
	// calls it.
	next func(ctx context.Context) taskJob
	// onNudge runs at the start and after each nudge, before next. It can be nil.
	onNudge func(ctx context.Context)
	nudges  chan struct{}
}

func newTaskSlots() taskSlots { return taskSlots{nudges: make(chan struct{}, 1)} }

// Nudge asks for a look at the due rows now. It never blocks. A nudge that finds
// another one in the queue is dropped, because that one sees the same rows.
func (s *taskSlots) Nudge() {
	select {
	case s.nudges <- struct{}{}:
	default:
	}
}

// run works until ctx ends and then waits for the jobs in flight.
func (s *taskSlots) run(ctx context.Context) {
	ticker := time.NewTicker(taskWorkerTick)
	defer ticker.Stop()
	var wg sync.WaitGroup
	defer wg.Wait()

	busy := make(chan struct{}, taskWorkerSlots)
	// ended holds one signal: at least one job ended since the last look.
	ended := make(chan struct{}, 1)
	nudged := true
	for ctx.Err() == nil {
		if nudged && s.onNudge != nil {
			s.onNudge(ctx)
		}
		nudged = false
		s.fill(ctx, &wg, busy, ended)
		select {
		case <-ctx.Done():
		case <-ticker.C:
		case <-ended:
		case <-s.nudges:
			nudged = true
		}
	}
}

// fill starts jobs until each slot is busy or no job is due.
func (s *taskSlots) fill(ctx context.Context, wg *sync.WaitGroup, busy, ended chan struct{}) {
	for ctx.Err() == nil {
		select {
		case busy <- struct{}{}:
		default:
			return
		}
		job := s.next(ctx)
		if job == nil {
			<-busy
			return
		}
		wg.Go(func() {
			defer func() {
				<-busy
				select {
				case ended <- struct{}{}:
				default:
				}
			}()
			job(ctx)
		})
	}
}
