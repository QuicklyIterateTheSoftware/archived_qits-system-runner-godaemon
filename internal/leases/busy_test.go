package leases

import (
	"context"
	"strings"
	"testing"
	"time"
)

// qits-5199: what the end of the node mirror waits for, told from
// outside the containers (steps.go).

func (fx *fixture) busy() string { return fx.d.Busy(context.Background()) }

const e1Top = topIdle +
	"5100                4980                Ss                  sh -c d=$1; wd=$2; s=$3; shift 3 umask 022 qits-exec-run /tmp/qits-exec.e1 /work/a  make\n" +
	"5101                5100                S                   make\n"

func TestTheMirrorWaitsForACommandThatAnOlderRunnerStarted(t *testing.T) {
	fx := newFixture(t)
	c := fx.node.seen(l1, "running", 0, "RELEASE", h1, "")
	eq(t, "", fx.busy())
	fx.node.top(c, e1Top)
	eq(t, "a command of an older runner runs in lease "+l1, fx.busy())
	fx.node.top(c, topIdle)
	eq(t, "", fx.busy())
	eq(t, 0, len(fx.fake.CallsOf("exec"))) // nothing enters the container
}

// The first stands for a preparer, the second for a request's container: Busy treats both alike.
func TestTheMirrorWaitsForAStepOfAStepDaemonAndForNoIdleContainer(t *testing.T) {
	fx := newFixture(t)
	fx.node.seen(l1, "running", 0, "RELEASE", h1, "")
	second := fx.node.seen(l2, "running", 0, "RELEASE", h1, releaseMounts(work(rr)))
	eq(t, "", fx.busy())
	eq(t, 2, len(fx.fake.CallsOf("top"))) // one call a container
	fx.node.top(second, topIdle+"5200                5021                Ss                  /usr/bin/bash -c set -eu ./mvnw verify\n")
	eq(t, "a step runs in lease "+l2, fx.busy())
}

func TestTheMirrorWaitsForNoWorkspaceNorExitedReleaseButForAnImageBuild(t *testing.T) {
	fx := newFixture(t)
	fx.node.top(fx.node.seen(l1, "running", 0, "WORKSPACE", h1, ""), e1Top)
	fx.node.top(fx.node.seen("exited", "exited", 0, "RELEASE", h1, ""), e1Top)
	eq(t, "", fx.busy())
	eq(t, 0, len(fx.fake.CallsOf("top")))
	eq(t, 0, len(fx.fake.CallsOf("exec")))

	fx.node.seen(l2, "running", 0, "IMAGE_BUILD", h1, "")
	eq(t, "image build "+l2+" runs", fx.busy())
}

func TestWhatDockerDoesNotSayCountsAsRunning(t *testing.T) {
	fx := newFixture(t, withSeams(func(s *Seams) {
		s.StepLook = 50 * time.Millisecond
	}))
	fx.node.seen(l1, "running", 0, "RELEASE", h1, "")
	fx.fake.Hang("top", time.Minute)
	if why := fx.busy(); !strings.HasPrefix(why, "it is not known what runs in lease "+l1) {
		t.Fatal(why)
	}
	fx.fake.Hang("top", 0)
	fx.node.script("top", 1, "", "Error response from daemon: ps: unrecognized option: e")
	if why := fx.busy(); !strings.Contains(why, "unrecognized option") {
		t.Fatal(why)
	}
	fx.node.script("ps", 1, "", "Cannot connect to the Docker daemon")
	if why := fx.busy(); !strings.Contains(why, "could not list the lease containers") {
		t.Fatal(why)
	}
}
