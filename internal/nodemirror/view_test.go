package nodemirror_test

import (
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/qits-integrations-golib/docker"
	"qits.wohlben.eu/qits-system-golib/protocol"

	"qits.wohlben.eu/qits-system-runner-godaemon/internal/leases/fakedocker"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/leases/slots"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/nodemirror"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/runner"
)

// Ported from NodeGitObjectsViewTest (qits-3545, qits-4030). The Java view
// read the configuration from a supplier; the Go area reads the one its last
// convergence was given, so a test sets it by converging (viewConfig) and
// forgets the calls that made.

const (
	viewImage = "registry.example:5000/qits/build-images/release-tools:1"
	held      = "/var/lib/qits-mirror-node/p-1/qits-ci-service.git/objects"
	objects   = "/qits-node-git/p-1/qits-ci-service.git/objects"
)

var repo = &protocol.LeaseRepository{ProjectID: "p-1", Name: "qits-ci-service"}

func newView(t *testing.T) *fixture {
	f := newFixture(t)
	f.fake.Answer("version", 0, "26.1.5+dfsg1\n", "")
	f.fake.AnswerFor("exec", held, 0, "", "")
	f.fake.AnswerFor("volume-inspect", stateVol, 0, stateVol+"\n", "")
	f.viewConfig(ptr(on()))
	return f
}

func ptr(m protocol.NodeMirror) *protocol.NodeMirror { return &m }

// viewConfig is the Java's config supplier: the area converges to m (absent mirror) and the calls are forgotten.
func (f *fixture) viewConfig(m *protocol.NodeMirror) {
	f.mirrorAbsent()
	f.converge(m, nil)
	f.fake.Reset()
}

func request(r *protocol.LeaseRepository) protocol.LeaseEntry {
	return protocol.LeaseEntry{LeaseID: "l1", SlotType: protocol.SlotRelease, Desired: protocol.DesiredRunning,
		Spec: &protocol.LeaseSpec{Image: viewImage}, SpecHash: p("h"), WorkVolume: p("rel-r1"), Repository: r}
}

func preparer() protocol.LeaseEntry {
	return protocol.LeaseEntry{LeaseID: "l2", SlotType: protocol.SlotRelease, Desired: protocol.DesiredRunning,
		Spec: &protocol.LeaseSpec{Image: viewImage}, SpecHash: p("h"), Role: p(protocol.RolePreparer), Repository: repo}
}

func none(t *testing.T, env map[string]string, views []docker.VolumeView, msg ...any) {
	t.Helper()
	truth(t, len(env) == 0 && len(views) == 0, append([]any{env, views}, msg...)...)
}

func TestARequestsLeaseGetsItsRepositorysObjectsAloneReadOnlyWhereThePreparerSeesThemToo(t *testing.T) {
	f := newView(t)

	env, views := f.a.GitObjects(slots.Release, request(repo))

	eq(t, []docker.VolumeView{docker.VolumeViewReadOnly(stateVol, "p-1/qits-ci-service.git/objects", objects)}, views)
	eq(t, "type=volume,source="+stateVol+",target="+objects+",readonly,volume-subpath=p-1/qits-ci-service.git/objects",
		views[0].Spelling())
	eq(t, map[string]string{"QITS_NODE_GIT_OBJECTS": objects}, env)
	truth(t, f.has("exec", mirrorName, "test", "-d", held), f.fake.Calls())
	truth(t, strings.HasPrefix(objects, protocol.NodeGitDir+"/"), "the same path below the preparer's whole mirror")
}

func TestARepositoryTheMirrorDoesNotHoldIsNotMounted(t *testing.T) {
	f := newView(t)
	f.fake.AnswerFor("exec", held, 1, "", "")

	env, views := f.a.GitObjects(slots.Release, request(repo))
	none(t, env, views)
}

