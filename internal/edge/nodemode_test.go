package edge

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/qits-system-golib/protocol"

	"qits.wohlben.eu/qits-system-runner-godaemon/internal/runner"
)

func TestUseOffAsksTheProgramOfTheMachineAndNothingElse(t *testing.T) {
	const program = "#!/bin/sh\necho \"$*\" >> \"$QITS_HOST_ROOT/program.log\"\necho \"The agent runs again.\"\n"
	for name, state := range map[string]string{"it runs": "", "a person stopped it": "stopped"} {
		t.Run(name, func(t *testing.T) {
			m := joinedAgent(t, program)
			if state != "" {
				write(t, filepath.Join(m.dir, "host", state), "")
			}
			r := m.run(t, "use-off")
			eq(t, scriptRun{0, "The agent runs again."}, r)
			eq(t, "use off\n", readFile(t, filepath.Join(m.dir, "host/program.log")))
			eq(t, "", m.log(t), "systemd is not asked by the helper")
		})
	}
	m := joinedAgent(t, "#!/bin/sh\necho no such command\nexit 2\n")
	eq(t, scriptRun{14, "no such command"}, m.run(t, "use-off"))
	if err := os.Remove(m.unit); err != nil {
		t.Fatal(err)
	}
	eq(t, scriptRun{10, "absent"}, m.run(t, "use-off"))
}

func TestTheRunnerAnswersTheModes(t *testing.T) {
	const helper = "docker run --rm"
	minutes := func(n int) *int { return &n }
	for name, c := range map[string]struct {
		op      protocol.DockerOp
		minutes *int
		ran     runner.DockerResult
		status  protocol.DockerStatus
		says    string
	}{
		"tunnel pause is retired": {protocol.DockerTunnelPause, minutes(5), ok("1798392600\n"), protocol.StatusRefused, "qits-node-tunnel is no longer managed"},
		"use off":                 {protocol.DockerUseOff, nil, ok("Shared networks: 1.\nThe agent runs again.\n"), protocol.StatusOK, `{"said":"Shared networks: 1. The agent runs again."}`},
		"use off in a swap":       {protocol.DockerUseOff, nil, failed(125, "The container name is already in use by container c1."), protocol.StatusRefused, "being changed right now"},
		"use off, no agent":       {protocol.DockerUseOff, nil, failed(10, "absent"), protocol.StatusRefused, "nodes-agent is not installed on this machine"},
		"use off does not work":   {protocol.DockerUseOff, nil, failed(14, "the agent stays off"), protocol.StatusFailed, "the agent stays off"},
		"nothing that it can do":  {protocol.DockerStop, nil, ok(""), protocol.StatusRefused, "no mode STOP"},
	} {
		t.Run(name, func(t *testing.T) {
			f := newAreaFixture(t)
			f.fake.prefix(helper, c.ran)
			r := f.area.NodeMode(bg, protocol.Docker{RequestID: "r", Op: c.op, Minutes: c.minutes})
			said := r.Body
			if r.Stderr != nil {
				said = *r.Stderr
			}
			eq(t, c.status, r.Status, said)
			check(t, strings.Contains(said, c.says), said)
			if c.op == protocol.DockerTunnelPause || c.op == protocol.DockerStop {
				eq(t, 0, len(f.fake.callsWith(helper)), "the machine is not asked")
			}
		})
	}
}

func TestTheHelperOfUseOffGetsTheModeAndNothingElse(t *testing.T) {
	f := newAreaFixture(t)
	f.area.NodeMode(bg, protocol.Docker{RequestID: "r", Op: protocol.DockerUseOff})
	runs := f.fake.callsWith("docker run")
	eq(t, 1, len(runs))
	eq(t, []string{AgentScript, "sh", "use-off"}, runs[0][len(runs[0])-3:])
	check(t, strings.Contains(strings.Join(runs[0], " "), AgentPurpose), "the name of the agent's helper: never beside an update by another runner")
}

// modeHost is a machine that a mode asks.
type modeHost struct {
	AgentHost
	during func(ctx context.Context) runner.DockerResult
	asked  int
}

func (h *modeHost) UseOff(ctx context.Context) runner.DockerResult { h.asked++; return h.during(ctx) }

func TestUseOffIsNotBlockedDuringAnUpdate(t *testing.T) {
	f := newAreaFixture(t)
	h := &modeHost{during: func(context.Context) runner.DockerResult { return ok("The agent runs again.") }}
	f.area.agents = h
	check(t, f.area.turn.agentBegins(time.Now()))
	answered := make(chan protocol.DockerResult, 1)
	go func() { answered <- f.area.NodeMode(bg, protocol.Docker{RequestID: "r", Op: protocol.DockerUseOff}) }()
	select {
	case r := <-answered:
		eq(t, protocol.StatusOK, r.Status)
	case <-time.After(5 * time.Second):
		t.Fatal("USE_OFF waited for the update")
	}
	eq(t, 1, h.asked)
	f.area.turn.agentEnds()
}

// The agent starts again in the middle of the watch of a new one: by hand, and not by systemd.
func TestUseOffDuringTheProofPutsNothingBack(t *testing.T) {
	n := newAgentNode(t)
	n.look = func(n *agentNode) bool {
		if n.looked == 3 {
			n.started()
		}
		return n.looked != 2 // the helper's name is taken meanwhile
	}
	n.round()
	n.round()
	eq(t, []string{"install"}, n.did)
	eq(t, buildB, n.on.Build)
}

// A runner that has started in a pause knows nothing of it: the machine does.
func TestAnInstallationOfTheAgentInAPauseIsNoTry(t *testing.T) {
	m := joinedAgent(t, "#!/bin/sh\n")
	write(t, filepath.Join(m.dir, "host/paused"), "")
	eq(t, scriptRun{agentPaused, "the tunnel is paused"}, m.run(t, "install", "ab", "cd"))

	n := newAgentNode(t)
	n.result = failed(agentPaused, "the tunnel is paused")
	for range agentTries + 1 {
		n.round()
	}
	check(t, n.agent.load() == agentState{}, n.agent.load())
	eq(t, agentTries+1, len(n.did))
	n.result = ok("")
	n.round()
	eq(t, buildB, n.on.Build, "after the pause")
}

func TestUseOffGoesOnWhenItsRequestIsCutOff(t *testing.T) {
	f := newAreaFixture(t)
	gone, cut := context.WithCancel(bg)
	cut()
	f.area.agents = &modeHost{during: func(ctx context.Context) runner.DockerResult {
		check(t, ctx.Err() == nil, "the connection ending must not cancel USE_OFF")
		return ok("The agent runs again.")
	}}
	eq(t, protocol.StatusOK, f.area.NodeMode(gone, protocol.Docker{RequestID: "r", Op: protocol.DockerUseOff}).Status)
}
