package nodemirror_test

import (
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/qits-system-golib/protocol"

	"qits.wohlben.eu/qits-system-runner-godaemon/internal/leases"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/leases/fakedocker"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/leases/slots"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/nodemirror"
)

// qits-5511: a reset interrupts the releases, and waits for everything else.

var thePreparer = leases.Interruptible{LeaseID: "l1", ContainerID: "c1", What: "the release preparer (lease l1)"}

func (c *readers) reads(first string, readers ...leases.Interruptible) {
	c.mu.Lock()
	c.reading = leases.Reading{First: first, Go: readers}
	c.mu.Unlock()
}

// asksReset is a pass with a git reset asked for.
func (f *fixture) asksReset() { cfg := on(); f.converge(&cfg, resets(1, 0, 0)) }

func (f *fixture) waitsFor(option string) string {
	f.t.Helper()
	cfg := on()
	all, _ := f.check(&cfg).Data["resetWaits"].(map[string]any)
	one, _ := all[option].(map[string]any)
	why, _ := one["waits"].(string)
	return why
}

func releaseWaits(f *fixture) string {
	e := protocol.LeaseEntry{LeaseID: "l1", SlotType: protocol.SlotRelease}
	return f.a.GitWaits(slots.For(e), e)
}

// The holder of the mount never goes by itself: before, the reset waited for good.
func TestAResetInterruptsAPermanentHolderAndIsDoneWithinTwoMinutes(t *testing.T) {
	f, n, c := busy(t)
	c.reads("", thePreparer)
	began := f.now()

	f.asksReset()
	f.holds(n)
	eq(t, 1, c.interrupted)
	eq(t, protocol.NodeMirrorResets{}, f.a.Applied())
	eq(t, nodemirror.ResetWaits, releaseWaits(f), "none is made between the end and the reset")
	eq(t, "it interrupts the release preparer (lease l1)", f.waitsFor("git"))

	c.reads("") // its container is gone
	f.goOn(15 * time.Second)
	f.asksReset()
	eq(t, *resets(1, 0, 0), f.a.Applied())
	eq(t, "", f.waitsFor("git"))
	eq(t, "", f.a.ReleaseWaits())
	eq(t, "", releaseWaits(f))
	eq(t, 1, f.kickedAll, "the releases go on")
	truth(t, f.now().Sub(began) < 2*time.Minute)
}

func TestAResetNeverInterruptsAnythingElseAndSaysWhatItWaitsFor(t *testing.T) {
	f, n, c := busy(t)
	c.never = []string{"workspace lease l9 in ws9"}
	c.reads("", thePreparer)
	for range 3 {
		f.asksReset()
		f.goOn(time.Hour)
	}
	f.untouched(n)
	eq(t, 0, c.interrupted, "nor a release, for nothing")
	eq(t, "", f.a.ReleaseWaits(), "releases go on meanwhile")
	eq(t, "", releaseWaits(f))
	const why = "it waits for the end of workspace lease l9 in ws9, which mounts it and is not interrupted"
	eq(t, why, f.waitsFor("git"))
	cfg := on()
	r := f.check(&cfg)
	truth(t, r.OK && strings.Contains(r.Detail, "the reset of its git is not done since 2026-12-24T18:00:00Z: "+why), r.Detail)

	c.never = nil
	f.asksReset()
	eq(t, 1, c.interrupted)
}

func TestAStepThatPublishesEndsFirstForTenMinutesAtMost(t *testing.T) {
	f, n, c := busy(t)
	c.reads("a step in lease l1 publishes", thePreparer)
	f.asksReset()
	f.holds(n)
	eq(t, "it waits for 10 min at most, as a step in lease l1 publishes", f.waitsFor("git"))
	f.goOn(nodemirror.HoldMax - time.Second)
	f.asksReset()
	eq(t, 0, c.interrupted)
	f.goOn(time.Second)
	f.asksReset()
	eq(t, 1, c.interrupted)
	eq(t, 1, f.logged("waits no longer for a reset"), f.logs.all())
	c.reads("")
	f.goOn(15 * time.Second)
	f.asksReset()
	eq(t, *resets(1, 0, 0), f.a.Applied())
}

// awaitsPerson is what a person would have to rerun.
func (c *readers) awaitsPerson(what string, readers ...leases.Interruptible) {
	c.mu.Lock()
	c.reading = leases.Reading{Person: what, Go: readers}
	c.mu.Unlock()
}