func TestALeaseWithoutARepositoryOrWithGitOffGetsNothingAndAsksNothing(t *testing.T) {
	f := newView(t)
	env, views := f.a.GitObjects(slots.Release, request(nil))
	none(t, env, views)
	f.viewConfig(ptr(off()))
	env, views = f.a.GitObjects(slots.Release, request(repo))
	none(t, env, views)
	f.viewConfig(nil)
	env, views = f.a.GitObjects(slots.Release, request(repo))
	none(t, env, views)
	env, views = f.a.GitObjects(slots.Preparer, preparer())
	none(t, env, views)
	eq(t, 0, len(f.fake.CallsOf("exec")), f.fake.Calls())
}

func TestADockerOlderThan26CannotMountASubpathSoTheLeaseGetsNothing(t *testing.T) {
	f := newView(t)
	f.fake.Answer("version", 0, "25.0.3\n", "")

	env, views := f.a.GitObjects(slots.Release, request(repo))
	none(t, env, views)
	eq(t, 0, len(f.fake.CallsOf("exec")), "the mirror is not even asked")
	eq(t, 25, *f.a.Engine(t.Context()))
}

func TestADockerThatDoesNotSayItsVersionIsAskedAgainAtTheNextCreate(t *testing.T) {
	f := newView(t)
	f.fake.Answer("version", 1, "", "Cannot connect to the Docker daemon")
	env, views := f.a.GitObjects(slots.Release, request(repo))
	none(t, env, views)

	f.fake.Answer("version", 0, "29.7.2\n", "")
	_, views = f.a.GitObjects(slots.Release, request(repo))
	eq(t, 1, len(views))
	eq(t, 29, *f.a.Engine(t.Context()))
}

func TestThePreparerGetsTheWholeMirrorReadOnlyWhileGitIsOnAndItsVolumeIsThere(t *testing.T) {
	f := newView(t)

	env, views := f.a.GitObjects(slots.Preparer, preparer())

	eq(t, []docker.VolumeView{docker.VolumeViewReadOnly(stateVol, "", "/qits-node-git")}, views)
	eq(t, map[string]string{"QITS_NODE_GIT_MIRROR": "/qits-node-git"}, env)
	eq(t, 0, len(f.fake.CallsOf("exec")), "the preparer's mount names no repository")

	f.fake.AnswerFor("volume-inspect", stateVol, 1, "", "Error: No such volume: "+stateVol)
	env, views = f.a.GitObjects(slots.Preparer, preparer())
	none(t, env, views)
}

func TestADockerThatCannotSayWhetherTheVolumeIsThereGivesThePreparerNothing(t *testing.T) {
	f := newView(t)
	f.fake.AnswerFor("volume-inspect", stateVol, 1, "", "Cannot connect to the Docker daemon")

	env, views := f.a.GitObjects(slots.Preparer, preparer())
	none(t, env, views)
}

func TestNoOtherTypeEverSeesTheMirror(t *testing.T) {
	f := newView(t)
	for _, policy := range []*slots.Policy{slots.ImageBuild, slots.Workspace} {
		eq(t, slots.NodeGitNone, policy.NodeGitObjects(), policy.Name)
		env, views := f.a.GitObjects(policy, request(repo))
		none(t, env, views, policy.Name)
	}
	eq(t, slots.NodeGitRepository, slots.Release.NodeGitObjects())
	eq(t, slots.NodeGitWhole, slots.Preparer.NodeGitObjects())
	env, views := f.a.GitObjects(nil, request(repo))
	none(t, env, views, "no policy")
	eq(t, 0, len(f.fake.Calls()), f.fake.Calls())
}

// routed is the mirror healthy and its git routed for the leases, as a look does.
func (f *fixture) routed() {
	f.mirrorIs(f.stamp(on(), gateway), "running", "healthy")
	f.on(on())
}

