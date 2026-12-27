package edge

import (
	"context"
	"encoding/json"
	"strconv"
	"strings"
	"time"

	"qits.wohlben.eu/qits-system-golib/protocol"

	"qits.wohlben.eu/qits-system-runner-godaemon/internal/runner"
)

// What an admin may ask of the machine itself (nodes-15): two fixed modes of the helpers, of which one takes minutes and
// nothing else. Who asked and why is in the target's audit at qits-system, which asks for the runner.

// modeRefused is the exit of a pause that is refused. 10 is that there is nothing of the kind on the machine, anything else a failure.
const modeRefused = 14

// pauseWithin is how long after its request a pause may begin. qits-system waits longer for the answer, so that nothing goes after
// it has told the caller that no answer came.
const pauseWithin = time.Minute

const busy = "the machine is being changed right now, for example by an update; try again"

// NodeMode answers a TUNNEL_PAUSE or USE_OFF. The body of an OK is {"backAt": …} or {"said": …}.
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
		if r.Minutes == nil || *r.Minutes < 1 || *r.Minutes > protocol.MaxPauseMinutes {
			return answer(protocol.StatusRefused, nil, "a pause is 1 to "+strconv.Itoa(protocol.MaxPauseMinutes)+" minutes")
		}
		asked := a.env.Clock()
		latest := asked.Add(pauseWithin)
		ran, turn := a.turn.now(func() runner.DockerResult {
			ran := a.host.PauseTunnel(ctx, *r.Minutes, latest)
			// nodes-agent stays as it is until the tunnel is back: also when nobody knows whether it goes.
			if ran.OK() || ran.TimedOut {
				a.turn.last = latest.Add(time.Duration(*r.Minutes) * time.Minute)
			}
			return ran
		})
		if !turn {
			return answer(protocol.StatusRefused, nil, busy)
		}
		if !ran.OK() {
			return answer(modeStatus(ran, modeRefused), nil, modeWhy(ran, "qits-node-tunnel is not installed on this machine"))
		}
		end, err := strconv.ParseInt(lastLine(ran.Stdout), 10, 64)
		if err != nil {
			return answer(protocol.StatusFailed, nil, "the helper did not say when the pause ends")
		}
		backAt := time.Unix(end, 0).UTC().Format(time.RFC3339)
		a.log.Info("system-runner pauses qits-node-tunnel for "+strconv.Itoa(*r.Minutes)+" minutes, as an admin asked", "request", r.RequestID, "backAt", backAt)
		return answer(protocol.StatusOK, map[string]string{"backAt": backAt}, "")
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
