package pulls

import (
	"context"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/qits-integrations-golib/docker"

	"qits.wohlben.eu/qits-system-runner-godaemon/internal/leases/fakedocker"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/runner"
)

// Java: LeaseImagesPassTest (the scope and the pass; the domain's window
// before the first estate and its scope from the Ack are the domain's tests).

const (
	wsImage      = registry + "workspace:2026.1023.1"
	oldTag       = registry + "workspace:2026.1001.1"
	releaseTools = registry + "build-images/release-tools:latest"
	mirror       = registry + "qits-mirror-node:2026.1209.225025"
	selfImage    = registry + "qits-system-runner:2026.1210.1"
)

var slotPrefixes = []string{registry + "ci-", registry + "workspace", registry + "project-agent", "", registry + "build-images"}

func id(c byte) string { return "sha256:" + strings.Repeat(string(c), 64) }

func removals(f *fakedocker.Fake) [][]string {
	var out [][]string
	for _, c := range f.Calls() {
		c = fakedocker.WithoutConfig(c)
		if len(c) > 1 && c[0] == "image" && c[1] == "rm" {
			out = append(out, c)
		}
	}
	return out
}

func TestTheScopeCoversEverySlotPrefixAndThePlatformImagesInsideTheRegistryOnly(t *testing.T) {
	if !ScopeOf(nil, slotPrefixes, []string{mirror, selfImage}).Empty() {
		t.Fatal("nothing before an estate (qits-2513)")
	}
	s := ScopeOf([]string{releaseTools}, slotPrefixes, []string{mirror, selfImage, "docker.io/acme/mirror:1", "", " "})
	for _, r := range []string{"project-agent", "workspace", "ci-go", "build-images/ci-slot", "build-images/release-tools", "qits-mirror-node", "qits-system-runner"} {
		if !s.Covers(registry + r) {
			t.Fatal(r)
		}
	}
	for _, r := range []string{registry + "workspaces", registry + "build-images-old", registry + "qits-ci", "docker.io/acme/mirror", "other.example/qits/workspace", "postgres"} {
		if s.Covers(r) {
			t.Fatal(r)
		}
	}
	for _, k := range []string{"docker.io/acme/mirror:1", releaseTools, mirror, selfImage} {
		if !s.Keep[k] {
			t.Fatal(k)
		}
	}
	if root, ok := Root(registry + "workspace"); !ok || root != "registry.example:5000/qits/" {
		t.Fatal(root)
	}
	if _, ok := Root("docker.io/library"); ok {
		t.Fatal("no root")
	}
	if _, ok := Root("workspace"); ok {
		t.Fatal("no root")
	}
}

func TestAPassRemovesEveryUnusedPlatformImageThatIsNotCurrentAndNothingElse(t *testing.T) {
	rtOld, ciSlot, agentOld, wsOld, mirrorOld, selfOld, wsUsed := id('b'), id('c'), id('d'), id('e'), id('f'), id('1'), id('4')
	f := fakedocker.New()
	f.AnswerFor("image-inspect", releaseTools, 0, id('a')+"\n", "")
	f.AnswerFor("image-inspect", mirror, 0, id('2')+"\n", "")
	f.AnswerFor("image-inspect", selfImage, 0, id('3')+"\n", "")
	f.AnswerFor("ps", "ancestor="+wsUsed, 0, "c0ffee\n", "")
	f.Answer("image-ls", 0, strings.Join([]string{
		releaseTools + "|" + id('a'),
		registry + "build-images/release-tools:<none>|" + rtOld,
		registry + "build-images/ci-slot:<none>|" + ciSlot,
		registry + "project-agent:2026.1208.72528|" + agentOld,
		registry + "project-agent:<none>|" + agentOld,
		registry + "workspace:2026.1206.233553|" + wsOld,
		registry + "workspace:in-use|" + wsUsed,
		mirror + "|" + id('2'),
		registry + "qits-mirror-node:2026.1208.113404|" + mirrorOld,
		selfImage + "|" + id('3'),
		registry + "qits-system-runner:<none>|" + selfOld,
		registry + "qits-mirror-node:latest|" + id('2'),
		registry + "qits-ci:2026.1|" + id('5'),
		"postgres:15|" + id('6'),
		"<none>:<none>|" + id('7'),
		"other.example/qits/workspace:1|" + id('8'),
	}, "\n")+"\n", "")
	scope := ScopeOf([]string{releaseTools}, slotPrefixes, []string{mirror, selfImage})
	p := NewImagesPass(func() Scope { return scope }, f.Docker(10*time.Second), nil)
	if err := p.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	eq(t, [][]string{
		{"image", "rm", rtOld},
		{"image", "rm", ciSlot},
		{"image", "rm", registry + "project-agent:2026.1208.72528"},
		{"image", "rm", registry + "workspace:2026.1206.233553"},
		{"image", "rm", registry + "qits-mirror-node:2026.1208.113404"},
		{"image", "rm", selfOld},
	}, removals(f))
	eq(t, "lease-images", p.Name())
}

