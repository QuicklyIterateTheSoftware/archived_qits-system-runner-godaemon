package nodemirror_test

import (
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/qits-system-golib/protocol"

	"qits.wohlben.eu/qits-system-runner-godaemon/internal/leases/fakedocker"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/nodemirror"
)

// qits-5569: a new image that does not serve goes, and the one before serves again.

func (f *fixture) serves(n *node, m protocol.NodeMirror) {
	f.t.Helper()
	eq(f.t, f.stamp(m, gateway), n.runs())
	eq(f.t, routing, written(f.t, f.a.Written()))
	eq(f.t, "", f.a.ReleaseWaits())
}

// idle is busy with nothing running.
func idle(t *testing.T) (*fixture, *node) {
	f, n, c := busy(t)
	c.set("")
	return f, n
}

func TestAMirrorThatCannotBeStartedLeavesTheOldImageInService(t *testing.T) {
	f, n := idle(t)
	n.broken[newImg] = true

	f.on(bumped())

	f.serves(n, on())
	eq(t, 1, f.logged(newImg+" did not serve, it could not be started"), f.logs.all())
}

func TestAMirrorThatDoesNotBecomeHealthyIsTakenBack(t *testing.T) {
	f, n := idle(t)
	n.sick[newImg] = true
	f.on(bumped())
	eq(t, f.stamp(bumped(), gateway), n.runs())
	truth(t, f.a.ReleaseWaits() != "", "no step starts without a mirror")
	f.goOn(nodemirror.TrialMax - time.Second)
	f.on(bumped())
	eq(t, f.stamp(bumped(), gateway), n.runs(), "it has its time")
	f.goOn(time.Second)

	f.on(bumped())

	f.serves(n, on())
	m := bumped()
	r := f.check(&m)
	truth(t, strings.Contains(r.Detail, newImg+" did not serve, it was starting after 1m30s: the image before runs until"), r.Detail)

	// nothing more is done for an hour, then it is tried again
	f.fake.Reset()
	f.goOn(nodemirror.TrialPause - time.Minute)
	f.on(bumped())
	f.untouched(n)
	delete(n.sick, newImg)
	f.goOn(time.Minute)
	f.on(bumped())
	f.serves(n, bumped())
	eq(t, nil, f.check(&m).Data["failedImage"])
}

func TestAnotherImageIsTakenAtOnceAfterOneThatFailed(t *testing.T) {
	for _, during := range []bool{false, true} { // the trial of the one that fails
		f, n := idle(t)
		n.sick[newImg] = true
		third := on()
		third.Image = p(newImg + "-2")
		n.images[*third.Image] = true
		f.on(bumped())
		if !during {
			f.goOn(nodemirror.TrialMax)
			f.on(bumped())
			f.serves(n, on())
		}

		f.on(third)
		f.serves(n, third)
	}
}

// Two that do not serve, one after the other: the way back is the one that did.
func TestTheWayBackIsTheImageThatServed(t *testing.T) {
	f, n := idle(t)
	third := on()
	third.Image = p(newImg + "-2")
	n.images[*third.Image] = true
	n.sick[newImg], n.sick[*third.Image] = true, true
	f.on(bumped())
	f.on(third)
	eq(t, f.stamp(third, gateway), n.runs())
	f.goOn(nodemirror.TrialMax)
	f.on(third)
	f.serves(n, on())
}

func TestAnImageTakenBackDuringItsTrialLeavesTheOldOneItsOwnTime(t *testing.T) {
	f, n := idle(t)
	n.sick[newImg] = true
	f.on(bumped())
	n.sick[mirrorImg] = true // it takes a moment to be healthy
	f.goOn(nodemirror.TrialMax - 10*time.Second)
	f.on(on())
	eq(t, f.stamp(on(), gateway), n.runs())
	f.fake.Reset()
	f.goOn(20 * time.Second)

	f.on(on())

	eq(t, f.stamp(on(), gateway), n.runs())
	eq(t, 0, len(f.fake.CallsOf("rm"))+len(f.fake.CallsOf("create")), f.fake.Calls())
}

func TestAnImageThatFailedStaysWhileTheOneBeforeCannotBeHad(t *testing.T) {
	f, n := idle(t)
	n.sick[newImg] = true
	f.on(bumped())
	delete(n.images, mirrorImg)
	n.refuse("manifest unknown")
	f.fake.Reset()
	for i := range 40 {
		f.goOn(15 * time.Second)
		f.on(bumped())
		if i >= 6 {
			f.a.PullEnded()
		}
	}
	eq(t, f.stamp(bumped(), gateway), n.runs())
	eq(t, 0, len(f.fake.CallsOf("rm"))+len(f.fake.CallsOf("create")), f.fake.Calls())

	n.refuse("")
	f.on(bumped()) // pulls it again
	f.a.PullEnded()
	f.on(bumped())
	f.serves(n, on())
}

