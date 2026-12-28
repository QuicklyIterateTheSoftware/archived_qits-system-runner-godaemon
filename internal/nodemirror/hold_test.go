package nodemirror_test

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"qits.wohlben.eu/qits-system-golib/protocol"

	"qits.wohlben.eu/qits-system-runner-godaemon/internal/leases"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/leases/fakedocker"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/leases/slots"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/nodemirror"
)

// qits-5199: a healthy mirror is not stopped under a release step; qits-5569: nor does it hold the others off.

const stepRuns = "a step runs in lease l1"

// readers is the leases' answer: what runs.
type readers struct {
	mu   sync.Mutex
	busy string
	look func() // called at each Busy

	// for a reset (qits-5511)
	never       []string
	reading     leases.Reading
	asked       []bool // was a mirror said to run
	interrupted int
	spared      int
}

func (c *readers) Busy(context.Context) string {
	c.mu.Lock()
	look, busy := c.look, c.busy
	c.mu.Unlock()
	if look != nil {
		look()
	}
	return busy
}

func (c *readers) Never(context.Context, []string) ([]string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.never, nil
}

func (c *readers) Readers(_ context.Context, _ []string, mirror bool) (leases.Reading, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.asked = append(c.asked, mirror)
	return c.reading, nil
}

func (c *readers) Spare() { c.mu.Lock(); c.spared++; c.mu.Unlock() }

func (c *readers) Interrupt([]leases.Interruptible) { c.mu.Lock(); c.interrupted++; c.mu.Unlock() }

func (c *readers) set(busy string) { c.mu.Lock(); c.busy = busy; c.mu.Unlock() }

func (c *readers) looks(fn func()) { c.mu.Lock(); c.look = fn; c.mu.Unlock() }

func (f *fixture) goOn(d time.Duration) {
	f.mu.Lock()
	f.clock = f.clock.Add(d)
	f.mu.Unlock()
}

// busy is a node whose healthy mirror runs on() while a step runs, and whose new images can be pulled.
func busy(t *testing.T) (*fixture, *node, *readers) {
	t.Helper()
	f, n := running(t)
	n.refuse("")
	f.mu.Lock()
	f.clock, f.tick = time.Date(2026, 12, 24, 18, 0, 0, 0, time.UTC), time.Millisecond
	f.mu.Unlock()
	c := &readers{busy: stepRuns}
	f.a.UseReaders(c)
	n.mu.Lock()
	n.images[newImg] = true
	n.mu.Unlock()
	return f, n, c
}

// atTheLimit has what runs keep the mirror for all its time, and the hold begin.
func (f *fixture) atTheLimit() {
	f.t.Helper()
	f.on(bumped())
	f.goOn(nodemirror.IdleWait)
	f.on(bumped())
}

// holds is the old mirror running and routed as before, with new image builds waiting.
func (f *fixture) holds(n *node) {
	f.t.Helper()
	eq(f.t, f.stamp(on(), gateway), n.runs(), "the old mirror runs")
	eq(f.t, 0, len(f.fake.CallsOf("stop")), f.fake.Calls())
	eq(f.t, routing, written(f.t, f.a.Written()), "a running command keeps its mirror")
	eq(f.t, nodemirror.HoldWaits, f.a.ReleaseWaits())
}

func TestAnIdleNodesMirrorIsReplacedAtOnce(t *testing.T) {
	f, n, c := busy(t)
	c.set("")

	f.on(bumped())

	eq(t, f.stamp(bumped(), gateway), n.runs())
	eq(t, "", f.a.ReleaseWaits())
}

func TestALongStepKeepsItsMirrorAndHoldsNothingUp(t *testing.T) {
	f, n, c := busy(t)
	for range 4 * 60 { // an hour
		f.on(bumped())
		f.untouched(n)
		f.goOn(15 * time.Second)
	}
	eq(t, 0, len(f.waitsTold()), "no step was told to wait")
	eq(t, 1, f.logged("steps and image builds go on meanwhile, until 2026-12-24T20:00:00Z, now "+stepRuns), f.logs.all())

	c.set("")
	f.on(bumped())

	eq(t, f.stamp(bumped(), gateway), n.runs())
	eq(t, "", f.a.ReleaseWaits())
	eq(t, 1, f.logged("stops its node mirror after 1h0m0s: no release step and no image build runs any more"), f.logs.all())
}

