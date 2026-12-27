package edge

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/qits-system-golib/protocol"

	"qits.wohlben.eu/qits-system-runner-godaemon/internal/runner"
)

// pauseSystemctl is a systemd whose units are files with their state below host/units. What systemd-run starts at once is run
// when a test says so: host/later.
const pauseSystemctl = `#!/bin/sh
U=$QITS_HOST_ROOT/units
mkdir -p "$U"
echo "systemctl $*" >> "$QITS_HOST_ROOT/log"
verb=$1; shift
[ "$1" = --quiet ] && { quiet=1; shift; }
case "$verb" in
  is-active) s=$(cat "$U/$1" 2>/dev/null || echo inactive); [ -n "${quiet:-}" ] || echo "$s"; [ "$s" = active ] ;;
  is-enabled) cat "$U/$1.enabled" 2>/dev/null || echo disabled ;;
  stop) for u; do echo inactive > "$U/$u"; done
    [ ! -e "$QITS_HOST_ROOT/on-stop-timer" ] || { cat "$QITS_HOST_ROOT/on-stop-timer" > "$U/qits-node-tunnel-back.timer"; cat "$QITS_HOST_ROOT/on-stop-service" > "$U/qits-node-tunnel-back.service"; } ;;
  start|restart) echo active > "$U/$1" ;;
  disable) echo inactive > "$U/$2" ;;
  show) echo 42 ;;
esac
`

const pauseSystemdRun = `#!/bin/sh
echo "systemd-run $*" >> "$QITS_HOST_ROOT/log"
for a; do
  case "$a" in
    --unit=*) unit=${a#--unit=} ;;
    --on-active=*) timer=1 ;;
    --*) ;;
    *) break ;;
  esac
  shift
done
[ ! -e "$QITS_HOST_ROOT/no-$unit" ] || exit 1
if [ -n "${timer:-}" ]; then [ -e "$QITS_HOST_ROOT/lost" ] || echo active > "$QITS_HOST_ROOT/units/$unit.timer"; else shift 2; echo "$*" > "$QITS_HOST_ROOT/later"; fi
`

type pauseMachine struct {
	t   *testing.T
	dir string
}

