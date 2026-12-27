package leases

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"qits.wohlben.eu/qits-system-golib/protocol"

	"qits.wohlben.eu/qits-system-runner-godaemon/internal/identity"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/leases/fakedocker"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/leases/volumes"
)

// qits-5464: the look for what no estate names, over the purge's fixture: the
// real Purger, and the keeper's scripts run on a real directory as /work.

const (
	other = "rel-qrels-rr-2" // what the estates hold
	aged4 = "rel-qaged-rr-4" // a folder without a volume
	stts4 = "rel-qstts-rr-4" // a volume with its folder and git volume
	docs9 = "rel-qdocs-rr-9" // a git volume alone
	day   = 24 * time.Hour   // LeftoverAge
	half  = 30 * time.Minute // LeftoversEvery
	weeks = 17 * 24 * time.Hour
)

func workGit(key string) string { return work(key + "-git") }

type leaving struct {
	*purging
	mu      sync.Mutex
	estate  protocol.Estate
	refused bool // the dispatcher says that the estate may not be used now
}

func newLeaving(t *testing.T, opts ...option) *leaving {
	fx := &leaving{purging: newPurging(t, opts...)}
	fx.fake.Clock(fx.clock.Now)
	return fx
}

// give makes e the newest estate, as the dispatcher and the leases area see it.
func (fx *leaving) give(e protocol.Estate) {
	fx.mu.Lock()
	fx.estate = e
	fx.mu.Unlock()
	if len(e.WorkVolumes) == 0 {
		fx.d.ForgetLeftovers()
	}
	_ = fx.d.Estate(context.Background(), e)
}

func (fx *leaving) newest() (protocol.Estate, bool) {
	fx.mu.Lock()
	defer fx.mu.Unlock()
	return fx.estate, !fx.refused
}

func (fx *leaving) lookOnly() { fx.d.LookForLeftovers(context.Background(), fx.newest) }

// round is what the dispatcher makes of an estate: hold, purge, look, sweep.
func (fx *leaving) round(e protocol.Estate) {
	fx.t.Helper()
	fx.give(e)
	if err := fx.d.HoldWorkVolumes(context.Background(), e); err != nil {
		fx.t.Fatal(err)
	}
	if err := fx.hk.Purge(context.Background(), e); err != nil {
		fx.t.Fatal(err)
	}
	fx.lookOnly()
	fx.sweep()
}

// folder is a directory in /work last changed age ago.
func (fx *leaving) folder(name string, age time.Duration) {
	fx.t.Helper()
	if err := os.MkdirAll(filepath.Join(fx.dir, name, "in"), 0o755); err != nil {
		fx.t.Fatal(err)
	}
	fx.touch(name, age)
}

func (fx *leaving) touch(name string, age time.Duration) {
	fx.t.Helper()
	at := fx.clock.Now().Add(-age)
	if err := os.Chtimes(filepath.Join(fx.dir, name), at, at); err != nil {
		fx.t.Fatal(err)
	}
}

// volume is one of this runner's volumes, made age ago and bound where its name says.
func (fx *leaving) volume(name string, age time.Duration) {
	key := strings.TrimSuffix(strings.TrimPrefix(name, "qits-system-runner-work-"), "-r1")
	if request, git := strings.CutSuffix(key, "-git"); git {
		key = request + "/git"
	}
	fx.fake.VolumeAt(name, "/var/lib/docker/volumes/"+releaseWork+"/_data/"+key, map[string]string{identity.OwnerLabel(): target})
	fx.fake.SetVolumeCreated(name, fx.clock.Now().Add(-age).Format(time.RFC3339))
}

// request is a leftover volume with its folder and its git volume.
func (fx *leaving) request(key string, age time.Duration) {
	fx.volume(work(key), age)
	fx.volume(workGit(key), age)
	fx.folder(key, age)
}

func (fx *leaving) has(volume string) bool { return slices.Contains(fx.fake.VolumeNames(), volume) }

// whole reports whether nothing of key's request is gone.
func (fx *leaving) whole(key string) bool {
	return fx.has(work(key)) && fx.has(workGit(key)) && fx.at(key+"/in")
}

