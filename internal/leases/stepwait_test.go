package leases

import (
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/qits-system-golib/protocol"
)

// qits-5526: a release container is not replaced under a step of its step daemon.

// kindOfRelease is an entry whose container with the mounts of before is replaced.
type kindOfRelease struct {
	name  string
	entry func() protocol.LeaseEntry
}

var bothKinds = []kindOfRelease{
	{"a request's container", func() protocol.LeaseEntry { return pipeline(l1, h1, "9g") }},
	{"a preparer", func() protocol.LeaseEntry {
		p := preparer(l1, h1)
		p.Memory = str("9g")
		return p
	}},
}

// runsOutdated is l1's container with the mounts of an older runner.
func (fx *fixture) runsOutdated(top string) *ctr {
	fx.node.image(releaseImage)
	c := fx.node.seen(l1, "running", 0, "RELEASE", h1, "mounts-of-before")
	c.memory = oneG
	fx.node.top(c, top)
	return c
}

func (fx *fixture) keeps(entry protocol.LeaseEntry) {
	fx.t.Helper()
	if o := fx.converge(entry); o.State != protocol.LeaseRunning || o.Silent || fx.stopped() || !fx.d.launcher.Kept(l1) {
		fx.t.Fatalf("not kept: %+v %s %v", o, detail(o), fx.fake.Joined())
	}
}

func (fx *fixture) replaces(entry protocol.LeaseEntry) {
	fx.t.Helper()
	if o := fx.converge(entry); !o.Running || !fx.stopped() || len(fx.runsOf(lease(l1))) != 1 || fx.d.launcher.Kept(l1) {
		fx.t.Fatalf("not replaced: %+v %s %v", o, detail(o), fx.fake.Joined())
	}
}

func (fx *fixture) said(level, text string) int {
	n := 0
	for _, line := range strings.Split(fx.logs.String(), "\n") {
		if strings.Contains(line, "level="+level) && strings.Contains(line, text) {
			n++
		}
	}
	return n
}

func TestAReleaseContainerIsReplacedOnlyOnceNoStepRunsInIt(t *testing.T) {
	for _, kind := range bothKinds {
		t.Run(kind.name, func(t *testing.T) {
			fx := newFixture(t)
			c := fx.runsOutdated(topStep)
			for range 3 {
				fx.keeps(kind.entry())
				fx.clock.add(ShrinkRetryEvery)
			}
			if len(fx.updates()) == 0 {
				t.Fatal("its memory is not set:", fx.fake.Joined())
			}
			eq(t, 1, fx.said("INFO", "a step runs in it"))
			eq(t, 0, fx.said("WARN", ""))
			fx.drainKicks()
			fx.d.RetryShrinks()
			select {
			case ids := <-fx.kicks:
				eq(t, []string{l1}, ids)
			default:
				t.Fatal("it is not asked to try again")
			}
			fx.node.top(c, topIdle)
			fx.replaces(kind.entry())
			eq(t, 0, fx.said("WARN", ""))
		})
	}
}

func TestAReleaseContainerInWhichNothingRunsIsReplacedAtTheFirstLook(t *testing.T) {
	for _, kind := range bothKinds {
		t.Run(kind.name, func(t *testing.T) {
			fx := newFixture(t)
			fx.runsOutdated(topIdle)
			fx.replaces(kind.entry())
			eq(t, 1, len(fx.fake.CallsOf("top")))
		})
	}
}

func TestAReleaseContainerIsKeptWhileItIsNotKnownWhatRunsInIt(t *testing.T) {
	fx := newFixture(t)
	fx.runsOutdated(topIdle)
	fx.node.script("top", 1, "", "Error response from daemon: ps: unrecognized option: e")
	entry := pipeline(l1, h1, "9g")
	fx.keeps(entry)
	fx.clock.add(StepWaitMax - time.Second)
	fx.keeps(entry)
	eq(t, 1, fx.said("INFO", "it is not known what runs in it"))
	fx.node.unscript("top")
	fx.replaces(entry)
}

func TestAReleaseContainerDockerNeverSaysAnythingOfIsReplacedAfterStepWaitMax(t *testing.T) {
	for name, silent := range map[string]func(fx *fixture){
		"an error":  func(fx *fixture) { fx.node.script("top", 1, "", "Error response from daemon") },
		"no answer": func(fx *fixture) { fx.fake.Hang("top", 2*time.Second) },
	} {
		t.Run(name, func(t *testing.T) {
			fx := newFixture(t, withSeams(func(s *Seams) { s.StepLook = 20 * time.Millisecond }))
			fx.runsOutdated(topIdle)
			silent(fx)
			entry := pipeline(l1, h1, "9g")
			fx.keeps(entry)
			fx.clock.add(StepWaitMax)
			fx.replaces(entry)
			eq(t, 1, fx.said("WARN", "after 30 min of waiting: it is not known what runs in it"))
		})
	}
}