// The first look finds nothing, and a step starts before the hold is told.
func TestAStepThatStartsRightBeforeTheHoldKeepsItsMirror(t *testing.T) {
	f, n, c := busy(t)
	c.set("")
	c.looks(func() { c.set(stepRuns) }) // Busy answers what ran before its look

	f.on(bumped())

	f.goesOn(n)
	f.toldOfTheHoldAlone()
}

func TestNoHoldOutlastsAMinute(t *testing.T) {
	f, n, c := busy(t)
	c.set("")
	looks := 0
	c.looks(func() {
		if looks++; looks == 2 { // docker takes longer than the hold over it
			f.goOn(nodemirror.SwapMax)
			eq(t, "", f.a.ReleaseWaits())
		}
	})
	f.on(bumped())
	f.goesOn(n) // a step may run by now
	c.looks(nil)
	f.on(bumped())
	eq(t, f.stamp(bumped(), gateway), n.runs())
}

// The hold is on before the look that decides: an image build that asks later
// waits, and one that asked before is seen by the look.
func TestTheHoldIsOnBeforeItIsAskedWhatRuns(t *testing.T) {
	f, _, c := busy(t)
	c.set("")
	var said []string
	c.looks(func() { said = append(said, f.a.ReleaseWaits()) })

	f.on(bumped())

	eq(t, []string{"", nodemirror.HoldWaits}, said)
}

func TestAtTheLimitTheMirrorIsReplacedAlthoughAStepRuns(t *testing.T) {
	f, n, _ := busy(t)
	f.on(bumped())
	f.goOn(nodemirror.IdleWait - time.Second)
	f.on(bumped())
	f.untouched(n)
	f.goOn(time.Second)
	f.on(bumped())
	f.holds(n)
	f.goOn(nodemirror.HoldMax)

	f.on(bumped())

	eq(t, f.stamp(bumped(), gateway), n.runs())
	eq(t, "", f.a.ReleaseWaits())
	calls := f.fake.Calls()
	stop := indexOf(calls, is("stop", "-t", "10", mirrorName))
	truth(t, indexOf(calls, emptied) < stop, "unrouted, then stopped", calls)
	eq(t, 1, f.logged("stops its node mirror after 2h10m0s although "+stepRuns), f.logs.all())
}

// A node without an idle moment is drained: what runs ends first, for ten minutes at most.
func TestAtTheLimitTheMirrorGoesOnceWhatRunsHasEnded(t *testing.T) {
	f, n, c := busy(t)
	f.atTheLimit()
	for range 39 { // to 15 s before the end
		f.goOn(15 * time.Second)
		f.on(bumped())
		f.holds(n)
	}
	eq(t, 1, f.logged("no release step and no image build starts for 10 min at most, while "+stepRuns), f.logs.all())
	c.set("")

	f.on(bumped())

	eq(t, f.stamp(bumped(), gateway), n.runs())
	eq(t, "", f.a.ReleaseWaits())
	eq(t, 0, f.logged("may fail"), f.logs.all())
}

// A step of a minute is followed by the next one unless steps are held.
func TestOffOnANodeOfShortStepsCutsNone(t *testing.T) {
	f, n, c := busy(t)
	ends := time.Minute
	for at := time.Duration(0); n.runs() != ""; at += 15 * time.Second {
		truth(t, at <= nodemirror.ChangeWait+2*time.Minute, "it goes in the end", f.logs.all())
		if at >= ends {
			if f.a.ReleaseWaits() == "" {
				ends = at + time.Minute
			} else {
				c.set("")
			}
		}
		f.on(off())
		f.goOn(15 * time.Second)
	}
	eq(t, 0, f.logged("may fail"), f.logs.all())
	eq(t, "", f.a.ReleaseWaits())
}

// silentAbout has docker not say which image the mirror runs, while on.
func (f *fixture) silentAbout(on *bool) {
	f.fake.Func(func(args []string) (fakedocker.Answer, bool) {
		return fakedocker.Answer{Code: 1, Err: "timeout"}, *on && fakedocker.Key(args) == "inspect" && contains(args, "{{.Config.Image}}")
	})
}

