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
// not the runner's: their daemon reads the hold, and the time of the mirror's
// stop, from the files of tell.go (qits-5518).
//
// A pass never waits: it looks once, and the next one goes on. What ends the
// hold is the end of a pass that did not ask for it again, and, whatever the
// passes do, the clock (holdingLocked).
//
// A reset does not wait for release commands (qits-5511, clears): it has their
// containers made anew, and theirs start again once the mirror is back. It
// waits for what publishes, ResetMax or HoldMax at most, and for good for a
// container it must not interrupt; it holds nothing for that one. Its hold is
// its own, beside the one of a mirror that is to be replaced.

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
	// ResetMax is how long the build or push of a release image may keep a
	// reset. qits-release ends a build after an hour at the latest.
	ResetMax = time.Hour
	// ResetPause is how long a reset that failed is not tried again: else it
	// would end the releases again and again.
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
	// Readers is what a reset waits for and interrupts; mirror: one runs, and may be read through.
	Readers(ctx context.Context, mounting []string, mirror bool) (leases.Reading, error)
	// Interrupt has the containers of readers made anew, soon.
	Interrupt(readers []leases.Interruptible)
	// Spare takes that back for those that have not begun to go.
	Spare()
}

// hold is the hold's state; since, waits, reset and resetWaits are under Area.mu, the rest is a pass's own.
type hold struct {
	since time.Time
	waits string
	// reset is when a reset's own hold began: no release container is made
	// either. resetWaits is what it waits for, resetAsked that this pass needs it.
	reset      time.Time
	resetWaits string
	resetAsked bool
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
	a.tellWaits(ctx, false) // also before Busy looks: a daemon starts no step from here on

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
	a.endResetHold()
	asked := a.hold.asked
	a.hold.asked = false
	a.mu.Lock()
	defer a.mu.Unlock()
	if asked || a.hold.since.IsZero() {
		return
	}
	a.log.Info(fmt.Sprintf("system-runner's release commands no longer wait for the end of its node mirror, %s after they began to",
		a.env.Clock().Sub(a.hold.since).Round(time.Second)))
	a.hold.since, a.hold.waits = time.Time{}, ""
}

// endResetHold ends a reset's hold that this pass did not ask for, or whose
// time is over. A reset that has interrupted releases by then and is not done
// has failed.
func (a *Area) endResetHold() {
	asked := a.hold.resetAsked
	a.hold.resetAsked = false
	a.mu.Lock()
	on, commands := !a.hold.reset.IsZero(), a.commands
	if !on || asked && a.resettingLocked() {
		a.mu.Unlock()
		return
	}
	held := a.env.Clock().Sub(a.hold.reset)
	a.hold.reset, a.hold.resetWaits = time.Time{}, ""
	a.mu.Unlock()
	for _, t := range a.tries {
		if t.interrupted {
			a.pauses(t, t.why)
		}
	}
	if commands != nil {
		commands.Spare()
	}
	if held > 0 {
		a.log.Info(fmt.Sprintf("system-runner's releases no longer wait for a reset of its node mirror, %s after they began to", held.Round(time.Second)))
	}
}

// resetTry is how far the reset of a volume to generation is.
type resetTry struct {
	generation int64
	// since is when it was first free to interrupt, but for what ends first.
	since time.Time
	// interrupted: releases were, and it is not done.
	interrupted bool
	// until is when it is tried again after it failed; why is the reason, or the last answer.
	until time.Time
	why   string
	// again is until when one that failed is tried again all the same. After that nothing is touched before until.
	again time.Time
	// said is the reasons it was logged with.
	said map[string]bool
}

// paused is why the reset is not even tried now; "" when it is.
func (a *Area) paused(t *resetTry) string {
	if now := a.env.Clock(); !now.Before(t.until) || now.Before(t.again) {
		return ""
	}
	return t.pause()
}

func (t *resetTry) pause() string {
	return t.why + "; it is not tried again before " + t.until.UTC().Format(time.RFC3339)
}

// news reports whether why was not logged yet. Two tries of one cause differ in a helper's name.
func (t *resetTry) news(why string) bool {
	cause := anyID.ReplaceAllString(why, "")
	if t.said[cause] {
		return false
	}
	if t.said == nil {
		t.said = map[string]bool{}
	}
	t.said[cause] = true
	return true
}

// try is the volume's; a person's new reset begins anew.
func (a *Area) try(volume string, generation int64) *resetTry {
	t := a.tries[volume]
	if t == nil || t.generation != generation {
		t = &resetTry{generation: generation}
		a.tries[volume] = t
	}
	return t
}

// pauses has a reset that failed touch nothing for ResetPause.
func (a *Area) pauses(t *resetTry, why string) {
	*t = resetTry{generation: t.generation, until: a.env.Clock().Add(ResetPause), why: why, said: t.said}
}

// resetFailed is a reset that did not get done although nothing was in its
// way any more. It is tried again for the rest of HoldMax, a hold that is on
// stays on; then not before the pause is over: each try stops the mirror.
func (a *Area) resetFailed(t *resetTry, why string) {
	now := a.env.Clock()
	if !now.Before(t.until) {
		a.pauses(t, why)
		t.again = now.Add(HoldMax - a.resetHeld())
	}
	a.hold.resetAsked = now.Before(t.again)
}

