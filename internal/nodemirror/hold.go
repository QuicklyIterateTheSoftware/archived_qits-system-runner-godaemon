package nodemirror

import (
	"context"
	"fmt"
	"time"

	"qits.wohlben.eu/qits-system-runner-godaemon/internal/leases/names"
)

// The hold (qits-5199): a healthy mirror is not stopped under a release
// step that may read through it. The runner does not see the steps, which
// the step daemon of each release container runs for qits-release
// (qits-5338), so it waits for the release containers that run (Commands.Busy):
// the mirror goes once none runs, or after HoldMax. Meanwhile no new image
// build is made (GitWaits), as the shared builder pulls through the mirror.
//
// A pass never waits: it looks once, and the next one goes on. What ends the
// hold is the end of a pass that did not ask for it again, and, whatever the
// passes do, the clock (holdingLocked).

const (
	// HoldMax is how long release containers that run may keep a mirror that is to go.
	HoldMax = 10 * time.Minute
	// HoldGrace is how much longer than HoldMax new image builds wait at most:
	// time for the pass that then stops the mirror.
	HoldGrace = time.Minute
	// HoldWaits is why an image build waits during a hold.
	HoldWaits = "the node mirror is about to be replaced; an image build waits for that"
)

// Commands is what may read through the mirror in the node's leases (leases.Domain).
type Commands interface {
	// Busy is what runs, or may run as docker does not say; "" when nothing does.
	Busy(ctx context.Context) string
}

// hold is the hold's state; since and waits are under Area.mu, the rest is a pass's own.
type hold struct {
	since time.Time
	waits string
	// asked: this pass wants the mirror gone and it is not gone yet.
	asked bool
}

// UseCommands is what the mirror's end waits for; without it, it waits for nothing.
func (a *Area) UseCommands(c Commands) {
	a.mu.Lock()
	a.commands = c
	a.mu.Unlock()
}

// mayStop is whether the mirror may be stopped now: "", or why not yet. It
// begins the hold, and must be followed by remove when it says "".
func (a *Area) mayStop(ctx context.Context, seen Seen) string {
	a.mu.Lock()
	commands := a.commands
	if commands == nil || !seen.Healthy() {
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

	waits := names.Brief(commands.Busy(ctx))
	a.mu.Lock()
	a.hold.waits = waits
	a.mu.Unlock()
	a.hold.asked = true
	waited := a.env.Clock().Sub(since)
	switch {
	case waits == "":
		if !began {
			a.log.Info(fmt.Sprintf("system-runner stops its node mirror after %s: no release container runs any more", waited.Round(time.Second)))
		}
		return ""
	case waited >= HoldMax:
		a.log.Warn(fmt.Sprintf("system-runner stops its node mirror after %s although %s: a release step that reads through it now may fail",
			waited.Round(time.Second), waits))
		return ""
	case began:
		a.log.Info(fmt.Sprintf("system-runner's node mirror is to be replaced once no release container runs, in %d min at most; now %s",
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