func TestADockerThatDoesNotSayTheImageShortensNoWait(t *testing.T) {
	f, n, c := busy(t)
	silent := false
	f.silentAbout(&silent)
	f.on(bumped())
	f.goOn(20 * time.Minute)
	f.on(bumped())
	silent = true
	for range 60 { // longer than the wait and the hold of any other change
		f.on(bumped())
		f.untouched(n)
		f.goOn(15 * time.Second)
	}
	silent = false
	f.on(bumped())
	f.untouched(n)
	eq(t, 1, f.logged("steps and image builds go on meanwhile"), "one wait", f.logs.all())

	// and the way back is known
	c.set("")
	n.sick[newImg] = true
	silent = true
	f.on(bumped())
	f.untouched(n)
	silent = false
	f.on(bumped())
	eq(t, f.stamp(bumped(), gateway), n.runs())
	f.goOn(nodemirror.TrialMax)
	f.on(bumped())
	f.serves(n, on())
}

func TestADockerThatDoesNotSayTheImageKeepsTheHold(t *testing.T) {
	f, n, _ := busy(t)
	silent := false
	f.silentAbout(&silent)
	f.atTheLimit()
	silent = true
	f.goOn(nodemirror.HoldMax)
	f.on(bumped())
	f.holds(n)
	f.goOn(nodemirror.HoldGrace)
	f.on(bumped())
	f.goesOn(n)
}

// Run with -race.
func TestTheCheckAndTheLeasesReadBesideThePasses(t *testing.T) {
	f, _, c := busy(t)
	stop, done := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		m := bumped()
		for {
			select {
			case <-stop:
				return
			default:
				f.a.Check(context.Background(), &m)
				f.a.GitWaits(nil, protocol.LeaseEntry{})
				f.a.ReleaseWaits()
			}
		}
	}()
	for i := range 60 {
		c.set(stepRuns)
		if i%5 != 4 {
			c.set("")
		}
		m := bumped()
		if i%10 >= 5 {
			m = on()
		}
		f.on(m)
		f.goOn(15 * time.Second)
	}
	close(stop)
	<-done
}

// The old mirror's client may be gone.
func TestAChangeOfMoreThanTheImageWaitsForTenMinutes(t *testing.T) {
	f, n, _ := busy(t)
	rotated := bumped()
	rotated.ClientSecret = p("another-secret")
	f.on(rotated)
	f.goOn(nodemirror.ChangeWait - time.Second)
	f.on(rotated)
	f.untouched(n)
	f.goOn(time.Second)
	f.on(rotated)
	f.holds(n)
	f.goOn(nodemirror.HoldMax)
	f.on(rotated)
	eq(t, f.stamp(rotated, gateway), n.runs())
}

func TestAMirrorThatIsNotHealthyIsReplacedAtOnceEvenDuringAHold(t *testing.T) {
	f, n, _ := busy(t)
	f.atTheLimit()
	f.holds(n)
	n.set("exited")

	f.on(bumped())

	eq(t, f.stamp(bumped(), gateway), n.runs())
	eq(t, "", f.a.ReleaseWaits())
}

func TestTheFirstMirrorIsMadeAtOnce(t *testing.T) {
	f, n, _ := busy(t)
	n.mu.Lock()
	n.stamp = ""
	n.mu.Unlock()

	f.on(bumped())

	eq(t, f.stamp(bumped(), gateway), n.runs())
	eq(t, "", f.a.ReleaseWaits())
}

func TestAWantedImageThatChangesBackEndsTheHold(t *testing.T) {
	f, n, _ := busy(t)
	f.atTheLimit()
	f.holds(n)

	f.on(on())

	f.goesOn(n)
	f.toldOfTheHoldAlone()
	eq(t, 1, f.logged("release steps no longer wait for its node mirror, 0s after they were told to"), f.logs.all())

	// and a later replacement has its whole time
	f.goOn(nodemirror.IdleWait)
	f.on(bumped())
	f.goesOn(n)
}

func TestAWantedImageThatIsNotHereHoldsNothing(t *testing.T) {
	f, n, _ := busy(t)
	f.atTheLimit()
	f.holds(n)
	n.refuse("manifest unknown")
	third := on()
	third.Image = p(newImg + "-2")

	f.on(third)
	f.ended(1)

	f.goesOn(n)
	f.toldOfTheHoldAlone()
}