const aBuild = "a step in lease l1 builds or pushes an image"

// A build has its whole hour, and the steps of other releases start until its last ten minutes.
func TestAReleaseImagesBuildEndsFirstForAnHourAtMost(t *testing.T) {
	f, n, c := busy(t)
	c.awaitsPerson(aBuild, thePreparer)
	for at := time.Duration(0); at < nodemirror.ResetMax-nodemirror.HoldMax; at += 5 * time.Minute {
		f.asksReset()
		f.untouched(n)
		eq(t, "", releaseWaits(f), at)
		eq(t, "", f.a.ReleaseWaits(), at)
		f.goOn(5 * time.Minute)
	}
	eq(t, "it waits for 60 min at most, as "+aBuild, f.waitsFor("git"))
	f.asksReset()
	eq(t, nodemirror.ResetWaits, releaseWaits(f), "the last ten minutes")
	f.goOn(nodemirror.HoldMax - time.Second)
	f.asksReset()
	eq(t, 0, c.interrupted)
	f.goOn(time.Second)
	f.asksReset()
	eq(t, 1, c.interrupted)
}

func TestABuildThatEndsLetsTheResetGoOnAtOnce(t *testing.T) {
	f, _, c := busy(t)
	c.awaitsPerson(aBuild, thePreparer)
	f.asksReset()
	f.goOn(20 * time.Minute)
	c.reads("", thePreparer)
	f.asksReset()
	eq(t, 1, c.interrupted)
	c.reads("")
	f.asksReset()
	eq(t, *resets(1, 0, 0), f.a.Applied())
}

func TestAnImageBuildLeaseThatDoesNotEndDoesNotStopTheResetAtTheLimit(t *testing.T) {
	f, _, c := busy(t)
	c.awaitsPerson("image build l2 runs")
	f.asksReset()
	f.goOn(nodemirror.ResetMax - nodemirror.HoldMax)
	f.asksReset()
	eq(t, protocol.NodeMirrorResets{}, f.a.Applied())
	f.goOn(nodemirror.HoldMax)
	f.asksReset()
	eq(t, *resets(1, 0, 0), f.a.Applied())
}

// failsAt has the docker call that match knows fail while broken.
func (f *fixture) failsAt(broken *bool, match func([]string) bool) {
	f.fake.Func(func(a []string) (fakedocker.Answer, bool) {
		return fakedocker.Answer{Code: 1, Err: "Error response from daemon: it does not go"}, *broken && match(a)
	})
}

// The releases are back once the hold is over; before, each look ended them again.
func TestAResetThatFailsAfterTheReleasesWentInterruptsThemOnce(t *testing.T) {
	for name, match := range map[string]func([]string) bool{
		"unroute":   emptied,
		"directory": func(a []string) bool { return contains(a, nodemirror.EmptyArg0) },
		"volume":    func(a []string) bool { return fakedocker.Key(a) == "volume-rm" && a[len(a)-1] == stateVol },
		"mirror":    func(a []string) bool { return fakedocker.Key(a) == "rm" },
	} {
		t.Run(name, func(t *testing.T) {
			f, _, c := busy(t)
			broken := true
			f.failsAt(&broken, match)
			c.reads("", thePreparer)
			remade := false
			for range 4 * 30 { // half an hour
				before := c.interrupted
				f.asksReset()
				switch {
				case c.interrupted > before:
					c.reads("")
				case !remade && releaseWaits(f) == "":
					remade = true
					c.reads("", thePreparer)
				}
				f.goOn(15 * time.Second)
			}
			eq(t, 1, c.interrupted)
			truth(t, remade, "the releases go on")
			eq(t, protocol.NodeMirrorResets{}, f.a.Applied())
			truth(t, strings.Contains(f.waitsFor("git"), "it is not tried again before"), f.waitsFor("git"))

			// a person asks once more, and docker works again
			broken = false
			cfg := on()
			f.converge(&cfg, resets(2, 0, 0))
			eq(t, 2, c.interrupted)
			c.reads("")
			f.converge(&cfg, resets(2, 0, 0))
			eq(t, *resets(2, 0, 0), f.a.Applied())
		})
	}
}