func pausable(t *testing.T) pauseMachine {
	m := pauseMachine{t, t.TempDir()}
	joinedBinaryHost(t, m.dir)
	for _, d := range []string{"bin", "host/units"} {
		if err := os.MkdirAll(filepath.Join(m.dir, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	stub(t, filepath.Join(m.dir, "bin/systemd-run"), pauseSystemdRun)
	m.set("units/qits-node-tunnel", "active")
	m.set("units/qits-node-tunnel.enabled", "enabled")
	return m
}

func (m pauseMachine) set(path, content string) {
	write(m.t, filepath.Join(m.dir, "host", path), content+"\n")
}
func (m pauseMachine) run(args ...string) scriptRun {
	m.t.Helper()
	return runHostScript(m.t, m.dir, pauseSystemctl, TunnelScript, args...)
}
func (m pauseMachine) pause(minutes string) scriptRun {
	m.t.Helper()
	return m.run("tunnel-pause", minutes, strconv.FormatInt(time.Now().Unix()+60, 10))
}
func (m pauseMachine) tunnel() string {
	return strings.TrimSpace(readFile(m.t, filepath.Join(m.dir, "host/units/qits-node-tunnel")))
}

// later runs what was started to happen after the answer.
func (m pauseMachine) later() {
	m.t.Helper()
	script := readFile(m.t, filepath.Join(m.dir, "host/later"))
	runHostScript(m.t, m.dir, pauseSystemctl, script)
}
func (m pauseMachine) log() string { return readFile(m.t, filepath.Join(m.dir, "host/log")) }

func TestAPauseSetsTheWayBackBeforeItStopsTheTunnel(t *testing.T) {
	m := pausable(t)
	before := time.Now().Unix()
	r := m.pause("15")
	eq(t, 0, r.exit, r.out)
	end, err := strconv.ParseInt(r.out, 10, 64)
	check(t, err == nil && end >= before+900 && end <= time.Now().Unix()+900, r.out)
	eq(t, "active", m.tunnel(), "the answer still has to get through")
	check(t, strings.HasPrefix(readFile(t, filepath.Join(m.dir, "host/later")), "sleep 5; "), "the answer needs the tunnel for a moment")
	log := m.log()
	back := strings.Index(log, "--unit=qits-node-tunnel-back")
	stop := strings.Index(log, "--unit=qits-node-tunnel-pause")
	check(t, back >= 0 && stop > back, log)
	check(t, strings.Contains(log, fmt.Sprintf("--on-active=15m --on-calendar=@%d --timer-property=AccuracySec=1s systemctl start qits-node-tunnel", end)), log)
	m.later()
	eq(t, "inactive", m.tunnel())
}

func TestTheTunnelIsNotStoppedWithoutAWayBack(t *testing.T) {
	for name, c := range map[string]struct{ path, content string }{
		"systemd makes no timer":   {"no-qits-node-tunnel-back", ""},
		"the timer is not there":   {"lost", ""},
		"the stop cannot be set":   {"no-qits-node-tunnel-pause", ""},
		"a restart would not help": {"units/qits-node-tunnel.enabled", "disabled"},
		"a person has stopped it":  {"units/qits-node-tunnel", "inactive"},
		"a pause is there already": {"units/qits-node-tunnel-back.timer", "active"},
	} {
		t.Run(name, func(t *testing.T) {
			m := pausable(t)
			m.set(c.path, c.content)
			r := m.pause("15")
			check(t, r.exit == 14 || r.exit == 15, r.exit, r.out)
			check(t, !exists(filepath.Join(m.dir, "host/later")), "nothing stops it later either")
			if name == "the stop cannot be set" {
				eq(t, "inactive", strings.TrimSpace(readFile(t, filepath.Join(m.dir, "host/units/qits-node-tunnel-back.timer"))), "the next try is not refused")
			}
		})
	}
	m := pausable(t)
	eq(t, 0, m.pause("15").exit)
	m.set("units/qits-node-tunnel-back.timer", "inactive")
	m.later()
	eq(t, "active", m.tunnel(), "the timer went in between, as after a sleep of the machine")
}

// The machine sleeps after the last look at the timer, and the timer goes off before the stop: its start did nothing, as the tunnel still ran.
func TestAStopThatComesAfterTheTimerIsUndone(t *testing.T) {
	for name, after := range map[string][2]string{"the timer is gone": {"inactive", "inactive"}, "its start still runs": {"active", "active"}} {
		t.Run(name, func(t *testing.T) {
			m := pausable(t)
			eq(t, 0, m.pause("15").exit)
			m.set("on-stop-timer", after[0])
			m.set("on-stop-service", after[1])
			m.later()
			eq(t, "active", m.tunnel())
			check(t, strings.Contains(m.log(), "systemctl stop qits-node-tunnel\n"), m.log())
		})
	}
}

func TestAPauseThatComesTooLateIsNone(t *testing.T) {
	m := pausable(t)
	r := m.run("tunnel-pause", "15", strconv.FormatInt(time.Now().Unix()-1, 10))
	eq(t, 14, r.exit, r.out)
	check(t, !exists(filepath.Join(m.dir, "host/log")), "systemd is not asked")
}

func TestAPauseIsOneToFifteenMinutes(t *testing.T) {
	for _, minutes := range []string{"", "0", "16", "99", "-1", "1h", "5 ", "1;reboot", "015"} {
		m := pausable(t)
		r := m.pause(minutes)
		eq(t, 14, r.exit, minutes, r.out)
		check(t, !exists(filepath.Join(m.dir, "host/log")), "systemd is not asked")
	}
	eq(t, 0, pausable(t).pause("1").exit)
}

func TestNothingEndsAPauseEarly(t *testing.T) {
	m := pausable(t)
	eq(t, 0, m.pause("15").exit)
	m.later()
	for _, args := range [][]string{{"install", "ab"}, {"tunnel-install", "ab"}, {"tunnel-restore"}} {
		r := m.run(args...)
		eq(t, Paused, r.exit, r.out)
		eq(t, "inactive", m.tunnel())
	}
	eq(t, 14, m.pause("15").exit, "nor makes it longer")
	eq(t, 0, m.run("digest").exit, "a read is as before")
}

func TestATargetThatIsDeletedInAPauseStaysWithoutItsTunnel(t *testing.T) {
	m := pausable(t)
	eq(t, 0, m.pause("15").exit)
	eq(t, 0, m.run("leave").exit)
	eq(t, "inactive", strings.TrimSpace(readFile(t, filepath.Join(m.dir, "host/units/qits-node-tunnel-back.timer"))))
	eq(t, "inactive", m.tunnel())
}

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
		"a pause":                {protocol.DockerTunnelPause, minutes(5), ok("1798392600\n"), protocol.StatusOK, `{"backAt":"2026-12-27T17:30:00Z"}`},
		"one is there already":   {protocol.DockerTunnelPause, minutes(5), failed(14, "a pause runs already"), protocol.StatusRefused, "a pause runs already"},
		"no way back":            {protocol.DockerTunnelPause, minutes(5), failed(15, "the way back could not be set"), protocol.StatusFailed, "the way back could not be set"},
		"no tunnel":              {protocol.DockerTunnelPause, minutes(5), failed(10, "absent"), protocol.StatusRefused, "qits-node-tunnel is not installed on this machine"},
		"an update runs":         {protocol.DockerTunnelPause, minutes(5), failed(125, "The container name is already in use by container c1."), protocol.StatusRefused, "being changed right now"},
		"docker is silent":       {protocol.DockerTunnelPause, minutes(5), timedOut(), protocol.StatusFailed, "did not answer in time"},
		"without minutes":        {protocol.DockerTunnelPause, nil, ok("1\n"), protocol.StatusRefused, "1 to 15 minutes"},
		"too long":               {protocol.DockerTunnelPause, minutes(16), ok("1\n"), protocol.StatusRefused, "1 to 15 minutes"},
		"use off":                {protocol.DockerUseOff, nil, ok("Shared networks: 1.\nThe agent runs again.\n"), protocol.StatusOK, `{"said":"Shared networks: 1. The agent runs again."}`},
		"use off in a swap":      {protocol.DockerUseOff, nil, failed(125, "The container name is already in use by container c1."), protocol.StatusRefused, "being changed right now"},
		"use off, no agent":      {protocol.DockerUseOff, nil, failed(10, "absent"), protocol.StatusRefused, "nodes-agent is not installed on this machine"},
		"use off does not work":  {protocol.DockerUseOff, nil, failed(14, "the agent stays off"), protocol.StatusFailed, "the agent stays off"},
		"nothing that it can do": {protocol.DockerStop, nil, ok(""), protocol.StatusRefused, "no mode STOP"},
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
			if c.says == "1 to 15 minutes" || c.op == protocol.DockerStop {
				eq(t, 0, len(f.fake.callsWith(helper)), "the machine is not asked")
			}
		})
	}
}