// resetHeld is how long the reset's hold is on, 0 when it is not.
func (a *Area) resetHeld() time.Duration {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.hold.reset.IsZero() {
		return 0
	}
	return a.env.Clock().Sub(a.hold.reset)
}

// clears is whether a reset may take the mirror and the volumes away now: "",
// or why not yet. Containers that mount one of them, or run a release command,
// are interrupted if they are a release's.
//
// A build or push of a release image has ResetMax to end, as a person reruns
// one that is cut off. Releases go on until the last HoldMax of it, for which
// nothing new starts: a longer hold would fail the steps that wait to start.
func (a *Area) clears(ctx context.Context, seen Seen, t *resetTry, volumes ...string) string {
	a.hold.overdue = false
	var mounting []string
	for _, volume := range volumes {
		names, why := a.mounting(ctx, volume)
		if why != "" {
			a.hold.resetAsked = true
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
	mirror := seen.Runs()
	if !mirror && len(mounting) == 0 {
		return "" // nobody reads through it
	}
	never, err := commands.Never(ctx, mounting)
	if err != nil {
		a.hold.resetAsked = true
		return "it is not known what mounts " + strings.Join(volumes, " or ") + ": " + names.Brief(err.Error())
	}
	if len(never) > 0 {
		t.since = time.Time{}
		return "it waits for the end of " + strings.Join(never, ", ") + ", which mounts it and is not interrupted"
	}

	var reads leases.Reading
	for {
		if reads, err = commands.Readers(ctx, mounting, mirror); err != nil {
			a.hold.resetAsked = true
			return "it is not known what runs in the releases' containers: " + names.Brief(err.Error())
		}
		now := a.env.Clock()
		if len(reads.Blocked) > 0 {
			// Once releases were interrupted it may be one look of docker's that failed.
			a.hold.resetAsked = t.interrupted && a.resetHeld() < HoldMax
			if !t.interrupted {
				t.since = time.Time{}
			}
			return "it waits, without interrupting it, for " + strings.Join(reads.Blocked, ", ")
		}
		if now.Before(t.until) && len(reads.Go) > 0 {
			return t.pause()
		}
		if t.since.IsZero() {
			t.since = now
		}
		if reads.Person != "" && now.Sub(t.since) < ResetMax-HoldMax && !t.interrupted {
			return a.waitsForPerson(reads)
		}
		if a.beginsResetHold(now) {
			a.tellWaits(ctx, false)
			continue // looked again: a start from here on is refused, and a daemon starts no step
		}
		break
	}

	held, why := a.resetHeld(), ""
	wantsPerson := reads.Person != "" && a.env.Clock().Sub(t.since) < ResetMax
	switch {
	case held >= HoldMax && (wantsPerson || held >= HoldMax+HoldGrace && len(reads.Go) > 0):
		a.pauses(t, "the releases' containers did not go within "+minutes(held))
		return t.pause()
	case wantsPerson:
		why = a.waitsForPerson(reads)
	case reads.First != "" && held < HoldMax:
		why = "it waits for " + minutes(HoldMax) + " at most, as " + names.Brief(reads.First)
	case len(reads.Go) > 0:
		if still := reads.Person + reads.First; still != "" && !t.interrupted {
			a.log.Warn(fmt.Sprintf("system-runner waits no longer for a reset of its node mirror after %s, although %s",
				a.env.Clock().Sub(t.since).Round(time.Second), names.Brief(still)))
		}
		t.interrupted = true
		commands.Interrupt(reads.Go)
		what := make([]string, len(reads.Go))
		for i, r := range reads.Go {
			what[i] = r.What
		}
		why = "it interrupts " + strings.Join(what, ", ")
	default:
		a.hold.overdue = reads.Person+reads.First != "" // what did not end is marked before the mirror goes
	}
	if why != "" {
		a.hold.resetAsked = true
	}
	a.mu.Lock()
	a.hold.resetWaits = why
	a.mu.Unlock()
	return why
}

func (a *Area) waitsForPerson(reads leases.Reading) string {
	return "it waits for " + minutes(ResetMax) + " at most, as " + names.Brief(reads.Person)
}

// beginsResetHold reports whether the reset's hold began now.
func (a *Area) beginsResetHold(now time.Time) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	if !a.hold.reset.IsZero() {
		return false
	}
	a.hold.reset = now
	return true
}

func minutes(d time.Duration) string { return fmt.Sprintf("%d min", int(d/time.Minute)) }

// holdingLocked is whether release commands are refused for the hold now. By
// the clock too, so that a pass that hangs or fails cannot leave it on.
func (a *Area) holdingLocked() bool { return a.within(a.hold.since) || a.resettingLocked() }

// resettingLocked is whether a reset's hold is on.
func (a *Area) resettingLocked() bool { return a.within(a.hold.reset) }

func (a *Area) within(since time.Time) bool {
	return !since.IsZero() && a.env.Clock().Sub(since) < HoldMax+HoldGrace
}

func (a *Area) holding() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.holdingLocked()
}