// qits-4030: a release container that would see the mirror's objects waits while git is on and
// not routed yet, and is made once it is.
func TestAContainerThatWouldSeeTheMirrorsObjectsWaitsWhileGitIsNotRouted(t *testing.T) {
	f := newView(t)
	waits := f.a.GitWaits(slots.Release, request(repo))
	truth(t, strings.Contains(waits, "node mirror does not serve its git yet"), waits)
	truth(t, f.a.GitWaits(slots.Preparer, preparer()) != "")

	f.routed()

	eq(t, "", f.a.GitWaits(slots.Release, request(repo)))
	eq(t, "", f.a.GitWaits(slots.Preparer, preparer()))
}

func TestNothingWaitsThatWouldNotSeeTheMirrorsObjectsAnyway(t *testing.T) {
	f := newView(t)
	eq(t, "", f.a.GitWaits(slots.Release, request(nil)), "no repository")
	for _, policy := range []*slots.Policy{slots.ImageBuild, slots.Workspace} {
		eq(t, "", f.a.GitWaits(policy, request(repo)), policy.Name)
	}
	f.fake.Answer("version", 0, "25.0.3\n", "")
	eq(t, "", f.a.GitWaits(slots.Release, request(repo)), "docker 25")
	truth(t, f.a.GitWaits(slots.Preparer, preparer()) != "", "the whole mirror needs no subpath")
	f.viewConfig(ptr(off()))
	eq(t, "", f.a.GitWaits(slots.Release, request(repo)), "git off")
	eq(t, "", f.a.GitWaits(slots.Preparer, preparer()), "git off")
	f.viewConfig(nil)
	eq(t, "", f.a.GitWaits(slots.Preparer, preparer()), "no Ack")
}

// qits-4030: a lease that names a repository and gets no objects says why, every time.
func TestALeaseThatNamesARepositoryAndGetsNoObjectsSaysWhy(t *testing.T) {
	f := newView(t)
	f.viewConfig(ptr(off()))
	f.logs.reset()
	f.a.GitObjects(slots.Release, request(repo))
	f.viewConfig(ptr(on()))
	f.fake.Answer("version", 0, "25.0.3\n", "")
	f.a.GitObjects(slots.Release, request(repo))
	f.a.GitObjects(slots.Release, request(repo))

	var said []string
	for _, l := range f.logs.all() {
		if strings.Contains(l, "gives lease") {
			said = append(said, l)
		}
	}
	eq(t, []string{
		"INFO system-runner gives lease l1 no node git objects: the node mirror's git is off",
		"INFO system-runner gives lease l1 no node git objects: docker 25 cannot mount a volume subpath (26 or newer can)",
		"INFO system-runner gives lease l1 no node git objects: docker 25 cannot mount a volume subpath (26 or newer can)",
	}, said)
}

func TestTheMajorVersionIsReadOffDockersOwnSpelling(t *testing.T) {
	major := func(v string) any {
		if m := nodemirror.Major(v); m != nil {
			return *m
		}
		return nil
	}
	eq(t, 26, major("26.1.5+dfsg1"))
	eq(t, 29, major("29.7.2\n"))
	eq(t, 25, major("25"))
	eq(t, nil, major("")) // Java's null and "" are both Go's ""
	eq(t, nil, major("v26.1"))
	eq(t, nil, major("26a"))
	eq(t, nil, major("123456.1"))
}

// --- qits-4677: docker not answering is not a no -------------------------------------------------

// heldHang is the fake's hang key of the mirror's test -d.
var heldHang = "exec+" + fakedocker.Safe(held)

// asking is newView over a docker bounded by within, routed, asking again after 1 ms.
func asking(t *testing.T, within time.Duration) *fixture {
	f := newFixtureWithin(t, within)
	f.askAgain = time.Millisecond
	f.a = f.area()
	f.fake.Answer("version", 0, "26.1.5+dfsg1\n", "")
	f.fake.AnswerFor("exec", held, 0, "", "")
	f.fake.AnswerFor("volume-inspect", stateVol, 0, stateVol+"\n", "")
	f.viewConfig(ptr(on()))
	f.routed()
	f.fake.Reset()
	f.logs.reset()
	return f
}

