package leases

import (
	"testing"

	"qits.wohlben.eu/qits-system-golib/protocol"
)

// holdMakings takes all three makings until the returned func is called.
func (fx *fixture) holdMakings() func() {
	var releases []chan struct{}
	for _, id := range []string{"x", "y", "z"} {
		release := make(chan struct{})
		in := make(chan struct{})
		go fx.d.launcher.turns.Run(id, func() { fx.d.launcher.turns.Begin(id, nil, true); close(in); <-release })
		<-in
		releases = append(releases, release)
	}
	return func() {
		for _, r := range releases {
			close(r)
		}
	}
}

// Second review, N6: a preparer that may be replaced, but has no turn, runs
// on and takes its memory, and waits for the turn; it is replaced in it.
func TestAPreparerThatMayGoWaitsForItsTurnAndTakesItsMemoryMeanwhile(t *testing.T) {
	fx := newFixture(t)
	fx.node.image(releaseImage)
	fx.oldPreparerRuns()
	free := fx.holdMakings()
	p := preparer(l1, h2)
	p.Memory = str("9g")
	o := fx.converge(p)
	if o.State != protocol.LeaseStarting || detail(o) != WaitsForTurn || !o.Silent {
		t.Fatalf("%s %s", o.State, detail(o))
	}
	if fx.stopped() || len(fx.updates()) == 0 || !fx.d.launcher.Kept(l1) {
		t.Fatalf("replaced without a turn, or no memory: %v", fx.fake.Joined())
	}
	eq(t, "", fx.marks())
	free()
	await(t, "the turn is free", func() bool { return fx.d.launcher.turns.Held() == 1 })
	if o := fx.converge(p); !o.Running || !fx.stopped() || len(fx.runsOf(lease(l1))) != 1 {
		t.Fatalf("%+v %s %v", o, detail(o), fx.fake.Joined())
	}
}