func (fx *leaving) gone(key string) bool {
	return !fx.has(work(key)) && !fx.has(workGit(key)) && !fx.at(key)
}

func (fx *leaving) said(what string) int { return strings.Count(fx.logs.String(), what) }

func (fx *leaving) untouched() {
	fx.t.Helper()
	if fx.count(volumes.Move) != 0 || fx.index("volume rm") >= 0 {
		fx.t.Fatal(fx.fake.Joined())
	}
}

// The first reproduction: docker still makes the volume when it is purged, so
// one inventory lacks it, qits-system deletes its row, and it appears after.
func TestAVolumeMadeWhileItWasPurgedIsRemovedADayLater(t *testing.T) {
	fx := newLeaving(t)
	purge := protocol.Estate{WorkVolumes: []string{other}, Leases: held().Leases, Purges: []string{work(rr)}}
	var once sync.Once
	fx.fake.OnStart(func(argv []string) {
		if argv[0] == "volume" && argv[1] == "create" && argv[len(argv)-1] == work(rr) {
			once.Do(func() {
				fx.give(purge)
				if fx.listed() {
					t.Error("the inventory lacks it")
				}
				fx.give(held(other))
			})
		}
	})
	fx.give(held(rr))
	if err := fx.d.HoldWorkVolumes(context.Background(), held(rr)); err != nil {
		t.Fatal(err)
	}
	fx.touch(rr, 0)
	for range 3 {
		fx.round(held(other))
	}
	if !fx.has(work(rr)) || !fx.at(rr) {
		t.Fatal("reproduced: both are there")
	}
	fx.clock.add(day + half)
	fx.round(held(other))
	if !fx.has(work(rr)) || !fx.at(rr) || fx.said("found a leftover no estate names: volume "+work(rr)) != 1 {
		t.Fatal(fx.logs.String())
	}
	fx.clock.add(half)
	fx.round(held(other))
	if fx.has(work(rr)) || fx.at(rr) || len(fx.entries()) != 0 {
		t.Fatal(fx.fake.VolumeNames(), fx.entries(), fx.logs.String())
	}
	if !fx.has(work(other)) || !fx.at(other) {
		t.Fatal("what the estate holds stays")
	}
}

// The second reproduction, and the two steps: the first look logs, the second
// removes and logs again before.
func TestWhatNoEstateNamesIsLoggedFirstAndRemovedHalfAnHourLater(t *testing.T) {
	fx := newLeaving(t)
	fx.folder(aged4, weeks)
	fx.request(stts4, weeks)
	fx.volume(workGit(docs9), weeks)
	names := []string{"folder /work/" + aged4, "volume " + work(stts4), "git volume " + workGit(docs9)}
	from := fx.clock.Now().Add(half).Format(time.RFC3339)
	fx.round(held(other))
	fx.untouched()
	for _, n := range names {
		if fx.said("found a leftover no estate names: "+n+", 408 h old (2026-12-05T10:00:00Z); it may be removed from "+from) != 1 {
			t.Fatal(n, fx.logs.String())
		}
	}
	eq(t, 3, fx.said("found a leftover")) // the folder and the git volume go with their volume
	fx.clock.add(half - time.Second)
	fx.round(held(other))
	fx.untouched()
	eq(t, 1, fx.count(volumes.Folders)) // no look is due
	fx.clock.add(time.Second)
	fx.round(held(other))
	if !fx.gone(aged4) || !fx.gone(stts4) || !fx.gone(docs9) || len(fx.entries()) != 0 {
		t.Fatal(fx.fake.VolumeNames(), fx.entries(), fx.logs.String())
	}
	log := fx.logs.String()
	for i, done := range []string{"moved the release work directory " + aged4, "purged " + work(stts4), "purged " + workGit(docs9)} {
		said, did := strings.Index(log, "removes a leftover no estate names: "+names[i]+", 408 h old"), strings.Index(log, done)
		if said < 0 || did < said {
			t.Fatal(names[i], said, did, log)
		}
	}
	if !fx.has(work(other)) || !fx.at(other) || strings.Contains(log, "level=WARN") {
		t.Fatal(log)
	}
	// and again every half hour
	fx.folder(aged4, weeks)
	for range 2 {
		fx.clock.add(half)
		fx.round(held(other))
	}
	if fx.at(aged4) {
		t.Fatal("looked for again")
	}
}

