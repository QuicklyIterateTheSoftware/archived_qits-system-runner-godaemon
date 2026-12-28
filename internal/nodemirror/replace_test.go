package nodemirror_test

import (
	"strings"
	"sync"
	"testing"
	"time"

	"qits.wohlben.eu/qits-system-golib/protocol"

	"qits.wohlben.eu/qits-system-runner-godaemon/internal/leases/fakedocker"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/nodemirror"
)

// qits-5049: a replacement's image is on the node before the old mirror is touched.

const newImg = "registry.example:5000/qits/qits-mirror-node:2026.1203.1"

// node answers for the mirror's images and its container as docker would:
// what is pulled is here, what is created runs healthy, what is removed is gone.
type node struct {
	mu      sync.Mutex
	images  map[string]bool
	refusal string // why a pull fails; "" lets it work
	stamp   string // the running mirror's; "" is none
	status  string
	image   string          // the mirror's
	sick    map[string]bool // images whose mirror runs and is never healthy
	broken  map[string]bool // images whose container cannot be started
	agent   agentOf
}

func (n *node) answer(args []string) (fakedocker.Answer, bool) {
	n.mu.Lock()
	defer n.mu.Unlock()
	last := args[len(args)-1]
	if a, ok := n.agent.answer(args); ok {
		return a, true
	}
	switch key := fakedocker.Key(args); {
	case key == "image-inspect" && !n.images[last]:
		return fakedocker.Answer{Code: 1, Err: "Error: No such image: " + last}, true
	case key == "image-inspect":
		return fakedocker.Answer{Out: "sha256:aaaa\n"}, true
	case key == "pull" && n.refusal != "":
		return fakedocker.Answer{Code: 1, Err: n.refusal}, true
	case key == "pull":
		n.images[last] = true
	case key == "inspect" && last == mirrorName && n.stamp == "":
		return fakedocker.Answer{Code: 1, Err: "Error: No such object: " + mirrorName}, true
	case key == "inspect" && last == mirrorName && contains(args, "{{.Config.Image}}"):
		return fakedocker.Answer{Out: n.image + "\n"}, true
	case key == "inspect" && last == mirrorName:
		health := "healthy"
		if n.sick[n.image] {
			health = "starting"
		}
		return fakedocker.Answer{Out: n.stamp + "|" + n.status + "|" + health + "\n"}, true
	case key == "rm" && last == mirrorName:
		n.stamp = ""
	case key == "start" && last == mirrorName && n.broken[n.image]:
		return fakedocker.Answer{Code: 1, Err: "exec format error"}, true
	case key == "start" && last == mirrorName:
		n.status = "running"
	case key == "create":
		for _, a := range args {
			if s, ok := strings.CutPrefix(a, "qits.system.runner.mirror="); ok {
				n.stamp, n.status = s, "created"
			}
			if n.images[a] {
				n.image = a
			}
		}
	}
	return fakedocker.Answer{}, false
}

func (n *node) refuse(why string) {
	n.mu.Lock()
	n.refusal = why
	n.mu.Unlock()
}

func (n *node) runs() string {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.stamp
}

func (n *node) set(status string) {
	n.mu.Lock()
	n.status = status
	n.mu.Unlock()
}

// running is a node whose mirror runs on(), healthy and routed, and whose pulls fail.
func running(t *testing.T) (*fixture, *node) {
	t.Helper()
	f := newFixture(t)
	f.dockerPulls = true
	f.a = f.area()
	n := &node{images: map[string]bool{mirrorImg: true}, status: "running", image: mirrorImg,
		sick: map[string]bool{}, broken: map[string]bool{}, refusal: "manifest unknown"}
	n.stamp = f.stamp(on(), gateway)
	f.fake.Func(n.answer)
	f.on(on())
	eq(t, routing, written(t, f.a.Written()))
	f.fake.Reset()
	f.logs.reset()
	return f, n
}

func bumped() protocol.NodeMirror {
	m := on()
	m.Image = p(newImg)
	return m
}

func (f *fixture) pulls() int { return len(f.fake.CallsOf("pull")) }

// pulled waits until n pulls began; ended, until the last one was answered too.
func (f *fixture) pulled(n int) {
	f.t.Helper()
	waitFor(f.t, "the pull", func() bool { return f.pulls() >= n })
}

