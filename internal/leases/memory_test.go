package leases

import (
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"qits.wohlben.eu/qits-system-golib/protocol"

	"qits.wohlben.eu/qits-system-runner-godaemon/internal/leases/fakedocker"
)

// EstateReconcileTest's memory cases: a running lease's memory changed in
// place (qits-3601), the generation the limit is (qits-3983), and the
// smaller limit held back while the memory in use does not fit (qits-4348). The
// look itself is tested in shrink_test.go.

const oneG, twoG = int64(1 << 30), int64(2 << 30)

// topStep is docker top of a release container whose step daemon runs a step.
const topStep = topIdle + "5030                5021                Ss                  /usr/bin/bash -c ./mvnw verify\n"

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

func TestASmallerMemoryWaitsForWhatCannotBeReclaimedAndIsTriedAgainWithoutAnEstate(t *testing.T) {
	fx := newFixture(t)
	fx.runningRelease(l1, twoG)
	fx.converge(granted(l1, "2g", 5))
	if generation(fx.look()[l1]) != 5 {
		t.Fatal(fx.look())
	}
	fx.node.uses(oneG + 1)
	fx.converge(granted(l1, "1g", 6))
	if len(fx.updates()) != 0 {
		t.Fatal("the limit stays")
	}
	r := fx.look()[l1]
	if *r.MemoryLimitBytes != twoG || generation(r) != 6 {
		t.Fatalf("reported at the size it has, as the answer to the current entry: %+v", r)
	}
	// tried again: each retry the dispatcher's kick brings
	for i := 0; i < ShrinkWarnAttempt; i++ {
		fx.d.RetryShrinks()
		fx.converge(granted(l1, "1g", 6))
	}
	kept := strings.Count(fx.logs.String(), itoa(oneG+1)+" bytes in use cannot be reclaimed")
	if kept != 2 || !strings.Contains(fx.logs.String(), "level=WARN msg=\"system-runner keeps lease") {
		t.Fatalf("one INFO, one WARN: %s", fx.logs)
	}
	// too little left free below the limit holds it as well
	fx.node.uses(oneG - ShrinkMargin + 1)
	fx.d.RetryShrinks()
	fx.converge(granted(l1, "1g", 6))
	if len(fx.updates()) != 0 {
		t.Fatal(fx.updates())
	}
	// 32 MiB of headroom left: applied at the next retry, with no estate sent
	fx.node.uses(oneG - ShrinkMargin)
	fx.d.RetryShrinks()
	fx.converge(granted(l1, "1g", 6))
	eq(t, []string{updateTo(oneG)}, fx.updates())
	if r := fx.look()[l1]; *r.MemoryLimitBytes != oneG || generation(r) != 6 {
		t.Fatalf("%+v", r)
	}
}

func TestAConvergenceOfAHeldShrinkWithoutARetryOnlyNotesTheEntry(t *testing.T) {
	fx := newFixture(t)
	fx.runningRelease(l1, twoG)
	fx.node.uses(twoG)
	fx.converge(granted(l1, "1g", 6))
	looks := fx.node.looked()
	fx.converge(granted(l1, "1g", 7))
	if fx.node.looked() != looks {
		t.Fatal("a convergence of a lease whose shrink waits just notes the entry")
	}
	if generation(fx.look()[l1]) != 7 {
		t.Fatal(fx.look())
	}
}

func TestAHeldShrinkWaitsForTheStepThatRunsAndIsThenApplied(t *testing.T) {
	fx := newFixture(t)
	c := fx.runningRelease(l1, twoG)
	fx.converge(granted(l1, "2g", 5))
	fx.node.uses(twoG)
	fx.converge(granted(l1, "128m", 6))
	if r := fx.look()[l1]; *r.MemoryLimitBytes != twoG || generation(r) != 6 {
		t.Fatalf("%+v", r)
	}
	before := strings.Count(fx.logs.String(), "level=WARN")
	fx.node.uses(0)
	fx.node.top(c, topStep)
	fx.d.RetryShrinks()
	fx.converge(granted(l1, "1g", 7))
	if r := fx.look()[l1]; *r.MemoryLimitBytes != twoG || generation(r) != 7 {
		t.Fatalf("%+v", r)
	}
	for i := 0; i < ShrinkWarnAttempt+1; i++ {
		fx.d.RetryShrinks()
		fx.converge(granted(l1, "1g", 7))
	}
	if len(fx.updates()) != 0 || strings.Count(fx.logs.String(), "level=WARN") != before {
		t.Fatalf("the limit stays while a step runs, unwarned: %v %s", fx.updates(), fx.logs)
	}
	fx.node.top(c, topIdle)
	fx.d.RetryShrinks()
	fx.converge(granted(l1, "1g", 7))
	eq(t, []string{updateTo(oneG)}, fx.updates())
	if r := fx.look()[l1]; generation(r) != 7 || *r.MemoryLimitBytes != oneG {
		t.Fatalf("%+v", r)
	}
}