func TestNoScopeRemovesNothingAndTheCurrentRepositorysOldTagGoes(t *testing.T) {
	f := fakedocker.New()
	f.AnswerFor("image-inspect", wsImage, 0, "sha256:aaaa\n", "")
	f.Answer("image-ls", 0, wsImage+"|sha256:aaaa\n"+oldTag+"|sha256:cccc\n", "")
	scope := NoScope
	p := NewImagesPass(func() Scope { return scope }, f.Docker(10*time.Second), nil)
	p.Run(context.Background())
	if len(f.Calls()) != 0 {
		t.Fatal("no estate: nothing asked", f.Calls())
	}
	scope = ScopeOfCurrent([]string{wsImage})
	eq(t, 1, p.Sweep(context.Background()))
	eq(t, [][]string{{"image", "rm", oldTag}}, removals(f))
}

func TestAListingDockerDidNotAnswerWholeRemovesNothing(t *testing.T) {
	f := fakedocker.New()
	f.Answer("image-ls", 1, "", "Cannot connect")
	p := NewImagesPass(func() Scope { return ScopeOfCurrent([]string{wsImage}) }, f.Docker(10*time.Second), nil)
	eq(t, 0, p.Sweep(context.Background()))
	eq(t, 0, len(removals(f)))
}

func TestSweepSoonIsCoalescedAndRunsOffTheCaller(t *testing.T) {
	f := fakedocker.New()
	f.AnswerFor("image-inspect", wsImage, 0, "sha256:aaaa\n", "")
	f.Answer("image-ls", 0, wsImage+"|sha256:aaaa\n"+oldTag+"|sha256:cccc\n", "")
	p := NewImagesPass(func() Scope { return ScopeOfCurrent([]string{wsImage}) }, f.Docker(10*time.Second), nil)
	p.SweepSoon(context.Background(), wsImage)
	deadline := time.Now().Add(5 * time.Second)
	for len(removals(f)) == 0 {
		if time.Now().After(deadline) {
			t.Fatal("never swept")
		}
		time.Sleep(5 * time.Millisecond)
	}
	eq(t, [][]string{{"image", "rm", oldTag}}, removals(f))
}

func TestRepositoryAndSameImage(t *testing.T) {
	eq(t, "registry:5000/qits/workspace", Repository("registry:5000/qits/workspace:1"))
	eq(t, "registry:5000/qits/workspace", Repository("registry:5000/qits/workspace@sha256:ab"))
	eq(t, "registry:5000/qits/workspace", Repository("registry:5000/qits/workspace"))
	if !SameImage("sha256:abcd", "abc") || SameImage("", "x") || SameImage("sha256:ab", "sha256:cd") {
		t.Fatal("same image")
	}
}

// qits-5560: only docker's "No such image" means that a named image is not here.
func TestAFailedLookupKeepsTheNamedImage(t *testing.T) {
	named := registry + "workspace@" + id('9')
	agentOld := registry + "project-agent:1"
	for words, want := range map[string][][]string{
		"failed to connect to the docker API at unix:///var/run/docker.sock; check if the path is correct and if the daemon" +
			" is running: dial unix /var/run/docker.sock: connect: no such file or directory": nil,
		"Error response from daemon: context deadline exceeded":                 nil,
		"Error response from daemon: content digest " + id('9') + ": not found": {{"image", "rm", agentOld}},
		"Error response from daemon: No such image: " + named:                   {{"image", "rm", id('a')}, {"image", "rm", agentOld}},
	} {
		f := fakedocker.New()
		f.AnswerFor("image-inspect", named, 1, "", words)
		f.Answer("image-ls", 0, registry+"workspace:<none>|"+id('a')+"\n"+agentOld+"|"+id('b')+"\n", "")
		p := NewImagesPass(func() Scope { return ScopeOf([]string{named}, slotPrefixes, nil) }, f.Docker(10*time.Second), nil)
		p.Sweep(context.Background())
		eq(t, want, removals(f))
	}
}

