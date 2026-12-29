package nodemirror_test

import (
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/qits-system-golib/protocol"

	"qits.wohlben.eu/qits-system-runner-godaemon/internal/leases/fakedocker"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/nodemirror"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/runner"
)

// nodes-18: the agent of nodes-control may run the mirror in the runner's place.

const guestVol, holdVol = "qits-system-runner-mirror-guest-r1", "qits-system-runner-mirror-hold-r1"

// agentOf is what the agent has on the node.
type agentOf struct {
	claims string // the lines of docker ps
	mirror string // "<stamp>|<status>|<health>" of its container with the mirror's name; "" for none
	hold   string // until when
	silent bool   // docker ps fails
}

func (a *agentOf) answer(args []string) (fakedocker.Answer, bool) {
	last := args[len(args)-1]
	switch key := fakedocker.Key(args); {
	case key == "ps" && contains(args, "label="+nodemirror.AgentLabel):
		if a.silent {
			return fakedocker.Answer{Code: 1, Err: "Cannot connect to the Docker daemon"}, true
		}
		return fakedocker.Answer{Out: a.claims}, true
	case key == "volume-inspect" && last == holdVol:
		if a.hold == "" {
			return fakedocker.Answer{Code: 1, Err: "Error response from daemon: get " + last + ": no such volume"}, true
		}
		return fakedocker.Answer{Out: a.hold + "\n"}, true
	case key == "inspect" && last == mirrorName && a.mirror != "":
		if strings.Contains(strings.Join(args, " "), nodemirror.AgentLabel) {
			return fakedocker.Answer{Out: a.mirror + "\n"}, true
		}
		_, state, _ := strings.Cut(a.mirror, "|")
		return fakedocker.Answer{Out: "|" + state + "\n"}, true
	}
	return fakedocker.Answer{}, false
}

func (n *node) has(a agentOf) { n.mu.Lock(); n.agent = a; n.mu.Unlock() }

// changedNothing is that no container was made, started, stopped or removed, and that no step was told anything.
func (f *fixture) changedNothing() {
	f.t.Helper()
	for _, verb := range []string{"create", "start", "stop", "rm"} {
		eq(f.t, 0, len(f.fake.CallsOf(verb)), f.fake.Calls())
	}
	eq(f.t, 0, len(f.waitsTold())+len(f.stopsTold()), f.fake.Calls())
}

const (
	claimed = "c1c1c1c1c1c1|" + mirrorName + "-next\n"
	taken   = "c1c1c1c1c1c1|" + mirrorName + "\n"
)

func guestOf(t *testing.T) (*fixture, *node) {
	f, n, _ := busy(t)
	n.has(agentOf{claims: taken, mirror: "a1|running|healthy"})
	f.on(on())
	return f, n
}

func TestAClaimedMirrorIsLeftToTheAgentAndAnswered(t *testing.T) {
	f, n, _ := busy(t)
	n.has(agentOf{claims: claimed})

	f.on(bumped())

	f.changedNothing()
	eq(t, map[string]string{"qits.system.runner.version": "", nodemirror.ClaimLabel: "c1c1c1c1c1c1"}, f.fake.Volumes()[guestVol])
	eq(t, routing, written(t, f.a.Written()), "the mirror that runs is routed on")
	eq(t, "", f.a.ReleaseWaits())

	f.fake.Reset()
	f.on(bumped())
	eq(t, -1, indexOf(f.fake.CallsOf("volume"), func(c []string) bool { return c[1] == "create" }), "answered once")
	eq(t, "agent", f.check(nil).Data["manager"])
}

func TestAnotherClaimGetsAnAnswerOfItsOwnAndSoDoesOneWhoseAnswerIsGone(t *testing.T) {
	f, n, _ := busy(t)
	n.has(agentOf{claims: claimed})
	f.on(on())
	n.has(agentOf{claims: "d2d2d2d2d2d2|" + mirrorName + "-next\n" + taken})
	f.on(on())
	eq(t, "d2d2d2d2d2d2", f.fake.Volumes()[guestVol][nodemirror.ClaimLabel])

	f.fake.DropVolume(guestVol)
	f.on(on())
	eq(t, "d2d2d2d2d2d2", f.fake.Volumes()[guestVol][nodemirror.ClaimLabel])
}

func TestTheAgentsMirrorIsRoutedAndNotReplaced(t *testing.T) {
	f, n := guestOf(t)
	eq(t, routing, written(t, f.a.Written()))

	n.has(agentOf{claims: taken, mirror: "a2|running|starting"}) // another one, whose health check has not run yet
	f.on(bumped())
	eq(t, routing, written(t, f.a.Written()))
	eq(t, "", f.a.ReleaseWaits())

	n.has(agentOf{claims: taken, mirror: "a2|running|unhealthy"})
	f.on(bumped())
	eq(t, "", written(t, f.a.Written()), "one that does not serve is unrouted")
	truth(t, f.a.ReleaseWaits() != "")
	f.changedNothing()
}

