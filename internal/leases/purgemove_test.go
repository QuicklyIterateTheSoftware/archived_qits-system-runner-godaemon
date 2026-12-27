package leases

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"qits.wohlben.eu/qits-system-golib/protocol"

	"qits.wohlben.eu/qits-system-runner-godaemon/internal/housekeeping"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/leases/fakedocker"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/leases/volumes"
)

// qits-5456: the purge of a request held anew on the same node, with the real
// Purger, and the keeper's scripts run on a real directory in the place of /work.

const releaseKeeper = "qits-system-runner-release-work-keeper-r1"

type purging struct {
	*fixture
	dir string
	hk  *housekeeping.Area
}

func newPurging(t *testing.T, opts ...option) *purging {
	fx := &purging{fixture: newFixture(t, opts...), dir: t.TempDir()}
	fx.fake.Volume(releaseWork, nil)
	fx.fake.Shell(releaseKeeper, "/work", fx.dir)
	fx.hk = housekeeping.New(fx.d.env, nil, housekeeping.Options{WorkVolumes: fx.d})
	return fx
}

// hold is an estate that holds rr, and its checkout file written by a step.
func (fx *purging) hold(file string) {
	fx.t.Helper()
	ctx := context.Background()
	_ = fx.d.Estate(ctx, held(rr))
	if err := fx.d.HoldWorkVolumes(ctx, held(rr)); err != nil {
		fx.t.Fatal(err)
	}
	if !fx.d.releaseWork.Made(rr) {
		fx.t.Fatal("not held", fx.logs.String())
	}
	if err := os.WriteFile(filepath.Join(fx.dir, rr, file), nil, 0o644); err != nil {
		fx.t.Fatal(err)
	}
}

// purge is an estate that purges rr's volume, without the sweep after it.
func (fx *purging) purge() {
	fx.t.Helper()
	e := protocol.Estate{Leases: []protocol.LeaseEntry{preparer(l1, h1)}, Purges: []string{work(rr)}}
	_ = fx.d.Estate(context.Background(), e)
	if err := fx.hk.Purge(context.Background(), e); err != nil {
		fx.t.Fatal(err)
	}
}

func (fx *purging) sweep() { fx.d.SweepPurged(context.Background()) }

func (fx *purging) at(path string) bool {
	_, err := os.Lstat(filepath.Join(fx.dir, path))
	return err == nil
}

// entries is what is in .purged.
func (fx *purging) entries() []string {
	list, err := os.ReadDir(filepath.Join(fx.dir, ".purged"))
	if err != nil && !os.IsNotExist(err) {
		fx.t.Fatal(err)
	}
	out := []string{}
	for _, e := range list {
		out = append(out, e.Name())
	}
	return out
}

func (fx *purging) listed() bool {
	l, err := fx.d.Look(context.Background())
	if err != nil {
		fx.t.Error(err)
	}
	return slices.Contains(l.Volumes, work(rr))
}

// failing makes the keeper's execs of script answer a while on is true.
func (fx *purging) failing(script string, a fakedocker.Answer) *atomic.Bool {
	on := &atomic.Bool{}
	on.Store(true)
	fx.fake.Func(func(argv []string) (fakedocker.Answer, bool) {
		return a, on.Load() && argv[0] == "exec" && slices.Contains(argv, script)
	})
	return on
}

func (fx *purging) count(script string) int {
	n := 0
	for _, c := range fx.fake.CallsOf("exec") {
		if slices.Contains(c, script) {
			n++
		}
	}
	return n
}

// The first reproduction: an inventory at any moment of the purge, asked at
// the start of every docker call it makes.
func TestNoInventoryLacksAPurgedVolumeWhileItsDirectoryIsThere(t *testing.T) {
	fx := newPurging(t)
	fx.hold("old")
	var looking atomic.Bool
	lacked := false
	inventory := func() {
		if !looking.CompareAndSwap(false, true) {
			return // the look's own calls
		}
		defer looking.Store(false)
		if !fx.listed() {
			lacked = true
			if fx.at(rr) {
				t.Errorf("an inventory lacks %s while its directory is there", work(rr))
			}
		}
	}
	fx.fake.OnStart(func([]string) { inventory() })
	fx.purge()
	fx.sweep()
	inventory()
	fx.fake.OnStart(nil)
	if !lacked || fx.at(rr) || len(fx.entries()) != 0 {
		t.Fatal(lacked, fx.at(rr), fx.entries())
	}
	moved, gone, deleted := strings.Index(fx.logs.String(), "moved the release work directory "+rr+" to /work/.purged/"+rr+"."),
		strings.Index(fx.logs.String(), "purged "+work(rr)), strings.Index(fx.logs.String(), "deleted the purged release work directory "+rr+".")
	if moved < 0 || gone < moved || deleted < gone {
		t.Fatal(moved, gone, deleted, fx.logs.String())
	}
}

