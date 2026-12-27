package nodemirror

import (
	"context"
	"fmt"
	"strings"
	"time"

	"qits.wohlben.eu/qits-system-runner-godaemon/internal/leases"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/leases/names"
)

// The hold (qits-5199): a healthy mirror is not stopped under a release
// command that may read through it, nor under a step of a container's step
// daemon (qits-5338). While one runs, no new command of the runner starts, and
// the mirror goes once none runs, or after HoldMax: then the ones that still
// run are marked first (Commands.Cut), so that one that fails is told as
// ended without a result, which qits-release runs again. A daemon's steps are
// not the runner's: a new one is not held back, and one that still runs at
// HoldMax is not marked.
//
// A pass never waits: it looks once, and the next one goes on. What ends the
// hold is the end of a pass that did not ask for it again, and, whatever the
// passes do, the clock (holdingLocked).
//
// A reset does not wait for release commands (qits-5511, clears): it has their
// containers made anew, and theirs start again once the mirror is back. It
// waits for a command that publishes, HoldMax at most, and for good for a
// container it must not interrupt; it holds nothing for that one.

const (
	// HoldMax is how long release commands that run may keep a mirror that is to go.
	HoldMax = 10 * time.Minute
	// HoldGrace is how much longer than HoldMax new ones are refused at most:
	// time for the pass that then stops the mirror.
	HoldGrace = time.Minute
	// CutWithin bounds the marking of the commands that still run.
	CutWithin = 30 * time.Second
	// HoldWaits is the refusal of a release command during a hold.
	HoldWaits = "the node mirror is about to be replaced; a release command waits for that"
	// ResetWaits is why no release container is made during a reset's hold.
	ResetWaits = "the node mirror is being reset; a release container is made once that is done"
	// ResetPause is how long a reset that did not get done within its hold
	// interrupts nothing: else it would end the releases again and again.
	ResetPause = time.Hour
)

// Commands is what may read through the mirror in the node's leases (leases.Domain).
type Commands interface {
	// Busy is what runs, or starts, or may run as docker does not say; "" when
	// nothing does. A start it does not see has not yet asked ReleaseWaits.
	Busy(ctx context.Context) string
	// Cut marks every release command that runs.
	Cut(ctx context.Context)

	// Never is which of the containers named mounting a reset must not interrupt.
	Never(ctx context.Context, mounting []string) ([]string, error)
	// Readers is the release containers a reset interrupts, and what is to end first; "" for nothing.
	Readers(ctx context.Context, mounting []string) (first string, readers []leases.Interruptible, err error)
	// Interrupt has the containers of readers made anew, soon.
	Interrupt(readers []leases.Interruptible)
}