// Two looks find the leftovers; between them, or at the second, something says no.
func TestNothingIsRemovedWithoutAnEstateThatMayDecideIt(t *testing.T) {
	for name, second := range map[string]func(fx *leaving){
		"it may not be used": func(fx *leaving) {
			fx.refused = true
			fx.round(held(other))
		},
		"it holds no work volume": func(fx *leaving) { fx.round(held()) },
		"one between held no work volume": func(fx *leaving) {
			fx.give(held())
			fx.round(held(other))
		},
		// each question docker and the keeper are asked
		"volume ls": func(fx *leaving) {
			fx.node.script("volume-ls", 1, "", noDocker)
			fx.lookOnly()
		},
		"the age of a volume": func(fx *leaving) {
			fx.node.script("volume-inspect+"+work(stts4), 1, "", noDocker)
			fx.round(held(other))
		},
		"the age of a git volume": func(fx *leaving) {
			fx.node.script("volume-inspect+"+workGit(docs9), 1, "", noDocker)
			fx.round(held(other))
		},
		"the work volume of a folder": func(fx *leaving) {
			fx.node.script("volume-inspect+"+work(aged4), 1, "", noDocker)
			fx.round(held(other))
		},
		"the work volume of a git volume": func(fx *leaving) {
			fx.node.script("volume-inspect+"+work(docs9), 1, "", noDocker)
			fx.round(held(other))
		},
		"the release work volume": func(fx *leaving) {
			fx.node.script("volume-inspect+"+releaseWork, 1, "", noDocker)
			fx.round(held(other))
		},
		"the keeper": func(fx *leaving) {
			fx.failing(volumes.Folders, fakedocker.Answer{Code: 1, Err: "Error response from daemon: busy"})
			fx.round(held(other))
		},
	} {
		t.Run(name, func(t *testing.T) {
			fx := newLeaving(t)
			fx.folder(aged4, weeks)
			fx.request(stts4, weeks)
			fx.volume(workGit(docs9), weeks)
			fx.round(held(other))
			eq(t, 3, fx.said("found a leftover"))
			fx.clock.add(half)
			second(fx)
			fx.untouched()
			if !fx.at(aged4+"/in") || !fx.whole(stts4) || !fx.has(workGit(docs9)) || fx.said("removes a leftover") != 0 {
				t.Fatal(fx.logs.String())
			}
		})
	}
}

func TestNoEstateIsNoLook(t *testing.T) {
	fx := newLeaving(t)
	fx.folder(aged4, weeks)
	for range 3 {
		fx.d.LookForLeftovers(context.Background(), func() (protocol.Estate, bool) { return protocol.Estate{}, false })
		fx.clock.add(half)
	}
	eq(t, 0, len(fx.fake.Calls()))
	eq(t, 0, fx.said("leftover"))
}

// A look that got no answer keeps the names it knew, says the cause once, and
// the next one removes them. One after an estate without work volumes begins anew.
func TestAFailedLookForgetsNothingAndAnEmptyEstateEverything(t *testing.T) {
	fx := newLeaving(t)
	fx.folder(aged4, weeks)
	fx.round(held(other))
	broken := fx.failing(volumes.Folders, fakedocker.Answer{Code: 1, Err: "sh: cd: Input/output error"})
	for range 2 {
		fx.clock.add(half)
		fx.round(held(other))
	}
	eq(t, 1, fx.said("could not look for leftovers"))
	broken.Store(false)
	fx.clock.add(half)
	fx.round(held(other))
	if fx.at(aged4) || fx.said("found a leftover") != 1 {
		t.Fatal(fx.logs.String())
	}

	fx.folder(aged4, weeks)
	fx.clock.add(half)
	fx.round(held(other))
	eq(t, 2, fx.said("found a leftover"))
	fx.clock.add(half)
	fx.round(held())
	fx.round(held(other))
	if !fx.at(aged4) {
		t.Fatal("the names were forgotten")
	}
	eq(t, 3, fx.said("found a leftover"))
	fx.clock.add(half)
	fx.round(held(other))
	if fx.at(aged4) {
		t.Fatal(fx.logs.String())
	}
}

