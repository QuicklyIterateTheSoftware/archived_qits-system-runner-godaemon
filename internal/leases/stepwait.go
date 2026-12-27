package leases

import (
	"context"
	"fmt"
	"time"
)

// StepWaitMax is how long a release container that is to be replaced is kept
// for the steps of its step daemon (qits-5526). The longest known step takes
// about 21 minutes.
const StepWaitMax = 30 * time.Minute

// stepWait is since when a container is kept for its steps; warned: that it
// is replaced all the same was said.
type stepWait struct {
	since  time.Time
	warned bool
}

// keptForSteps looks what runs in the container that is about to be replaced
// and reports whether it is kept for that, StepWaitMax at most from the first
// look that was not idle. What docker does not say counts as running, but not
// when gaveUp: another limit for a docker that does not say has passed then.
func (l *Launcher) keptForSteps(ctx context.Context, leaseID, container string, gaveUp bool) bool {
	what, err := l.runsIn(ctx, container)
	if err == nil && what == "" || err != nil && gaveUp {
		return false
	}
	why := what + " runs in it"
	if err != nil {
		why = "it is not known what runs in it: " + err.Error()
	}
	now := l.now()
	l.mu.Lock()
	was, had := l.stepWaits[leaseID]
	next := was
	if !had {
		next.since = now
	}
	waited := now.Sub(next.since)
	over := waited >= StepWaitMax
	next.warned = was.warned || over
	l.stepWaits[leaseID] = next
	l.mu.Unlock()
	switch {
	case !had:
		l.log.Info(fmt.Sprintf("system-runner keeps lease %s's old container %s for %d min at most: %s",
			leaseID, container, int64(StepWaitMax/time.Minute), why))
	case over && !was.warned:
		l.log.Warn(fmt.Sprintf("system-runner replaces lease %s's container %s after %d min of waiting: %s",
			leaseID, container, int64(waited/time.Minute), why))
	}
	return !over
}
