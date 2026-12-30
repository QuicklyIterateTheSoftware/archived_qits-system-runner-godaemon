package edge

import (
	"context"
	"encoding/json"
	"strings"

	"qits.wohlben.eu/qits-system-golib/protocol"

	"qits.wohlben.eu/qits-system-runner-godaemon/internal/runner"
)

// What an admin may ask of the machine itself (nodes-15): fixed modes of the helper.
// Who asked and why is in the target's audit at qits-system, which asks for the runner.

const busy = "the machine is being changed right now, for example by an update; try again"

// NodeMode answers USE_OFF (and refuses TUNNEL_PAUSE, as qits-node-tunnel is no longer managed).
// The body of an OK is {"said": …}.
func (a *Area) NodeMode(ctx context.Context, r protocol.Docker) protocol.DockerResult {
	answer := func(status protocol.DockerStatus, body any, why string) protocol.DockerResult {
		result := protocol.DockerResult{RequestID: r.RequestID, Status: status}
		if status == protocol.StatusOK {
			raw, _ := json.Marshal(body)
			result.Body = string(raw)
			return result
		}
		a.log.Warn("system-runner did not do " + string(r.Op) + " on its machine: " + why)
		result.Stderr = &why
		return result
	}
	// Once begun it goes on: the caller may be cut off by the very thing that it asks for.
	ctx = context.WithoutCancel(ctx)
	switch r.Op {
	case protocol.DockerTunnelPause:
		return answer(protocol.StatusRefused, nil, "qits-node-tunnel is no longer managed by this runner")
	case protocol.DockerUseOff:
		// The emergency way, so it does not need the turn: an update is watched for minutes. While the helper itself installs, restores or
		// mends, Docker refuses a second one of its name. To the watch, the agent's new start is one by hand (restartedSince).
		ran := a.agents.UseOff(ctx)
		if !ran.OK() {
			return answer(modeStatus(ran, 0), nil, modeWhy(ran, "nodes-agent is not installed on this machine"))
		}
		a.log.Info("system-runner took the routes of the shared networks away, as an admin asked", "request", r.RequestID)
		return answer(protocol.StatusOK, map[string]string{"said": clip(ran.Stdout)}, "")
	}
	return answer(protocol.StatusRefused, nil, "no mode "+string(r.Op))
}

// modeStatus is REFUSED when nothing was tried.
func modeStatus(ran runner.DockerResult, refused int) protocol.DockerStatus {
	if !ran.TimedOut && (ran.ExitCode == agentMoved || refused != 0 && ran.ExitCode == refused || strings.Contains(ran.Detail(), "is already in use")) {
		return protocol.StatusRefused
	}
	return protocol.StatusFailed
}

func modeWhy(ran runner.DockerResult, absent string) string {
	switch {
	case ran.TimedOut:
		return "the machine did not answer in time; it may still do it"
	case ran.ExitCode == agentMoved:
		return absent
	case strings.Contains(ran.Detail(), "is already in use"):
		return busy
	}
	if said := lastLine(ran.Stdout); said != "" {
		return clip(said)
	}
	return clip(ran.Detail())
}
