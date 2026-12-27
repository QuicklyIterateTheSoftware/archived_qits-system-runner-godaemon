package leases

import (
	"context"
	"slices"
	"strings"
	"testing"

	"qits.wohlben.eu/qits-integrations-golib/docker"
	"qits.wohlben.eu/qits-system-golib/protocol"

	"qits.wohlben.eu/qits-system-runner-godaemon/internal/leases/execs"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/leases/names"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/leases/slots"
)

// qits-5511: what a reset of the node mirror interrupts, and what it never does.

const l3 = "33333333-e0bb-4d93-90d4-391aa10d9153"

// resetting is a node mirror of which only the wait counts.
type resetting struct{ waits string }

func (m *resetting) Artifacts(names.NodeArtifacts) map[string]string { return nil }
func (m *resetting) ReleaseWaits() string                            { return "" }
func (m *resetting) GitWaits(*slots.Policy, protocol.LeaseEntry) string {
	return m.waits
}
func (m *resetting) GitObjects(*slots.Policy, protocol.LeaseEntry) (map[string]string, []docker.VolumeView) {
	return nil, nil
}

func (fx *fixture) never(containers ...string) []string {
	fx.t.Helper()
	out, err := fx.d.Never(context.Background(), containers)
	if err != nil {
		fx.t.Fatal(err)
	}
	return out
}

func (fx *fixture) readers(containers ...string) (string, []Interruptible) {
	fx.t.Helper()
	r := fx.reads(containers...)
	return r.First, r.Go
}

func (fx *fixture) reads(containers ...string) Reading {
	fx.t.Helper()
	r, err := fx.d.Readers(context.Background(), containers, true)
	if err != nil {
		fx.t.Fatal(err)
	}
	return r
}

func (fx *fixture) estateIs(entries ...protocol.LeaseEntry) {
	fx.t.Helper()
	fx.estate = protocol.Estate{Leases: entries}
	if err := fx.d.Estate(context.Background(), fx.estate); err != nil {
		fx.t.Fatal(err)
	}
}

func TestOnlyAReleaseOfTheEstateIsInterrupted(t *testing.T) {
	fx := newFixture(t)
	fx.node.seen(l1, "running", 0, "RELEASE", h1, "")
	eq(t, []string{"release lease " + l1 + " in " + lease(l1)}, fx.never(lease(l1))) // no estate yet
	fx.node.image(releaseImage)
	fx.estateIs(preparer(l1, h1), workspace(l2, h1))
	fx.node.seen(l2, "running", 0, "WORKSPACE", h1, "")
	fx.node.seen(l3, "running", 0, "RELEASE", h1, "")

	eq(t, 0, len(fx.never(lease(l1))))
	eq(t, []string{"workspace lease " + l2 + " in " + lease(l2), "release lease " + l3 + " in " + lease(l3), "container somebodys"},
		fx.never(lease(l1), lease(l2), lease(l3), "somebodys"))

	fx.node.shrinkLook("runs e1\ndone\n")
	first, readers := fx.readers(lease(l1))
	eq(t, "", first)
	eq(t, []Interruptible{{LeaseID: l1, ContainerID: "c-" + l1, What: "the release preparer (lease " + l1 + ")"}}, readers)

	// one that has exited holds its mount, and nothing of it starts again by itself
	fx.node.seen(l1, "exited", 0, "RELEASE", h1, "")
	eq(t, []string{"release lease " + l1 + " (exited) in " + lease(l1)}, fx.never(lease(l1)))
}

// The artifacts and image caches are mounted by nobody: who runs a command may read them.
func TestAnIdleReleaseContainerIsInterruptedOnlyForItsMount(t *testing.T) {
	fx := newFixture(t)
	fx.node.image(releaseImage)
	fx.estateIs(release(l1, h1))
	c := fx.node.seen(l1, "running", 0, "RELEASE", h1, "")
	fx.node.shrinkLook("done\n")
	_, readers := fx.readers()
	eq(t, 0, len(readers))
	_, readers = fx.readers(lease(l1))
	eq(t, 1, len(readers))
	fx.node.shrinkLook("runs build-1\ndone\n")
	_, readers = fx.readers()
	eq(t, 1, len(readers))
	fx.node.shrinkLook("done\n") // nobody recorded it, and docker top shows it
	fx.node.top(c, topIdle+"5200                5021                Ss                  /usr/bin/bash -c ./mvnw verify\n")
	_, readers = fx.readers()
	eq(t, 1, len(readers))
}

func TestWhatPublishesAndAnImageBuildEndFirst(t *testing.T) {
	fx := newFixture(t)
	fx.node.image(releaseImage)
	fx.estateIs(release(l1, h1))
	fx.node.seen(l1, "running", 0, "RELEASE", h1, "")
	fx.node.shrinkLook("runs a\nends publish-1\ndone\n")
	first, readers := fx.readers(lease(l1))
	eq(t, "command publish-1 in lease "+l1+" publishes", first)
	eq(t, 1, len(readers)) // and it is interrupted at the limit

	fx.node.shrinkLook("runs a\n") // cut off before its end
	if first, _ = fx.readers(lease(l1)); !strings.HasPrefix(first, "it is not known what runs in lease "+l1) {
		t.Fatal(first)
	}

	fx.node.shrinkLook("done\n")
	fx.node.seen(l2, "running", 0, "IMAGE_BUILD", h1, "")
	eq(t, "image build "+l2+" runs", fx.reads().Person)
	fx.node.seen(l2, "exited", 0, "IMAGE_BUILD", h1, "")
	fx.node.shrinkLook("person imgr-1\ndone\n")
	r := fx.reads()
	eq(t, "command imgr-1 in lease "+l1+" builds or pushes a release image", r.Person)
	eq(t, 1, len(r.Go))
}

