package nodemirror_test

import (
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/qits-system-golib/protocol"

	"qits.wohlben.eu/qits-system-runner-godaemon/internal/leases/fakedocker"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/nodemirror"
)

// qits-5518: the step daemons read from the routing volume when a step waits for the mirror.

const (
	// busy()'s clock begins at 18:00. The hold of a reset and that at a limit are 11 minutes, a swap's is one (qits-5569).
	heldUntil1811 = `{"reason":"` + nodemirror.HoldWaits + `","until":"2026-12-24T18:11:00Z"}`
	heldUntil1801 = `{"reason":"` + nodemirror.HoldWaits + `","until":"2026-12-24T18:01:00Z"}`
	swapUntil1805 = `{"reason":"` + nodemirror.HoldWaits + `","until":"2026-12-24T18:05:00Z"}`
	heldUntil2011 = `{"reason":"` + nodemirror.HoldWaits + `","until":"2026-12-24T20:11:00Z"}`
	notServed     = `{"reason":"the node mirror does not serve its git yet; a release step or an image build reads through it only, so it waits","until":"`
)

// waitsTold is every content written to release-waits, in order.
func (f *fixture) waitsTold() []string {
	var out []string
	for _, c := range f.runsWith(nodemirror.ReleaseWaitsArg0) {
		out = append(out, envOf(c, nodemirror.ReleaseWaitsEnv))
	}
	return out
}

// stopsTold is every content written to mirror-stopped, in order.
func (f *fixture) stopsTold() []string {
	var out []string
	for _, c := range f.runsWith(nodemirror.StoppedArg0) {
		out = append(out, envOf(c, nodemirror.StoppedEnv))
	}
	return out
}

func tells(content string) func([]string) bool {
	return func(c []string) bool { return contains(c, nodemirror.ReleaseWaitsEnv+"="+content) }
}

func tellsStop(c []string) bool { return contains(c, nodemirror.StoppedArg0) }

var stops = is("stop", "-t", "10", mirrorName)

// toldOfTheHoldAlone is one hold told and taken back, and no other helper run.
func (f *fixture) toldOfTheHoldAlone() {
	f.t.Helper()
	told := f.waitsTold()
	eq(f.t, 2, len(told), told)
	truth(f.t, strings.Contains(told[0], nodemirror.HoldWaits) && told[1] == "", told)
	eq(f.t, 2, len(f.fake.CallsOf("run")), f.fake.Calls())
}

// sick has the old mirror run, but not healthy.
func (f *fixture) sick(n *node) {
	old := n.runs()
	f.fake.Func(func(args []string) (fakedocker.Answer, bool) {
		sick := fakedocker.Key(args) == "inspect" && args[len(args)-1] == mirrorName && n.runs() == old
		return fakedocker.Answer{Out: old + "|running|unhealthy\n"}, sick
	})
}

// breaks has every write of what the steps are told fail while on.
func (f *fixture) breaks(on *bool) {
	f.fake.Func(func(args []string) (fakedocker.Answer, bool) {
		tell := contains(args, nodemirror.ReleaseWaitsArg0) || contains(args, nodemirror.StoppedArg0)
		return fakedocker.Answer{Code: 1, Err: "no space left on device"}, *on && tell
	})
}

func TestTheStepsAreToldToWaitBeforeItIsLookedWhatRuns(t *testing.T) {
	f, _, c := busy(t)
	c.set("")
	var told []string
	c.looks(func() { told = f.waitsTold() })

	f.on(bumped())

	eq(t, []string{heldUntil1801}, told)
	write := f.runsWith(nodemirror.ReleaseWaitsArg0)[0]
	truth(t, contains(write, nodeGitVol+":/node-git"), write)
	truth(t, contains(write, nodemirror.WriteScript(nodemirror.ReleaseWaitsEnv, "release-waits")), "whole, then renamed", write)
}