// The leases area itself asks nothing for an estate without work volumes.
func TestAnEstateWithoutWorkVolumesIsNoLook(t *testing.T) {
	fx := newLeaving(t)
	fx.folder(aged4, weeks)
	fx.round(held(other))
	fx.clock.add(half)
	fx.fake.Reset()
	empty := func() (protocol.Estate, bool) { return held(), true }
	fx.d.LookForLeftovers(context.Background(), empty)
	eq(t, 0, len(fx.fake.Calls()))
	fx.lookOnly()
	if !fx.at(aged4) || fx.said("found a leftover") != 2 {
		t.Fatal(fx.logs.String())
	}
}

// Something changes while the second look is at its questions, after it took
// the estate; each time the leftover stays.
func TestTheLastQuestionIsAskedOfTheNewestEstate(t *testing.T) {
	ctx := context.Background()
	for name, c := range map[string]struct {
		make   func(fx *leaving)
		at     func(argv []string) bool
		change func(fx *leaving)
	}{
		"the connection is lost": {change: func(fx *leaving) {
			fx.mu.Lock()
			fx.refused = true
			fx.mu.Unlock()
		}},
		"it holds nothing": {change: func(fx *leaving) {
			fx.mu.Lock()
			fx.estate = held()
			fx.mu.Unlock()
		}},
		"one held nothing": {change: func(fx *leaving) { fx.give(held()); fx.give(held(other)) }},
		"purged":           {change: func(fx *leaving) { e := held(other); e.Purges = []string{work(stts4)}; fx.give(e) }},
		"held and let go": {
			at: func(argv []string) bool { return slices.Contains(argv, volumes.Folders) },
			change: func(fx *leaving) {
				if why := fx.d.releaseWork.Ensure(ctx, fx.d.env.Docker.Driver, stts4, time.Second); why != "" {
					fx.t.Error(why)
				}
			}},
	} {
		t.Run(name, func(t *testing.T) {
			fx := newLeaving(t)
			fx.request(stts4, weeks)
			fx.round(held(other))
			fx.clock.add(half)
			if c.at == nil { // the container check, the last but one of docker's answers
				c.at = func(argv []string) bool { return argv[0] == "ps" && slices.Contains(argv, "volume="+work(stts4)) }
			}
			var changed atomic.Bool
			fx.fake.OnStart(func(argv []string) {
				if c.at(argv) && changed.CompareAndSwap(false, true) {
					c.change(fx)
				}
			})
			fx.lookOnly()
			fx.untouched()
			if !changed.Load() || !fx.whole(stts4) || fx.said("removes a leftover") != 0 || fx.said("keeps the volume "+work(stts4)) != 1 {
				t.Fatal(fx.logs.String())
			}
		})
	}
}

// The volume of a folder, or of a git volume, is there again when docker is
// asked under the lock; or the key is held just before the change.
func TestAFolderOrAGitVolumeWhoseVolumeIsBackStays(t *testing.T) {
	for _, change := range []func(fx *leaving, key string){
		func(fx *leaving, key string) { fx.volume(work(key), 0) },
		func(fx *leaving, key string) { fx.give(held(other, key)) },
	} {
		for _, key := range []string{aged4, docs9} {
			fx := newLeaving(t)
			fx.folder(aged4, weeks)
			fx.volume(workGit(docs9), weeks)
			fx.round(held(other))
			fx.clock.add(half)
			fx.fake.OnStart(func(argv []string) {
				if argv[0] == "ps" && slices.Contains(argv, "volume="+workGit(key)) {
					change(fx, key)
				}
			})
			fx.lookOnly()
			if fx.at(aged4) != (key == aged4) || fx.has(workGit(docs9)) != (key == docs9) {
				t.Fatal(key, fx.logs.String())
			}
		}
	}
}

