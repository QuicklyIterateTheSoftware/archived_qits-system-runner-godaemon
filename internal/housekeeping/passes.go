package housekeeping

import (
	"context"
	"fmt"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"qits.wohlben.eu/qits-system-runner-godaemon/internal/identity"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/runner"
)

// BuilderPass cleans the runner's own builder by the pins it was given last
// (qits-5447). It is all the runner removes on a schedule: the images are the
// node's agent's (qits-5496).
type BuilderPass struct {
	Cleanup *HostCleanup
	// Wait waits for the node's first estate: without the open release requests
	// the builder deletes nothing, and the next pass is hours away. False when
	// the runner stops meanwhile.
	Wait func(ctx context.Context) bool
	Log  *slog.Logger
}

func (BuilderPass) Name() string { return "builder" }
func (p BuilderPass) Run(ctx context.Context) error {
	if !p.Wait(ctx) {
		return nil
	}
	r := p.Cleanup.BuildCache(ctx, false)
	p.Log.Info(fmt.Sprintf("%s's scheduled clean-up of its builder: %s", identity.LogName, r.Summary()))
	p.Log.Debug(fmt.Sprintf("%s's scheduled clean-up of its builder, report: %s", identity.LogName, r.Encode()))
	return nil
}

// --- the schedule (Java: the toolkit's Housekeeping) --------------------------------------------

// DefaultInterval is a pass every 6 h: often enough that a busy builder never
// gathers more than a few hours of layers, rarely enough that a quiet node is
// not woken for nothing.
const DefaultInterval = 6 * time.Hour

// Schedule runs the passes once on Start and then every Interval after the
// last one ended, on its own goroutine: never a lane's, so a pass that takes
// minutes delays no lease. Stopping never interrupts a pass: the docker call in
// flight finishes under its deadline, the pass then starts no next step.
type Schedule struct {
	passes   []runner.HousekeepingPass
	interval time.Duration
	log      *slog.Logger

	startOnce, stopOnce sync.Once
	started             atomic.Bool
	stop, done          chan struct{}
}

// NewSchedule runs passes, in order, every interval.
func NewSchedule(passes []runner.HousekeepingPass, interval time.Duration, log *slog.Logger) *Schedule {
	if interval <= 0 {
		interval = DefaultInterval
	}
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	return &Schedule{passes: append([]runner.HousekeepingPass(nil), passes...), interval: interval, log: log,
		stop: make(chan struct{}), done: make(chan struct{})}
}

// Passes is the passes, in the order they run.
func (s *Schedule) Passes() []runner.HousekeepingPass {
	return append([]runner.HousekeepingPass(nil), s.passes...)
}

// Start begins: a pass now, then one every interval. Once per process; a later
// call, or one after Stop, changes nothing. It returns at once.
func (s *Schedule) Start(ctx context.Context) {
	s.startOnce.Do(func() {
		s.started.Store(true)
		if s.stopped() {
			close(s.done)
			return
		}
		go func() {
			defer close(s.done)
			for {
				s.Pass(ctx)
				t := time.NewTimer(s.interval)
				select {
				case <-t.C:
				case <-s.stop:
					t.Stop()
					return
				case <-ctx.Done():
					t.Stop()
					return
				}
			}
		}()
	})
}

// Pass is one pass. A failed or panicking pass is logged and the next one runs.
func (s *Schedule) Pass(ctx context.Context) {
	for _, p := range s.passes {
		if s.stopped() || ctx.Err() != nil {
			return
		}
		s.one(ctx, p)
	}
}

func (s *Schedule) one(ctx context.Context, p runner.HousekeepingPass) {
	defer func() {
		if r := recover(); r != nil {
			s.log.Warn(fmt.Sprintf("%s's %s housekeeping failed: %v", identity.LogName, p.Name(), r))
		}
	}()
	if err := p.Run(ctx); err != nil {
		s.log.Warn(fmt.Sprintf("%s's %s housekeeping failed: %s", identity.LogName, p.Name(), err))
	}
}

func (s *Schedule) stopped() bool {
	select {
	case <-s.stop:
		return true
	default:
		return false
	}
}

// Stop starts no further pass or step; the docker call in flight finishes under its deadline.
func (s *Schedule) Stop() { s.stopOnce.Do(func() { close(s.stop) }) }

// Wait waits up to d for the schedule's goroutine to end after Stop; true when it is done.
func (s *Schedule) Wait(d time.Duration) bool {
	if !s.started.Load() {
		return true
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-s.done:
		return true
	case <-t.C:
		return false
	}
}