func TestAnIdleNodesStepsAreToldBeforeTheMirrorIsStoppedAndAreFreeOnceTheNewOneIsRouted(t *testing.T) {
	f, _, c := busy(t)
	f.tick = 0 // it reads exact times
	c.set("")

	f.on(bumped())

	calls := f.since(0)
	wait, stopTold, stop := indexOf(calls, tells(swapUntil1805)), indexOf(calls, tellsStop), indexOf(calls, stops)
	routed := indexOf(calls, func(c []string) bool { return contains(c, nodemirror.ContentEnv+"="+routing) })
	free := indexOf(calls, tells(""))
	truth(t, 0 <= wait && wait < stopTold && stopTold < stop && stop < routed && routed < free, wait, stopTold, stop, routed, free)
	eq(t, []string{heldUntil1801, swapUntil1805, ""}, f.waitsTold())
	eq(t, []string{"2026-12-24T18:00:00Z"}, f.stopsTold())
}

func TestTheStepsWaitUntilTheNewMirrorIsRoutedAndALongWaitIsToldAnew(t *testing.T) {
	f, _, c := busy(t)
	f.tick = 0 // it reads exact times
	c.set("")
	f.probe.answer(ready, refused)

	f.on(bumped())
	want := []string{heldUntil1801, swapUntil1805, notServed + `2026-12-24T18:05:00Z"}`}
	eq(t, want, f.waitsTold())

	f.goOn(150 * time.Second)
	f.on(bumped())
	eq(t, want, f.waitsTold(), "half of the time is left")
	f.goOn(15 * time.Second)
	f.on(bumped())
	want = append(want, notServed+`2026-12-24T18:07:45Z"}`)
	eq(t, want, f.waitsTold())

	f.probe.answer(ready, nodemirror.ProbeAnswer{OK: true})
	f.on(bumped())
	eq(t, append(want, ""), f.waitsTold())
	eq(t, "", f.a.ReleaseWaits())
}

func TestAPassWithNothingToTellStartsNoHelperAndTheFirstOneClearsWhatADeadRunnerLeft(t *testing.T) {
	f, n := running(t)
	f.on(on())
	f.untouched(n)

	f.a = f.area()
	f.on(on())
	eq(t, []string{""}, f.waitsTold())
	f.fake.Reset()
	f.on(on())
	f.untouched(n)
}

// The hold has less than a minute left then, and the new mirror may take longer.
func TestAtTheLimitTheStepsAreToldToWaitForTheNewMirrorToo(t *testing.T) {
	f, _, _ := busy(t)
	f.tick = 0 // it reads exact times
	f.atTheLimit()
	f.goOn(nodemirror.HoldMax)

	f.on(bumped())

	longer := `{"reason":"` + nodemirror.HoldWaits + `","until":"2026-12-24T20:15:00Z"}`
	eq(t, []string{heldUntil2011, longer, ""}, f.waitsTold())
	eq(t, []string{"2026-12-24T20:10:00Z"}, f.stopsTold())
	calls := f.since(0)
	wait, stopTold, stop := indexOf(calls, tells(longer)), indexOf(calls, tellsStop), indexOf(calls, stops)
	truth(t, 0 <= wait && wait < stopTold && stopTold < stop, wait, stopTold, stop)
}

func TestTheStepsAreToldOfTheEndOfAMirrorThatIsNotHealthyWithoutAHold(t *testing.T) {
	f, n, c := busy(t)
	asked := false
	c.looks(func() { asked = true })
	f.sick(n)

	f.on(bumped())

	eq(t, f.stamp(bumped(), gateway), n.runs(), "replaced in the same pass")
	truth(t, !asked, "it waits for nothing")
	calls := f.since(0)
	wait, stopTold, stop := indexOf(calls, tells(notServed+`2026-12-24T18:05:00Z"}`)), indexOf(calls, tellsStop), indexOf(calls, stops)
	truth(t, 0 <= wait && wait < stopTold && stopTold < stop, wait, stopTold, stop)
	eq(t, "", f.waitsTold()[len(f.waitsTold())-1])
}