// Everything here is in the node from the start, at both looks and a third.
func TestWhatIsNoLeftoverStays(t *testing.T) {
	ended := func(e protocol.LeaseEntry) protocol.LeaseEntry { e.Desired = protocol.DesiredEnded; return e }
	with := func(key string) protocol.LeaseEntry { e := release(l2, h1); e.WorkVolume = str(key); return e }
	lease := func(entries ...protocol.LeaseEntry) protocol.Estate {
		e := held(other)
		e.Leases = append(e.Leases, entries...)
		return e
	}
	unknown := with(stts4)
	unknown.SlotType = "LATER"
	adopting := workspace(l2, h1)
	adopting.WorkVolume, adopting.Adopt = nil, &protocol.Adopt{Volume: str(work(stts4))}
	purges := held(other)
	purges.Purges = []string{workGit(stts4)} // the Purger refuses it; the look sees it named
	for name, c := range map[string]struct {
		e    protocol.Estate
		make func(fx *leaving)
	}{
		"held":                       {e: held(other, stts4)},
		"purged":                     {e: purges},
		"with a RUNNING lease":       {e: lease(with(stts4))},
		"with an ENDED lease":        {e: lease(ended(with(stts4)))},
		"with a lease of a new type": {e: lease(ended(unknown))},
		"adopted by an ENDED lease":  {e: lease(ended(adopting))},
		"its git name is held":       {e: held(other, stts4+"-git")},
		"its git name is in a lease": {e: lease(ended(with(stts4 + "-git")))},
		"younger than a day": {make: func(fx *leaving) {
			fx.request(stts4, day-half-time.Minute) // still so at the second look
		}},
		"of the future": {make: func(fx *leaving) { fx.request(stts4, -day) }},
		"of no age": {make: func(fx *leaving) {
			fx.fake.SetVolumeCreated(work(stts4), "<no value>")
			fx.touch(stts4, 0)
		}},
		"of docker's zero time": {make: func(fx *leaving) {
			fx.fake.SetVolumeCreated(work(stts4), "0001-01-01T00:00:00Z")
		}},
		"of the epoch": {make: func(fx *leaving) {
			fx.fake.SetVolumeCreated(work(stts4), "1970-01-01T00:00:00Z")
		}},
		"without the owner label": {make: func(fx *leaving) {
			fx.fake.Volume(work(stts4), nil)
		}},
	} {
		t.Run(name, func(t *testing.T) {
			fx := newLeaving(t)
			fx.request(stts4, weeks)
			if c.make != nil {
				c.make(fx)
			}
			if c.e.WorkVolumes == nil {
				c.e = held(other)
			}
			looks := 3
			if name == "younger than a day" {
				looks = 2
			}
			for range looks {
				fx.give(c.e)
				fx.lookOnly()
				fx.clock.add(half)
			}
			fx.untouched()
			if !fx.whole(stts4) || fx.said("found a leftover") != 0 {
				t.Fatal(fx.logs.String())
			}
			eq(t, looks, fx.count(volumes.Folders)) // it was looked
		})
	}
}

