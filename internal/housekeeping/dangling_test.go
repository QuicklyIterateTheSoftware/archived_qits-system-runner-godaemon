package housekeeping

import (
	"bytes"
	"context"
	"log/slog"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/qits-integrations-golib/docker"
	"qits.wohlben.eu/qits-system-golib/protocol"
)

// qits-5538: a node threw away its release image, pulled by digest and so
// without a tag, in the moment no container used it.

const releaseTools = "registry.qits.example/qits/build-images/release-tools@sha256:"

var (
	releaseNow = releaseTools + strings.Repeat("a1", 32)
	releaseOld = releaseTools + strings.Repeat("b2", 32)
)

// storedImage is one image of a classic image store: its id is no registry digest.
type storedImage struct {
	id      string
	refs    []string // name:tag or name@digest
	size    string
	usedBy  string // the container created from it, "" none
	refused string // docker's words for a removal
}

func (i storedImage) tagged() bool {
	for _, r := range i.refs {
		if !strings.Contains(r, "@") {
			return true
		}
	}
	return false
}

// imageStore is a docker with images, which lists, inspects, removes and
// prunes as the classic store does.
type imageStore struct {
	*fakeDocker
	images []storedImage
}

func (s *imageStore) serve(f *fakeDocker) {
	s.fakeDocker = f
	f.hook = func(argv []string) (docker.Separated, bool) {
		line := strings.Join(argv[1:], " ")
		last := argv[len(argv)-1]
		switch {
		case line == "image prune -f":
			s.drop(func(i storedImage) bool { return !i.tagged() && i.usedBy == "" })
		case strings.HasPrefix(line, "image ls"):
			return docker.Separated{Stdout: s.list(strings.Contains(line, "dangling=true"))}, true
		case strings.HasPrefix(line, "image inspect"):
			i, ok := s.find(last)
			if !ok {
				return docker.Separated{ExitCode: 1, StderrTail: "Error response from daemon: No such image: " + last}, true
			}
			if strings.Contains(line, "RepoDigests") {
				return docker.Separated{Stdout: strings.Join(i.refs, "\n") + "\n"}, true
			}
			return docker.Separated{Stdout: i.id + "\n"}, true
		case strings.HasPrefix(line, "image rm"):
			i, ok := s.find(last)
			switch {
			case !ok:
				return docker.Separated{ExitCode: 1, StderrTail: "No such image: " + last}, true
			case i.usedBy != "":
				return docker.Separated{ExitCode: 1, StderrTail: "conflict: container " + i.usedBy + " is using it"}, true
			case i.refused != "" && len(argv) == 4:
				return docker.Separated{ExitCode: 1, StderrTail: i.refused}, true
			}
			s.drop(func(o storedImage) bool { return o.id == i.id })
		case line == "ps -a -q --no-trunc":
			out := ""
			for _, i := range s.images {
				if i.usedBy != "" {
					out += i.usedBy + "\n"
				}
			}
			return docker.Separated{Stdout: out}, true
		case strings.HasPrefix(line, "inspect --type container"):
			out := ""
			for _, i := range s.images {
				if i.usedBy != "" {
					out += i.id + " \n"
				}
			}
			return docker.Separated{Stdout: out}, true
		default:
			return docker.Separated{}, false
		}
		return docker.Separated{}, true
	}
}

func (s *imageStore) list(dangling bool) string {
	out := ""
	for _, i := range s.images {
		if !i.tagged() {
			out += i.id + "|<none>|<none>|" + hcOld + "|" + i.size + "\n"
		} else if !dangling {
			for _, r := range i.refs {
				name, tag, _ := strings.Cut(r, ":")
				out += i.id + "|" + name + "|" + tag + "|" + hcOld + "|" + i.size + "\n"
			}
		}
	}
	return out
}

func (s *imageStore) find(ref string) (storedImage, bool) {
	for _, i := range s.images {
		if i.id == ref || contains(i.refs, ref) {
			return i, true
		}
	}
	return storedImage{}, false
}

func (s *imageStore) drop(gone func(storedImage) bool) {
	var left []storedImage
	for _, i := range s.images {
		if !gone(i) {
			left = append(left, i)
		}
	}
	s.images = left
}

