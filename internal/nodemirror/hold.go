package nodemirror

import (
	"context"
	"fmt"
	"strings"
	"time"

	"qits.wohlben.eu/qits-system-runner-godaemon/internal/leases"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/leases/names"
)

// The wait and the hold: a healthy mirror is not stopped under a release step
// that may read through it, nor under an image build (qits-5199). The wait is
// for a moment in which none runs, and refuses nothing (qits-5569): one long
// build would else keep every other release off the node. The hold is for the
// seconds of the swap: no step and no image build starts. A node that has no
// such moment within the wait is drained: the hold is on until what runs has
// ended, for HoldMax at most. That holds releases up, but cuts no step off.
// The steps are the step daemons', not the runner's (qits-5338): their daemon
// reads the hold, and the time of the mirror's stop, from the files of tell.go
// (qits-5518). It starts none meanwhile, and one that ran at the stop and
// failed counts as lost, which qits-release runs again.
//
// A pass never waits: it looks once, and the next one goes on. What ends the
// hold is the end of a pass that did not ask for it again, and, whatever the
// passes do, the clock (holdingLocked).
//
// A reset does not wait for release steps (qits-5511, clears): it has their
// containers made anew, and they start again once the mirror is back. It
// waits for what publishes, ResetMax or HoldMax at most, and for good for a
// container it must not interrupt; it holds nothing for that one. Its hold is
// its own, beside the one of a mirror that is to be replaced.

const (
	// IdleWait is how long what runs may keep a mirror of which only the image is to change: the old one
	// serves as well. Measured over 24 h on three nodes, the longest time without an idle moment was 41 min.
	IdleWait = 2 * time.Hour
	// ChangeWait is the same for any other change, and for off: the old mirror may have a client or an
	// address that is no longer good.
	ChangeWait = 10 * time.Minute
	// SwapMax is how long the hold of a swap in an idle moment lasts at most, by the clock.
	SwapMax = time.Minute
	// HoldMax is how long nothing new starts at most before the mirror goes although something runs: at the
	// end of such a wait, and before a reset interrupts it.
	HoldMax = 10 * time.Minute
	// HoldGrace is how much longer than HoldMax new steps and image builds wait at most:
	// time for the pass that then stops the mirror.
	HoldGrace = time.Minute
	// HoldWaits is why an image build waits during a hold, and a release step,
	// whose daemon is told it (tell.go).
	HoldWaits = "the node mirror is about to be replaced; release steps and image builds wait for that"
	// ResetWaits is why no release container is made during a reset's hold.
	ResetWaits = "the node mirror is being reset; a release container is made once that is done"
	// ResetMax is how long the build or push of a release image may keep a
	// reset. qits-release ends a build after an hour at the latest.
	ResetMax = time.Hour
	// ResetPause is how long a reset that failed is not tried again: else it
	// would end the releases again and again.
	ResetPause = time.Hour
)

// Readers is what may read through the mirror in the node's leases (leases.Domain).
type Readers interface {
	// Busy is what runs, or starts, or may run as docker does not say; "" when
	// nothing does. A build's start it does not see has not yet asked ReleaseWaits.
	Busy(ctx context.Context) string

	// Never is which of the containers named mounting a reset must not interrupt.
	Never(ctx context.Context, mounting []string) ([]string, error)
	// Readers is what a reset waits for and interrupts; mirror: one runs, and may be read through.
	Readers(ctx context.Context, mounting []string, mirror bool) (leases.Reading, error)
	// Interrupt has the containers of readers made anew, soon.
	Interrupt(readers []leases.Interruptible)
	// Spare takes that back for those that have not begun to go.
	Spare()
}

// wait is a replacement's wait for a moment in which nothing runs; until is when the node is drained instead.
// asked is a pass's own, the rest is under Area.mu.
type wait struct {
	since, until time.Time
	waits        string
	asked        bool
}

// hold is the hold's state; since, most, reset and resetWaits are under Area.mu, the rest is a pass's own.
type hold struct {
	since time.Time
	most  time.Duration // SwapMax, or HoldMax and HoldGrace for a drain
	// reset is when a reset's own hold began: no release container is made
	// either. resetWaits is what it waits for, resetAsked that this pass needs it.
	reset      time.Time
	resetWaits string
	resetAsked bool
	// asked: this pass wants the mirror gone and it is not gone yet.
	asked bool
}

// UseReaders is what the mirror's end waits for; without it, it waits for nothing.
func (a *Area) UseReaders(r Readers) {
	a.mu.Lock()
	a.readers = r
	a.mu.Unlock()
}