func TestAResetAndOffTellTheStepsBeforeTheStopToo(t *testing.T) {
	for what, pass := range map[string]func(f *fixture){
		"reset": func(f *fixture) { cfg := on(); f.converge(&cfg, resets(1, 0, 0)) },
		"off":   func(f *fixture) { f.on(off()) },
	} {
		held := heldUntil1811
		if what == "off" {
			held = heldUntil1801
		}
		f, _, c := busy(t)
		c.set("")
		pass(f)
		calls := f.since(0)
		wait, stopTold, stop := indexOf(calls, tells(held)), indexOf(calls, tellsStop), indexOf(calls, stops)
		truth(t, 0 <= wait && wait < stopTold && stopTold < stop, what, wait, stopTold, stop)
		eq(t, []string{held, ""}, f.waitsTold(), what)
	}
}

func TestAMirrorThatHadExitedIsNotToldAsStopped(t *testing.T) {
	f, n, _ := busy(t)
	n.set("exited")

	f.on(bumped())

	eq(t, f.stamp(bumped(), gateway), n.runs())
	eq(t, 0, len(f.stopsTold()), "no step read through it")
}

func TestAWriteToTheStepsThatFailsDelaysNothingAndIsWarnedOfOnce(t *testing.T) {
	f, n, c := busy(t)
	broken := true
	f.breaks(&broken)
	f.atTheLimit()
	for range 3 {
		f.on(bumped())
		f.holds(n)
	}
	c.set("")

	f.on(bumped())

	eq(t, f.stamp(bumped(), gateway), n.runs())
	eq(t, routing, written(t, f.a.Written()))
	eq(t, "", f.a.ReleaseWaits())
	eq(t, 1, f.logged("could not write "+nodeGitVol+"/release-waits: no space left on device"), f.logs.all())
	eq(t, 1, f.logged("could not write "+nodeGitVol+"/mirror-stopped: no space left on device"), f.logs.all())

	broken = false
	f.fake.Reset()
	f.on(bumped())
	eq(t, []string{""}, f.waitsTold(), "written once it can be")
}

func TestWhatAHelperThatTimedOutMayWriteLateIsWrittenOver(t *testing.T) {
	f := newFixtureWithin(t, 50*time.Millisecond)
	f.mirrorIs(f.stamp(on(), gateway), "running", "healthy")
	f.fake.Hang("run-rm+"+nodemirror.ReleaseWaitsArg0, time.Second)
	f.on(on())
	eq(t, "", f.a.ReleaseWaits())
	f.fake.Hang("run-rm+"+nodemirror.ReleaseWaitsArg0, 0)
	f.fake.Reset()
	for range nodemirror.LeftHelperLooks + 2 {
		f.on(on())
	}
	eq(t, nodemirror.LeftHelperLooks, len(f.waitsTold()))
}

// qits-5579: until the file was emptied, not until the new container started.
func TestTheLogSaysHowLongTheStepsWereToldToWait(t *testing.T) {
	f, _, c := busy(t)
	f.tick = 0
	c.set("")
	f.probe.answer(ready, refused)
	f.on(bumped())
	const line = "release steps no longer wait for its node mirror, "
	eq(t, 0, f.logged("no longer wait"), f.logs.all())
	f.goOn(21 * time.Second)
	f.probe.answer(ready, nodemirror.ProbeAnswer{OK: true})
	f.on(bumped())
	eq(t, 1, f.logged(line+"21s after they were told to"), f.logs.all())
	f.on(bumped())
	eq(t, 1, f.logged("no longer wait"), "once", f.logs.all())
}

func TestTheLoggedTimeEndsWithTheFilesOwnAndAWriteThatFailsEndsNothing(t *testing.T) {
	for late, want := range map[time.Duration]string{2 * time.Minute: "2m0s", 7 * time.Minute: "5m0s"} {
		f, _, c := busy(t)
		f.tick = 0
		c.set("")
		broken := false
		f.breaks(&broken)
		f.probe.answer(ready, refused)
		f.on(bumped())
		f.probe.answer(ready, nodemirror.ProbeAnswer{OK: true})
		broken = true
		f.on(bumped())
		eq(t, 0, f.logged("no longer wait"), f.logs.all())
		f.goOn(late)
		broken = false
		f.on(bumped())
		eq(t, 1, f.logged("no longer wait for its node mirror, "+want+" after"), f.logs.all())
	}
}

func TestARunnerThatDidNotTellTheStepsToWaitLogsNoEndOfIt(t *testing.T) {
	f, _ := running(t)
	f.a = f.area()
	f.on(on())
	eq(t, []string{""}, f.waitsTold())
	eq(t, 0, f.logged("no longer wait"), f.logs.all())
}