func TestTheHelperOfAModeGetsTheModeAndTheMinutesAndNothingElse(t *testing.T) {
	f := newAreaFixture(t)
	five := 5
	f.area.NodeMode(bg, protocol.Docker{RequestID: "r", Op: protocol.DockerTunnelPause, Minutes: &five})
	f.area.NodeMode(bg, protocol.Docker{RequestID: "r", Op: protocol.DockerUseOff})
	runs := f.fake.callsWith("docker run")
	eq(t, 2, len(runs))
	eq(t, []string{TunnelScript, "sh", "tunnel-pause", "5"}, runs[0][len(runs[0])-5:len(runs[0])-1])
	latest, err := strconv.ParseInt(runs[0][len(runs[0])-1], 10, 64)
	check(t, err == nil && latest > time.Now().Unix()+50 && latest <= time.Now().Unix()+60, latest)
	eq(t, []string{AgentScript, "sh", "use-off"}, runs[1][len(runs[1])-3:])
	check(t, strings.Contains(strings.Join(runs[1], " "), AgentPurpose), "the name of the agent's helper: never beside an update by another runner")
}

// modeHost is a machine that a mode asks.
type modeHost struct {
	nodeHost
	AgentHost
	during func(ctx context.Context) runner.DockerResult
	asked  int
}

func (h *modeHost) PauseTunnel(ctx context.Context, _ int, _ time.Time) runner.DockerResult {
	h.asked++
	return h.during(ctx)
}
func (h *modeHost) UseOff(ctx context.Context) runner.DockerResult { h.asked++; return h.during(ctx) }

func modes(f *areaFixture, during func(ctx context.Context) runner.DockerResult) (*modeHost, map[protocol.DockerOp]func(ctx context.Context) protocol.DockerResult) {
	h := &modeHost{during: during}
	f.area.host, f.area.agents = h, h
	five := 5
	ask := func(op protocol.DockerOp, minutes *int) func(ctx context.Context) protocol.DockerResult {
		return func(ctx context.Context) protocol.DockerResult {
			return f.area.NodeMode(ctx, protocol.Docker{RequestID: "r", Op: op, Minutes: minutes})
		}
	}
	return h, map[protocol.DockerOp]func(ctx context.Context) protocol.DockerResult{
		protocol.DockerTunnelPause: ask(protocol.DockerTunnelPause, &five), protocol.DockerUseOff: ask(protocol.DockerUseOff, nil),
	}
}

