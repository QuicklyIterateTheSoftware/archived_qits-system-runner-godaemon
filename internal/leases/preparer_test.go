package leases

import (
	"slices"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/qits-system-golib/protocol"

	"qits.wohlben.eu/qits-system-runner-godaemon/internal/leases/fakedocker"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/leases/slots"
)

// EstateReconcileTest's qits-4734 cases: the old preparer runs on until the
// new image is here.

const toolsNext = registry + "build-images/ci-slot:2026.1222.1"

func nextPreparer(memory string, generation int64) protocol.LeaseEntry {
	p := preparer(l1, h2)
	p.Spec.Image = toolsNext
	if memory != "" {
		p.Memory = str(memory)
	}
	p.MemoryGeneration = generation
	return p
}

func (fx *fixture) oldPreparerRuns() {
	fx.node.seen(l1, "running", 0, "RELEASE", h1, fx.d.volumes.MountsHash(volumesShape(slots.Preparer), releaseWork, nil))
}

func (fx *fixture) stopped() bool { return fx.touched("stop", lease(l1)) }

func (fx *fixture) drainKicks() {
	for {
		select {
		case <-fx.kicks:
		default:
			return
		}
	}
}

// qits-4734: every release request of a node stood still while a new image
// was pulled. qits-5338: once it is here the old preparer goes at once, as
// qits-release drains it before it changes its spec; nothing is looked into.
func TestAnOldPreparerRunsUntilTheNewImageIsHere(t *testing.T) {
	fx := newFixture(t)
	fx.node.image(wsImage)
	fx.fake.Hang("pull+"+fakedocker.Safe(toolsNext), 2*time.Second)
	fx.oldPreparerRuns()
	began := time.Now()
	outs := fx.apply(protocol.Estate{Leases: []protocol.LeaseEntry{nextPreparer("2g", 5), workspace(l2, h1)}})
	if took := time.Since(began); took > time.Second {
		t.Fatalf("the estate waited %s for the pull", took)
	}
	if o := outs[l1]; o.State != protocol.LeaseRunning || o.Silent {
		t.Fatalf("%+v %s", o, detail(o))
	}
	if !outs[l2].Running {
		t.Fatalf("another lease is not held up: %+v %s", outs[l2], detail(outs[l2]))
	}
	await(t, "one pull", func() bool { return fx.pullsOf(toolsNext) == 1 })
	if !fx.touched("update", lease(l1)) {
		t.Fatal("it takes memory changes:", fx.fake.Joined())
	}
	if fx.stopped() || !fx.d.launcher.Kept(l1) {
		t.Fatal("it runs on while the image is pulled")
	}
	if !strings.Contains(fx.logs.String(), "system-runner keeps lease "+l1+"'s old container until "+toolsNext+" is pulled") {
		t.Fatal(fx.logs)
	}

	// the image is here: replaced at once
	fx.awaitPulled(toolsNext)
	o := fx.converge(nextPreparer("2g", 5))
	if o.State != protocol.LeaseRunning || !fx.stopped() || len(fx.runsOf(lease(l1))) != 1 {
		t.Fatalf("%+v %s %v", o, detail(o), fx.fake.Joined())
	}
	if run := fx.runsOf(lease(l1))[0]; !slices.Contains(run, toolsNext) {
		t.Fatal(run)
	}
	if fx.pullsOf(toolsNext) != 1 || fx.d.launcher.Kept(l1) {
		t.Fatal(fx.fake.Joined())
	}
	eq(t, 0, len(fx.fake.CallsOf("exec")))
	if strings.Contains(fx.logs.String(), "could not converge lease "+l1) {
		t.Fatal(fx.logs)
	}
}

func TestAPullThatFailsLeavesTheOldPreparerRunning(t *testing.T) {
	fx := newFixture(t)
	fx.node.script("pull+"+fakedocker.Safe(toolsNext), 1, "", "Error response from daemon: manifest unknown")
	fx.oldPreparerRuns()
	e := protocol.Estate{Leases: []protocol.LeaseEntry{nextPreparer("", 0)}}
	fx.apply(e)
	await(t, "the pull failed", func() bool {
		_, p := fx.d.pulls.PullingSince(toolsNext)
		return !p && fx.pullsOf(toolsNext) == 1
	})
	o := fx.apply(e)[l1]
	if o.State != protocol.LeaseRunning || o.Failed || fx.stopped() {
		t.Fatalf("%+v %s", o, detail(o))
	}
	found := false
	for _, line := range strings.Split(fx.logs.String(), "\n") {
		found = found || strings.Contains(line, "level=WARN") && strings.Contains(line, "old container") &&
			strings.Contains(line, "manifest unknown")
	}
	if !found {
		t.Fatal(fx.logs)
	}
}
