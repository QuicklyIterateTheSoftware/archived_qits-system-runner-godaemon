package edge

import (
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
  stop) for u; do echo inactive > "$U/$u"; done ;;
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
	r := m.run("tunnel-pause", "15")
	eq(t, 0, r.exit, r.out)
	end, err := strconv.ParseInt(r.out, 10, 64)
	check(t, err == nil && end >= before+900 && end <= time.Now().Unix()+900, r.out)
	eq(t, "active", m.tunnel(), "the answer still has to get through")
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
			r := m.run("tunnel-pause", "15")
			check(t, r.exit == 14 || r.exit == 15, r.exit, r.out)
			check(t, !exists(filepath.Join(m.dir, "host/later")), "nothing stops it later either")
			if name == "the stop cannot be set" {
				eq(t, "inactive", strings.TrimSpace(readFile(t, filepath.Join(m.dir, "host/units/qits-node-tunnel-back.timer"))), "the next try is not refused")
			}
		})
	}
	m := pausable(t)
	eq(t, 0, m.run("tunnel-pause", "15").exit)
	m.set("units/qits-node-tunnel-back.timer", "inactive")
	m.later()
	eq(t, "active", m.tunnel(), "the timer went in between, as after a sleep of the machine")
}

func TestAPauseIsOneToFifteenMinutes(t *testing.T) {
	for _, minutes := range []string{"", "0", "16", "99", "-1", "1h", "5 ", "1;reboot", "015"} {
		m := pausable(t)
		r := m.run("tunnel-pause", minutes)
		eq(t, 14, r.exit, minutes, r.out)
		check(t, !exists(filepath.Join(m.dir, "host/log")), "systemd is not asked")
	}
	eq(t, 0, pausable(t).run("tunnel-pause", "1").exit)
}

func TestNothingEndsAPauseEarly(t *testing.T) {
	m := pausable(t)
	eq(t, 0, m.run("tunnel-pause", "15").exit)
	m.later()
	for _, args := range [][]string{{"install", "ab"}, {"tunnel-install", "ab"}, {"tunnel-restore"}} {
		r := m.run(args...)
		eq(t, Paused, r.exit, r.out)
		eq(t, "inactive", m.tunnel())
	}
	eq(t, 14, m.run("tunnel-pause", "15").exit, "nor makes it longer")
	eq(t, 0, m.run("digest").exit, "a read is as before")
}

func TestATargetThatIsDeletedInAPauseStaysWithoutItsTunnel(t *testing.T) {
	m := pausable(t)
	eq(t, 0, m.run("tunnel-pause", "15").exit)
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
	eq(t, []string{TunnelScript, "sh", "tunnel-pause", "5"}, runs[0][len(runs[0])-4:])
	eq(t, []string{AgentScript, "sh", "use-off"}, runs[1][len(runs[1])-3:])
	check(t, strings.Contains(strings.Join(runs[1], " "), "nodes-use-off"), "an update of the agent does not keep it waiting")
}