func (f *fixture) ended(n int) {
	f.t.Helper()
	f.pulled(n)
	f.a.PullEnded()
}

func (f *fixture) logged(part string) int {
	n := 0
	for _, l := range f.logs.all() {
		if strings.Contains(l, part) {
			n++
		}
	}
	return n
}

// untouched is the old mirror running, routed and told to the leases as before, and no helper run.
func (f *fixture) untouched(n *node) {
	f.t.Helper()
	eq(f.t, 0, len(f.fake.CallsOf("run")), f.fake.Calls())
	f.goesOn(n)
}

// goesOn is untouched but for the helpers that ran.
func (f *fixture) goesOn(n *node) {
	f.t.Helper()
	eq(f.t, f.stamp(on(), gateway), n.runs(), "the old mirror runs")
	for _, verb := range []string{"stop", "rm", "create"} {
		eq(f.t, 0, len(f.fake.CallsOf(verb)), verb, f.fake.Calls())
	}
	eq(f.t, routing, written(f.t, f.a.Written()))
	eq(f.t, nodemirror.NodeGitURL(gateway), f.a.LeaseGit())
	eq(f.t, "", f.a.ReleaseWaits(), "image builds go on")
}

func TestAReplacementPullsThenUnroutesThenRemovesThenCreates(t *testing.T) {
	f, n := running(t)
	n.refuse("")

	f.on(bumped())
	f.ended(1)
	f.untouched(n)
	f.on(bumped())

	calls := f.since(0)
	pull := indexOf(calls, is("pull", newImg))
	unroute := indexOf(calls, emptied)
	stop := indexOf(calls, is("stop", "-t", "10", mirrorName))
	rm := indexOf(calls, is("rm", "-f", mirrorName))
	create := indexOf(calls, func(c []string) bool { return c[0] == "create" })
	truth(t, 0 <= pull && pull < unroute && unroute < stop && stop < rm && rm < create, calls)
	eq(t, 1, f.pulls())
	eq(t, f.stamp(bumped(), gateway), n.runs())
	eq(t, routing, written(t, f.a.Written()), "the new mirror is routed")
	eq(t, 0, f.logged("could not pull"), f.logs.all())
}

func TestAPullThatFailsKeepsTheOldMirrorSaysSoOncePerCauseAndIsTriedAtEveryLook(t *testing.T) {
	f, n := running(t)
	for i := 1; i <= 3; i++ {
		f.on(bumped())
		f.ended(i)
		f.untouched(n)
	}
	eq(t, 1, f.logged("pulls its node mirror's image "+newImg+"; the mirror that runs stays"), f.logs.all())
	eq(t, 1, f.logged("could not pull its node mirror's image "+newImg+", so the mirror that runs stays"), f.logs.all())

	// another cause is said, once, whatever port the runner's side had
	for i, port := range []string{"51234", "51299", "51300"} {
		n.refuse("read tcp 10.0.0.1:" + port + "->10.0.0.2:443: connection reset by peer; " + secret)
		f.on(bumped())
		f.ended(4 + i)
	}
	f.on(bumped())
	f.ended(7)
	eq(t, 1, f.logged("connection reset"), f.logs.all())
	eq(t, 2, f.logged("could not pull"), f.logs.all())
	f.untouched(n)

	// and it works in the end
	n.refuse("")
	f.on(bumped())
	f.ended(8)
	f.on(bumped())
	eq(t, f.stamp(bumped(), gateway), n.runs())
	eq(t, 1, f.logged("has its node mirror's image "+newImg+" now"), f.logs.all())
	eq(t, 0, f.logged(secret), "no secret is logged")
}

func TestAPullThatHangsHoldsUpNoLookAndOnlyOneRuns(t *testing.T) {
	f, n := running(t)
	f.fake.Hang("pull", time.Minute)
	for i := 0; i < 3; i++ {
		offlaneWithin(t, "a look", 2*time.Second, func() { f.on(bumped()) })
		f.pulled(1)
		f.untouched(n)
	}
	eq(t, 1, f.pulls())

	// the old mirror is looked at meanwhile: exited, it is unrouted and started, then routed again
	n.set("exited")
	offlaneWithin(t, "a look", 2*time.Second, func() { f.on(bumped()) })
	truth(t, f.has("start", mirrorName), f.fake.Calls())
	eq(t, 0, len(f.fake.CallsOf("rm")), f.fake.Calls())
	eq(t, routing, written(t, f.a.Written()))
}