func (f *fixture) said(level string) []string {
	var out []string
	for _, l := range f.logs.all() {
		if strings.HasPrefix(l, level+" ") && strings.Contains(l, "no node git") {
			out = append(out, l)
		}
	}
	return out
}

func TestATestThatTimedOutIsAskedAgainBeforeTheLeaseIsMade(t *testing.T) {
	f := asking(t, 50*time.Millisecond)
	f.fake.Hang(heldHang, time.Second)

	waits := f.a.GitWaits(slots.Release, request(repo))
	eq(t, "docker did not answer whether the node mirror holds p-1/qits-ci-service; it is asked again", waits)
	waitFor(t, "the lease kicked again", func() bool { return len(f.kicks()) > 0 })
	eq(t, []runner.LeaseID{"l1"}, f.kicks())

	f.fake.Hang(heldHang, 0)
	eq(t, "", f.a.GitWaits(slots.Release, request(repo)))
	env, views := f.a.GitObjects(slots.Release, request(repo))
	eq(t, 1, len(views))
	eq(t, map[string]string{"QITS_NODE_GIT_OBJECTS": objects}, env)
	eq(t, 2, len(f.fake.CallsOf("exec")), "GitObjects takes the answer GitWaits got")
	eq(t, 0, len(f.said("WARN"))+len(f.said("INFO")), f.logs.all())
}

func TestACleanExit1OfTestIsANoAndIsNotAskedAgain(t *testing.T) {
	f := asking(t, deadline)
	f.fake.AnswerFor("exec", held, 1, "", "")

	eq(t, "", f.a.GitWaits(slots.Release, request(repo)))
	env, views := f.a.GitObjects(slots.Release, request(repo))
	none(t, env, views)
	eq(t, 1, len(f.fake.CallsOf("exec")), f.fake.Calls())
	eq(t, 0, len(f.kicks()))
	eq(t, []string{"INFO system-runner gives lease l1 no node git objects: the mirror does not hold p-1/qits-ci-service"},
		f.said("INFO"))
	eq(t, 0, len(f.said("WARN")))
}

func TestThreeUnansweredAttemptsGiveNoMountAndAWarn(t *testing.T) {
	f := asking(t, 50*time.Millisecond)
	// exit 1 with docker's words, another exit, a timeout: none is test -d's no
	f.fake.AnswerFor("exec", held, 1, "", "Error response from daemon: container is restarting")
	truth(t, f.a.GitWaits(slots.Release, request(repo)) != "", "exit 1 with stderr")
	f.fake.AnswerFor("exec", held, 126, "", "")
	truth(t, f.a.GitWaits(slots.Release, request(repo)) != "", "exit 126")
	f.fake.Hang(heldHang, time.Second)
	eq(t, "", f.a.GitWaits(slots.Release, request(repo)), "the third attempt is the last")
	f.fake.Hang(heldHang, 0)

	env, views := f.a.GitObjects(slots.Release, request(repo))
	none(t, env, views)
	eq(t, 3, len(f.fake.CallsOf("exec")), f.fake.Calls())
	eq(t, []string{"WARN system-runner gives lease l1 no node git objects: docker did not answer whether the node" +
		" mirror holds p-1/qits-ci-service in 3 attempts"}, f.said("WARN"))
	eq(t, 0, len(f.said("INFO")))

	// the next create asks afresh: nothing of this one is remembered
	f.fake.AnswerFor("exec", held, 0, "", "")
	eq(t, "", f.a.GitWaits(slots.Release, request(repo)))
	_, views = f.a.GitObjects(slots.Release, request(repo))
	eq(t, 1, len(views))
}