// The second reproduction: the deletion fails. The new hold gets a directory
// of its own and nothing under /work/<key> is deleted in place; the entry goes
// with a later pass, once docker has no volume of the key.
func TestAFailedDeletionDoesNotBlockANewHoldAndIsTriedAgain(t *testing.T) {
	fx := newPurging(t)
	fx.hold("old")
	broken := fx.failing(volumes.Remove, fakedocker.Answer{Code: 1, Err: "rm: can't remove: Directory not empty"})
	fx.purge()
	fx.sweep()
	if fx.listed() || fx.at(rr) || len(fx.entries()) != 1 {
		t.Fatal("the volume is gone, and its directory with it", fx.entries())
	}
	entry := fx.entries()[0]
	fx.sweep()
	if n := strings.Count(fx.logs.String(), "could not delete the purged release work directory "+entry); n != 1 {
		t.Fatalf("the same cause is said once, not %d times: %s", n, fx.logs.String())
	}
	broken.Store(false)

	fx.hold("new")
	if fx.at(rr+"/old") || !fx.at(rr+"/new") {
		t.Fatal("the new hold has a directory of its own")
	}
	for _, c := range fx.fake.Joined() {
		if strings.Contains(c, "rm -rf") && !strings.Contains(c, ".purged") {
			t.Fatal("deleted in place", c)
		}
	}
	fx.sweep()
	eq(t, []string{entry}, fx.entries()) // docker lists a volume of the key: kept
	fx.purge()
	fx.sweep()
	if fx.at(rr) || len(fx.entries()) != 0 {
		t.Fatal("both go with the next purge", fx.entries())
	}
}

func TestAFailedDeletionIsDoneByTheNextPass(t *testing.T) {
	fx := newPurging(t)
	fx.hold("old")
	broken := fx.failing(volumes.Remove, fakedocker.Answer{Code: 1, Err: "busy"})
	fx.purge()
	fx.sweep()
	eq(t, 1, len(fx.entries()))
	broken.Store(false)
	fx.sweep()
	eq(t, []string{}, fx.entries())
	fx.fake.Reset()
	fx.sweep()
	eq(t, 0, len(fx.fake.Calls())) // an idle node is asked nothing
}

func TestAFailedMoveKeepsTheVolumeAndIsTriedAgain(t *testing.T) {
	fx := newPurging(t)
	fx.hold("old")
	broken := fx.failing(volumes.Move, fakedocker.Answer{Code: 1, Err: "mv: Read-only file system"})
	fx.purge()
	fx.purge()
	if !fx.listed() || !fx.at(rr+"/old") || fx.index("volume rm") >= 0 {
		t.Fatal(fx.fake.Joined())
	}
	eq(t, 2, fx.count(volumes.Move))
	eq(t, 1, strings.Count(fx.logs.String(), "could not move the release work directory "+rr))
	broken.Store(false)
	fx.purge()
	if fx.listed() || fx.at(rr) || len(fx.entries()) != 1 {
		t.Fatal(fx.entries())
	}
}