func TestARollbackWhileTheImageIsPulledKeepsTheMirrorAndEndsThePull(t *testing.T) {
	f, n := running(t)
	f.fake.Hang("pull", time.Minute)
	f.on(bumped())
	f.pulled(1)

	offlaneWithin(t, "the rollback", 2*time.Second, func() { f.on(on()) })
	f.fake.Hang("pull", 0) // the pull has ended: nothing is taken of it
	f.on(on())

	f.untouched(n)
	eq(t, 1, f.pulls())
}

func TestOffWhileTheImageIsPulledRemovesTheMirrorAtOnce(t *testing.T) {
	f, n := running(t)
	f.fake.Hang("pull", time.Minute)
	f.on(bumped())
	f.pulled(1)

	offlaneWithin(t, "off", 2*time.Second, func() { f.on(off()) })

	eq(t, "", n.runs())
	eq(t, "", written(t, f.a.Written()))
	eq(t, "", f.a.LeaseGit())
	eq(t, 0, len(f.fake.CallsOf("create")))
}

func TestANewSecretWithTheImageThatRunsReplacesAtOnceEvenWhileAnotherImageIsPulled(t *testing.T) {
	f, n := running(t)
	f.fake.Hang("pull", time.Minute)
	f.on(bumped())
	f.pulled(1)
	rotated := on()
	rotated.ClientSecret = p("another-secret")

	offlaneWithin(t, "the new secret", 2*time.Second, func() { f.on(rotated) })

	eq(t, f.stamp(rotated, gateway), n.runs())
	eq(t, routing, written(t, f.a.Written()))
	eq(t, 1, f.pulls(), "the image was here")
}

func TestANewSecretWithTheImageThatIsPulledIsTakenWithoutASecondPull(t *testing.T) {
	f, n := running(t)
	f.fake.Hang("pull", time.Minute)
	f.on(bumped())
	f.pulled(1)
	rotated := bumped()
	rotated.ClientSecret = p("another-secret")
	f.on(rotated)
	f.untouched(n)

	n.refuse("")
	f.fake.Hang("pull", 0)
	f.ended(1)
	f.on(rotated)

	eq(t, 1, f.pulls())
	eq(t, f.stamp(rotated, gateway), n.runs(), "the newest state is made")
}

func TestAThirdImageWhileTheSecondIsPulledIsPulledInItsPlace(t *testing.T) {
	f, n := running(t)
	f.fake.Hang("pull+"+fakedocker.Safe(newImg), time.Minute)
	f.on(bumped())
	f.pulled(1)
	n.refuse("")
	third := on()
	third.Image = p(newImg + "-2")

	f.on(third)
	f.ended(2)
	f.on(third)

	eq(t, f.stamp(third, gateway), n.runs())
}

// A runner that restarted knows the old mirror by its stamp alone: it routes
// it, and the check names both stamps.
func TestARestartedRunnerRoutesTheOldMirrorWhileTheImageCannotBeHad(t *testing.T) {
	f, n := running(t)
	f.a = f.area()

	f.on(bumped())

	eq(t, f.stamp(on(), gateway), n.runs())
	eq(t, routing, written(t, f.a.Written()))
	eq(t, nodemirror.NodeGitURL(gateway), f.a.LeaseGit())
	m := bumped()
	r := f.check(&m)
	truth(t, r.OK)
	eq(t, any(f.stamp(on(), gateway)), r.Data["stamp"])
	eq(t, any(f.stamp(bumped(), gateway)), r.Data["configuredStamp"])
	eq(t, any("healthy"), r.Data["state"])
	eq(t, any("mirror"), r.Data["routing"])
}

