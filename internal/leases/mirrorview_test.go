package leases

import (
	"slices"
	"strings"
	"testing"

	"qits.wohlben.eu/qits-system-golib/protocol"
)

// qits-5518: a release container reads what the runner tells of the node mirror.

const mirrorView = "type=volume,source=" + nodeGit + ",target=/run/qits-node-mirror,readonly"

func TestARequestsContainerAndThePreparerSeeTheRoutingVolumeReadOnlyAndNoOtherLeaseDoes(t *testing.T) {
	for what, entry := range map[string]protocol.LeaseEntry{"request": release(l1, h1), "preparer": preparer(l1, h1)} {
		fx := newFixture(t)
		fx.node.image(releaseImage)
		fx.converge(entry)
		run := fx.runsOf(lease(l1))[0]
		if i := slices.Index(run, mirrorView); i < 1 || run[i-1] != "--mount" {
			t.Fatal(what, run)
		}
		if strings.Contains(strings.Join(run, " "), ":/run/qits-node") {
			t.Fatal(what, "not where git reads the node's routing", run)
		}
		calls := fx.fake.Calls()
		made := slices.IndexFunc(calls, func(c []string) bool {
			return c[0] == "volume" && c[1] == "create" && c[len(c)-1] == nodeGit
		})
		created := slices.IndexFunc(calls, func(c []string) bool { return c[0] == "create" && slices.Contains(c, lease(l1)) })
		if made < 0 || made > created {
			t.Fatal(what, "made, labelled, before the container", made, created)
		}
		eq(t, map[string]string{"qits.system.runner": target}, fx.fake.Volumes()[nodeGit])
	}
	for _, entry := range []protocol.LeaseEntry{workspace(l1, h1), imageBuild(l1, h1)} {
		fx := newFixture(t, withPlane(&plane{present: true}))
		fx.node.image(wsImage)
		fx.node.image(releaseImage)
		fx.converge(entry)
		if run := strings.Join(fx.runsOf(lease(l1))[0], " "); strings.Contains(run, "/run/qits-node-mirror") {
			t.Fatal(run)
		}
	}
}

func TestAReleaseContainerMadeWithoutTheMirrorsViewRunsOn(t *testing.T) {
	// the mounts labels of the runner before: over the work volume alone
	fx := newFixture(t)
	fx.node.image(releaseImage)
	fx.node.seen(l1, "running", 0, "RELEASE", h1, releaseMounts(work(rr)))
	if o := fx.converge(release(l1, h1)); !o.Running {
		t.Fatalf("%+v %s", o, detail(o))
	}
	fx.oldPreparerRuns()
	if o := fx.converge(preparer(l1, h1)); !o.Running {
		t.Fatalf("%+v %s", o, detail(o))
	}
	if fx.stopped() || len(fx.runsOf(lease(l1))) > 0 {
		t.Fatal(fx.fake.Joined())
	}
}