func TestAYesIsNotRememberedAcrossLeases(t *testing.T) {
	f := asking(t, deadline)
	eq(t, "", f.a.GitWaits(slots.Release, request(repo)))
	_, views := f.a.GitObjects(slots.Release, request(repo))
	eq(t, 1, len(views))

	f.fake.AnswerFor("exec", held, 1, "", "") // a reset removed it
	eq(t, "", f.a.GitWaits(slots.Release, request(repo)))
	env, views := f.a.GitObjects(slots.Release, request(repo))
	none(t, env, views)
}

func TestAnUnansweredVersionProbeIsAskedAgainWithinTheSameLease(t *testing.T) {
	f := asking(t, deadline)
	f.fake.Answer("version", 1, "", "Cannot connect to the Docker daemon")

	eq(t, "docker did not answer which version it is; it is asked again", f.a.GitWaits(slots.Release, request(repo)))
	f.fake.Answer("version", 0, "what\n", "")
	truth(t, f.a.GitWaits(slots.Release, request(repo)) != "", "a version that is none is no answer")
	f.fake.Answer("version", 0, "27.0.1\n", "")
	eq(t, "", f.a.GitWaits(slots.Release, request(repo)))

	_, views := f.a.GitObjects(slots.Release, request(repo))
	eq(t, 1, len(views))
	eq(t, 3, len(f.fake.CallsOf("version")), f.fake.Calls())
	eq(t, 1, len(f.fake.CallsOf("exec")), "the mirror is asked once docker said its version")
	eq(t, 27, *f.a.Engine(t.Context()), "a known version is kept")
}

func TestAnInspectThatCannotSayWhetherTheStateVolumeIsThereIsAskedAgain(t *testing.T) {
	f := asking(t, deadline)
	f.fake.AnswerFor("volume-inspect", stateVol, 1, "", "Cannot connect to the Docker daemon")

	waits := f.a.GitWaits(slots.Preparer, preparer())
	eq(t, "docker did not answer whether "+stateVol+" is there; it is asked again", waits)
	waitFor(t, "the preparer kicked again", func() bool { return len(f.kicks()) > 0 })
	eq(t, []runner.LeaseID{"l2"}, f.kicks())

	f.fake.AnswerFor("volume-inspect", stateVol, 0, stateVol+"\n", "")
	eq(t, "", f.a.GitWaits(slots.Preparer, preparer()))
	env, views := f.a.GitObjects(slots.Preparer, preparer())
	eq(t, []docker.VolumeView{docker.VolumeViewReadOnly(stateVol, "", "/qits-node-git")}, views)
	eq(t, map[string]string{"QITS_NODE_GIT_MIRROR": "/qits-node-git"}, env)

	// docker's own no is not asked again
	f.fake.AnswerFor("volume-inspect", stateVol, 1, "", "Error: No such volume: "+stateVol)
	eq(t, "", f.a.GitWaits(slots.Preparer, preparer()))
	env, views = f.a.GitObjects(slots.Preparer, preparer())
	none(t, env, views)
	eq(t, 4, len(f.fake.CallsOf("volume")), "that of before is asked for too", f.fake.Calls())
	eq(t, []string{"INFO system-runner gives the preparer l2 no node git mirror: " + stateVol + " is not there yet"},
		f.said("INFO"))
}

func TestOneLeasesAttemptsStayWithinSeconds(t *testing.T) {
	truth(t, nodemirror.AskAttempts*nodemirror.AskDeadline+(nodemirror.AskAttempts-1)*nodemirror.AskAgainAfter <=
		nodemirror.AskWithin, "three calls that time out, and the kicks between them, fit the bound")
	truth(t, nodemirror.AskWithin <= 30*time.Second)

	f := asking(t, deadline)
	start := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	f.clock = start
	f.fake.AnswerFor("exec", held, 125, "", "Error response from daemon: No such container")
	truth(t, f.a.GitWaits(slots.Release, request(repo)) != "", "the first attempt")
	f.clock = start.Add(25 * time.Second) // a look that came late: one more would end past AskWithin
	eq(t, "", f.a.GitWaits(slots.Release, request(repo)), "past the bound")
	env, views := f.a.GitObjects(slots.Release, request(repo))
	none(t, env, views)
	eq(t, []string{"WARN system-runner gives lease l1 no node git objects: docker did not answer whether the node" +
		" mirror holds p-1/qits-ci-service in 2 attempts"}, f.said("WARN"))
}