func TestTheImageBeforeIsNamedAsLongAsItMayComeBack(t *testing.T) {
	f, n := idle(t)
	eq(t, "", f.a.ImageBefore())
	n.sick[newImg] = true
	during := ""
	f.fake.Func(func(args []string) (fakedocker.Answer, bool) {
		if fakedocker.Key(args) == "create" {
			during = f.a.ImageBefore()
		}
		return fakedocker.Answer{}, false
	})
	f.on(bumped())
	eq(t, mirrorImg, during, "from before its container's successor is made")
	eq(t, mirrorImg, f.a.ImageBefore())
	delete(n.sick, newImg)
	f.on(bumped())
	eq(t, "", f.a.ImageBefore())
}

func TestAMirrorThatServedIsNotTakenBackLater(t *testing.T) {
	f, n := idle(t)
	f.on(bumped())
	f.on(bumped()) // seen healthy
	n.sick[newImg] = true
	f.goOn(time.Hour)
	f.on(bumped())
	eq(t, f.stamp(bumped(), gateway), n.runs())
}

func TestAChangeOfTheConfigurationHasNoWayBack(t *testing.T) {
	f, n := idle(t)
	rotated := bumped()
	rotated.ClientSecret = p("another-secret")
	n.sick[newImg] = true
	f.on(rotated)
	f.goOn(time.Hour)
	f.on(rotated)
	eq(t, f.stamp(rotated, gateway), n.runs())
}

func TestAResetDuringATrialGivesTheNewImageItsTimeAgain(t *testing.T) {
	f, n := idle(t)
	n.sick[newImg] = true
	cfg := bumped()
	f.on(cfg)
	f.goOn(nodemirror.TrialMax)
	f.converge(&cfg, resets(1, 0, 0))
	eq(t, *resets(1, 0, 0), f.a.Applied())
	eq(t, f.stamp(cfg, gateway), n.runs())
	f.goOn(nodemirror.TrialMax)
	f.converge(&cfg, resets(1, 0, 0))
	f.serves(n, on())
}

func TestWhenNeitherImageCanBeStartedBothAreTriedAgain(t *testing.T) {
	f, n := idle(t)
	n.broken[newImg], n.broken[mirrorImg] = true, true
	f.on(bumped())
	eq(t, "created", n.status)
	truth(t, f.a.ReleaseWaits() != "")
	n.stamp = "" // docker's rm of the fake answers as the node does
	delete(n.broken, mirrorImg)
	f.on(bumped())
	f.serves(n, on())
}

// The steps wait for the new mirror's routing: it is looked for sooner than every 15 seconds.
func TestTheLooksAreCloseTogetherUntilTheNewMirrorIsRouted(t *testing.T) {
	f, _ := idle(t)
	eq(t, nodemirror.LookEvery, f.a.UntilLook(nodemirror.LookEvery))
	f.probe.answer(ready, refused)
	f.on(bumped())
	eq(t, nodemirror.SwapLook, f.a.UntilLook(nodemirror.LookEvery))
	f.goOn(nodemirror.TrialMax)
	eq(t, nodemirror.LookEvery, f.a.UntilLook(nodemirror.LookEvery), "not for good")
	f.goOn(-nodemirror.TrialMax)
	f.probe.answer(ready, nodemirror.ProbeAnswer{OK: true})
	f.on(bumped())
	eq(t, nodemirror.LookEvery, f.a.UntilLook(nodemirror.LookEvery))
}

// qits-5579: docker starts the bad image, says that it did not, and then does nothing more.
func TestABadImageThatStartedUnseenIsTakenBackToo(t *testing.T) {
	f, n := idle(t)
	n.sick[newImg] = true
	lies := true
	f.fake.Func(func(args []string) (fakedocker.Answer, bool) {
		key := fakedocker.Key(args)
		mirrors := key == "create" || (key == "start" || key == "rm") && args[len(args)-1] == mirrorName
		if !lies || !mirrors || n.runs() != f.stamp(bumped(), gateway) {
			return fakedocker.Answer{}, false
		}
		if key == "start" {
			n.answer(args)
		}
		return fakedocker.Answer{Code: 1, Err: "timeout"}, true
	})
	f.on(bumped())
	lies = false
	eq(t, f.stamp(bumped(), gateway), n.runs())
	eq(t, "running", n.status)

	f.on(bumped()) // it is found, and has its time from now on
	f.goOn(nodemirror.TrialMax - time.Second)
	f.on(bumped())
	eq(t, f.stamp(bumped(), gateway), n.runs())
	f.goOn(time.Second)
	f.on(bumped())

	f.serves(n, on())
}

// qits-5623: nothing serves meanwhile, so the steps would be refused for good.
func TestADamagedImageToGoBackToIsPulledAndServesInPlaceOfTheSickOne(t *testing.T) {
	f, n := idle(t)
	f.tick = 0
	n.sick[newImg] = true
	broken := false
	f.inspects(&broken, mirrorImg, damaged)
	f.on(bumped())
	broken = true
	f.looksAt(bumped(), nodemirror.TrialMax)
	for range 3 {
		f.looksAt(bumped(), 15*time.Second)
	}
	eq(t, 0, f.pulls())
	eq(t, f.stamp(bumped(), gateway), n.runs(), "it may serve yet")
	truth(t, f.a.ReleaseWaits() != "")
	f.looksAt(bumped(), 15*time.Second)
	eq(t, [][]string{{"pull", mirrorImg}}, f.fake.CallsOf("pull"))

	broken = false // the pull repaired it
	f.on(bumped())

	f.serves(n, on())
}