// qits-5623: the file is the runner's before until the routing is decided, but for a hold of this one.
func TestAHoldOfANewRunnerIsTakenBackAlsoBeforeItsFirstGoodLook(t *testing.T) {
	for _, fails := range []bool{false, true} { // the write of the hold, which may have reached the file
		f, n, c := busy(t)
		silent, broken := false, fails
		f.restarted(c, &silent, func(key string, args []string) bool { return key == "inspect" && args[len(args)-1] == mirrorName })
		f.breaks(&broken)
		c.set("")
		looks := 0
		c.looks(func() {
			if looks++; looks == 1 {
				c.set(stepRuns) // Busy answers what ran before its look
			} else {
				silent, broken = true, false
			}
		})

		f.on(bumped())

		eq(t, 2, looks)
		eq(t, []string{heldUntil1801, ""}, f.waitsTold(), fails)
		eq(t, 0, len(f.wrote()), "the routing is not decided")
		eq(t, f.stamp(on(), gateway), n.runs())
		f.on(bumped())
		eq(t, 2, len(f.waitsTold()), "once")
	}
}

// qits-5623
func TestAResetsHoldOfANewRunnerIsTakenBackAlsoBeforeItsFirstGoodLook(t *testing.T) {
	f, _, c := busy(t)
	silent := true
	f.restarted(c, &silent, ofNetworks)
	c.reads("a step that publishes")
	f.asksReset()
	eq(t, []string{heldUntil1811}, f.waitsTold())

	f.on(on()) // it is asked for no more

	eq(t, []string{heldUntil1811, ""}, f.waitsTold())
	eq(t, 0, len(f.wrote()), "the routing is not decided")
}

// qits-5579: each end is logged with its own time.
func TestASecondSwapOfOneRunnerIsLoggedWithItsOwnTime(t *testing.T) {
	f, _ := idle(t)
	f.tick = 0
	swap := func(m protocol.NodeMirror, took time.Duration) {
		f.probe.answer(ready, refused)
		f.on(m)
		f.goOn(took)
		f.probe.answer(ready, nodemirror.ProbeAnswer{OK: true})
		f.on(m)
	}
	swap(bumped(), 21*time.Second)
	f.goOn(time.Hour)
	swap(on(), 33*time.Second)
	for _, took := range []string{"21s", "33s"} {
		eq(t, 1, f.logged("no longer wait for its node mirror, "+took+" after they were told to"), f.logs.all())
	}
}

// qits-5579: the reason is written more than once meanwhile, and the time counts from the first.
func TestTheLoggedTimeOfADrainIsTheWholeOfIt(t *testing.T) {
	f, _, c := busy(t)
	f.tick = 0
	f.atTheLimit()
	for range 16 {
		f.goOn(15 * time.Second)
		f.on(bumped())
	}
	c.set("")
	f.probe.answer(ready, refused)
	f.on(bumped())
	f.goOn(20 * time.Second)
	f.probe.answer(ready, nodemirror.ProbeAnswer{OK: true})
	f.on(bumped())
	truth(t, len(f.waitsTold()) > 2, f.waitsTold())
	eq(t, 1, f.logged("no longer wait for its node mirror, 4m20s after they were told to"), f.logs.all())
}

// qits-5623: a first look that takes the mirror away has decided the routing.
func TestARestartedRunnerThatReplacesASickMirrorAtItsFirstLookTellsTheStepsBeforeTheStop(t *testing.T) {
	f, n, c := busy(t)
	f.tick = 0
	silent := false
	f.restarted(c, &silent, ofNetworks)
	f.sick(n)

	f.on(bumped())

	eq(t, f.stamp(bumped(), gateway), n.runs(), "replaced in the same pass")
	calls := f.since(0)
	wait, stop := indexOf(calls, tells(notServed+`2026-12-24T18:05:00Z"}`)), indexOf(calls, stops)
	truth(t, 0 <= wait && wait < stop, wait, stop)
	eq(t, "", f.waitsTold()[len(f.waitsTold())-1])
}