func TestTestDsNoIsAnExit1InTimeWithNothingOnStderr(t *testing.T) {
	truth(t, nodemirror.Absent(runner.DockerResult{ExitCode: 1}))
	truth(t, nodemirror.Absent(runner.DockerResult{ExitCode: 1, Stderr: " \n"}))
	truth(t, !nodemirror.Absent(runner.DockerResult{ExitCode: 1, Stderr: "Error response from daemon"}))
	truth(t, !nodemirror.Absent(runner.DockerResult{ExitCode: -1, TimedOut: true}))
	truth(t, !nodemirror.Absent(runner.DockerResult{ExitCode: 1, TimedOut: true}))
	truth(t, !nodemirror.Absent(runner.DockerResult{ExitCode: 126}))
	truth(t, !nodemirror.Absent(runner.DockerResult{}))
}

// --- qits-5510: the artifacts are waited for too -------------------------------------------------

// waiter is a lease that gets the mirror's addresses in its environment.
type waiter struct {
	what   string
	policy *slots.Policy
	entry  protocol.LeaseEntry
}

// objectsWaiters see the mirror's git objects too; addressWaiters only read through it.
func objectsWaiters() []waiter {
	return []waiter{{"release", slots.Release, request(repo)}, {"preparer", slots.Preparer, preparer()}}
}

func addressWaiters() []waiter {
	build := protocol.LeaseEntry{LeaseID: "l3", SlotType: protocol.SlotImageBuild}
	fromGit := build
	fromGit.LeaseID, fromGit.Repository = "l4", repo
	return []waiter{{"no repository", slots.Release, request(nil)}, {"image build", slots.ImageBuild, build},
		{"image build from git", slots.ImageBuildGit, fromGit}}
}

func allWaiters() []waiter { return append(objectsWaiters(), addressWaiters()...) }

// waitsAre asks GitWaits for each; part is in every answer, "" for no wait.
func (f *fixture) waitsAre(part string, ws []waiter, msg ...any) {
	f.t.Helper()
	for _, w := range ws {
		why := f.a.GitWaits(w.policy, w.entry)
		truth(f.t, (why == "") == (part == "") && strings.Contains(why, part), append([]any{w.what, ": ", why, " "}, msg...)...)
	}
}

func (f *fixture) kicksAre(want int, msg ...any) {
	f.t.Helper()
	f.mu.Lock()
	got := f.kickedAll
	f.mu.Unlock()
	eq(f.t, want, got, msg...)
}

// restarted is a runner that just restarted beside a healthy mirror of m; the paths in unready answer 503.
func restarted(t *testing.T, m protocol.NodeMirror, unready ...string) *fixture {
	t.Helper()
	f := newView(t)
	f.mirrorIs(f.stamp(m, gateway), "running", "healthy")
	f.on(m)
	f.a = f.area()
	for _, path := range unready {
		f.probe.answer(path, answered503)
	}
	f.mu.Lock()
	f.kickedAll = 0
	f.mu.Unlock()
	f.fake.Reset()
	return f
}

func (f *fixture) ready(path string) { f.probe.answer(path, nodemirror.ProbeAnswer{OK: true}) }

const (
	noGit       = "does not serve its git yet"
	noArtifacts = "does not serve its artifacts yet"
	neither     = "does not serve its git and artifacts yet"
)

