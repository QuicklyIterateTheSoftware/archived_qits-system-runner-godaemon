package nodemirror_test

import (
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/qits-system-golib/protocol"

	"qits.wohlben.eu/qits-system-runner-godaemon/internal/leases"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/leases/slots"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/nodemirror"
)

// qits-5511: a reset interrupts the releases, and waits for everything else.

var thePreparer = leases.Interruptible{LeaseID: "l1", ContainerID: "c1", What: "the release preparer (lease l1)"}

func (c *commands) reads(first string, readers ...leases.Interruptible) {
	c.mu.Lock()
	c.first, c.readers = first, readers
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
	eq(t, 0, len(c.cuts))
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

func TestACommandThatPublishesEndsFirstForTenMinutesAtMost(t *testing.T) {
	f, n, c := busy(t)
	c.reads("command imgp-1 in lease l1 publishes", thePreparer)
	f.asksReset()
	f.holds(n)
	eq(t, "it waits for 10 min at most, as command imgp-1 in lease l1 publishes", f.waitsFor("git"))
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

func TestAnImageBuildThatDoesNotEndIsMarkedAndTheResetDone(t *testing.T) {
	f, _, c := busy(t)
	c.reads("image build l2 runs")
	f.asksReset()
	eq(t, protocol.NodeMirrorResets{}, f.a.Applied())
	f.goOn(nodemirror.HoldMax)
	f.asksReset()
	eq(t, *resets(1, 0, 0), f.a.Applied())
	eq(t, 1, len(c.cuts))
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
	f.untouched(n)
	truth(t, strings.Contains(f.waitsFor("git"), "interrupts no release again before 2026-12-24T19:11:00Z"), f.waitsFor("git"))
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
	f.holds(n)
	eq(t, 0, c.interrupted)
	eq(t, "", releaseWaits(f))
}