func TestAnAgentThatReplacesTheMirrorKeepsTheRoutingAndHoldsBuilds(t *testing.T) {
	f, n := guestOf(t)
	n.has(agentOf{claims: taken, mirror: "a1|exited|", hold: "2026-12-24T18:01:00Z"})
	f.on(on())
	eq(t, routing, written(t, f.a.Written()))
	eq(t, nodemirror.HoldWaits, f.a.ReleaseWaits())

	f.goOn(2 * time.Minute)
	f.on(on())
	eq(t, "", written(t, f.a.Written()), "a hold ends by its clock")
	f.changedNothing()
}

func TestARunnersOwnSwapEndsBeforeItMakesWay(t *testing.T) {
	f, n, _ := busy(t)
	f.atTheLimit()
	f.holds(n)
	n.has(agentOf{claims: claimed})
	f.on(bumped())
	eq(t, 0, len(f.fake.Volumes()[guestVol]), "no answer while its hold is on")
}

func TestTheRunnerStartsItsMirrorOnceTheAgentsIsGone(t *testing.T) {
	f, n := guestOf(t)
	n.mu.Lock()
	n.stamp = "" // the agent has removed the runner's
	n.mu.Unlock()
	f.on(on())
	f.changedNothing()

	n.has(agentOf{})
	f.on(on())

	eq(t, f.stamp(on(), gateway), n.runs())
	eq(t, routing, written(t, f.a.Written()))
	_, there := f.fake.Volumes()[guestVol]
	truth(t, !there, "the answer is gone")
	told := f.waitsTold()
	truth(t, len(told) > 0 && told[len(told)-1] == "", told)
}

func TestARestartedRunnerStaysAGuest(t *testing.T) {
	f, n := guestOf(t)
	n.mu.Lock()
	n.stamp = ""
	n.mu.Unlock()
	f.fake.Reset()
	f.a = f.area()
	f.on(bumped())
	f.changedNothing()
	eq(t, routing, written(t, f.a.Written()))
}

func TestADockerThatDoesNotSayWhoseTheMirrorIsChangesNothing(t *testing.T) {
	f, n, c := busy(t)
	c.set("")
	n.has(agentOf{silent: true})
	f.on(bumped())
	f.changedNothing()
	eq(t, routing, written(t, f.a.Written()))

	// also not a process that has seen nothing yet, on a node without a mirror
	n.mu.Lock()
	n.stamp = ""
	n.mu.Unlock()
	f.a = f.area()
	f.fake.Reset()
	f.on(bumped())
	f.changedNothing()
	eq(t, 0, len(f.fake.CallsOf("run")), "nor is anything routed")
}

func TestAResetIsNotDoneByAGuest(t *testing.T) {
	f, _ := guestOf(t)
	cfg := on()
	f.converge(&cfg, &protocol.NodeMirrorResets{Git: 1})
	f.changedNothing()
	waits := f.check(&cfg).Data["resetWaits"].(map[string]any)["git"].(map[string]any)
	truth(t, strings.Contains(stringOf(waits["waits"]), "the agent of nodes-control runs the node mirror"), waits)
}

func TestADecommissionLeavesTheAgentsMirror(t *testing.T) {
	f, _ := guestOf(t)
	for _, a := range []*nodemirror.Area{f.a, f.area()} { // the second has not looked yet
		eq(t, []runner.TeardownItem{
			{Kind: runner.TeardownContainer, Name: writerBase}, {Kind: runner.TeardownContainer, Name: proberBase},
			{Kind: runner.TeardownVolume, Name: oldVol}, {Kind: runner.TeardownVolume, Name: guestVol},
		}, a.Teardown())
	}
}

// nodes-80: the workspaces' files are the agent's when it says so, and the runner's own leases go to the mirror all the same.
func TestAnAgentThatWritesTheRoutingIsTheOnlyOne(t *testing.T) {
	f, n := guestOf(t)
	eq(t, routing, written(t, f.a.Written()), "an agent from before does not write it")
	writes := func() int { return len(f.fake.CallsOf("run")) }

	f.fake.Reset()
	n.has(agentOf{claims: strings.TrimSpace(taken) + "|agent\n", mirror: "a1|running|healthy"})
	f.on(on())
	for _, mirror := range []string{"a1|running|unhealthy", "a2|running|healthy"} {
		n.has(agentOf{claims: strings.TrimSpace(taken) + "|agent\n", mirror: mirror})
		f.on(on())
	}
	eq(t, 0, writes(), f.fake.Calls())
	truth(t, f.a.LeaseGit() != "")
	eq(t, "", f.a.ReleaseWaits())
	eq(t, "mirror", f.check(nil).Data["routing"])

	// also not a process that has written nothing yet
	f.a = f.area()
	f.on(on())
	eq(t, 0, writes(), f.fake.Calls())

	n.mu.Lock()
	n.stamp = ""
	n.mu.Unlock()
	n.has(agentOf{})
	f.on(on())
	eq(t, routing, written(t, f.a.Written()), "its own again")
	truth(t, writes() > 0)
}