// The container goes with what runs in it, and the next one waits for the mirror; the lease never ends.
func TestAnInterruptedPreparerIsMadeAnewOnceTheResetIsDone(t *testing.T) {
	const waits = "the mirror is being reset"
	mirror := &resetting{waits: waits}
	fx := newFixture(t, withDeps(func(d *Deps) { d.Mirror = mirror }))
	fx.node.image(releaseImage)
	fx.oldPreparerRuns()
	fx.node.shrinkLook("runs e1\ndone\n")
	p := preparer(l1, h1)
	fx.estateIs(p)
	eq(t, protocol.LeaseRunning, fx.converge(p).State)
	fx.drainKicks()

	_, readers := fx.readers(lease(l1))
	fx.d.Interrupt(readers)
	fx.d.Interrupt(readers)
	eq(t, 1, strings.Count(fx.logs.String(), "interrupts the release preparer"))
	eq(t, []string{l1}, <-fx.kicks)
	fx.node.seen(l1, "exited", 0, "RELEASE", h1, "") // seen in the middle of its removal
	eq(t, 0, len(fx.never(lease(l1))))
	_, again := fx.readers(lease(l1))
	eq(t, 1, len(again))
	fx.oldPreparerRuns()

	o := fx.converge(p)
	if !fx.stopped() || o.State != protocol.LeaseStarting || !strings.Contains(detail(o), waits) {
		t.Fatal(o, detail(o), fx.fake.Joined())
	}
	eq(t, 0, len(fx.runsOf(lease(l1))))
	first, readers := fx.readers()
	eq(t, "", first)
	eq(t, 0, len(readers))

	mirror.waits = ""
	eq(t, protocol.LeaseRunning, fx.converge(p).State)
	eq(t, 1, len(fx.runsOf(lease(l1))))
}

func TestTheLookReadsTheStepDaemonsRecordsToo(t *testing.T) {
	fx := newFixture(t)
	fx.node.image(releaseImage)
	fx.estateIs(release(l1, h1))
	fx.node.seen(l1, "running", 0, "RELEASE", h1, "")
	fx.node.shrinkLook("done\n")
	fx.readers(lease(l1))
	calls := fx.fake.CallsOf("exec")
	eq(t, true, slices.Contains(calls[len(calls)-1], execs.Steps))
	eq(t, execs.StepsDir, calls[len(calls)-1][len(calls[len(calls)-1])-1])
}

// Also for the caches, which nobody mounts: before, a reset went on under such a command.
func TestARunningCommandThatMustNotBeInterruptedIsWaitedFor(t *testing.T) {
	fx := newFixture(t)
	fx.node.seen(l1, "running", 0, "RELEASE", h1, "")
	fx.node.shrinkLook("runs e1\ndone\n")
	want := []string{"release lease " + l1 + ", in which a command runs or may run"}
	eq(t, want, fx.reads().Blocked) // no estate yet
	fx.estateIs(release(l2, h1))
	r := fx.reads()
	eq(t, want, r.Blocked) // and not in it
	eq(t, 0, len(r.Go))
	fx.node.shrinkLook("done\n")
	eq(t, 0, len(fx.reads().Blocked))
}

func TestAPreparerIsInterruptedOnlyOnceItsNextImageIsHere(t *testing.T) {
	fx := newFixture(t)
	fx.oldPreparerRuns()
	fx.node.shrinkLook("runs e1\ndone\n")
	fx.node.script("pull", 1, "", "manifest unknown")
	p := nextPreparer("", 0)
	fx.estateIs(p)
	fx.converge(p)
	r := fx.reads(lease(l1))
	eq(t, 0, len(r.Go))
	if len(r.Blocked) != 1 || !strings.Contains(r.Blocked[0], "the release preparer (lease "+l1+"), as its next container's image ") {
		t.Fatal(r.Blocked)
	}
	// nor when its image is another one since it was to go
	fx.d.Interrupt([]Interruptible{{LeaseID: l1, ContainerID: "c-" + l1, What: "x"}})
	eq(t, protocol.LeaseRunning, fx.converge(p).State)
	eq(t, false, fx.stopped())

	fx.node.image(p.Spec.Image)
	eq(t, 1, len(fx.reads(lease(l1)).Go))
	fx.converge(p)
	eq(t, true, fx.stopped())
}

func TestASparedContainerStays(t *testing.T) {
	fx := newFixture(t)
	fx.node.image(releaseImage)
	fx.oldPreparerRuns()
	p := preparer(l1, h1)
	fx.estateIs(p)
	_, readers := fx.readers(lease(l1))
	fx.d.Interrupt(readers)
	fx.d.Spare()
	eq(t, protocol.LeaseRunning, fx.converge(p).State)
	eq(t, false, fx.stopped())
	eq(t, "", fx.markLines())
}

func TestWithoutAMirrorOnlyAMountCounts(t *testing.T) {
	fx := newFixture(t)
	fx.node.image(releaseImage)
	fx.estateIs(release(l1, h1), release(l2, h1))
	fx.node.seen(l1, "running", 0, "RELEASE", h1, "")
	fx.node.seen(l2, "running", 0, "RELEASE", h1, "")
	fx.node.shrinkLook("runs e1\ndone\n")
	r, err := fx.d.Readers(context.Background(), []string{lease(l2)}, false)
	if err != nil || len(r.Go) != 1 || r.Go[0].LeaseID != l2 {
		t.Fatal(r, err)
	}
}