// One pass docker does not answer is no reason to withdraw the kept mirror's routing.
func TestAnInspectThatFailsAtTheChangeKeepsTheOldMirrorsRouting(t *testing.T) {
	f, n := running(t)
	first := true
	f.fake.Func(func(args []string) (fakedocker.Answer, bool) {
		if fakedocker.Key(args) == "inspect" && first {
			first = false
			return fakedocker.Answer{Code: 1, Err: "Cannot connect to the Docker daemon"}, true
		}
		return fakedocker.Answer{}, false
	})

	f.on(bumped())

	truth(t, !first)
	f.untouched(n)
}

// qits-5623: docker has an image, and cannot read it.
const damaged = "Error response from daemon: content digest sha256:aa: not found"

// inspects has docker answer err about image, while on.
func (f *fixture) inspects(on *bool, image, err string) {
	f.fake.Func(func(args []string) (fakedocker.Answer, bool) {
		return fakedocker.Answer{Code: 1, Err: err}, *on && fakedocker.Key(args) == "image-inspect" && args[len(args)-1] == image
	})
}

// looksAt is a pass for m after d, and the end of a pull it began.
func (f *fixture) looksAt(m protocol.NodeMirror, d time.Duration) {
	f.goOn(d)
	f.on(m)
	f.a.PullEnded()
}

func TestTheThirdErrorInARowAMinuteAfterTheFirstPullsADamagedImage(t *testing.T) {
	for what, after := range map[string][]time.Duration{
		"looks 15 s apart": {0, 15 * time.Second, 15 * time.Second, 15 * time.Second, 15 * time.Second},
		"looks 2 s apart":  {0, 2 * time.Second, 2 * time.Second, 2 * time.Second, 54 * time.Second},
		"slow looks":       {0, 2 * time.Minute, time.Second},
	} {
		f, n, _ := busy(t)
		f.tick = 0
		broken := true
		f.inspects(&broken, newImg, damaged)
		for i, d := range after {
			eq(t, 0, f.pulls(), what, i)
			f.looksAt(bumped(), d)
			f.untouched(n)
		}
		eq(t, 1, f.pulls(), what)
		eq(t, len(after)-1, f.logged("does not know whether"), what, f.logs.all())
		eq(t, 1, f.logged("cannot read the one it has"), what, f.logs.all())

		broken = false // the pull repaired it
		f.on(bumped())
		f.untouched(n)
		f.goOn(nodemirror.IdleWait)
		f.on(bumped())
		f.holds(n)
	}
}

func TestADamagedImageIsPulledAgainFiveMinutesAfterTheEndOfTheLastPull(t *testing.T) {
	for _, why := range []string{"", "manifest unknown"} {
		f, n, _ := busy(t)
		f.tick = 0
		n.refuse(why)
		broken := true
		f.inspects(&broken, newImg, damaged)
		for range 5 {
			f.looksAt(bumped(), 15*time.Second)
		}
		eq(t, 1, f.pulls())
		for pulls := 1; pulls < 5; pulls++ {
			f.looksAt(bumped(), 15*time.Second) // sees its end
			f.looksAt(bumped(), nodemirror.DamagedPause-time.Second)
			eq(t, pulls, f.pulls(), why)
			f.looksAt(bumped(), time.Second)
			eq(t, pulls+1, f.pulls(), why)
		}
		f.untouched(n)
		eq(t, 4, f.logged("does not know whether"), f.logs.all())
		eq(t, 1, f.logged("could not pull"), f.logs.all())
		eq(t, 1, f.logged("tries again every 5 min"), f.logs.all())
	}
}

func TestAPullOfADamagedImageThatTakesLongIsNotFollowedByAnotherMeanwhile(t *testing.T) {
	f, n, _ := busy(t)
	f.tick = 0
	broken := true
	f.inspects(&broken, newImg, damaged)
	f.fake.Hang("pull", time.Minute)
	for range 40 {
		f.on(bumped())
		f.untouched(n)
		f.goOn(15 * time.Second)
	}
	f.pulled(1)
	eq(t, 1, f.pulls())
	f.fake.Hang("pull", 0)
	f.a.PullEnded()
	f.looksAt(bumped(), 0)
	f.looksAt(bumped(), nodemirror.DamagedPause-time.Second)
	eq(t, 1, f.pulls(), "from its end, not its start")
	f.looksAt(bumped(), time.Second)
	eq(t, 2, f.pulls())
}