// hold is the hold's state; since, waits and reset are under Area.mu, the rest is a pass's own.
type hold struct {
	since time.Time
	waits string
	// reset: the hold is a reset's, and no release container is made either.
	reset bool
	// asked: this pass wants the mirror gone and it is not gone yet.
	asked bool
	// overdue: this pass stops the mirror although commands may run.
	overdue bool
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
	a.hold.overdue = false
	a.mu.Lock()
	commands := a.commands
	if commands == nil || !seen.Healthy() {
		a.mu.Unlock()
		return ""
	}
	now := a.env.Clock()
	began := a.hold.since.IsZero()
	if began {
		a.hold.since = now // before Busy looks: a start from here on is refused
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
			a.log.Info(fmt.Sprintf("system-runner stops its node mirror after %s: no release command runs any more", waited.Round(time.Second)))
		}
		return ""
	case waited >= HoldMax:
		a.hold.overdue = true
		a.log.Warn(fmt.Sprintf("system-runner stops its node mirror after %s although %s: a command that runs now and fails is told as ended without a result, a step of a step daemon as failed",
			waited.Round(time.Second), waits))
		return ""
	case began:
		a.log.Info(fmt.Sprintf("system-runner's node mirror is to be replaced; no release command starts for %d min at most, while %s",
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
	a.log.Info(fmt.Sprintf("system-runner's release commands no longer wait for the end of its node mirror, %s after they began to",
		a.env.Clock().Sub(a.hold.since).Round(time.Second)))
	a.hold.since, a.hold.waits, a.hold.reset = time.Time{}, "", false
}

// clears is whether a reset may take the mirror and the volumes away now: "",
// or why not yet. Containers that mount one of them, or run a release command,
// are interrupted if they are a release's.
func (a *Area) clears(ctx context.Context, seen Seen, volumes ...string) string {
	a.hold.overdue = false
	var mounting []string
	for _, volume := range volumes {
		names, why := a.mounting(ctx, volume)
		if why != "" {
			return why
		}
		mounting = append(mounting, names...)
	}
	a.mu.Lock()
	commands := a.commands
	a.mu.Unlock()
	if commands == nil {
		if len(mounting) > 0 {
			return strings.Join(volumes, " or ") + " is mounted by " + strings.Join(mounting, ", ") + "; it waits for them"
		}
		return a.mayStop(ctx, seen)
	}
	never, err := commands.Never(ctx, mounting)
	if err != nil {
		return "it is not known what mounts " + strings.Join(volumes, " or ") + ": " + names.Brief(err.Error())
	}
	if len(never) > 0 {
		return "it waits for the end of " + strings.Join(never, ", ") + ", which mounts it and is not interrupted"
	}

	now := a.env.Clock()
	if now.Before(a.resetAfter) {
		if _, readers, err := commands.Readers(ctx, mounting); err != nil || len(readers) > 0 {
			return "it was not done within " + minutes(HoldMax+HoldGrace) + ", and interrupts no release again before " +
				a.resetAfter.UTC().Format(time.RFC3339)
		}
	}
	a.mu.Lock()
	if a.hold.since.IsZero() {
		a.hold.since = now // before the look: a start from here on is refused
	}
	a.hold.reset = true
	since := a.hold.since
	a.mu.Unlock()

	first, readers, err := commands.Readers(ctx, mounting)
	waited := a.env.Clock().Sub(since)
	why := ""
	switch {
	case err != nil:
		why = "it is not known what runs in the releases' containers: " + names.Brief(err.Error())
	case first != "" && waited < HoldMax:
		why = "it waits for " + minutes(HoldMax) + " at most, as " + names.Brief(first)
	case len(readers) > 0 && waited >= HoldMax+HoldGrace:
		a.resetAfter = a.env.Clock().Add(ResetPause)
		return "the releases' containers did not go within " + minutes(waited) + "; it interrupts none again before " +
			a.resetAfter.UTC().Format(time.RFC3339)
	case len(readers) > 0:
		if first != "" {
			a.log.Warn(fmt.Sprintf("system-runner waits no longer for a reset of its node mirror after %s, although %s",
				waited.Round(time.Second), names.Brief(first)))
		}
		commands.Interrupt(readers)
		what := make([]string, len(readers))
		for i, r := range readers {
			what[i] = r.What
		}
		why = "it interrupts " + strings.Join(what, ", ")
	default:
		a.hold.overdue = first != "" // an image build that did not end: marked before the mirror goes
	}
	if why != "" {
		a.hold.asked = true
	}
	a.mu.Lock()
	a.hold.waits = why
	a.mu.Unlock()
	return why
}

func minutes(d time.Duration) string { return fmt.Sprintf("%d min", int(d/time.Minute)) }

// holdingLocked is whether release commands are refused for the hold now. By
// the clock too, so that a pass that hangs or fails cannot leave it on.
func (a *Area) holdingLocked() bool {
	return !a.hold.since.IsZero() && a.env.Clock().Sub(a.hold.since) < HoldMax+HoldGrace
}

func (a *Area) holding() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.holdingLocked()
}
