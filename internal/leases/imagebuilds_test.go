package leases

import (
	"context"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"qits.wohlben.eu/qits-system-golib/protocol"

	"qits.wohlben.eu/qits-system-runner-godaemon/internal/buildplane"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/leases/fakedocker"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/runner"
)

// qits-5338: builds on the node's shared builder that qits-release begins and
// ends itself, over the keeper as production has it.

const (
	step         = "step-1-1"
	buildNet     = "qits-system-runner-shared-r1"
	oldBuildNet  = "qits-system-runner-build-r1"
	builderAt    = "tcp://qits-system-runner-buildkitd-r1:1234"
	sharedByStep = "image build " + step + " of lease " + l1 + " runs"
)

// buildFixture is a node with a build plane and one release lease that builds images.
type buildFixture struct {
	*fixture
	env   runner.Env
	deps  Deps
	waits atomic.Value // string: the mirror's ReleaseWaits
	entry protocol.LeaseEntry
}

type waitingMirror struct {
	Mirror
	waits *atomic.Value
}

func (m waitingMirror) ReleaseWaits() string { return m.waits.Load().(string) }

func newBuildFixture(t *testing.T, opts ...option) *buildFixture {
	t.Helper()
	b := &buildFixture{}
	b.waits.Store("")
	plane := func(e *runner.Env, d *Deps, _ *Seams) {
		area, err := buildplane.New(*e, nil)
		if err != nil {
			t.Fatal(err)
		}
		d.BuildPlane, d.Mirror = area, waitingMirror{waits: &b.waits}
		b.env, b.deps = *e, *d
	}
	b.fixture = newFixture(t, append(opts, plane)...)
	b.node.image(b.deps.BuildPlane.BuilderImage())
	b.node.seen(l1, "running", 0, "RELEASE", h1, "")
	b.entry = release(l1, h1)
	b.entry.Spec.Env[protocol.EnvReleaseImageBuilder] = protocol.ImageBuilderRootless
	b.takes(b.entry)
	return b
}

func (b *buildFixture) takes(entries ...protocol.LeaseEntry) {
	b.t.Helper()
	if err := b.d.Estate(context.Background(), protocol.Estate{Leases: entries}); err != nil {
		b.t.Fatal(err)
	}
}

// restart is the next runner on the node: its state files, and no estate yet.
func (b *buildFixture) restart() {
	b.t.Helper()
	b.d.Close()
	area, err := buildplane.New(b.env, nil)
	if err != nil {
		b.t.Fatal(err)
	}
	b.deps.BuildPlane = area
	if b.d, err = NewWith(b.env, b.deps, Seams{NoTicker: true}); err != nil {
		b.t.Fatal(err)
	}
	b.t.Cleanup(b.d.Close)
}

func (b *buildFixture) ask(op protocol.ImageBuildOp, id string) protocol.ImageBuildResult {
	b.t.Helper()
	r := protocol.SharedImageBuild{RequestID: "r-" + id, Op: op, LeaseID: l1, BuildID: id}
	if op == protocol.ImageBuildBegin {
		r.Image = str("svc")
	}
	got := b.d.ImageBuild(context.Background(), r)
	eq(b.t, "r-"+id, got.RequestID)
	return got
}

// begins asks for a build and wants the answer: an address, or a detail with said in it.
func (b *buildFixture) begins(id string, status protocol.DockerStatus, address, said string) {
	b.t.Helper()
	r := b.ask(protocol.ImageBuildBegin, id)
	if r.Status != status || deref(r.Address) != address || !strings.Contains(deref(r.Detail), said) || (said == "") != (r.Detail == nil) {
		b.t.Fatalf("%s %q (%s), want %s %q (%s)", r.Status, deref(r.Address), deref(r.Detail), status, address, said)
	}
}

func (b *buildFixture) ends(id string) {
	b.t.Helper()
	eq(b.t, protocol.StatusOK, b.ask(protocol.ImageBuildEnd, id).Status)
}

func (b *buildFixture) joined() bool {
	c := b.node.get(lease(l1))
	b.node.mu.Lock()
	defer b.node.mu.Unlock()
	return c != nil && slices.Contains(c.networks, buildNet)
}

func (b *buildFixture) onRecord(key string) bool {
	return b.deps.BuildPlane.(*buildplane.Area).SharedBuilds().Runs(key)
}

func TestABuildJoinsTheSharedBuilderUntilItsEnd(t *testing.T) {
	b := newBuildFixture(t)
	eq(t, true, b.d.SharesBuilder())
	b.begins(step, protocol.StatusOK, builderAt, "")
	b.begins(step, protocol.StatusOK, builderAt, "")
	eq(t, true, b.joined())
	eq(t, sharedByStep, b.busy())
	b.node.image(b.entry.Spec.Image)
	eq(t, sharedByStep, b.reads().Person) // a reset of the mirror waits for it (qits-5511)
	b.begins("step-2-1", protocol.StatusOK, builderAt, "")
	b.ends(step)
	eq(t, true, b.joined())
	b.ends("step-2-1")
	eq(t, false, b.joined())
	eq(t, "", b.busy())
	b.ends(step)
	b.ends("never-begun")
	b.begins(step, protocol.StatusOK, "", "ended already")
	eq(t, false, b.joined())
}