func TestAShrinkHeldForAMomentIsTriedAgainWithinSeconds(t *testing.T) {
	fx := newFixture(t)
	fx.runningRelease(l1, twoG)
	fx.converge(granted(l1, "2g", 5))
	fx.node.uses(twoG)
	fx.converge(granted(l1, "1g", 6))
	fx.node.uses(0)
	select {
	case ids := <-fx.kicks:
		eq(t, []string{l1}, ids)
	case <-time.After(ShrinkRetryQuick + 5*time.Second):
		t.Fatal("no quick retry")
	}
	fx.converge(granted(l1, "1g", 6))
	eq(t, []string{updateTo(oneG)}, fx.updates())
}

func TestAShrinkThatRunningWorkHoldsForTenMinutesIsWarnedOfOnce(t *testing.T) {
	fx := newFixture(t)
	c := fx.runningRelease(l1, twoG)
	fx.node.top(c, topStep)
	fx.converge(granted(l1, "1g", 6))
	for i := 0; i < ShrinkWarnAttempt+1; i++ {
		fx.d.RetryShrinks()
		fx.converge(granted(l1, "1g", 6))
	}
	if strings.Contains(fx.logs.String(), "level=WARN") {
		t.Fatal(fx.logs)
	}
	fx.clock.add(ShrinkWarnAfter)
	for i := 0; i < 3; i++ {
		fx.d.RetryShrinks()
		fx.converge(granted(l1, "1g", 6))
	}
	if n := strings.Count(fx.logs.String(), "level=WARN"); n != 1 || !strings.Contains(fx.logs.String(), "a step runs in it and may have started under a larger limit") {
		t.Fatalf("%d %s", n, fx.logs)
	}
}

func TestALookThatHangsHoldsNoOtherLeaseUp(t *testing.T) {
	fx := newFixture(t)
	fx.runningRelease(l1, twoG)
	fx.node.image(wsImage)
	fx.node.stuck = 3 * time.Second
	var wg sync.WaitGroup
	wg.Add(1)
	go func() { defer wg.Done(); fx.converge(granted(l1, "1g", 6)) }()
	await(t, "the look began", func() bool { return fx.node.looked() > 0 })
	began := time.Now()
	if o := fx.converge(workspace(l2, h2)); !o.Running {
		t.Fatalf("%+v %s", o, detail(o))
	}
	if took := time.Since(began); took > 2*time.Second {
		t.Fatalf("the other lease took %s", took)
	}
	wg.Wait()
}

func TestAnOrdinaryShrinkIsAppliedWhileAStepRuns(t *testing.T) {
	fx := newFixture(t)
	c := fx.runningRelease(l1, twoG)
	fx.converge(granted(l1, "2g", 5))
	fx.node.top(c, topStep)
	fx.converge(granted(l1, "1g", 6))
	eq(t, []string{updateTo(oneG)}, fx.updates())
}

func TestTheFirstShrinkARestartedRunnerSeesWaitsForTheStepThatRuns(t *testing.T) {
	fx := newFixture(t)
	c := fx.runningRelease(l1, twoG)
	fx.node.top(c, topStep)
	fx.converge(granted(l1, "1g", 6))
	if len(fx.updates()) != 0 || generation(fx.look()[l1]) != 6 {
		t.Fatal(fx.updates())
	}
	fx.node.top(c, topIdle)
	fx.d.RetryShrinks()
	fx.converge(granted(l1, "1g", 6))
	eq(t, []string{updateTo(oneG)}, fx.updates())
}

func TestANewStepsLargerMemoryIsSetWhileAShrinkWaited(t *testing.T) {
	fx := newFixture(t)
	fx.runningRelease(l1, twoG)
	fx.node.uses(twoG)
	fx.converge(granted(l1, "1g", 6))
	fx.converge(granted(l1, "3g", 7))
	eq(t, []string{updateTo(3 << 30)}, fx.updates())
	if generation(fx.look()[l1]) != 7 || len(fx.d.launcher.HeldShrinks()) != 0 {
		t.Fatal(fx.look())
	}
}

// A daemon's step that needs more than it declared, or what one left behind, is the
// container's memory like any other: the limit stays although no step is waited for.
func TestASmallerMemoryDoesNotKillAStepThatUsesMoreThanItDeclared(t *testing.T) {
	fx := newFixture(t)
	c := fx.runningRelease(l1, twoG)
	fx.converge(granted(l1, "2g", 5))
	fx.node.top(c, topStep)
	fx.node.uses(oneG + oneG/2)
	fx.converge(granted(l1, "1g", 6))
	if len(fx.updates()) != 0 {
		t.Fatalf("the limit went below the memory in use: %v", fx.updates())
	}
	if r := fx.look()[l1]; *r.MemoryLimitBytes != twoG || generation(r) != 6 {
		t.Fatalf("qits-system is told the size it keeps: %+v", r)
	}
}