// An image that was repaired and is damaged once more has no pause to wait for.
func TestAnImageDamagedAnewIsPulledAfterAMinuteAgain(t *testing.T) {
	f, n, _ := busy(t)
	f.tick = 0
	broken := true
	f.inspects(&broken, newImg, damaged)
	for pulls := 1; pulls <= 2; pulls++ {
		broken = true
		for range 5 {
			f.looksAt(bumped(), 15*time.Second)
		}
		eq(t, pulls, f.pulls())
		broken = false
		f.looksAt(bumped(), 15*time.Second)
	}
	f.untouched(n)
}

func TestSilenceAboutAnImageStartsNoPullAndBeginsTheCountAnew(t *testing.T) {
	for _, silence := range []string{"Cannot connect to the Docker daemon", "Error response from daemon: context deadline exceeded"} {
		f, n, _ := busy(t)
		f.tick = 0
		silent := true
		f.inspects(&silent, newImg, silence)
		for range 4 * 60 { // an hour
			f.looksAt(bumped(), 15*time.Second)
		}
		eq(t, 0, f.pulls(), silence)
		f.untouched(n)

		broken := false
		f.inspects(&broken, newImg, damaged)
		for range 3 { // four errors, and silence: never a minute of errors in a row
			broken = true
			for range 4 {
				f.looksAt(bumped(), 15*time.Second)
			}
			broken = false
			f.looksAt(bumped(), 15*time.Second)
		}
		eq(t, 0, f.pulls(), silence)
		broken = true
		for range 5 {
			f.looksAt(bumped(), 15*time.Second)
		}
		eq(t, 1, f.pulls(), silence)
	}
}

// Of two images the errors are not added up, nor those of a replacement that was not wanted meanwhile.
func TestTheErrorsOfAnotherImageOrOfAnEarlierChangeDoNotCount(t *testing.T) {
	third := on()
	third.Image = p(newImg + "-2")
	for what, between := range map[string]protocol.NodeMirror{"another": third, "none": on()} {
		f, _, _ := busy(t)
		f.tick = 0
		broken := true
		f.inspects(&broken, newImg, damaged)
		f.inspects(&broken, *third.Image, damaged)
		for range 3 {
			for _, m := range []protocol.NodeMirror{bumped(), bumped(), between} {
				f.looksAt(m, time.Minute)
			}
		}
		eq(t, 0, f.pulls(), what)
	}
}

// The wait goes on until the error has lasted; then it begins when the image can be read again.
func TestAnImageDamagedDuringTheWaitIsPulledAndTheWaitBeginsAnew(t *testing.T) {
	f, n, _ := busy(t)
	f.tick = 0
	broken := false
	f.inspects(&broken, newImg, damaged)
	f.on(bumped())
	f.goOn(nodemirror.IdleWait / 2)
	broken = true
	for range 4 {
		f.looksAt(bumped(), 15*time.Second)
	}
	m := bumped()
	truth(t, f.check(&m).Data["replacement"] != nil, "the wait goes on")
	eq(t, 0, f.pulls())
	f.looksAt(bumped(), 15*time.Second)
	eq(t, 1, f.pulls())
	eq(t, nil, f.check(&m).Data["replacement"])

	broken = false
	f.on(bumped())
	f.goOn(nodemirror.IdleWait - time.Second)
	f.on(bumped())
	f.untouched(n)
	f.goOn(time.Second)
	f.on(bumped())
	f.holds(n)
}

// Nothing is refused for an image that cannot be had: the drain ends once the error has lasted.
func TestAnImageDamagedDuringTheHoldEndsItAndIsPulled(t *testing.T) {
	f, n, _ := busy(t)
	f.tick = 0
	broken := false
	f.inspects(&broken, newImg, damaged)
	f.atTheLimit()
	broken = true
	for range 4 {
		f.looksAt(bumped(), 15*time.Second)
		f.holds(n)
	}
	eq(t, 0, f.pulls())

	f.looksAt(bumped(), 15*time.Second)

	eq(t, 1, f.pulls())
	f.goesOn(n)
	f.toldOfTheHoldAlone()
	broken = false
	f.on(bumped())
	f.goesOn(n) // no second drain follows
}
