package dispatch

import (
	"context"
	"slices"
	"sync"
	"testing"

	"qits.wohlben.eu/qits-system-golib/protocol"

	"qits.wohlben.eu/qits-system-runner-godaemon/internal/leases"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/runner"
)

// lookingLeases records what each look was told of the estate, and the order of its calls.
type lookingLeases struct {
	slowLeases
	mu     sync.Mutex
	calls  []string
	usable []bool
	held   [][]string
	newest func() (protocol.Estate, bool)
	panics bool
}

func (l *lookingLeases) LookForLeftovers(_ context.Context, newest func() (protocol.Estate, bool)) {
	e, ok := newest()
	l.mu.Lock()
	defer l.mu.Unlock()
	l.calls = append(l.calls, "look")
	l.usable, l.held, l.newest = append(l.usable, ok), append(l.held, e.WorkVolumes), newest
	if l.panics {
		panic("the look")
	}
}

func (l *lookingLeases) SweepPurged(context.Context) { l.add("sweep") }
func (l *lookingLeases) ForgetLeftovers()            { l.add("forget") }

func (l *lookingLeases) add(call string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.calls = append(l.calls, call)
}

func (l *lookingLeases) did() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return slices.Clone(l.calls)
}

// ask is what a look under way is told now.
func (l *lookingLeases) ask() bool {
	l.mu.Lock()
	newest := l.newest
	l.mu.Unlock()
	_, ok := newest()
	return ok
}

func holding(keys ...string) protocol.Estate { return protocol.Estate{WorkVolumes: keys} }

func looking(t *testing.T, l *lookingLeases) (*Dispatcher, *fakeSession, func(f protocol.Frame) bool) {
	d, s := newDispatcher(t, l)
	ctx := context.Background()
	d.OnSessionStart(ctx, s, nil)
	d.OnAck(ctx, protocol.Ack{CapabilityVersion: 1, Slots: 4}, s)
	// give hands over an estate, and is what its look was told
	return d, s, func(f protocol.Frame) bool {
		t.Helper()
		n := len(l.did())
		d.OnFrame(ctx, f, s)
		waitFor(t, "the look and the sweep of an estate", func() bool {
			did := l.did()[n:]
			return slices.Contains(did, "look") && did[len(did)-1] == "sweep"
		})
		l.mu.Lock()
		defer l.mu.Unlock()
		return l.usable[len(l.usable)-1]
	}
}

// qits-5464: every estate is followed by a look, and then the sweep, on the
// sweep's lane; the look may use an estate of this connection while the target serves.
func TestALookComesBeforeEverySweepAndMayUseTheNewestEstate(t *testing.T) {
	l := &lookingLeases{}
	_, _, give := looking(t, l)
	if !give(holding("rel-a")) || !l.ask() {
		t.Fatal("an estate of this connection")
	}
	if did := l.did(); !slices.Equal(did, []string{"look", "sweep"}) || !slices.Equal(l.held[0], []string{"rel-a"}) {
		t.Fatal(did, l.held)
	}
	l.panics = true
	give(holding("rel-a"))
	if did := l.did(); !slices.Equal(did, []string{"look", "sweep", "look", "sweep"}) {
		t.Fatal("the sweep runs although the look failed", did)
	}
}

func TestALookIsRefusedAnEstateThatMayNotDecide(t *testing.T) {
	ctx := context.Background()
	for name, stop := range map[string]func(d *Dispatcher, s *fakeSession){
		"the connection is lost": func(d *Dispatcher, _ *fakeSession) { d.OnSessionLost() },
		"a new connection without an estate": func(d *Dispatcher, s *fakeSession) {
			d.OnSessionLost()
			d.OnSessionStart(ctx, s, nil)
			d.OnAck(ctx, protocol.Ack{CapabilityVersion: 1, Slots: 4}, s)
		},
		"the runner rolls over": func(_ *Dispatcher, s *fakeSession) { s.draining.Store(true) },
		"the socket is closed":  func(_ *Dispatcher, s *fakeSession) { s.lost.Store(true) },
		"it is deleted":         func(d *Dispatcher, s *fakeSession) { d.decommissioning.Store(true) },
		"it ends":               func(d *Dispatcher, s *fakeSession) { d.closing.Store(true) },
		"a lease is unreadable": func(d *Dispatcher, s *fakeSession) {
			e := unreadEstate("bad")
			e.WorkVolumes = []string{"rel-a"}
			d.OnFrame(ctx, e, s)
		},
		"a lease that is to end is unreadable": func(d *Dispatcher, s *fakeSession) {
			d.OnFrame(ctx, runner.PartialEstate{Estate: holding("rel-a")}, s)
		},
	} {
		t.Run(name, func(t *testing.T) {
			l := &lookingLeases{}
			d, s, give := looking(t, l)
			if !give(holding("rel-a")) {
				t.Fatal("it may be used at first")
			}
			stop(d, s)
			if l.ask() { // a look under way asks again before each removal
				t.Fatal("it may still be used")
			}
		})
	}
}

// A target for release leases alone is answered with 0 slots for good, and it is
// the one with the leftovers.
func TestALookMayUseTheEstateOfATargetWithoutSlots(t *testing.T) {
	l := &lookingLeases{}
	d, s, give := looking(t, l)
	d.OnAck(context.Background(), protocol.Ack{CapabilityVersion: 1, Slots: 0}, s)
	if !give(holding("rel-a")) || !l.ask() {
		t.Fatal("a release-only target is never looked at")
	}
}

// After each of them that ends, the next estate counts again.
func TestALookMayUseTheEstateAfterAnUnreadableOne(t *testing.T) {
	l := &lookingLeases{}
	_, _, give := looking(t, l)
	e := unreadEstate("bad")
	e.WorkVolumes = []string{"rel-a"}
	if give(e) || !give(holding("rel-a")) {
		t.Fatal(l.usable)
	}
}

// Every estate without work volumes makes the looks begin anew, also one a
// newer estate overtakes before its own jobs run.
func TestAnEstateWithoutWorkVolumesIsNeverMissed(t *testing.T) {
	l := &lookingLeases{}
	d, s, give := looking(t, l)
	give(holding("rel-a"))
	at, end := make(chan struct{}), make(chan struct{})
	d.lanes.Submit(laneConverge, func(context.Context) { close(at); <-end })
	<-at
	d.OnFrame(context.Background(), holding(), s)
	d.OnFrame(context.Background(), holding("rel-a"), s)
	if did := l.did(); !slices.Equal(did, []string{"look", "sweep", "forget"}) {
		t.Fatal(did)
	}
	close(end)
}

var _ leases.Leases = (*lookingLeases)(nil)