// A move that did not answer was made all the same: a failure for now, and
// done when the purge is tried again.
func TestAMoveThatTimedOutButWasMadeIsDoneNextTime(t *testing.T) {
	fx := newPurging(t)
	fx.hold("old")
	broken := fx.failing(volumes.Move, fakedocker.Answer{Code: 1, Err: "docker did not answer within 10s"})
	if err := os.MkdirAll(filepath.Join(fx.dir, ".purged"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(filepath.Join(fx.dir, rr), filepath.Join(fx.dir, ".purged", rr+".0a1b2c")); err != nil {
		t.Fatal(err)
	}
	fx.purge()
	fx.sweep()
	if !fx.listed() || len(fx.entries()) != 1 {
		t.Fatal("the volume stays, and what was moved with it", fx.entries())
	}
	broken.Store(false)
	fx.purge()
	fx.sweep()
	if fx.listed() || fx.at(rr) || len(fx.entries()) != 0 {
		t.Fatal(fx.entries())
	}
}

func TestNothingIsMovedWhileAContainerMountsTheVolumeOrDockerDoesNotSay(t *testing.T) {
	for _, a := range []fakedocker.Answer{
		{Out: "some-stopped-container\n"},
		{Code: 1, Err: noDocker},
	} {
		fx := newPurging(t)
		fx.hold("old")
		fx.fake.Func(func(argv []string) (fakedocker.Answer, bool) {
			return a, argv[0] == "ps" && slices.Contains(argv, "-a") && slices.Contains(argv, "volume="+work(rr))
		})
		fx.purge()
		fx.purge()
		if !fx.listed() || !fx.at(rr+"/old") || fx.count(volumes.Move) != 0 || fx.index("volume rm") >= 0 {
			t.Fatal(fx.fake.Joined())
		}
		eq(t, 1, strings.Count(fx.logs.String(), "did not purge "+work(rr)))
	}
}

// The start of a runner, without a purge in the estate.
func TestAnEntryAnEarlierRunnerLeftIsDeletedAndWhatIsNoEntryIsLeftAlone(t *testing.T) {
	fx := newPurging(t)
	for _, name := range []string{rr + ".0a1b2c", rr, "-rf", "UPPER.0a1b2c"} {
		if err := os.MkdirAll(filepath.Join(fx.dir, ".purged", name, "in"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	fx.sweep()
	eq(t, []string{"-rf", "UPPER.0a1b2c", rr}, fx.entries())
	fx.fake.Reset()
	fx.sweep()
	eq(t, 0, len(fx.fake.Calls()))
}

// The sweep makes neither the release work volume nor the keeper.
func TestANodeWithoutReleaseWorkIsSweptWithoutMakingAny(t *testing.T) {
	fx := newFixture(t)
	fx.d.SweepPurged(context.Background())
	fx.d.SweepPurged(context.Background())
	eq(t, 1, len(fx.fake.Calls())) // is there a release work volume
	eq(t, 0, len(fx.fake.VolumeNames()))
}

// docker refuses the removal although it named no container before: the
// volume keeps its data under .purged, also when docker does not answer, and
// a new hold of it finds a directory; also with the next runner.
func TestAMovedDirectoryIsKeptWhileDockerListsItsVolume(t *testing.T) {
	fx := newPurging(t)
	fx.hold("old")
	fx.node.script("volume-rm+"+work(rr), 1, "", "Error response from daemon: remove "+work(rr)+": volume is in use")
	fx.purge()
	fx.sweep()
	entries := fx.entries()
	if len(entries) != 1 || !fx.listed() || fx.at(rr) {
		t.Fatal(entries)
	}
	fx.node.script("volume-inspect+"+work(rr), 1, "", noDocker)
	fx.sweep()
	eq(t, entries, fx.entries())
	eq(t, 0, fx.count(volumes.Remove))
	fx.node.unscript("volume-inspect+" + work(rr))

	next, err := NewWith(fx.d.env, fx.d.deps, Seams{NoTicker: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(next.Close)
	fx.d = next
	ctx := context.Background()
	_ = next.Estate(ctx, held(rr))
	_ = next.HoldWorkVolumes(ctx, held(rr)) // the volume is there: its directory is not asked after
	next.SweepPurged(ctx)                   // which finds that it was moved
	fx.hold("new")
	eq(t, entries, fx.entries())
}

// A slow deletion holds no lock a new hold needs.
func TestANewHoldDoesNotWaitForTheDeletion(t *testing.T) {
	fx := newPurging(t)
	fx.hold("old")
	fx.purge()
	entry := fx.entries()[0]
	at, end := make(chan struct{}), make(chan struct{})
	var once sync.Once
	fx.fake.OnStart(func(argv []string) {
		if argv[0] == "exec" && slices.Contains(argv, volumes.Remove) {
			once.Do(func() { close(at); <-end })
		}
	})
	fx.fake.Func(func(argv []string) (fakedocker.Answer, bool) { // the deletion as the keeper's ps shows it
		return fakedocker.Answer{Out: "PID COMMAND\n7 rm -rf -- /work/.purged/" + entry + "\n"},
			argv[0] == "exec" && slices.Equal(argv[2:], volumes.PsLook)
	})
	swept := make(chan struct{})
	go func() { fx.sweep(); close(swept) }()
	<-at
	made := make(chan struct{})
	go func() { defer close(made); fx.hold("new") }()
	select {
	case <-made:
	case <-time.After(5 * time.Second):
		t.Error("the new hold waits for the deletion of the old directory")
	}
	close(end)
	<-swept
	<-made
	if !fx.at(rr+"/new") || len(fx.entries()) != 0 {
		t.Fatal(fx.entries())
	}
}

// The estate that holds the key again comes just before the purge moves the
// directory; and a hold is made while the purge waits for the key's lock.
func TestAKeyHeldAgainWhileItsPurgeWaitsIsNotMoved(t *testing.T) {
	fx := newPurging(t)
	fx.hold("old")
	ctx := context.Background()
	e := protocol.Estate{Leases: []protocol.LeaseEntry{preparer(l1, h1)}, Purges: []string{work(rr)}}
	_ = fx.d.Estate(ctx, e)
	still := fx.d.StillPurged(work(rr))
	_ = fx.d.Estate(ctx, held(rr))
	if !still || fx.d.ReleaseWorkPurging(ctx, work(rr), rr) {
		t.Fatal("the newest estate holds it")
	}

	_ = fx.d.Estate(ctx, e)
	at, end := make(chan struct{}), make(chan struct{})
	var once sync.Once
	fx.fake.OnStart(func(argv []string) {
		if argv[0] == "volume" && argv[1] == "inspect" && argv[len(argv)-1] == work(rr) {
			once.Do(func() { close(at); <-end })
		}
	})
	fx.d.releaseWork.NotListed(rr) // so that this hold asks docker, and has the lock meanwhile
	ensured := make(chan string, 1)
	go func() {
		ensured <- fx.d.releaseWork.Ensure(ctx, fx.d.env.Docker.Driver, rr, time.Second)
	}()
	<-at
	purged := make(chan bool, 1)
	go func() { purged <- fx.d.ReleaseWorkPurging(ctx, work(rr), rr) }()
	time.Sleep(50 * time.Millisecond) // it is at the lock
	close(end)
	eq(t, "", <-ensured)
	if <-purged || !fx.at(rr+"/old") || fx.count(volumes.Move) != 0 {
		t.Fatal("held since the purge began")
	}
}
