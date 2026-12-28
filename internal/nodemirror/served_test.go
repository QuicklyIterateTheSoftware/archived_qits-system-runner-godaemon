package nodemirror_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/qits-system-golib/protocol"

	"qits.wohlben.eu/qits-system-runner-godaemon/internal/nodemirror"
)

// qits-5645: the image that served last is the way back, also when its mirror is down at the swap.

func (f *fixture) servedFile() string { return filepath.Join(f.stateDir, nodemirror.ServedFile) }

func (f *fixture) readServed() string {
	b, _ := os.ReadFile(f.servedFile())
	return strings.TrimSpace(string(b))
}

// looksFor has a look at m every 15 seconds for d.
func (f *fixture) looksFor(m protocol.NodeMirror, d time.Duration) {
	for ; d > 0; d -= 15 * time.Second {
		f.goOn(15 * time.Second)
		f.on(m)
	}
}

// down puts the mirror that served out of service.
func (n *node) down(how string) {
	switch how {
	case "absent":
		n.stamp = ""
	case "unhealthy":
		n.sick[mirrorImg] = true
	default:
		n.set(how)
	}
}

func TestTheWayBackIsKnownAlsoWhenItsMirrorIsDown(t *testing.T) {
	for _, how := range []string{"exited", "absent", "unhealthy"} {
		for _, restart := range []bool{false, true} {
			name := how
			if restart {
				name += ", the runner restarts before the swap"
			}
			t.Run(name, func(t *testing.T) {
				f, n := idle(t)
				n.down(how)
				if restart {
					f.a = f.area()
				}
				n.sick[newImg] = true
				f.on(bumped())
				eq(t, f.stamp(bumped(), gateway), n.runs(), "at once")
				eq(t, mirrorImg, f.a.ImageBefore())
				delete(n.sick, mirrorImg)
				f.looksFor(bumped(), nodemirror.TrialMax+15*time.Second)
				f.serves(n, on())
			})
		}
	}
}

func TestATrialGoesOnAfterARestartOfTheRunner(t *testing.T) {
	f, n := idle(t)
	n.sick[newImg] = true
	f.on(bumped())
	f.goOn(time.Minute)
	f.a = f.area()

	f.on(bumped())
	eq(t, mirrorImg, f.a.ImageBefore())
	f.looksFor(bumped(), nodemirror.TrialMax)

	f.serves(n, on())
}

func TestAnImageThatNeverServedIsNoWayBack(t *testing.T) {
	f, n := idle(t)
	third := on()
	third.Image = p(newImg + "-2")
	n.images[*third.Image] = true
	n.sick[newImg], n.sick[*third.Image] = true, true
	n.stamp, f.stateDir = "", t.TempDir() // a node without a mirror so far
	f.a = f.area()
	f.on(bumped())
	f.looksFor(bumped(), 10*time.Minute)
	eq(t, "", f.readServed())

	f.looksFor(third, 3*time.Hour)

	eq(t, f.stamp(third, gateway), n.runs())
	eq(t, "", f.a.ImageBefore())
	eq(t, 2, len(f.fake.CallsOf("create")), "each of the two once")
}

func TestTwoBadImagesStopChangingPlaces(t *testing.T) {
	for _, how := range []string{"never healthy", "cannot be started"} {
		t.Run(how, func(t *testing.T) {
			f, n := idle(t)
			bad := n.sick
			if how != "never healthy" {
				bad = n.broken
			}
			n.down("exited")
			bad[newImg], bad[mirrorImg] = true, true
			f.looksFor(bumped(), 10*time.Hour)
			eq(t, 2, f.logged("is tried again in"), f.logs.all())
			eq(t, 1, f.logged("that one is not tried again"), f.logs.all())
			if how == "never healthy" {
				eq(t, 7, len(f.fake.CallsOf("create")))
				eq(t, f.stamp(bumped(), gateway), n.runs())
			}
			eq(t, "", f.readServed())

			f.a = f.area()
			f.fake.Reset()
			f.looksFor(bumped(), 3*time.Hour)
			for _, c := range f.fake.CallsOf("create") {
				truth(t, !contains(c, mirrorImg), "the old image was tried again")
			}
			delete(bad, newImg)
			f.looksFor(bumped(), 15*time.Second)
			f.serves(n, bumped())
		})
	}
}

// Both are out for a while, whatever keeps them from serving, and the new image is bad for good.
func TestAnOldImageThatWasOutForAWhileComesBack(t *testing.T) {
	for _, how := range []string{"never healthy", "cannot be started"} {
		t.Run(how, func(t *testing.T) {
			f, n := idle(t)
			bad := n.sick
			if how != "never healthy" {
				bad = n.broken
			}
			n.down("exited")
			bad[newImg], bad[mirrorImg] = true, true
			f.looksFor(bumped(), 20*time.Minute)
			truth(t, f.a.ReleaseWaits() != "")
			delete(bad, mirrorImg)
			f.looksFor(bumped(), time.Hour)
			f.serves(n, on())
		})
	}
}