// mayStop is whether the mirror may be stopped now: "", or why not yet; it must
// be followed by remove when it says "". patience is how long what runs may keep
// the mirror.
//
// Until then a node that is busy is only looked at. The hold begins when nothing
// runs, or at the limit, and it is looked again after that: what starts between
// a look and the stop would lose its mirror. At the limit it stays on until
// nothing runs, for HoldMax at most.
func (a *Area) mayStop(ctx context.Context, seen Seen, patience time.Duration) string {
	a.mu.Lock()
	readers := a.readers
	if readers == nil || !seen.Healthy() {
		a.mu.Unlock()
		return ""
	}
	now := a.env.Clock()
	first := a.wait.since.IsZero()
	if first {
		a.wait.since = now
	}
	a.wait.until = a.wait.since.Add(patience)
	since, limit, held := a.wait.since, !now.Before(a.wait.until), !a.hold.since.IsZero()
	a.mu.Unlock()
	a.wait.asked = true

	if !limit && !held {
		if waits := a.busy(ctx, readers); waits != "" {
			if first {
				a.log.Info(fmt.Sprintf("system-runner's node mirror is to be replaced once nothing reads through it; steps and image builds go on meanwhile, until %s, now %s",
					since.Add(patience).UTC().Format(time.RFC3339), waits))
			}
			return "it waits, as " + waits
		}
	}
	a.mu.Lock()
	begins := a.hold.since.IsZero() || limit && a.hold.most == SwapMax
	if begins {
		a.hold.since, a.hold.most = a.env.Clock(), SwapMax
		if limit {
			a.hold.most = HoldMax + HoldGrace
		}
	}
	began := a.hold.since
	a.mu.Unlock()
	a.tellWaits(ctx, false) // before the look: a daemon starts no step from here on

	waits := a.busy(ctx, readers)
	now = a.env.Clock()
	waited := now.Sub(since).Round(time.Second)
	drained := limit && (waits == "" || now.Sub(began) >= HoldMax)
	if drained {
		a.mu.Lock()
		a.wait.since = time.Time{} // a stop that fails has the whole wait again, instead of a hold at every look
		a.mu.Unlock()
	}
	switch {
	case waits == "" && (drained || a.holding()):
		if !first {
			a.log.Info(fmt.Sprintf("system-runner stops its node mirror after %s: no release step and no image build runs any more", waited))
		}
		return ""
	case waits == "":
		return "docker took too long to say that nothing runs" // the hold is over by the clock: a step may have started
	case drained:
		a.log.Warn(fmt.Sprintf("system-runner stops its node mirror after %s although %s: what reads through it now may fail",
			waited, waits))
		return ""
	case limit:
		a.hold.asked = true
		if begins {
			a.log.Info(fmt.Sprintf("system-runner's node mirror found no idle moment within %s; no release step and no image build starts for %s at most, while %s",
				waited, minutes(HoldMax), waits))
		}
	}
	return "it waits, as " + waits
}

// unanswered has a pass that docker did not answer change nothing: a wait goes on, and a hold for its time.
func (a *Area) unanswered() { a.hold.asked, a.wait.asked = a.holding(), true }

// busy is what runs, "" for nothing, and keeps it for the check.
func (a *Area) busy(ctx context.Context, readers Readers) string {
	waits := names.Brief(readers.Busy(ctx))
	a.mu.Lock()
	a.wait.waits = waits
	a.mu.Unlock()
	return waits
}

// endWait is a pass's end: a wait it did not ask for is over.
func (a *Area) endWait() {
	asked := a.wait.asked
	a.wait.asked = false
	if !asked {
		a.mu.Lock()
		a.wait.since, a.wait.waits = time.Time{}, ""
		a.mu.Unlock()
	}
}

// endHold is a pass's end: a hold it did not ask for is over.
func (a *Area) endHold() {
	a.endResetHold()
	a.endWait()
	asked := a.hold.asked
	a.hold.asked = false
	a.mu.Lock()
	defer a.mu.Unlock()
	if asked || a.hold.since.IsZero() {
		return
	}
	a.log.Info(fmt.Sprintf("system-runner's release steps and image builds no longer wait for the end of its node mirror, %s after they began to",
		a.env.Clock().Sub(a.hold.since).Round(time.Second)))
	a.hold.since = time.Time{}
}

// endResetHold ends a reset's hold that this pass did not ask for, or whose
// time is over. A reset that has interrupted releases by then and is not done
// has failed.
func (a *Area) endResetHold() {
	asked := a.hold.resetAsked
	a.hold.resetAsked = false
	a.mu.Lock()
	on, readers := !a.hold.reset.IsZero(), a.readers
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
	if readers != nil {
		readers.Spare()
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
// or why not yet. Containers that mount one of them, or run a release step,
// are interrupted if they are a release's.
//
// A build or push of a release image has ResetMax to end, as a person reruns
// one that is cut off. Releases go on until the last HoldMax of it, for which
// nothing new starts: a longer hold would fail the steps that wait to start.
func (a *Area) clears(ctx context.Context, seen Seen, t *resetTry, volumes ...string) string {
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
	readers := a.readers
	a.mu.Unlock()
	if readers == nil {
		if len(mounting) > 0 {
			return strings.Join(volumes, " or ") + " is mounted by " + strings.Join(mounting, ", ") + "; it waits for them"
		}
		return ""
	}
	mirror := seen.Runs()
	if !mirror && len(mounting) == 0 {
		return "" // nobody reads through it
	}
	never, err := readers.Never(ctx, mounting)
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
		if reads, err = readers.Readers(ctx, mounting, mirror); err != nil {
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
		readers.Interrupt(reads.Go)
		what := make([]string, len(reads.Go))
		for i, r := range reads.Go {
			what[i] = r.What
		}
		why = "it interrupts " + strings.Join(what, ", ")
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

// holdingLocked is whether release steps and image builds wait for the hold now. By
// the clock too, so that a pass that hangs or fails cannot leave it on.
func (a *Area) holdingLocked() bool {
	return a.within(a.hold.since, a.hold.most) || a.resettingLocked()
}

// resettingLocked is whether a reset's hold is on.
func (a *Area) resettingLocked() bool { return a.within(a.hold.reset, HoldMax+HoldGrace) }

func (a *Area) within(since time.Time, most time.Duration) bool {
	return !since.IsZero() && a.env.Clock().Sub(since) < most
}

func (a *Area) holding() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.holdingLocked()
}
