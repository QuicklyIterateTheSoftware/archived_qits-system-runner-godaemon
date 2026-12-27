package leases

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/qits-integrations-golib/docker"

	"qits.wohlben.eu/qits-system-runner-godaemon/internal/runner"
)

// The look before a smaller limit (qits-4348), over what the docker engine
// says of the container's memory; runner/enginestats_test.go has the engine's side.

const (
	idleLimit = int64(128) << 20
	mib       = int64(1) << 20
)

type shrinkBench struct {
	now    time.Time
	memory runner.ContainerMemory
	err    error
	top    docker.Separated
	looks  int
	logs   strings.Builder
	s      *shrinks
}

func newShrinkBench() *shrinkBench {
	b := &shrinkBench{now: time.Now(), top: docker.Separated{Stdout: topIdle}, memory: runner.ContainerMemory{Usage: mib}}
	d := runner.NewFakeDocker("docker", 20*time.Second, func(_ context.Context, argv []string, _ time.Duration) docker.Separated {
		if argv[1] != "top" {
			return docker.Separated{ExitCode: 1, StderrTail: "unexpected docker " + argv[1]}
		}
		return b.top
	})
	d.Memory = func(ctx context.Context, name string) (runner.ContainerMemory, error) {
		if _, limited := ctx.Deadline(); !limited || name != "c1" {
			return runner.ContainerMemory{}, errors.New("no deadline, or another container")
		}
		b.looks++
		return b.memory, b.err
	}
	b.s = newShrinks(target, d, func() time.Time { return b.now }, slog.New(slog.NewTextHandler(&b.logs, nil)), stepLook)
	return b
}

func (b *shrinkBench) look(kept bool) shrinkLook {
	return b.s.Look(context.Background(), release(l1, h1), "c1", idleLimit, kept)
}

func (b *shrinkBench) why(kept bool) string {
	if w := b.look(kept).waits; w != nil {
		return w.Why
	}
	return ""
}

func TestAShrinkNeverGoesBelowTheMemoryTheKernelCannotReclaim(t *testing.T) {
	b := newShrinkBench()
	b.memory = runner.ContainerMemory{Usage: 900 * mib, File: 800 * mib, SlabReclaimable: 20 * mib}
	eq(t, "", b.why(false)) // page cache, active or not, and slab are no reason
	b.memory.File = 300 * mib
	eq(t, &ShrinkWait{Why: "608174080 bytes in use cannot be reclaimed"}, b.look(false).waits) // a process, or a tmpfs file
	b.memory = runner.ContainerMemory{Usage: 900 * mib, File: 950 * mib}
	eq(t, "", b.why(false)) // figures of two moments
}

func TestPagesNotYetWrittenHoldAShrinkAndAreNoFault(t *testing.T) {
	b := newShrinkBench()
	b.memory = runner.ContainerMemory{Usage: 900 * mib, File: 860 * mib, Unwritten: 400 * mib}
	eq(t, &ShrinkWait{Why: "461373440 bytes in use cannot be reclaimed before the kernel wrote 419430400 of them to disk", ByWork: true},
		b.look(false).waits)
	b.memory.File = 500 * mib // too much without them as well
	eq(t, &ShrinkWait{Why: "838860800 bytes in use cannot be reclaimed"}, b.look(false).waits)
	b.memory = runner.ContainerMemory{Usage: 60 * mib, File: 20 * mib, Unwritten: 40 * mib} // written while it was counted
	eq(t, "", b.why(false))
}

func TestASmallerLimitLeavesAMarginAndAnIdleContainerStillFits(t *testing.T) {
	b := newShrinkBench()
	for _, used := range []int64{4, 96} {
		b.memory.Usage = used * mib
		eq(t, "", b.why(false))
	}
	b.memory.Usage++
	if b.why(false) == "" {
		t.Fatal("less than 32 MiB free is too little")
	}
}

func TestALookThatFailsIsAReasonNotToShrink(t *testing.T) {
	b := newShrinkBench()
	b.err = errors.New("the docker engine's stats have no file_dirty")
	eq(t, &ShrinkWait{Why: "its memory in use could not be read: the docker engine's stats have no file_dirty"}, b.look(false).waits)
	b.err, b.top = nil, docker.Separated{ExitCode: 1, StderrTail: "no such container"}
	if w := b.why(true); !strings.Contains(w, "could not be read") {
		t.Fatal(w)
	}
	eq(t, "", b.why(false)) // who runs is asked only of a limit that may have been kept
}

func TestALookThatHangsIsGivenUpAndItsLeaseIsLeftAloneForAWhile(t *testing.T) {
	b := newShrinkBench()
	b.err = context.DeadlineExceeded
	for _, rest := range []time.Duration{30, 60, 120, 240, 300, 300} {
		before := b.looks
		if w := b.why(false); !strings.Contains(w, "could not be read") {
			t.Fatal(w)
		}
		b.now = b.now.Add(rest*time.Second - time.Millisecond)
		eq(t, "the last look into it timed out", b.why(false))
		eq(t, before+1, b.looks) // docker is not asked again yet
		b.now = b.now.Add(time.Millisecond)
	}
	b.err = nil
	eq(t, "", b.why(false))
	// a docker top that hangs counts too, from the beginning
	b.top = docker.Separated{ExitCode: -1, TimedOut: true}
	b.why(true)
	eq(t, "the last look into it timed out", b.why(true))
	b.s.Retain(map[string]bool{})
	eq(t, "", b.why(false))
}

func TestALookIsGoodForAMomentOnly(t *testing.T) {
	b := newShrinkBench()
	look := b.look(true)
	b.now = b.now.Add(lookValid + time.Millisecond)
	set := 0
	eq(t, &ShrinkWait{Why: "the look into it is too old", ByWork: true}, b.s.Set(look, func() { set++ }))
	b.now = b.now.Add(-time.Second)
	eq(t, (*ShrinkWait)(nil), b.s.Set(look, func() { set++ }))
	eq(t, 1, set)
}

// One warning per runner that no limit of the node goes down, however many leases ask.
func TestAnEngineWithoutTheFiguresIsWarnedOfOnceForTheNode(t *testing.T) {
	b := newShrinkBench()
	ask := func(err error) {
		t.Helper()
		b.err = err
		for _, id := range []string{l1, l2, l1} {
			b.s.Look(context.Background(), release(id, h1), "c1", idleLimit, false)
			b.now = b.now.Add(shrinkBackoffMax) // past what a timeout leaves alone
		}
	}
	warned := func(want int) {
		t.Helper()
		if n := strings.Count(b.logs.String(), "lowers no memory limit on this node"); n != want {
			t.Fatalf("%d warnings, want %d: %s", n, want, b.logs.String())
		}
	}
	missing := runner.NodeWide{Err: errors.New("the docker engine's stats have no file_dirty")}
	stopped, slow := errors.New("the container does not run"), runner.NodeWide{Err: context.DeadlineExceeded}
	ask(stopped)
	ask(slow)
	warned(0)
	ask(missing)
	warned(1)
	if !strings.Contains(b.logs.String(), "level=WARN msg=\"system-runner of target "+target+" lowers no memory limit on this node until the docker engine says"+
		" what its containers use: the docker engine's stats have no file_dirty\"") {
		t.Fatal(b.logs.String())
	}
	ask(stopped)
	ask(slow)
	ask(missing) // nothing worked in between
	warned(1)
	ask(nil)
	warned(1)
	ask(runner.NodeWide{Err: errors.New("dial unix /var/run/docker.sock: connect: no such file or directory")})
	warned(2)
}