func (s *imageStore) ids() []string {
	out := []string{}
	for _, i := range s.images {
		out = append(out, i.id)
	}
	return out
}

func runningLease(image string) protocol.LeaseEntry {
	return protocol.LeaseEntry{LeaseID: "l1", SlotType: protocol.SlotRelease, Desired: protocol.DesiredRunning,
		Spec: &protocol.LeaseSpec{Image: image}}
}

// danglingFixture is the area over a node with one image of each kind.
func danglingFixture(o Options) (*areaFixture, *imageStore) {
	f := newAreaFixture(nil, o)
	s := &imageStore{images: []storedImage{
		{id: idBig, refs: []string{releaseNow}, size: "13.5GB"},
		{id: idMoved, refs: []string{releaseOld}, size: "13.5GB"},
		{id: idDangling, size: "5MB"}, // left by a local build
		{id: idInUse, refs: []string{"registry.qits.example/kept@sha256:" + strings.Repeat("c3", 32)}, size: "5MB", usedBy: cStopped},
		{id: idUnpinned, refs: []string{"old/thing:a"}, size: "6MB"},
	}}
	s.serve(f.fake)
	return f, s
}

func (f *areaFixture) danglingPass(t *testing.T) {
	t.Helper()
	for _, p := range f.area.schedule.Passes() {
		if p.Name() == "dangling-images" {
			equal(t, true, p.Run(ctx) == nil)
			return
		}
	}
	t.Fatal("no dangling-images pass")
}

// logged is the area's log from here on.
func (f *areaFixture) logged() *bytes.Buffer {
	var out bytes.Buffer
	for i, p := range f.area.schedule.passes {
		if d, ok := p.(DanglingImagesPass); ok {
			d.Log = slog.New(slog.NewTextHandler(&out, nil))
			f.area.schedule.passes[i] = d
		}
	}
	return &out
}

func TestAnImagePulledByDigestThatALeaseNamesOutlivesThePassWithoutAContainer(t *testing.T) {
	f, s := danglingFixture(Options{})
	_ = f.area.Purge(ctx, protocol.Estate{Leases: []protocol.LeaseEntry{runningLease(releaseNow)}})
	log := f.logged()
	f.danglingPass(t)
	equalSlices(t, []string{idBig, idInUse, idUnpinned}, s.ids(),
		"the named, the used and the tagged image stay, what nothing names goes")
	for _, removed := range []string{"removed the dangling image " + idMoved + " " + releaseOld, "removed the dangling image " + idDangling} {
		if !strings.Contains(log.String(), removed) {
			t.Fatalf("not logged: %s\n%s", removed, log)
		}
	}
	equal(t, 2, strings.Count(log.String(), "removed the dangling image"))
	for _, l := range f.fake.lines() {
		if strings.Contains(l, " -f") || strings.Contains(l, "--force") {
			t.Fatalf("a forced call: %s", l)
		}
	}
}

func TestEveryImageTheNodeIsToldToUseOutlivesThePassHoweverItIsNamed(t *testing.T) {
	digest := func(b string) string { return "@sha256:" + strings.Repeat(b, 32) }
	named := []storedImage{
		{id: idBig, refs: []string{"r.example/release-tools" + digest("a1")}, size: "1MB"},
		{id: idSmall, refs: []string{"r.example/workspace" + digest("a2")}, size: "1MB"},
		{id: idProt, refs: []string{"r.example/mirror" + digest("a3")}, size: "1MB"},
		{id: idPinned, refs: []string{"r.example/builder" + digest("a4")}, size: "1MB"},
		{id: idYoung, size: "1MB"}, // the runner's own, its tag moved on
	}
	f := newAreaFixture(nil, Options{Self: ptr("0123456789ab"), ProtectedImages: func() ([]string, bool) {
		return []string{named[2].refs[0], "not/here:1"}, true
	}})
	f.area.env.Runner.Buildkit.Image = named[3].refs[0]
	s := &imageStore{images: named}
	s.serve(f.fake)
	f.fake.answer("docker inspect --format {{.Image}} 0123456789ab", idYoung)
	_ = f.area.Purge(ctx, protocol.Estate{Leases: []protocol.LeaseEntry{runningLease(named[0].refs[0])},
		WarmImages: []string{named[1].refs[0]}})
	f.danglingPass(t)
	equalSlices(t, []string{idBig, idSmall, idProt, idPinned, idYoung}, s.ids())
}