// A reset that never works, on a node where nobody is in its way: one hold and
// ten minutes of tries for each pause, not a hold and a stopped mirror each pass.
func TestAResetThatKeepsFailingHoldsAnIdleNodeForTenMinutesOnly(t *testing.T) {
	for option, volume := range map[string]string{"git": stateVol, "artifacts": artsVol} {
		f, _, c := busy(t)
		f.tick = 20 * time.Millisecond
		broken, tries := true, 0
		f.failsAt(&broken, func(a []string) bool {
			hit := fakedocker.Key(a) == "volume-rm" && a[len(a)-1] == volume
			if hit {
				tries++
			}
			return hit
		})
		c.reads("")
		asked := map[string]*protocol.NodeMirrorResets{"git": resets(1, 0, 0), "artifacts": resets(0, 1, 0)}[option]
		cfg, held, stops := on(), 0, 0
		for pass := range 4 * 55 { // minutes, the pause is an hour
			f.converge(&cfg, asked)
			if f.a.ReleaseWaits() != "" || releaseWaits(f) != "" {
				held++
			}
			if pass == 4*11 {
				stops = len(f.fake.CallsOf("stop"))
			}
			f.goOn(15 * time.Second)
		}
		truth(t, held > 30 && held <= 41, option, "held after passes", held)
		truth(t, tries > 30 && tries <= 41, option, "tries", tries)
		eq(t, stops, len(f.fake.CallsOf("stop")), "the mirror runs on in the pause")
		eq(t, 2, f.logged("could not reset its node"), "the failure, and the pause")
		eq(t, 1, f.logged("INFO system-runner could not reset its node"), "the failure retries at INFO")
		eq(t, 1, f.logged("WARN system-runner could not reset its node"), "the pause warns")
		eq(t, 1, f.logged("and paused it; check Docker and the containers holding the volume on this node:"), "actionable pause warning")
		f.goOn(nodemirror.ResetPause)
		broken = false
		f.converge(&cfg, asked)
		eq(t, *asked, f.a.Applied())
	}
}

// After an interruption one look that docker did not answer looks like an image that is not here.
func TestOneFailedLookAfterTheInterruptionCostsNoPause(t *testing.T) {
	f, _, c := busy(t)
	c.reads("", thePreparer)
	f.asksReset()
	c.mu.Lock()
	c.reading = leases.Reading{Blocked: []string{"x, as its next container's image is not on the node yet"}}
	c.mu.Unlock()
	f.goOn(15 * time.Second)
	f.asksReset()
	eq(t, nodemirror.ResetWaits, releaseWaits(f))
	eq(t, 0, c.spared)
	c.reads("")
	f.goOn(15 * time.Second)
	f.asksReset()
	eq(t, *resets(1, 0, 0), f.a.Applied())
}

func TestEachNewReasonOfAResetIsLoggedOnce(t *testing.T) {
	f, _, c := busy(t)
	for range 3 {
		c.never = []string{"workspace lease l9 in ws9"}
		f.asksReset()
		c.never = []string{"container somebodys"}
		f.asksReset()
	}
	eq(t, 1, f.logged("INFO system-runner could not reset its node git mirror yet (generation 1), it tries again at the next look: it waits for the end of workspace lease l9"))
	eq(t, 1, f.logged("INFO system-runner could not reset its node git mirror yet (generation 1), it tries again at the next look: it waits for the end of container somebodys"))
	eq(t, 0, f.logged("WARN system-runner could not reset its node"), "normal waits never warn")
	eq(t, 1, f.logged("resets its node git mirror"))
}

func TestAFailureThatPassesIsTriedAgainBeforeTheReleasesAreBack(t *testing.T) {
	f, _, c := busy(t)
	broken := true
	f.failsAt(&broken, func(a []string) bool { return contains(a, nodemirror.EmptyArg0) })
	c.reads("")
	f.asksReset()
	eq(t, nodemirror.ResetWaits, releaseWaits(f))
	broken = false
	f.goOn(15 * time.Second)
	f.asksReset()
	eq(t, *resets(1, 0, 0), f.a.Applied())
	eq(t, "", releaseWaits(f))
	eq(t, 1, f.logged("INFO system-runner could not reset its node"), "transient failure logs INFO")
	eq(t, 0, f.logged("WARN system-runner could not reset its node"), "transient failure never warns")
}