// A workspace's processes are no steps: none keeps the first smaller limit after a restart.
func TestOnlyAReleaseContainerIsAskedForSteps(t *testing.T) {
	fx := newFixture(t)
	fx.node.image(wsImage)
	e := workspace(l2, h2)
	fx.converge(e)
	eq(t, 0, len(fx.fake.CallsOf("top")))
	if w := fx.d.launcher.shrink.Look(t.Context(), e, lease(l2), oneG, true).waits; w != nil {
		t.Fatal(w)
	}
	eq(t, 0, len(fx.fake.CallsOf("top")))
}

func TestAnEstateTriesAHeldShrinkAgain(t *testing.T) {
	fx := newFixture(t)
	fx.runningRelease(l1, twoG)
	fx.node.uses(twoG)
	fx.apply(protocol.Estate{Leases: []protocol.LeaseEntry{granted(l1, "1g", 6)}})
	eq(t, 0, len(fx.updates()))
	fx.node.uses(0)
	fx.apply(protocol.Estate{Leases: []protocol.LeaseEntry{granted(l1, "1g", 6)}})
	eq(t, []string{updateTo(oneG)}, fx.updates())
}

// The kernel writes pages within about half a minute, longer than ShrinkWarnAttempt
// tries take: that wait is ordinary and logs no warning (qits-5338).
func TestASmallerMemoryWaitsForUnwrittenPagesWithoutAWarning(t *testing.T) {
	fx := newFixture(t)
	fx.runningRelease(l1, twoG)
	fx.converge(granted(l1, "2g", 5))
	fx.node.unwritten = 500 << 20
	fx.converge(granted(l1, "512m", 6))
	for range 2 * ShrinkWarnAttempt {
		fx.clock.add(ShrinkRetryQuick)
		fx.d.RetryShrinks()
		fx.converge(granted(l1, "512m", 6))
	}
	if len(fx.updates()) != 0 || strings.Contains(fx.logs.String(), "level=WARN") {
		t.Fatal(fx.updates(), fx.logs)
	}
	if !strings.Contains(fx.logs.String(), "before the kernel wrote "+itoa(500<<20)+" of them to disk") {
		t.Fatal(fx.logs)
	}
	fx.node.unwritten = 0
	fx.d.RetryShrinks()
	fx.converge(granted(l1, "512m", 6))
	eq(t, []string{updateTo(512 << 20)}, fx.updates())
}

// qits-5338: a release runs from its first to its last step without docker exec from
// outside: neither a request's container nor the preparer's is entered in its life.
func TestAReleaseLeaseLivesAndEndsWithoutADockerExec(t *testing.T) {
	for name, entry := range map[string]func(string, int64) protocol.LeaseEntry{
		"a request": func(memory string, generation int64) protocol.LeaseEntry { return granted(l1, memory, generation) },
		"a preparer": func(memory string, generation int64) protocol.LeaseEntry {
			e := preparer(l1, h1)
			e.Memory, e.MemoryGeneration = str(memory), generation
			return e
		},
	} {
		t.Run(name, func(t *testing.T) {
			fx := newFixture(t)
			fx.node.image(releaseImage)
			apply := func(memory string, generation int64) {
				t.Helper()
				e := protocol.Estate{Leases: []protocol.LeaseEntry{entry(memory, generation)}}
				if o := fx.apply(e)[l1]; !o.Running {
					t.Fatalf("%+v %s", o, detail(o))
				}
			}
			apply("1g", 1)
			c := fx.node.get(lease(l1))
			fx.node.top(c, topStep)
			apply("2g", 2)
			fx.d.Busy(t.Context())
			for _, mounting := range [][]string{nil, {lease(l1)}} { // a reset of the mirror looks (qits-5511)
				if r, err := fx.d.Readers(t.Context(), mounting, true); err != nil || len(r.Go) != 1 {
					t.Fatal(r, err)
				}
			}
			fx.node.uses(twoG)
			apply("1g", 3) // held for the memory in use
			fx.node.uses(0)
			apply("1g", 3) // held for the step
			fx.node.top(c, topIdle)
			apply("1g", 3)
			eq(t, []string{updateTo(twoG), updateTo(oneG)}, fx.updates())
			fx.look()
			fx.apply(protocol.Estate{})
			if o := fx.d.Remove(t.Context(), l1); o.State != protocol.LeaseEnded {
				t.Fatalf("%+v", o)
			}
			for _, call := range fx.fake.CallsOf("exec") {
				if call = fakedocker.WithoutConfig(call); slices.Contains(call, lease(l1)) || slices.Contains(call, c.id) {
					t.Fatalf("docker exec in the release container: %q", call)
				}
			}
		})
	}
}