func TestAReleaseContainerWhoseStepsDoNotEndIsReplacedAfterStepWaitMaxWithOneWarning(t *testing.T) {
	for _, kind := range bothKinds {
		t.Run(kind.name, func(t *testing.T) {
			fx := newFixture(t)
			fx.runsOutdated(topStep)
			fx.keeps(kind.entry())
			fx.clock.add(StepWaitMax - time.Second)
			fx.keeps(kind.entry())
			fx.clock.add(time.Second)
			// it warns once, also when the turn comes later
			free := fx.holdMakings()
			for range 2 {
				if o := fx.converge(kind.entry()); detail(o) != WaitsForTurn || fx.stopped() {
					t.Fatalf("%+v %s", o, detail(o))
				}
			}
			free()
			await(t, "the turn is free", func() bool { return fx.d.launcher.turns.Held() == 1 })
			fx.replaces(kind.entry())
			eq(t, 1, fx.said("WARN", ""))
			eq(t, 1, fx.said("WARN", "replaces lease "+l1+"'s container "+lease(l1)+" after 30 min of waiting: a step runs in it"))
		})
	}
}

func TestTheWaitForStepsStartsAnewOnceTheContainerWasReplacedOrFitsAgain(t *testing.T) {
	entry := pipeline(l1, h1, "9g")
	for name, between := range map[string]func(fx *fixture, c *ctr){
		"replaced": func(fx *fixture, c *ctr) {
			fx.node.top(c, topIdle)
			fx.replaces(entry)
			fx.fake.Reset()
			fx.runsOutdated(topStep)
		},
		"fits again": func(fx *fixture, c *ctr) {
			fx.node.seen(l1, "running", 0, "RELEASE", h1, releaseMounts(work(rr)))
			if o := fx.converge(entry); !o.Running || fx.d.launcher.Kept(l1) {
				fx.t.Fatalf("%+v %s", o, detail(o))
			}
			fx.runsOutdated(topStep)
		},
	} {
		t.Run(name, func(t *testing.T) {
			fx := newFixture(t)
			c := fx.runsOutdated(topStep)
			fx.keeps(entry)
			fx.clock.add(StepWaitMax - time.Second)
			between(fx, c)
			fx.clock.add(time.Minute)
			fx.keeps(entry)
			fx.clock.add(StepWaitMax - time.Second)
			fx.keeps(entry)
			fx.clock.add(time.Second)
			fx.replaces(entry)
		})
	}
}

func TestALeaseThatEndsGoesAtOnceThoughAStepRunsInItsContainer(t *testing.T) {
	fx := newFixture(t)
	fx.runsOutdated(topStep)
	fx.keeps(pipeline(l1, h1, "9g"))
	if o := fx.converge(ended(l1)); o.State != protocol.LeaseEnded || !fx.stopped() {
		t.Fatalf("%+v %s", o, detail(o))
	}
}

func TestAReleaseContainerThatDoesNotRunIsReplacedWithoutALookForSteps(t *testing.T) {
	fx := newFixture(t)
	fx.node.image(releaseImage)
	fx.node.top(fx.node.seen(l1, "exited", 0, "RELEASE", h1, "mounts-of-before"), topStep)
	if o := fx.converge(pipeline(l1, h1, "9g")); !o.Running || len(fx.runsOf(lease(l1))) != 1 {
		t.Fatalf("%+v %s", o, detail(o))
	}
	eq(t, 0, len(fx.fake.CallsOf("top")))
}

// Neither its look nor its wait takes a turn, and one it was given goes back.
func TestALeaseKeptForAStepLeavesTheTurnsToOtherLeases(t *testing.T) {
	fx := newFixture(t)
	fx.node.image(wsImage)
	c := fx.runsOutdated(topStep)
	entry := pipeline(l1, h1, "9g")
	heldAtLook := -1
	fx.fake.OnStart(func(argv []string) {
		if argv[0] == "top" {
			heldAtLook = fx.d.launcher.turns.Held()
		}
	})
	fx.keeps(entry)
	eq(t, 0, heldAtLook)
	eq(t, 0, fx.d.launcher.turns.Held())

	free := fx.holdMakings()
	fx.keeps(entry) // with no turn free it does not wait for one
	eq(t, 0, len(fx.d.launcher.turns.Waiting()))
	fx.node.top(c, topIdle)
	eq(t, WaitsForTurn, detail(fx.converge(entry)))
	free()
	await(t, "the turn is given", func() bool { return fx.d.launcher.turns.Held() == 1 })
	fx.node.top(c, topStep)
	fx.keeps(entry)
	eq(t, 0, fx.d.launcher.turns.Held())
	if o := fx.converge(workspace(l2, h1)); !o.Running {
		t.Fatalf("%+v %s", o, detail(o))
	}
}