// The pull of a named image ends, or an estate names a new one, while the pass
// is between its two reads: the listing comes first, so what it holds is known.
func TestAnImagePulledDuringTheSweepStays(t *testing.T) {
	named := registry + "workspace@" + id('9')
	here := false
	var removed []string
	d := runner.NewFakeDocker("docker", 10*time.Second, func(_ context.Context, argv []string, _ time.Duration) docker.Separated {
		pulled := here
		here = true // it ends right after the pass's first call
		switch {
		case argv[1] == "image" && argv[2] == "inspect" && !pulled:
			return docker.Separated{ExitCode: 1, StderrTail: "Error response from daemon: No such image: " + named}
		case argv[1] == "image" && argv[2] == "inspect":
			return docker.Separated{Stdout: id('a') + "\n"}
		case argv[1] == "image" && argv[2] == "ls" && pulled:
			return docker.Separated{Stdout: registry + "workspace:<none>|" + id('a') + "\n"}
		case argv[1] == "image" && argv[2] == "rm":
			removed = append(removed, argv[len(argv)-1])
		}
		return docker.Separated{}
	})
	p := NewImagesPass(func() Scope { return ScopeOfCurrent([]string{named}) }, d, nil)
	eq(t, 0, p.Sweep(context.Background()))
	eq(t, 0, len(removed))

	// and the scope is read after the listing
	f := fakedocker.New()
	f.AnswerFor("image-inspect", wsImage, 0, id('a')+"\n", "")
	f.AnswerFor("image-inspect", oldTag, 1, "", "Error response from daemon: No such image: "+oldTag)
	f.Answer("image-ls", 0, wsImage+"|"+id('a')+"\n", "")
	p = NewImagesPass(func() Scope {
		if len(f.Calls()) == 0 {
			return ScopeOfCurrent([]string{oldTag})
		}
		return ScopeOfCurrent([]string{wsImage})
	}, f.Docker(10*time.Second), nil)
	eq(t, 0, p.Sweep(context.Background()))
}

// qits-5611: what the node is told to use is read again before each removal, so
// an estate that comes after the first one keeps what it names.
func TestAnImageANewEstateNamesDuringTheSweepStays(t *testing.T) {
	first, second, third := registry+"workspace:1", registry+"project-agent:1", registry+"ci-go:1"
	digest := registry + "project-agent@" + id('9')
	rm := func(images ...string) (out [][]string) {
		for _, image := range images {
			out = append(out, []string{"image", "rm", image})
		}
		return out
	}
	firstRemoval := func(argv []string) bool { return argv[0] == "image" && argv[1] == "rm" }
	for name, c := range map[string]struct {
		row     string   // the second image as it is listed
		named   []string // what the new estate names; nil is no scope
		code    int      // docker's answer for what is new in it
		out     string
		err     string
		arrives func(argv []string) bool // the call during which it comes; nil is the first removal
		want    [][]string
	}{
		"by its tag": {row: second, named: []string{wsImage, second}, out: id('b') + "\n", want: rm(first, third)},
		"by its digest": {row: registry + "project-agent:<none>", named: []string{wsImage, digest}, out: id('b') + "\n",
			want: rm(first, third)},
		"while its containers are asked for": {row: second, named: []string{wsImage, second}, out: id('b') + "\n",
			arrives: func(argv []string) bool { return argv[0] == "ps" && argv[len(argv)-1] == "ancestor="+id('b') },
			want:    rm(first, third)},
		"by a name docker cannot look up": {row: second, named: []string{wsImage, digest}, code: 1,
			err: "Error response from daemon: content digest " + id('9') + ": not found", want: rm(first, third)},
		"but docker does not answer": {row: second, named: []string{wsImage, digest}, code: 1,
			err: "Error response from daemon: context deadline exceeded", want: rm(first)},
		"but not known whole": {row: second, want: rm(first)},
		"and it is another one": {row: second, named: []string{wsImage, digest}, code: 1,
			err: "Error response from daemon: No such image: " + digest, want: rm(first, second, third)},
	} {
		t.Run(name, func(t *testing.T) {
			arrives := c.arrives
			if arrives == nil {
				arrives = firstRemoval
			}
			came := false
			f := fakedocker.New()
			f.OnStart(func(argv []string) { came = came || arrives(argv) })
			for _, image := range c.named {
				f.AnswerFor("image-inspect", image, c.code, c.out, c.err)
			}
			f.AnswerFor("image-inspect", wsImage, 0, id('0')+"\n", "")
			f.Answer("image-ls", 0, wsImage+"|"+id('0')+"\n"+first+"|"+id('a')+"\n"+c.row+"|"+id('b')+"\n"+third+"|"+id('c')+"\n", "")
			p := NewImagesPass(func() Scope {
				if came {
					return ScopeOf(c.named, slotPrefixes, nil)
				}
				return ScopeOf([]string{wsImage}, slotPrefixes, nil)
			}, f.Docker(10*time.Second), nil)
			eq(t, len(c.want), p.Sweep(context.Background()))
			eq(t, c.want, removals(f))
		})
	}
}