// qits-5521: the same container joins and leaves for each of its builds. An
// Engine before 28 gives the default route to the network whose name sorts first.
func TestTheDefaultRouteOfALeaseStaysOverAllItsBuilds(t *testing.T) {
	b := newBuildFixture(t)
	c := b.node.get(lease(l1))
	for _, on := range [][]string{{leaseNet}, {leaseNet, "qits-private"}} {
		c.networks = slices.Clone(on)
		route := slices.Min(on)
		for _, id := range []string{"a", "b", "c"} {
			id += "-" + route
			b.begins(id, protocol.StatusOK, builderAt, "")
			eq(t, len(on)+1, len(c.networks))
			eq(t, route, slices.Min(c.networks))
			b.ends(id)
			eq(t, on, c.networks)
		}
	}
}

// qits-5521: a build that began under an older runner, which joined its
// container to the build network, counts while it runs, and leaves both.
func TestABuildOnAnOlderRunnersNetworkCountsAndLeavesItAtItsEnd(t *testing.T) {
	b := newBuildFixture(t)
	b.begins(step, protocol.StatusOK, builderAt, "")
	c := b.node.get(lease(l1))
	c.networks = []string{leaseNet, oldBuildNet}
	eq(t, sharedByStep, b.busy())
	b.begins(step, protocol.StatusOK, builderAt, "") // asked again
	eq(t, true, b.joined())
	b.ends(step)
	eq(t, []string{leaseNet}, c.networks)
}

// What an older runner wrote down for a command (<lease>/<exec id>) is another
// build than one of the same id, and keeps no mirror.
func TestABuildAndAnOlderRunnersCommandOfOneNameAreTwo(t *testing.T) {
	b := newBuildFixture(t)
	k := b.deps.BuildPlane.(*buildplane.Area).SharedBuilds()
	if a, why := k.Begin(context.Background(), l1+"/"+step, rr, "svc", lease(l1)); a == "" {
		t.Fatal(why)
	}
	eq(t, "", b.busy()) // the command counts by itself
	b.begins(step, protocol.StatusOK, builderAt, "")
	b.ends(step)
	eq(t, true, b.onRecord(l1+"/"+step))
	eq(t, true, b.joined())
}

func TestABuildIsRefusedWhileTheMirrorIsHeldAndOneThatRunsIsNot(t *testing.T) {
	b := newBuildFixture(t)
	b.begins(step, protocol.StatusOK, builderAt, "")
	b.waits.Store("the node mirror is about to be replaced")
	b.begins("step-2-1", protocol.StatusRefused, "", "about to be replaced")
	eq(t, false, b.onRecord(buildKey(l1, "step-2-1")))
	b.begins(step, protocol.StatusOK, builderAt, "") // the hold waits for it, so it cannot wait for the hold
	b.ends(step)
	eq(t, "", b.busy())
}

func TestABuildWaitsForRoomOnTheDisk(t *testing.T) {
	b := newBuildFixture(t, withEnv(func(e *runner.Env) { e.Runner.PullReserve.Bytes = 1 << 62 }))
	b.begins(step, protocol.StatusRefused, "", "disk has")
	eq(t, "", b.busy())
}

// The mirror begins its hold and then asks Busy: a begin that asked before the
// hold is seen, though it is not on record yet.
func TestABeginUnderWayKeepsTheMirror(t *testing.T) {
	b := newBuildFixture(t)
	in, goOn := make(chan struct{}), make(chan struct{})
	var first atomic.Bool
	b.fake.Func(func(argv []string) (fakedocker.Answer, bool) {
		if argv[0] == "image" && argv[1] == "inspect" && first.CompareAndSwap(false, true) {
			close(in)
			<-goOn
		}
		return fakedocker.Answer{}, false
	})
	done := make(chan struct{})
	go func() { defer close(done); b.begins(step, protocol.StatusOK, builderAt, "") }()
	<-in
	eq(t, false, b.onRecord(buildKey(l1, step)))
	eq(t, "an image build begins", b.busy())
	close(goOn)
	<-done
	eq(t, sharedByStep, b.busy())
}

func TestABuildsEndNeedsNoContainerNoEstateAndNoRunnerThatKnewIt(t *testing.T) {
	b := newBuildFixture(t)
	b.begins(step, protocol.StatusOK, builderAt, "")
	b.begins("step-2-1", protocol.StatusOK, builderAt, "")
	b.restart()
	eq(t, sharedByStep, b.busy())
	b.ends(step)
	b.node.answer([]string{"rm", "-f", lease(l1)})
	b.ends("step-2-1")
	eq(t, false, b.onRecord(buildKey(l1, step)) || b.onRecord(buildKey(l1, "step-2-1")))
	b.restart()
	b.takes(b.entry)
	b.node.seen(l1, "running", 0, "RELEASE", h1, "")
	b.begins(step, protocol.StatusOK, "", "ended already")
}