func TestAResetWaitsForAStepItMustNotInterrupt(t *testing.T) {
	f, n, c := busy(t)
	c.mu.Lock()
	c.reading = leases.Reading{Blocked: []string{"release lease l9, in which a step runs or may run"}, Go: []leases.Interruptible{thePreparer}}
	c.mu.Unlock()
	cfg := on()
	for range 3 {
		f.converge(&cfg, resets(0, 1, 0))
		f.untouched(n)
		eq(t, "", releaseWaits(f))
		f.goOn(time.Hour)
	}
	eq(t, 0, c.interrupted)
	eq(t, "it waits, without interrupting it, for release lease l9, in which a step runs or may run", f.waitsFor("artifacts"))
}

// The hold of a mirror that is to be replaced is another one: nine minutes of it take nothing from the reset.
func TestAPublishHasItsTimeAlsoAfterTheHoldOfAReplacement(t *testing.T) {
	f, _, c := busy(t)
	m := bumped()
	f.on(m)
	f.goOn(9 * time.Minute)
	c.reads("a step in lease l1 publishes", thePreparer)
	f.converge(&m, resets(1, 0, 0))
	f.goOn(2 * time.Minute)
	f.converge(&m, resets(1, 0, 0))
	eq(t, 0, c.interrupted)
	eq(t, nodemirror.ResetWaits, releaseWaits(f))
}

func TestAResetThatIsGivenUpSparesWhatHasNotGone(t *testing.T) {
	f, _, c := busy(t)
	c.reads("", thePreparer)
	f.asksReset()
	eq(t, 0, c.spared)
	f.goOn(nodemirror.HoldMax + nodemirror.HoldGrace)
	f.asksReset()
	eq(t, 1, c.spared)
}

func TestNobodyIsInterruptedForAMirrorThatDoesNotRun(t *testing.T) {
	f, n, c := busy(t)
	n.set("exited")
	c.reads("", thePreparer)
	cfg := on()
	f.converge(&cfg, resets(0, 1, 0))
	eq(t, 0, c.interrupted)
	eq(t, *resets(0, 1, 0), f.a.Applied())
}

// Else a container that docker cannot remove would cost the releases an attempt every eleven minutes.
func TestAResetThatDoesNotGetDoneInterruptsAgainOnlyAfterAnHour(t *testing.T) {
	f, n, c := busy(t)
	c.reads("", thePreparer)
	f.asksReset()
	f.goOn(nodemirror.HoldMax + nodemirror.HoldGrace)
	f.asksReset()
	eq(t, 1, c.interrupted)
	f.goOn(15 * time.Second)
	f.asksReset()
	eq(t, 1, c.interrupted)
	eq(t, "", f.a.ReleaseWaits(), "the releases go on")
	eq(t, "", releaseWaits(f))
	eq(t, f.stamp(on(), gateway), n.runs())
	eq(t, 0, len(f.fake.CallsOf("stop")))
	truth(t, strings.Contains(f.waitsFor("git"), "is not tried again before 2026-12-24T19:11:00Z"), f.waitsFor("git"))
	eq(t, 1, f.logged("INFO system-runner could not reset its node git mirror yet (generation 1), it tries again at the next look: it interrupts"), "interruption wait logs INFO")
	eq(t, 1, f.logged("WARN system-runner could not reset its node git mirror (generation 1) and paused it; check Docker and the containers holding the volume on this node:"), "entering ResetPause logs actionable WARN")
	f.goOn(nodemirror.ResetPause)
	f.asksReset()
	eq(t, 2, c.interrupted)
}

func TestTheCachesAreResetTheSameWay(t *testing.T) {
	for option, asked := range map[string]*protocol.NodeMirrorResets{"artifacts": resets(0, 1, 0), "images": resets(0, 0, 1)} {
		f, n, c := busy(t)
		c.reads("", thePreparer)
		cfg := on()
		f.converge(&cfg, asked)
		f.holds(n)
		eq(t, 1, c.interrupted, option)
		eq(t, "it interrupts the release preparer (lease l1)", f.waitsFor(option))
		c.reads("")
		f.converge(&cfg, asked)
		eq(t, *asked, f.a.Applied(), option)
	}
}

// A replacement stays as polite as it was: it interrupts nothing, and containers are made.
func TestAReplacementInterruptsNothing(t *testing.T) {
	f, n, c := busy(t)
	c.reads("", thePreparer)
	f.on(bumped())
	f.untouched(n)
	f.goOn(nodemirror.IdleWait)
	f.on(bumped())
	f.holds(n)
	eq(t, 0, c.interrupted)
	eq(t, "", releaseWaits(f))
}