func TestAfterARestartNoContainerIsMadeWhileGitIsRoutedAndTheArtifactsAreNot(t *testing.T) {
	for _, w := range allWaiters() {
		t.Run(w.what, func(t *testing.T) {
			f := restarted(t, both(), readyArtifacts)
			f.on(both())
			eq(t, nodemirror.NodeGitURL(gateway), f.a.LeaseGit())
			for range 2 * nodemirror.AskAttempts {
				f.waitsAre(noArtifacts, []waiter{w})
			}
			eq(t, 0, len(f.fake.CallsOf("exec")), "a lease that waits spends no attempt at docker")
			f.on(both())
			f.kicksAre(0, "the artifacts are still missing")

			f.ready(readyArtifacts)
			f.on(both())
			f.kicksAre(1)
			f.waitsAre("", []waiter{w})
			truth(t, f.a.Artifacts(w.policy.NodeArtifacts)["QITS_NPM_PROXY_URL"] != "")
			f.on(both())
			f.kicksAre(1, "kicked once")
		})
	}
}

func TestEachLeaseIsKickedOnceItsOwnLastPartIsRouted(t *testing.T) {
	t.Run("artifacts first", func(t *testing.T) {
		f := restarted(t, both(), readyGit, readyArtifacts)
		f.on(both())
		f.waitsAre(neither, objectsWaiters())
		f.waitsAre(noArtifacts, addressWaiters())
		f.ready(readyArtifacts)
		f.on(both())
		f.kicksAre(1, "those that need no git")
		f.waitsAre("", addressWaiters())
		f.on(both())
		f.kicksAre(1, "git is still missing")
		f.ready(readyGit)
		f.on(both())
		f.kicksAre(2, "the others, though none asked since")
		f.waitsAre("", allWaiters())
	})
	t.Run("git first", func(t *testing.T) {
		f := restarted(t, both(), readyGit, readyArtifacts)
		f.on(both())
		f.waitsAre(neither, objectsWaiters())
		f.waitsAre(noArtifacts, addressWaiters())
		f.ready(readyGit)
		f.on(both())
		f.kicksAre(0, "all need the artifacts")
		f.ready(readyArtifacts)
		f.on(both())
		f.kicksAre(1)
		f.waitsAre("", allWaiters())
	})
	t.Run("both in one pass", func(t *testing.T) {
		f := restarted(t, both(), readyGit, readyArtifacts)
		f.on(both())
		f.waitsAre(neither, objectsWaiters())
		f.ready(readyGit)
		f.ready(readyArtifacts)
		f.on(both())
		f.kicksAre(1)
	})
	t.Run("git off", func(t *testing.T) {
		f := restarted(t, artifactsOnly(), readyArtifacts)
		f.on(artifactsOnly())
		f.waitsAre(noArtifacts, allWaiters())
		f.ready(readyArtifacts)
		f.on(artifactsOnly())
		f.kicksAre(1)
		f.waitsAre("", allWaiters())
	})
	t.Run("the artifacts are switched off", func(t *testing.T) {
		f := restarted(t, both(), readyArtifacts)
		f.on(both())
		f.waitsAre(noArtifacts, allWaiters())
		f.mirrorIs(f.stamp(on(), gateway), "running", "healthy")
		f.on(on())
		f.kicksAre(1)
		f.waitsAre("", allWaiters())
	})
}

// A lease that asks while the pass routes: before the part is there, and after the last look at it.
func TestALeaseThatBeginsToWaitDuringAPassIsKickedAtItsEnd(t *testing.T) {
	f := restarted(t, both())
	asked := 0
	f.fake.Func(func(args []string) (fakedocker.Answer, bool) {
		if contains(args, nodemirror.ArtifactsArg0) {
			asked++
			f.waitsAre(noArtifacts, allWaiters())
		}
		return fakedocker.Answer{}, false
	})
	f.on(both())
	eq(t, 1, asked)
	f.kicksAre(1)
	f.waitsAre("", allWaiters())
}