func TestARestartedRunnerWaitsAnewAndEndsAHoldThatWasOn(t *testing.T) {
	f, n, c := busy(t)
	f.atTheLimit()
	f.holds(n)
	f.a = f.area()
	f.a.UseReaders(c)

	f.on(bumped())
	f.goesOn(n)
	eq(t, []string{heldUntil2011, ""}, f.waitsTold())

	c.set("")
	f.on(bumped())
	eq(t, f.stamp(bumped(), gateway), n.runs())
}

// The runner ended after it had taken the old mirror away.
func TestARunnerRestartedInTheMiddleOfASwapMakesTheNewMirror(t *testing.T) {
	for what, left := range map[string]func(n *node){
		"removed": func(n *node) { n.stamp = "" },
		"stopped": func(n *node) { n.status = "exited" },
		"created": func(n *node) { n.status = "created" },
	} {
		f, n, c := busy(t)
		n.mu.Lock()
		if left(n); what == "created" {
			n.stamp, n.image = f.stamp(bumped(), gateway), newImg
		}
		n.mu.Unlock()
		f.a = f.area()
		f.a.UseReaders(c)

		f.on(bumped())

		eq(t, f.stamp(bumped(), gateway), n.runs(), what)
		eq(t, "running", n.status, what)
		eq(t, "", f.a.ReleaseWaits(), what)
	}
}

func TestTwoChangesShortlyAfterEachOtherMakeOneSwap(t *testing.T) {
	f, n, c := busy(t)
	third := on()
	third.Image = p(newImg + "-2")
	f.on(bumped())
	f.on(third) // is pulled
	f.ended(1)
	f.on(third)
	f.untouched(n)
	c.set("")

	f.on(third)

	eq(t, f.stamp(third, gateway), n.runs())
	eq(t, 1, len(f.fake.CallsOf("create")))
	eq(t, 1, len(f.stopsTold()))
}

func TestADockerThatIsSilentKeepsTheHoldForItsTimeOnly(t *testing.T) {
	f, n, _ := busy(t)
	f.atTheLimit()
	silent := true
	f.fake.Func(func(args []string) (fakedocker.Answer, bool) {
		if silent && fakedocker.Key(args) == "inspect" {
			return fakedocker.Answer{Code: 1, Err: "Cannot connect to the Docker daemon"}, true
		}
		return fakedocker.Answer{}, false
	})
	f.goOn((nodemirror.HoldMax + nodemirror.HoldGrace) / 2)
	f.on(bumped())
	eq(t, nodemirror.HoldWaits, f.a.ReleaseWaits())
	f.goOn((nodemirror.HoldMax + nodemirror.HoldGrace) / 2)
	eq(t, "", f.a.ReleaseWaits(), "over by the clock, before any pass")
	f.on(bumped())
	eq(t, "", f.a.ReleaseWaits())
	silent = false
	f.on(bumped())
	f.goesOn(n) // no second drain follows
}

func TestAPassThatHangsEndsItsHoldByTheClock(t *testing.T) {
	f, _, c := busy(t)
	in, out := make(chan struct{}), make(chan struct{})
	c.set("")
	looks := 0
	c.looks(func() {
		if looks++; looks == 2 { // the one during the hold
			close(in)
			<-out
		}
	})
	done := make(chan struct{})
	go func() { defer close(done); f.on(bumped()) }()
	<-in
	eq(t, nodemirror.HoldWaits, f.a.ReleaseWaits())
	f.goOn(nodemirror.SwapMax)
	eq(t, "", f.a.ReleaseWaits())
	close(out)
	<-done
}

func TestAPanicLeavesNoHoldOn(t *testing.T) {
	f, n, c := busy(t)
	f.atTheLimit()
	f.holds(n)
	c.looks(func() { panic("boom") })

	f.on(bumped())

	f.goesOn(n)
	f.toldOfTheHoldAlone()
}

func TestAMirrorWhoseRoutingCannotBeWithdrawnStaysAndHoldsNothing(t *testing.T) {
	f, n, c := busy(t)
	broken := true
	f.fake.Func(func(args []string) (fakedocker.Answer, bool) {
		return fakedocker.Answer{Code: 1, Err: "no space left on device"}, broken && emptied(args)
	})
	stays := func() {
		eq(t, f.stamp(on(), gateway), n.runs())
		eq(t, 0, len(f.fake.CallsOf("stop")), "the mirror was not stopped")
		eq(t, "", f.a.ReleaseWaits(), "steps and image builds go on")
	}
	f.atTheLimit()
	f.goOn(nodemirror.HoldMax)
	f.on(bumped())
	stays()
	f.goOn(15 * time.Second)
	f.on(bumped())
	stays() // not held at every look from now on
	c.set("")
	f.on(bumped())
	stays()

	broken = false
	f.on(bumped())
	eq(t, f.stamp(bumped(), gateway), n.runs())
}