func TestOnlyRequestsAreEverLookedAt(t *testing.T) {
	fx := newLeaving(t)
	folders := []string{"home", ".purged/" + aged4, "ws-42", "rel", "rel-", "rel--x", "rel-UP", "rel-a b", "rel-a\n100 rel-b",
		"rel-x-git", "xrel-qaged-rr-4", "lost+found"}
	for _, f := range folders {
		fx.folder(f, weeks)
	}
	if err := os.WriteFile(filepath.Join(fx.dir, "rel-file"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	outside := t.TempDir()
	if err := os.Symlink(outside, filepath.Join(fx.dir, "rel-link")); err != nil {
		t.Fatal(err)
	}
	vols := []string{work("ws-42"), work("ws-42-git"), work("home"), work("rel-git"), work("rel--x"), work("rel-a-git-git"),
		"qits-system-runner-sessions-rel-x-r1", dotClaude, m2,
		"qits-system-runner-work-" + aged4 + "-r2", "x" + work(aged4), "rel-qaged-rr-4"}
	for _, v := range vols {
		fx.volume(v, weeks)
	}
	for range 3 {
		fx.give(held(other))
		fx.lookOnly()
		fx.clock.add(half)
	}
	fx.untouched()
	eq(t, 0, fx.said("leftover"))
	for _, f := range append(folders, "rel-file", "rel-link") {
		if !fx.at(f) {
			t.Fatal(f)
		}
	}
	for _, v := range vols {
		if !fx.has(v) {
			t.Fatal(v)
		}
	}
}

// A stopped container keeps a volume, and one of the git volume the directory it is bound into.
func TestALeftoverAContainerMountsStays(t *testing.T) {
	for _, mounted := range []string{work(stts4), workGit(stts4), workGit(aged4), workGit(docs9)} {
		for _, a := range []fakedocker.Answer{{Out: "some-stopped-container\n"}, {Code: 1, Err: noDocker}} {
			fx := newLeaving(t)
			fx.request(stts4, weeks)
			fx.folder(aged4, weeks)
			fx.volume(workGit(docs9), weeks)
			fx.fake.Func(func(argv []string) (fakedocker.Answer, bool) {
				return a, argv[0] == "ps" && slices.Contains(argv, "-a") && slices.Contains(argv, "volume="+mounted)
			})
			for range 4 {
				fx.round(held(other))
				fx.clock.add(half)
			}
			key := strings.TrimSuffix(strings.TrimSuffix(strings.TrimPrefix(mounted, "qits-system-runner-work-"), "-r1"), "-git")
			for k, there := range map[string]bool{stts4: fx.whole(stts4), aged4: fx.at(aged4 + "/in"), docs9: fx.has(workGit(docs9))} {
				if there != (k == key) {
					t.Fatal(mounted, k, there, fx.logs.String())
				}
			}
			eq(t, 1, fx.said("did not remove the leftover")) // the cause, once
			eq(t, 0, fx.said("removes a leftover no estate names: "+map[string]string{
				stts4: "volume " + work(stts4), aged4: "folder /work/" + aged4, docs9: "git volume " + workGit(docs9)}[key]))
		}
	}
}

// The estate that holds the request again comes between the looks, or at any
// docker call of the second look, up to the move itself: all of it stays.
func TestALeftoverHeldAgainBeforeItIsMovedStays(t *testing.T) {
	// how many docker calls the second look makes before the move
	probe := newLeaving(t)
	probe.request(stts4, weeks)
	probe.round(held(other))
	probe.clock.add(half)
	probe.fake.Reset()
	probe.lookOnly()
	calls := slices.IndexFunc(probe.fake.Calls(), func(c []string) bool { return slices.Contains(c, volumes.Move) })
	if calls < 5 {
		t.Fatal(calls, probe.fake.Joined())
	}
	for at := range calls + 1 {
		fx := newLeaving(t)
		fx.request(stts4, weeks)
		fx.round(held(other))
		fx.clock.add(half)
		again := make(chan struct{})
		if at == 0 {
			fx.give(held(other, stts4))
			close(again)
		} else {
			var n atomic.Int32 // the hold's own calls count on, past at
			var once sync.Once
			fx.fake.OnStart(func([]string) {
				if int(n.Add(1)) == at {
					once.Do(func() {
						fx.give(held(other, stts4))
						go func() { // it may wait for the key's lock
							defer close(again)
							_ = fx.d.HoldWorkVolumes(context.Background(), held(other, stts4))
						}()
					})
				}
			})
		}
		fx.lookOnly()
		<-again
		if !fx.whole(stts4) || fx.count(volumes.Move) != 0 || fx.index("volume rm") >= 0 {
			t.Fatal(at, fx.fake.Joined(), fx.logs.String())
		}
	}
}

// Held and let go between two looks: the half hour begins anew.
func TestALeftoverHeldBetweenTwoLooksIsFoundAnew(t *testing.T) {
	fx := newLeaving(t)
	fx.request(stts4, weeks)
	fx.round(held(other))
	fx.clock.add(half / 2)
	fx.round(held(other, stts4))
	fx.clock.add(half / 2)
	fx.round(held(other))
	fx.untouched()
	eq(t, 2, fx.said("found a leftover"))
	fx.clock.add(half)
	fx.round(held(other))
	if !fx.gone(stts4) {
		t.Fatal(fx.logs.String())
	}
}

// A hold that comes while docker removes the volume, or the git volume, waits
// and then has a volume, a directory and a git volume of its own.
func TestAHoldDuringTheRemovalGetsEverythingAnew(t *testing.T) {
	for _, during := range []string{work(stts4), workGit(stts4)} {
		fx := newLeaving(t)
		ctx := context.Background()
		fx.request(stts4, weeks)
		if err := os.WriteFile(filepath.Join(fx.dir, stts4, "old"), nil, 0o644); err != nil {
			t.Fatal(err)
		}
		fx.touch(stts4, weeks)
		fx.round(held(other))
		fx.clock.add(half)
		held2 := make(chan string, 1)
		var once sync.Once
		fx.fake.OnStart(func(argv []string) {
			if argv[0] == "volume" && argv[1] == "rm" && argv[len(argv)-1] == during {
				once.Do(func() {
					fx.give(held(other, stts4))
					go func() {
						err := fx.d.HoldWorkVolumes(ctx, held(other, stts4))
						held2 <- fmt.Sprint(err) + fx.d.releaseWork.EnsureGit(ctx, fx.d.env.Docker.Driver, stts4, time.Second)
					}()
					select { // time enough for one that does not wait
					case why := <-held2:
						held2 <- why
					case <-time.After(100 * time.Millisecond):
					}
				})
			}
		})
		fx.lookOnly()
		eq(t, "<nil>", <-held2)
		fx.sweep()
		if !fx.has(work(stts4)) || !fx.has(workGit(stts4)) || !fx.at(stts4+"/git") || fx.at(stts4+"/old") ||
			fx.fake.VolumeMade(work(stts4)) == 0 || fx.fake.VolumeMade(workGit(stts4)) == 0 || !fx.d.releaseWork.Made(stts4) {
			t.Fatal(during, fx.fake.VolumeNames(), fx.entries(), fx.logs.String())
		}
	}
}

// The folder's removal holds the lock too: a hold that comes during the move gets a directory of its own.
func TestAHoldDuringTheMoveOfAFolderGetsOneOfItsOwn(t *testing.T) {
	fx := newLeaving(t)
	fx.folder(aged4, weeks)
	fx.round(held(other))
	fx.clock.add(half)
	done := make(chan struct{})
	var once sync.Once
	fx.fake.OnStart(func(argv []string) {
		if slices.Contains(argv, volumes.Move) {
			once.Do(func() {
				fx.give(held(other, aged4))
				go func() {
					defer close(done)
					_ = fx.d.HoldWorkVolumes(context.Background(), held(other, aged4))
				}()
				select {
				case <-done:
				case <-time.After(100 * time.Millisecond):
				}
			})
		}
	})
	fx.lookOnly()
	<-done
	if !fx.has(work(aged4)) || !fx.at(aged4) || fx.at(aged4+"/in") || !fx.d.releaseWork.Made(aged4) {
		t.Fatal(fx.logs.String())
	}
}

func TestAFolderThatCannotBeMovedIsTriedAgainAtTheNextLook(t *testing.T) {
	fx := newLeaving(t)
	fx.folder(aged4, weeks)
	broken := fx.failing(volumes.Move, fakedocker.Answer{Code: 1, Err: "mv: Read-only file system"})
	for range 3 {
		fx.round(held(other))
		fx.clock.add(half)
	}
	if !fx.at(aged4+"/in") || fx.count(volumes.Move) != 2 ||
		fx.said("level=WARN") != 1 || fx.said("could not move the release work directory "+aged4+" away: mv: Read-only") != 1 {
		t.Fatal(fx.count(volumes.Move), fx.logs.String())
	}
	broken.Store(false)
	fx.round(held(other))
	if fx.at(aged4) || len(fx.entries()) != 0 {
		t.Fatal(fx.logs.String())
	}
}

// docker refuses the volume's removal, or does not answer and ends it late:
// what was moved stays with a volume that is there, a hold gets a directory
// again, and docker is asked again at the next look.
func TestAVolumeDockerDoesNotRemoveIsHeldAgainOrTriedAgain(t *testing.T) {
	for _, detail := range []string{
		"Error response from daemon: remove x: volume is in use", // clear
		"docker did not answer within 10s",                       // it may still do it
	} {
		late := strings.Contains(detail, "did not answer")
		fx := newLeaving(t)
		fx.request(stts4, weeks)
		fx.round(held(other))
		fx.clock.add(half)
		fx.node.script("volume-rm+"+work(stts4), 1, "", detail)
		fx.round(held(other))
		if !fx.has(work(stts4)) || !fx.has(workGit(stts4)) || fx.at(stts4) || len(fx.entries()) != 1 || fx.said("could not remove it: ") != 1 {
			t.Fatal(fx.entries(), fx.logs.String())
		}
		// docker is asked for the volume at every hold only while it may still go
		fx.round(held(other, stts4))
		if !fx.at(stts4) || !fx.d.releaseWork.Made(stts4) {
			t.Fatal("the directory is made again")
		}
		inspects := func() int {
			fx.fake.Reset()
			_ = fx.d.releaseWork.Ensure(context.Background(), fx.d.env.Docker.Driver, stts4, time.Second)
			return len(fx.fake.Calls())
		}
		if asked := inspects() > 0; asked != late {
			t.Fatal(detail, asked)
		}
		if late { // it does it after all: the hold is made anew
			fx.fake.DropVolume(work(stts4))
			fx.round(held(other, stts4))
			if !fx.has(work(stts4)) || !fx.at(stts4) {
				t.Fatal(fx.logs.String())
			}
			continue
		}
		fx.node.unscript("volume-rm+" + work(stts4))
		fx.touch(stts4, weeks)
		for range 2 {
			fx.clock.add(half)
			fx.round(held(other))
		}
		if !fx.gone(stts4) || len(fx.entries()) != 0 {
			t.Fatal(fx.entries(), fx.logs.String())
		}
	}
}

// The purge of an estate still at its volume rm keeps its count of the holds,
// so its end does not take a new hold's git volume.
func TestTheRemovalOfALeftoverLeavesAPurgeUnderWayItsCount(t *testing.T) {
	fx := newLeaving(t)
	ctx := context.Background()
	fx.request(stts4, weeks)
	fx.round(held(other))
	e := held(other)
	e.Purges = []string{work(stts4)}
	fx.give(e)
	if !fx.d.ReleaseWorkPurging(ctx, work(stts4), stts4) { // its volume rm is slow
		t.Fatal(fx.logs.String())
	}
	fx.clock.add(half)
	fx.round(held(other))
	if !fx.gone(stts4) {
		t.Fatal(fx.logs.String())
	}
	fx.round(held(other, stts4))
	if why := fx.d.releaseWork.EnsureGit(ctx, fx.d.env.Docker.Driver, stts4, time.Second); why != "" {
		t.Fatal(why)
	}
	fx.d.ReleaseWorkPurged(ctx, stts4) // that rm ends: no such volume
	if !fx.has(workGit(stts4)) {
		t.Fatal("the new hold's git volume")
	}
}

// A node without release work gets neither its volume nor a keeper for a look;
// a leftover plain volume goes there all the same.
func TestALookMakesNeitherTheReleaseWorkVolumeNorAKeeper(t *testing.T) {
	fx := newLeaving(t)
	fx.fake.DropVolume(releaseWork)
	fx.volume(work(stts4), weeks)
	for range 2 {
		fx.give(held(other))
		fx.lookOnly()
		fx.clock.add(half)
	}
	if fx.has(work(stts4)) || fx.has(releaseWork) || len(fx.fake.CallsOf("run")) != 0 || len(fx.fake.CallsOf("exec")) != 0 {
		t.Fatal(fx.fake.Joined())
	}
}

// A lease's own plain request volume is made behind the key's lock too.
func TestAPlainRequestVolumeIsAHold(t *testing.T) {
	fx := newFixture(t)
	fx.node.image(releaseImage)
	fx.converge(release(l2, h1))
	if n := fx.d.releaseWork.Holds()[rr]; n != 1 || !slices.Contains(fx.fake.VolumeNames(), work(rr)) {
		t.Fatal(n, fx.fake.VolumeNames())
	}
}