// The simulation's mirrors need their time to be healthy.
func TestASlowNewImageServesBesideABrokenOldOne(t *testing.T) {
	s := newSim(t)
	s.f.on(on())
	s.n.set("exited")
	delete(s.ready, mirrorImg)
	s.ready[newImg] = 100 * time.Second
	s.runFor(20 * time.Minute)
	s.within(t, false)
	eq(t, newImg, s.n.image)
}

// The file is one line, checked by its stamp: anything else is no way back, and never in the way.
func TestAServedFileThatSaysNothingIsNoWayBack(t *testing.T) {
	old := newFixture(t).stamp(on(), gateway)
	rotated := on()
	rotated.ClientSecret = p("another-secret")
	for name, content := range map[string]string{
		"missing": "-", "empty": "", "binary": "\x00\x01 \xff\n", "cut": mirrorImg, "cut in the stamp": mirrorImg + " " + old[:5],
		"cut in the image": mirrorImg[4:] + " " + old, "of another configuration": mirrorImg + " " + newFixture(t).stamp(rotated, gateway),
		"with more in it": mirrorImg + " " + old + " x", "a directory": "/",
	} {
		t.Run(name, func(t *testing.T) {
			f, n := idle(t)
			n.stamp, f.stateDir = "", t.TempDir()
			switch content {
			case "-":
			case "/":
				eq(t, nil, os.MkdirAll(filepath.Join(f.servedFile(), "x"), 0o755))
			default:
				eq(t, nil, os.WriteFile(f.servedFile(), []byte(content), 0o644))
			}
			f.a = f.area()
			n.sick[newImg] = true
			f.on(bumped())
			f.looksFor(bumped(), 10*time.Minute)
			eq(t, f.stamp(bumped(), gateway), n.runs())
			eq(t, 1, len(f.fake.CallsOf("create")))
			delete(n.sick, newImg)
			f.on(bumped())
			f.serves(n, bumped())
		})
	}
}

// A state directory that takes no file, as on a full disk: one warning, the memory holds, and it is written once it can be.
func TestTheServedImageIsKnownWhileItsFileCannotBeWritten(t *testing.T) {
	f, n := idle(t)
	good := f.stateDir
	f.stateDir = filepath.Join(good, "a-file", "below")
	eq(t, nil, os.WriteFile(filepath.Join(good, "a-file"), nil, 0o644))
	f.a = f.area()
	f.on(on())
	f.looksFor(on(), 5*time.Minute)
	f.serves(n, on())
	eq(t, 1, f.logged("could not record which image"), f.logs.all())

	n.down("exited")
	n.sick[newImg] = true
	f.on(bumped())
	f.looksFor(bumped(), nodemirror.TrialMax+15*time.Second)
	f.serves(n, on())

	eq(t, nil, os.Remove(filepath.Join(good, "a-file")))
	f.looksFor(bumped(), 15*time.Second)
	eq(t, mirrorImg+" "+f.stamp(on(), gateway), f.readServed())
}

// The file is written when what serves changes, and by a healthy mirror alone.
func TestTheServedFileNamesTheMirrorThatServes(t *testing.T) {
	f, n := idle(t)
	was := mirrorImg + " " + f.stamp(on(), gateway)
	eq(t, was, f.readServed())
	eq(t, nil, os.Remove(f.servedFile()))
	f.looksFor(on(), time.Minute)
	eq(t, "", f.readServed(), "nothing changed")
	eq(t, nil, os.WriteFile(f.servedFile(), []byte(was), 0o644))

	n.sick[newImg] = true
	f.on(bumped())
	f.looksFor(bumped(), time.Minute)
	eq(t, was, f.readServed())
	delete(n.sick, newImg)
	f.looksFor(bumped(), 15*time.Second)
	eq(t, newImg+" "+f.stamp(bumped(), gateway), f.readServed())
}

// The runner before this one did not know the file and replaced the mirror: the first healthy look corrects it.
func TestAServedFileThatIsBehindIsCorrectedByTheMirrorThatRuns(t *testing.T) {
	f, n := idle(t)
	f.on(bumped())
	f.on(bumped())
	f.serves(n, bumped())
	eq(t, nil, os.WriteFile(f.servedFile(), []byte(mirrorImg+" "+f.stamp(on(), gateway)), 0o644))
	f.a = f.area()
	f.on(bumped())
	eq(t, newImg+" "+f.stamp(bumped(), gateway), f.readServed())
	n.sick[newImg] = true
	f.looksFor(bumped(), time.Hour)
	eq(t, f.stamp(bumped(), gateway), n.runs())
}