func TestOffWaitsForTheStepsToo(t *testing.T) {
	f, n, c := busy(t)
	f.on(off())
	eq(t, f.stamp(on(), gateway), n.runs())
	eq(t, "", f.a.ReleaseWaits())
	eq(t, "", written(t, f.a.Written()), "the workspaces clone from githost already")
	c.set("")
	f.on(off())
	eq(t, "", n.runs())
	eq(t, "", f.a.ReleaseWaits())
}

func TestOffAtTheLimitGoesOn(t *testing.T) {
	f, n, _ := busy(t)
	f.on(off())
	f.goOn(nodemirror.ChangeWait)
	f.on(off())
	eq(t, f.stamp(on(), gateway), n.runs())
	eq(t, nodemirror.HoldWaits, f.a.ReleaseWaits())
	f.goOn(nodemirror.HoldMax)
	f.on(off())
	eq(t, "", n.runs())
	eq(t, "", f.a.ReleaseWaits())
}

func TestDuringAHoldAnImageBuildWaitsAndNoOtherLease(t *testing.T) {
	f, _, c := busy(t)
	f.atTheLimit()
	build := protocol.LeaseEntry{LeaseID: "l2", SlotType: protocol.SlotImageBuild}
	eq(t, nodemirror.HoldWaits, f.a.GitWaits(slots.ImageBuild, build))
	for _, kind := range []protocol.SlotType{protocol.SlotWorkspace, protocol.SlotRelease} {
		entry := protocol.LeaseEntry{LeaseID: "l3", SlotType: kind}
		eq(t, "", f.a.GitWaits(slots.For(entry), entry), kind)
	}
	f.on(bumped())
	eq(t, 0, f.kickedAll)
	c.set("")
	f.on(bumped())
	eq(t, 1, f.kickedAll, "made once the hold is over")
	eq(t, "", f.a.GitWaits(slots.ImageBuild, build))
}

func TestTheCheckSaysWhatTheMirrorsEndWaitsFor(t *testing.T) {
	f, _, c := busy(t)
	m := bumped()
	f.on(m)
	r := f.check(&m)
	truth(t, r.OK)
	truth(t, strings.Contains(r.Detail, "to be replaced since 2026-12-24T18:00:00Z in an idle moment, steps go on until 2026-12-24T20:00:00Z, now "+stepRuns), r.Detail)
	eq(t, any(map[string]any{"since": "2026-12-24T18:00:00Z", "until": "2026-12-24T20:00:00Z", "waits": stepRuns}), r.Data["replacement"])
	eq(t, nil, r.Data["hold"])

	f.goOn(nodemirror.IdleWait)
	f.on(m)
	r = f.check(&m)
	truth(t, strings.Contains(r.Detail, "no image build starts while "+stepRuns), r.Detail)
	eq(t, any(map[string]any{"since": "2026-12-24T20:00:00Z", "waits": stepRuns}), r.Data["hold"])

	c.set("")
	f.on(m)
	f.on(m)
	for _, key := range []string{"hold", "replacement", "failedImage"} {
		eq(t, nil, f.check(&m).Data[key], key)
	}
}

// qits-5579: the look that is to end the drain takes longer than the hold, so a step may have started.
func TestAMirrorIsNeverStoppedOnceItsHoldHasRunOut(t *testing.T) {
	for _, ends := range []string{"", stepRuns} {
		f, n, c := busy(t)
		f.atTheLimit()
		f.goOn(nodemirror.HoldMax - time.Second)
		c.looks(func() { f.goOn(2 * time.Minute); c.set(ends) })

		f.on(bumped())

		eq(t, 0, len(f.fake.CallsOf("stop")), "then runs", ends)
		f.goesOn(n)
	}
}

// qits-5579: the old mirror serves, so the node works before it is drained again.
func TestAfterADrainThatRanOutStepsGoOnForAWholeNewWait(t *testing.T) {
	f, n, c := busy(t)
	f.atTheLimit()
	f.holds(n)
	c.looks(func() { f.goOn(nodemirror.HoldMax + nodemirror.HoldGrace) })
	f.on(bumped())
	f.goesOn(n)
	c.looks(nil)

	f.on(bumped()) // the new wait begins
	for range 2*4*60 - 1 {
		f.goOn(15 * time.Second)
		f.on(bumped())
		f.goesOn(n)
	}
	f.goOn(15 * time.Second)
	f.on(bumped())
	f.holds(n)
}