// The mirror goes while docker is asked what the lease sees of it.
func TestALeaseWaitsForAMirrorThatWentWhileDockerWasAsked(t *testing.T) {
	f := restarted(t, both())
	f.on(both())
	went := false
	f.fake.Func(func(args []string) (fakedocker.Answer, bool) {
		if fakedocker.Key(args) == "exec" && !went {
			went = true
			f.mirrorIs(f.stamp(both(), gateway), "running", "unhealthy")
			f.on(both())
		}
		return fakedocker.Answer{}, false
	})
	f.waitsAre(neither, objectsWaiters()[:1])
	truth(t, went)
	f.mirrorIs(f.stamp(both(), gateway), "running", "healthy")
	f.on(both())
	f.kicksAre(1)
	f.waitsAre("", objectsWaiters())
}

func TestALeaseWaitsOnlyForThePartsThatAreOnAndThatItReads(t *testing.T) {
	workspace := []waiter{{"workspace", slots.Workspace, protocol.LeaseEntry{LeaseID: "l5", SlotType: protocol.SlotWorkspace}}}
	refusedOne := both()
	refusedOne.ClientSecret = nil

	f := newView(t) // git alone is on, and not routed
	f.waitsAre(noGit, objectsWaiters())
	f.waitsAre("", addressWaiters(), "the artifacts are off")
	for what, m := range map[string]*protocol.NodeMirror{"off": ptr(off()), "refused": &refusedOne, "no mirror": nil} {
		f.viewConfig(m)
		f.waitsAre("", allWaiters(), what)
	}
	f.viewConfig(ptr(both()))
	f.waitsAre(neither, objectsWaiters())
	f.waitsAre("", workspace)

	f.a = f.area()
	f.waitsAre("", append(allWaiters(), workspace...), "no Ack yet")

	f = restarted(t, both(), readyGit)
	f.on(both())
	f.waitsAre(noGit, objectsWaiters())
	f.waitsAre("", append(addressWaiters(), workspace...))
}

func TestOnADockerOlderThan26AReleaseLeaseWaitsForTheArtifactsAlone(t *testing.T) {
	f := restarted(t, both(), readyGit, readyArtifacts)
	f.fake.Answer("version", 0, "25.0.3\n", "")
	f.on(both())
	f.waitsAre(noArtifacts, objectsWaiters()[:1])
	f.ready(readyArtifacts)
	f.on(both())
	f.kicksAre(1)
	f.waitsAre("", objectsWaiters()[:1])
}

// During a hold the old mirror is routed on: a release container waits for its artifacts, an image build for the end too.
func TestAReleaseLeaseThatWaitsForTheArtifactsDoesNotWaitForAHold(t *testing.T) {
	f, n, c := busy(t)
	n.mu.Lock()
	n.stamp = f.stamp(both(), gateway)
	n.mu.Unlock()
	next := both()
	next.Image = p(newImg)
	f.probe.answer(readyArtifacts, answered503)
	f.on(next)
	f.goOn(nodemirror.IdleWait)
	f.on(next) // the limit
	release, build := addressWaiters()[:1], addressWaiters()[1:]
	f.waitsAre(noArtifacts, release)
	f.waitsAre(nodemirror.HoldWaits, build)

	f.ready(readyArtifacts)
	f.on(next)
	f.kicksAre(1, "the release lease")
	f.waitsAre("", release)
	f.waitsAre(nodemirror.HoldWaits, build)
	f.on(next)
	f.kicksAre(1, "the hold goes on")
	c.set("")
	f.on(next)
	f.kicksAre(2, "the image builds")
	f.waitsAre("", build)
}

// What route lets go reads registry tables that have the image cache already.
func TestTheBuildPlaneKnowsTheImageCacheBeforeAnythingIsRouted(t *testing.T) {
	f := newView(t)
	m := gitAndImages()
	f.mirrorIs(f.stamp3(m, gateway, buildGW), "running", "healthy")
	var seen []string
	f.plane.recached = func() { seen = append(seen, f.a.ImageCacheGateway(&m)+" "+f.a.LeaseGit()) }
	f.on(m)
	eq(t, []string{buildGW + " "}, seen)
	eq(t, nodemirror.NodeGitURL(gateway), f.a.LeaseGit())
}
