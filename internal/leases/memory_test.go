package leases

import (
	"strconv"
	"strings"
	"testing"

	"qits.wohlben.eu/qits-system-golib/protocol"
)

// EstateReconcileTest's memory cases: a running lease's memory changed in
// place (qits-3601) and the generation the limit is (qits-3983). A smaller
// limit is no longer held back while processes live (qits-4348): qits-release
// shrinks a lease only once its step's exit is in (qits-5338).

const oneG, twoG = int64(1 << 30), int64(2 << 30)

func granted(id, memory string, generation int64) protocol.LeaseEntry {
	e := pipeline(id, h1, memory)
	e.MemoryGeneration = generation
	return e
}

func (fx *fixture) runningRelease(id string, bytes int64) *ctr {
	fx.node.image(releaseImage)
	c := fx.node.seen(id, "running", 0, "RELEASE", h1, releaseMounts(work(rr)))
	c.memory = bytes
	return c
}

func (fx *fixture) updates() []string {
	var out []string
	for _, c := range fx.fake.Joined() {
		if strings.HasPrefix(c, "update ") {
			out = append(out, c)
		}
	}
	return out
}

func updateTo(bytes int64) string {
	return "update --memory " + itoa(bytes) + " --memory-swap " + itoa(2*bytes) + " " + lease(l1)
}

func itoa(n int64) string { return strconv.FormatInt(n, 10) }

func generation(r protocol.LeaseReport) int64 {
	if r.MemoryLimitGeneration == nil {
		return -1
	}
	return *r.MemoryLimitGeneration
}

func TestAReleaseLeaseWithoutAStepIsHeldOpenWithTheEntrysMemory(t *testing.T) {
	fx := newFixture(t)
	fx.node.image(releaseImage)
	if o := fx.converge(pipeline(l1, h1, "3000m")); !o.Running {
		t.Fatalf("%+v %s", o, detail(o))
	}
	run := fx.runsOf(lease(l1))[0]
	eq(t, "3000m", run[indexOfArg(run, "--memory")+1])
	eq(t, []string{"--entrypoint", "/bin/sh", releaseImage, "-c"}, run[len(run)-5:len(run)-1])
	eq(t, map[string]string{"qits.system.runner": target, "qits.system.runner.work-key": rr}, fx.fake.Volumes()[work(rr)])
}

func indexOfArg(argv []string, a string) int {
	for i, v := range argv {
		if v == a {
			return i
		}
	}
	return -1
}

func TestARunningReleaseLeaseGetsItsNewMemoryInPlaceAndReportsTheLimitItHas(t *testing.T) {
	fx := newFixture(t)
	fx.runningRelease(l1, oneG)
	if o := fx.converge(pipeline(l1, h1, "2048m")); !o.Running {
		t.Fatalf("%+v", o)
	}
	eq(t, []string{updateTo(twoG)}, fx.updates())
	if len(fx.runsOf(lease(l1))) != 0 || fx.touched("stop", lease(l1)) {
		t.Fatal("never recreated for it")
	}
	if r := fx.look()[l1]; *r.MemoryLimitBytes != twoG || r.State != protocol.LeaseRunning {
		t.Fatalf("%+v", r)
	}
	// the limit it has now is the entry's: nothing more to do
	fx.converge(pipeline(l1, h1, "2048m"))
	eq(t, 1, len(fx.updates()))
	// a failed update is logged and tried again at the next convergence
	fx.node.script("update", 1, "", "Minimum memory limit allowed is 6MB")
	fx.converge(pipeline(l1, h1, "1g"))
	fx.converge(pipeline(l1, h1, "1g"))
	eq(t, []string{updateTo(twoG), updateTo(oneG), updateTo(oneG)}, fx.updates())
	if !strings.Contains(fx.logs.String(), "could not set lease "+l1+"'s memory to 1g") {
		t.Fatal(fx.logs)
	}
}

func TestTheInventoryReportsTheMemoryGenerationOnlyOfTheLimitTheRunnerApplied(t *testing.T) {
	fx := newFixture(t)
	c := fx.runningRelease(l1, oneG)
	if r := fx.look()[l1]; r.MemoryLimitGeneration != nil {
		t.Fatal("1g is no generation the runner applied")
	}
	fx.converge(granted(l1, "2048m", 5))
	if r := fx.look()[l1]; *r.MemoryLimitBytes != twoG || generation(r) != 5 {
		t.Fatalf("%+v", r)
	}
	// generation 6's update fails: 6 is never reported, 5 only while docker still says 5's limit
	fx.node.script("update", 1, "", "Minimum memory limit allowed is 6MB")
	fx.converge(granted(l1, "1g", 6))
	if r := fx.look()[l1]; *r.MemoryLimitBytes != twoG || generation(r) != 5 {
		t.Fatalf("the record before the failure stands: %+v", r)
	}
	// docker's limit moves to 6's after all: still no generation, as none was recorded for it
	c.memory = oneG
	if r := fx.look()[l1]; r.MemoryLimitGeneration != nil {
		t.Fatalf("%+v", r)
	}
	// generation 7 grants the limit the container already has: no update, and 7 is applied
	n := len(fx.updates())
	fx.converge(granted(l1, "1g", 7))
	if r := fx.look()[l1]; generation(r) != 7 || len(fx.updates()) != n {
		t.Fatalf("%+v", r)
	}
}

// qits-5338: qits-release orders a lease's memory against its steps, so a
// smaller limit is applied as asked, at once, and nothing is looked into first.
func TestASmallerMemoryIsAppliedAsAsked(t *testing.T) {
	fx := newFixture(t)
	fx.runningRelease(l1, twoG)
	fx.converge(granted(l1, "2g", 5))
	if generation(fx.look()[l1]) != 5 {
		t.Fatal(fx.look())
	}
	fx.converge(granted(l1, "1g", 6))
	eq(t, []string{updateTo(oneG)}, fx.updates())
	if r := fx.look()[l1]; *r.MemoryLimitBytes != oneG || generation(r) != 6 {
		t.Fatalf("%+v", r)
	}
	eq(t, 0, len(fx.fake.CallsOf("exec")))
}

// A restarted runner applies a smaller limit at once too: it noted none.
func TestTheFirstShrinkARestartedRunnerSeesIsAppliedAtOnce(t *testing.T) {
	fx := newFixture(t)
	fx.runningRelease(l1, twoG)
	fx.converge(granted(l1, "1g", 6))
	eq(t, []string{updateTo(oneG)}, fx.updates())
	eq(t, int64(6), generation(fx.look()[l1]))
}