// silentWhen has docker not answer the calls which names, while on.
func (f *fixture) silentWhen(on *bool, which func(key string, args []string) bool) {
	f.fake.Func(func(args []string) (fakedocker.Answer, bool) {
		return fakedocker.Answer{Code: 1, Err: "Error response from daemon: context deadline exceeded"}, *on && which(fakedocker.Key(args), args)
	})
}

// qits-5579: of the network, or of the wanted image.
func TestOneInspectThatFailsEndsNoWaitAndTakesNoRoutingBack(t *testing.T) {
	for what, key := range map[string]string{"network": "network-inspect", "image": "image-inspect"} {
		f, n, _ := busy(t)
		silent := false
		f.silentWhen(&silent, func(k string, _ []string) bool { return k == key })
		fails := func(m protocol.NodeMirror) {
			t.Helper()
			silent = true
			f.on(m)
			silent = false
			eq(t, f.stamp(on(), gateway), n.runs(), what)
			eq(t, routing, written(t, f.a.Written()), what)
			eq(t, nodemirror.NodeGitURL(gateway), f.a.LeaseGit(), what)
			f.a.PullEnded()
			eq(t, 0, f.pulls(), what, "no needless pull")
		}
		fails(on()) // no replacement is wanted
		f.untouched(n)

		f.on(bumped())
		f.goOn(nodemirror.IdleWait / 2)
		fails(bumped())
		f.untouched(n)
		f.goOn(nodemirror.IdleWait / 2)
		f.on(bumped())
		f.holds(n) // the wait was not begun anew

		f.goOn(time.Minute)
		fails(bumped())
		f.holds(n)
		f.goOn(nodemirror.HoldMax - time.Minute)
		f.on(bumped())
		eq(t, f.stamp(bumped(), gateway), n.runs(), what, "nor was the drain")
	}
}

func TestAnInspectOfTheBuildNetworkThatFailsTakesNoRoutingBack(t *testing.T) {
	f, n := running(t)
	n.images[mirrorImg] = true
	f.on(gitAndImages())
	f.on(gitAndImages())
	eq(t, "", f.a.ReleaseWaits())
	silent := true
	f.silentWhen(&silent, func(k string, args []string) bool { return k == "network-inspect" && contains(args, buildNet) })
	f.on(gitAndImages())
	eq(t, "", f.a.ReleaseWaits())
	silent = false
	f.plane.answer = "docker did not answer"
	f.on(gitAndImages())
	eq(t, "", f.a.ReleaseWaits())
	eq(t, routing, written(t, f.a.Written()))
}

// qits-5579: each inspect of the lease network alone; the second asks for its gateway.
func TestOneInspectOfTheLeaseNetworkThatFailsEndsNoWait(t *testing.T) {
	for nth := 1; nth <= 2; nth++ {
		f, n, _ := busy(t)
		silent, seen := false, 0
		f.silentWhen(&silent, func(key string, _ []string) bool {
			if key == "network-inspect" {
				seen++
			}
			return key == "network-inspect" && seen == nth
		})
		f.on(bumped())
		f.goOn(nodemirror.IdleWait / 2)
		silent, seen = true, 0
		f.on(bumped())
		silent = false
		truth(t, seen >= nth, seen)
		f.untouched(n)
		f.goOn(nodemirror.IdleWait / 2)
		f.on(bumped())
		f.holds(n) // the wait was not begun anew
	}
}

// qits-5579: else a busy node might never come to its drain.
func TestAShortHoldThatAStepEndsDoesNotBeginTheWaitAnew(t *testing.T) {
	f, n, c := busy(t)
	f.on(bumped())
	f.goOn(nodemirror.IdleWait / 2)
	c.set("")
	c.looks(func() { c.set(stepRuns) }) // Busy answers what ran before its look
	f.on(bumped())
	c.looks(nil)
	f.goesOn(n)
	f.toldOfTheHoldAlone()

	f.goOn(nodemirror.IdleWait / 2)
	f.on(bumped())
	f.holds(n)
}