func TestAPauseIsRefusedDuringAnUpdateAndUseOffIsNot(t *testing.T) {
	f := newAreaFixture(t)
	h, ask := modes(f, func(context.Context) runner.DockerResult { return ok("1798392600") })
	check(t, f.area.turn.agentBegins(time.Now()))
	for op, mode := range ask {
		answered := make(chan protocol.DockerResult, 1)
		go func() { answered <- mode(bg) }()
		select {
		case r := <-answered:
			if op == protocol.DockerUseOff { // the emergency way
				eq(t, protocol.StatusOK, r.Status)
				continue
			}
			eq(t, protocol.StatusRefused, r.Status)
			check(t, strings.Contains(*r.Stderr, "try again"), *r.Stderr)
		case <-time.After(5 * time.Second):
			t.Fatal(op, "waits for the update, and would be done long after its caller has given up")
		}
	}
	eq(t, 1, h.asked, "for a pause the machine is not asked")
	f.area.turn.agentEnds()
	for _, mode := range ask {
		eq(t, protocol.StatusOK, mode(bg).Status)
	}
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

func TestNoUpdateBeginsDuringAPause(t *testing.T) {
	f := newAreaFixture(t)
	var began []bool
	_, ask := modes(f, func(context.Context) runner.DockerResult {
		began = append(began, f.area.turn.agentBegins(time.Now().Add(time.Hour)))
		return failed(14, "no")
	})
	ask[protocol.DockerTunnelPause](bg)
	eq(t, []bool{false}, began)
}

func TestTheAgentIsNotUpdatedUntilTheTunnelIsBack(t *testing.T) {
	for name, c := range map[string]struct {
		ran   runner.DockerResult
		waits bool
	}{
		"a pause": {ok("1798392600"), true}, "nobody knows": {timedOut(), true}, "it is refused": {failed(14, "a pause runs already"), false},
	} {
		t.Run(name, func(t *testing.T) {
			f := newAreaFixture(t)
			_, ask := modes(f, func(context.Context) runner.DockerResult { return c.ran })
			ask[protocol.DockerTunnelPause](bg)
			// The tunnel's own round tries in the pause, and changes nothing.
			(tunnelTurn{nodeHost: &turnHost{}, turn: f.area.turn, now: func() time.Time { return time.Now().Add(-time.Hour) }}).Install(bg, "")
			back := time.Now().Add(5 * time.Minute) // later than AgentEvery after its start
			begins := f.area.turn.agentBegins(back.Add(time.Second))
			eq(t, !c.waits, begins)
			if begins {
				f.area.turn.agentEnds()
			}
			check(t, f.area.turn.agentBegins(back.Add(time.Minute+AgentEvery+time.Second)), "but after it")
			f.area.turn.agentEnds()
		})
	}
}

// A runner that has started in the pause knows nothing of it: the machine does.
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

func TestAModeGoesOnWhenItsRequestIsCutOff(t *testing.T) {
	f := newAreaFixture(t)
	gone, cut := context.WithCancel(bg)
	cut()
	_, ask := modes(f, func(ctx context.Context) runner.DockerResult {
		check(t, ctx.Err() == nil, "the connection that the pause takes away ends it")
		return ok("1798392600")
	})
	for _, mode := range ask {
		eq(t, protocol.StatusOK, mode(gone).Status)
	}
}

func TestAnUpdateOfThePausedTunnelIsTriedAgain(t *testing.T) {
	f := newUpdateFixture(t, buildA, true, Paused, served([]byte("new")))
	u := f.update()
	log, buf := newLog()
	u.log = log
	check(t, u.Check(bg))
	eq(t, buildA, u.hostDigest, "nothing was changed")
	check(t, u.Check(bg))
	eq(t, 2, len(f.installs), "it is not refused")
	check(t, !strings.Contains(buf.String(), "WARN") && !strings.Contains(buf.String(), "ERROR"), buf.String())
}

func TestANewTunnelFileInAPauseIsNoError(t *testing.T) {
	f := newFileFixture(t)
	f.installExit = Paused
	file := f.file(f.serving(routed))
	file.Round(bg)
	eq(t, "paused", file.State(), f.logged)
	check(t, strings.Contains(strings.Join(f.logged, " "), "after the pause") && !strings.Contains(strings.Join(f.logged, " "), "could not"), f.logged)
	f.installExit = 0
	file.Round(bg)
	eq(t, "applied", file.State(), f.logged)
}

// A file whose tunnel did not answer is looked at again after the pause, and not put back in it.
func TestATunnelFileIsNotPutBackInAPause(t *testing.T) {
	f := newFileFixture(t)
	f.silentAfterTheFirst(100)
	f.restoreExit = Paused
	file := f.file(f.serving(routed))
	file.Round(bg)
	eq(t, "paused", file.State(), f.logged)
	f.probes = nil // it answers again
	f.calls = nil
	file.Round(bg)
	check(t, !strings.Contains(strings.Join(f.calls, " "), "restore"), f.calls)
}