func TestThePassWaitsForTheFirstEstateAndRemovesNothingWithoutOne(t *testing.T) {
	known, looks, after := false, 0, 3
	f, s := danglingFixture(Options{
		ProtectedImages: func() ([]string, bool) { return []string{releaseNow}, known },
		Sleep: func(_ context.Context, d time.Duration) error {
			if d == toldPoll {
				looks++
				known = looks == after
			}
			return nil
		},
	})
	f.danglingPass(t)
	equal(t, 3, looks)
	equalSlices(t, []string{idBig, idInUse, idUnpinned}, s.ids(), "cleaned once the estate came")

	known, looks, after = false, 0, -1
	s.images = []storedImage{{id: idDangling, size: "5MB"}}
	f.fake.clear()
	log := f.logged()
	f.danglingPass(t)
	equal(t, int(toldWait/toldPoll), looks)
	equal(t, 0, len(f.fake.lines()), "docker is not even asked")
	equal(t, true, strings.Contains(log.String(), "until the next pass"))
	known = true
	f.danglingPass(t)
	equal(t, 0, len(s.ids()), "the next pass removes it")
}

func TestADockerThatDoesNotAnswerForANamedImageLosesNone(t *testing.T) {
	for _, call := range []string{"docker image inspect", "docker image ls", "docker ps -a", "docker version"} {
		f, s := danglingFixture(Options{ProtectedImages: func() ([]string, bool) { return []string{releaseNow}, true }})
		serve := f.fake.hook
		f.fake.hook = func(argv []string) (docker.Separated, bool) {
			if strings.HasPrefix(strings.Join(argv, " "), call) {
				return docker.Separated{ExitCode: -1, TimedOut: true}, true
			}
			return serve(argv)
		}
		log := f.logged()
		f.danglingPass(t)
		equal(t, 5, len(s.ids()), call)
		equal(t, 0, len(f.fake.starting("docker image rm")), call)
		equal(t, true, strings.Contains(log.String(), "level=WARN"), call)
	}
}

func TestAnImageNamedOrTakenIntoUseWhileThePassRunsStays(t *testing.T) {
	names := []string{releaseNow}
	f, s := danglingFixture(Options{ProtectedImages: func() ([]string, bool) { return names, true }})
	// the first removal's probe: a new estate names the old image again
	f.fake.before = func(argv []string) {
		if argv[1] == "version" {
			names = []string{releaseNow, releaseOld}
			s.images[2].usedBy = cRunning // and a container starts from the other
		}
	}
	log := f.logged()
	f.danglingPass(t)
	equal(t, 5, len(s.ids()))
	equalSlices(t, []string{"docker image rm " + idDangling}, f.fake.starting("docker image rm"), "docker refuses it: never forced")
	equal(t, true, strings.Contains(log.String(), "could not remove the dangling image "+idDangling))
}

func TestAnUnnamedImageOfTwoRepositoriesGoesByItsDigests(t *testing.T) {
	f, s := danglingFixture(Options{ProtectedImages: func() ([]string, bool) { return nil, true }})
	other := "mirror.example/release-tools@sha256:" + strings.Repeat("b2", 32)
	s.images = []storedImage{{id: idMoved, refs: []string{releaseOld, other}, size: "1GB", refused: "image is referenced in multiple repositories"}}
	f.danglingPass(t)
	equal(t, 0, len(s.ids()))
	equalSlices(t, []string{"docker image rm " + releaseOld + " " + other}, f.fake.starting("docker image rm"))
}

// The cleanup qits-system orders (GC_IMAGES) takes untagged images on every
// node too, and knew the named ones by tag and id only.
func TestTheOrderedImageCleanupKeepsANamedImagePulledByDigest(t *testing.T) {
	f, s := danglingFixture(Options{ProtectedImages: func() ([]string, bool) { return []string{releaseNow}, true }})
	r := f.area.Docker(ctx, protocol.Docker{RequestID: "1", Op: protocol.DockerGCImages, GC: ptr(`{"dryRun":false}`)})
	equal(t, protocol.StatusOK, r.Status)
	equalSlices(t, []string{idBig, idInUse, idUnpinned}, s.ids())
}
