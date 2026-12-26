package leases

import (
	"context"
	"strings"
	"testing"
)

// qits-5199: what the end of the node mirror waits for, read in the
// containers. qits-5338: the steps run in each release container's step
// daemon, which the runner does not see, so a release container that runs counts.

func (fx *fixture) busy() string { return fx.d.Busy(context.Background()) }

func TestTheMirrorWaitsForAReleaseContainerThatRunsAfterARunnerRestartToo(t *testing.T) {
	fx := newFixture(t) // it made none of what runs
	eq(t, "", fx.busy())
	fx.node.seen(l1, "running", 0, "RELEASE", h1, "")
	eq(t, "release lease "+l1+" runs", fx.busy())
	eq(t, 0, len(fx.fake.CallsOf("exec")))
}

func TestTheMirrorWaitsForNoWorkspaceNorExitedReleaseButForAnImageBuild(t *testing.T) {
	fx := newFixture(t)
	fx.node.seen(l1, "running", 0, "WORKSPACE", h1, "")
	fx.node.seen("exited", "exited", 0, "RELEASE", h1, "")
	eq(t, "", fx.busy())

	fx.node.seen(l2, "running", 0, "IMAGE_BUILD", h1, "")
	eq(t, "image build "+l2+" runs", fx.busy())
}

func TestWhatDockerDoesNotSayCountsAsRunning(t *testing.T) {
	fx := newFixture(t)
	fx.node.script("ps", 1, "", "Cannot connect to the Docker daemon")
	if why := fx.busy(); !strings.Contains(why, "could not list the lease containers") {
		t.Fatal(why)
	}
}