func TestABuildWhoseContainerWentHoldsNoMirrorAndIsSettled(t *testing.T) {
	b := newBuildFixture(t)
	b.begins(step, protocol.StatusOK, builderAt, "")
	b.node.answer([]string{"rm", "-f", lease(l1)})
	eq(t, "", b.busy())
	eq(t, true, b.onRecord(buildKey(l1, step)))
	b.clock.add(11 * time.Minute)
	b.fake.Func(func(argv []string) (fakedocker.Answer, bool) {
		return fakedocker.Answer{Out: "[]"}, slices.Contains(argv, "du")
	})
	if _, _, failure := b.d.CleanBuilder(context.Background(), false, []string{"golang:1.27"}); failure != "" {
		t.Fatal(failure)
	}
	eq(t, false, b.onRecord(buildKey(l1, step)))
	b.ends(step)
}

func TestABuildThatCannotHaveTheSharedBuilderIsToldWhy(t *testing.T) {
	b := newBuildFixture(t)
	b.node.script("network-connect", 1, "", "no such network")
	b.begins(step, protocol.StatusOK, "", "no such network")
	eq(t, false, b.onRecord(buildKey(l1, step)))
	b.node.unscript("network-connect")

	b.takes(release(l1, h1))
	b.begins(step, protocol.StatusOK, "", "no image builder")

	out := b.logs.String()
	for _, line := range strings.Split(out, "\n") {
		if strings.Contains(line, "with its request's own builder") && !strings.Contains(line, "level=INFO") {
			t.Errorf("expected INFO for own-builder fallback, got: %s", line)
		}
	}
	if n := strings.Count(out, "with its request's own builder"); n != 2 {
		t.Errorf("expected 2 own-builder fallback logs, got %d:\n%s", n, out)
	}

	b.takes(workspace(l1, h1))
	b.begins(step, protocol.StatusNotFound, "", "no running RELEASE lease")
	b.takes(b.entry)
	b.node.script("inspect", 1, "", noDocker)
	b.begins(step, protocol.StatusFailed, "", "did not answer")
	b.node.unscript("inspect")
	b.node.answer([]string{"stop", lease(l1)})
	b.begins(step, protocol.StatusNotFound, "", "no running container")

	none := newFixture(t)
	eq(t, false, none.d.SharesBuilder())
	eq(t, protocol.StatusOK, none.d.ImageBuild(context.Background(),
		protocol.SharedImageBuild{Op: protocol.ImageBuildEnd, LeaseID: l1, BuildID: step}).Status)
}

// qits-5496: the pins of a request outlive the runner, and the next one deletes
// nothing by them before its estate says which requests are open.
func TestTheBuilderIsCleanedByTheLastPinsOnceTheEstateIsThere(t *testing.T) {
	b := newBuildFixture(t)
	estate := protocol.Estate{Leases: []protocol.LeaseEntry{b.entry}, WorkVolumes: []string{rr}}
	if err := b.d.Estate(context.Background(), estate); err != nil {
		t.Fatal(err)
	}
	b.begins(step, protocol.StatusOK, builderAt, "")
	b.ends(step)
	b.fake.Func(func(argv []string) (fakedocker.Answer, bool) {
		return fakedocker.Answer{Out: `[{"id":"golang01","size":1,"createdAt":"2020-01-01T00:00:00Z","description":"pulled from docker.io/library/golang:1.27@sha256:a"},` +
			`{"id":"orphan01","size":7,"createdAt":"2020-01-01T00:00:00Z","description":"x"}]`}, slices.Contains(argv, "du")
	})
	cleans := func(what string, dryRun bool, pins []string, want ...string) {
		t.Helper()
		before := len(b.fake.Joined())
		if _, _, failure := b.d.CleanBuilder(context.Background(), dryRun, pins); failure != "" {
			t.Fatal(what, failure)
		}
		gone := map[string]bool{}
		for _, call := range b.fake.Joined()[before:] {
			if _, id, ok := strings.Cut(call, "buildctl prune --all --filter id=="); ok {
				gone[strings.Fields(id)[0]] = true
			} else if strings.Contains(call, "prune") {
				t.Fatal(what, call)
			}
		}
		eq(t, len(want), len(gone))
		for _, id := range want {
			eq(t, true, gone[id])
		}
	}
	cleans("never given pins", false, nil)
	cleans("a dry run brings the pins", true, []string{"golang:1.27"})
	b.restart()
	cleans("no estate yet", false, nil)
	if err := b.d.Estate(context.Background(), estate); err != nil {
		t.Fatal(err)
	}
	cleans("the estate is there", false, nil, "orphan01")
}
