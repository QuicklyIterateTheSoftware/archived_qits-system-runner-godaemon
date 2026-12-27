package nodemirror

import (
	"context"
	"fmt"
	"time"

	"qits.wohlben.eu/qits-system-runner-godaemon/internal/leases/names"
)

// The hold (qits-5199): a healthy mirror is not stopped under a release step
// that may read through it, nor under an image build. While one runs, no new
// image build starts, and the mirror goes once none runs, or after HoldMax.
// The steps are the step daemons', not the runner's (qits-5338): a new one is
// not held back, and one that still runs at HoldMax fails as its own failure.
//
// A pass never waits: it looks once, and the next one goes on. What ends the
// hold is the end of a pass that did not ask for it again, and, whatever the
// passes do, the clock (holdingLocked).

const (
	// HoldMax is how long release steps and image builds that run may keep a mirror that is to go.
	HoldMax = 10 * time.Minute
	// HoldGrace is how much longer than HoldMax new image builds wait at most:
	// time for the pass that then stops the mirror.
	HoldGrace = time.Minute
	// HoldWaits is why an image build waits during a hold.
	HoldWaits = "the node mirror is about to be replaced; an image build waits for that"
)

// Readers is what may read through the mirror in the node's leases (leases.Domain).
type Readers interface {
	// Busy is what runs, or starts, or may run as docker does not say; "" when
	// nothing does. A build's start it does not see has not yet asked ReleaseWaits.
	Busy(ctx context.Context) string
}

// hold is the hold's state; since and waits are under Area.mu, the rest is a pass's own.
type hold struct {
	since time.Time
	waits string
	// asked: this pass wants the mirror gone and it is not gone yet.
	asked bool
}

// UseReaders is what the mirror's end waits for; without it, it waits for nothing.
func (a *Area) UseReaders(r Readers) {
	a.mu.Lock()
	a.readers = r
	a.mu.Unlock()
}

// mayStop is whether the mirror may be stopped now: "", or why not yet. It
// begins the hold, and must be followed by remove when it says "".
func (a *Area) mayStop(ctx context.Context, seen Seen) string {
	a.mu.Lock()
	readers := a.readers
	if readers == nil || !seen.Healthy() {
		a.mu.Unlock()
		return ""
	}
	now := a.env.Clock()
	began := a.hold.since.IsZero()
	if began {
		a.hold.since = now // before Busy looks: an image build from here on waits
	}
	since := a.hold.since
	a.mu.Unlock()

	waits := names.Brief(readers.Busy(ctx))
	a.mu.Lock()
	a.hold.waits = waits
	a.mu.Unlock()
	a.hold.asked = true
	waited := a.env.Clock().Sub(since)
	switch {
	case waits == "":
		if !began {
			a.log.Info(fmt.Sprintf("system-runner stops its node mirror after %s: no release step and no image build runs any more", waited.Round(time.Second)))
		}
		return ""
	case waited >= HoldMax:
		a.log.Warn(fmt.Sprintf("system-runner stops its node mirror after %s although %s: what reads through it now may fail",
			waited.Round(time.Second), waits))
		return ""
	case began:
		a.log.Info(fmt.Sprintf("system-runner's node mirror is to be replaced; no image build starts for %d min at most, while %s",
			int(HoldMax/time.Minute), waits))
	}
	return "it waits, as " + waits
}

// endHold is a pass's end: a hold it did not ask for is over.
func (a *Area) endHold() {
	asked := a.hold.asked
	a.hold.asked = false
	a.mu.Lock()
	defer a.mu.Unlock()
	if asked || a.hold.since.IsZero() {
		return
	}
	a.log.Info(fmt.Sprintf("system-runner's image builds no longer wait for the end of its node mirror, %s after they began to",
		a.env.Clock().Sub(a.hold.since).Round(time.Second)))
	a.hold.since, a.hold.waits = time.Time{}, ""
}

// holdingLocked is whether image builds wait for the hold now. By
// the clock too, so that a pass that hangs or fails cannot leave it on.
func (a *Area) holdingLocked() bool {
	return !a.hold.since.IsZero() && a.env.Clock().Sub(a.hold.since) < HoldMax+HoldGrace
}

func (a *Area) holding() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.holdingLocked()
}
