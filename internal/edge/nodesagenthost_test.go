package edge

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// The stub's agent stays up unless its program has the word "crash" in it, and is stopped while host/stopped exists. Its
// service for containers is inactive while host/stopped-docker exists or its unit is absent, and stays up unless its unit
// has the word "crash" in it. The unit is the last argument.
const agentSystemctl = `#!/bin/sh
H=$QITS_HOST_ROOT
B=$H/usr/local/bin/nodes-agent
D=$H/etc/systemd/system/nodes-agent-docker.service
for u; do :; done
c=$B
[ "$u" = qits-node-tunnel-back.timer ] && { [ -f "$H/paused" ] && echo active || echo inactive; exit; }
[ "$u" = nodes-agent-docker ] && c=$D
case "$1" in
  is-active)
    if [ "$u" = nodes-agent-docker ]; then
      { [ -f "$H/stopped-docker" ] || [ ! -f "$D" ]; } && { echo inactive; exit 3; }
    else
      [ -f "$H/stopped" ] && { echo inactive; exit 3; }
    fi
    grep -q crash "$c" && { echo activating; exit 3; }
    echo active ;;
  show)
    [ -f "$H/show-fails" ] && { cat "$H/show-fails"; [ ! -s "$H/show-fails" ]; exit; }
    case "$*" in
      *NRestarts*) [ ! -f "$H/count-fails" ] || exit 1 ;;
    esac
    case "$*" in
      *NRestarts*) [ -f "$H/old-systemd" ] || cat "$H/restarts" 2>/dev/null || echo 0; exit 0 ;;
    esac
    if grep -q crash "$c"; then echo x >> "$H/pids"; wc -l < "$H/pids" | tr -d ' '; else cat "$H/pid" 2>/dev/null || echo 42; fi ;;
  *) echo "$*" >> "$H/systemctl.log" ;;
esac
`

const (
	buildA = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	buildB = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
)

// anAgent is a program that prints a unit, and one for containers, with a build unless that is "".
func anAgent(build, word string) string { return agentWith(build, word, word) }

// agentWith is anAgent whose unit for containers ends with docker, which printf reads; none when docker is "".
func agentWith(build, word, docker string) string {
	mark := ""
	if build != "" {
		mark = "\x00x" + "nodes-agent-build:" + build + "abc\x00\n"
	}
	units := ""
	if docker != "" {
		units = "[ \"$1\" = unit ] && [ \"${2:-}\" = docker ] && { printf '[Service]\\nExecStart=/usr/local/bin/nodes-agent docker\\n# of " + docker + "\\n'; exit 0; }\n"
	}
	return "#!/bin/sh\n" + units + "[ \"$1\" = unit ] && printf '[Service]\\nExecStart=/usr/local/bin/nodes-agent run\\n# of " + word + "\\n'\nexit 0\n" + mark
}

// dockerCrash is the word of a unit for containers that does not stay up; the program itself has no "crash" in it.
const dockerCrash = "cr\\141sh"

type agentMachine struct{ dir, program, unit, docker string }

func joinedAgent(t *testing.T, program string) agentMachine {
	dir := t.TempDir()
	m := agentMachine{dir, filepath.Join(dir, "host/usr/local/bin/nodes-agent"), filepath.Join(dir, "host/etc/systemd/system/nodes-agent.service"),
		filepath.Join(dir, "host/etc/systemd/system/nodes-agent-docker.service")}
	for _, d := range []string{filepath.Dir(m.program), filepath.Dir(m.unit), filepath.Join(dir, "state/nodes-agent")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	stub(t, m.program, program)
	write(t, m.unit, "[Service]\n# the old unit\n")
	t.Cleanup(func() { m.writable(t) }) // so that TempDir can remove it
	return m
}

func (m agentMachine) stageDirs() []string {
	return []string{filepath.Join(m.dir, "state"), filepath.Join(m.dir, "state/nodes-agent")}
}

func (m agentMachine) writable(t *testing.T) {
	for _, d := range m.stageDirs() {
		if err := os.Chmod(d, 0o755); err != nil {
			t.Error(err)
		}
	}
}

// stage is what lies under the state directory: path, size and time of each file.
func (m agentMachine) stage(t *testing.T) string {
	var found []string
	err := filepath.Walk(filepath.Join(m.dir, "state"), func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		found = append(found, fmt.Sprintf("%s %d %d", path, info.Size(), info.ModTime().UnixNano()))
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return strings.Join(found, "\n")
}

// run runs the helper's script with the state directory read-only, as production mounts it (/state:ro). Root is not
// stopped by the mode, so the script must not have changed anything under it either way.
func (m agentMachine) run(t *testing.T, args ...string) scriptRun {
	before := m.stage(t)
	if os.Geteuid() != 0 {
		for _, d := range m.stageDirs() {
			if err := os.Chmod(d, 0o555); err != nil {
				t.Fatal(err)
			}
		}
	}
	r := runHostScript(t, m.dir, agentSystemctl, AgentScript, args...)
	m.writable(t)
	eq(t, before, m.stage(t), "the helper writes nothing under its read-only state directory")
	return r
}

func (m agentMachine) install(t *testing.T, program string) scriptRun {
	write(t, filepath.Join(m.dir, "state", StagedAgent), program)
	r := m.run(t, "install", Sha256([]byte(program)), Sha256([]byte(readFile(t, m.program))))
	if r.exit == 0 || r.exit == agentDockerDown {
		run := startedRun(r.out)
		check(t, run != nil && run.PID == 42 && run.Restarts == 0 && run.Boot != "", "it says which run it started", r.out)
		_, r.out, _ = strings.Cut(r.out, "\n")
	}
	check(t, !exists(m.program+".swap"), "the update is settled")
	return r
}

func (m agentMachine) log(t *testing.T) string {
	b, _ := os.ReadFile(filepath.Join(m.dir, "host/systemctl.log"))
	return string(b)
}

func (m agentMachine) leftovers(t *testing.T) []string {
	found, _ := filepath.Glob(filepath.Join(m.dir, "host/*/*/*/*.new"))
	return found
}

func TestTheAgentScriptReads(t *testing.T) {
	dir := t.TempDir()
	eq(t, scriptRun{0, "absent"}, runHostScript(t, dir, agentSystemctl, AgentScript, "read"))
	marked := anAgent(buildA, "old")
	m := joinedAgent(t, marked)
	eq(t, scriptRun{0, Sha256([]byte(marked)) + " " + buildA}, m.run(t, "read"))
	bare := anAgent("", "older")
	stub(t, m.program, bare)
	eq(t, scriptRun{0, Sha256([]byte(bare)) + " -"}, m.run(t, "read"))
	write(t, filepath.Join(m.dir, "host/stopped"), "")
	eq(t, scriptRun{0, "stopped"}, m.run(t, "read"))
	eq(t, "", m.log(t), "a read changes nothing")
}

func TestTheAgentScriptInstalls(t *testing.T) {
	old, next := anAgent(buildA, "old"), anAgent(buildB, "new")
	m := joinedAgent(t, old)
	eq(t, scriptRun{0, "updated"}, m.install(t, next))
	eq(t, next, readFile(t, m.program))
	check(t, strings.Contains(readFile(t, m.unit), "# of new"), "the unit comes with the program")
	eq(t, old, readFile(t, m.program+".old"))
	eq(t, "daemon-reload\nreset-failed nodes-agent\nrestart nodes-agent\n"+
		"daemon-reload\nenable nodes-agent-docker\ndaemon-reload\nreset-failed nodes-agent-docker\nrestart nodes-agent-docker\n", m.log(t))
	eq(t, 0, len(m.leftovers(t)))

	eq(t, scriptRun{0, "restored"}, m.run(t, "restore", Sha256([]byte(next))))
	eq(t, old, readFile(t, m.program))
	eq(t, "[Service]\n# the old unit\n", readFile(t, m.unit))
	eq(t, 10, m.run(t, "restore", Sha256([]byte(next))).exit, "it is not the installed one any more")
}

func TestTheAgentScriptPutsTheOldOneBack(t *testing.T) {
	old := anAgent(buildA, "old")
	m := joinedAgent(t, old)
	eq(t, scriptRun{20, "rolled back"}, m.install(t, anAgent(buildB, "crash")))
	eq(t, old, readFile(t, m.program))
	eq(t, "[Service]\n# the old unit\n", readFile(t, m.unit))
	eq(t, 2, strings.Count(m.log(t), "restart nodes-agent\n"))
	eq(t, 0, len(m.leftovers(t)))

	m = joinedAgent(t, anAgent(buildA, "crash before"))
	eq(t, 21, m.install(t, anAgent(buildB, "crash")).exit)
}

func TestTheAgentScriptChangesNothingWhenItCannot(t *testing.T) {
	old := anAgent(buildA, "old")
	next := anAgent(buildB, "new")
	for name, c := range map[string]struct {
		exit int
		run  func(m agentMachine) scriptRun
	}{
		"another staged one": {11, func(m agentMachine) scriptRun {
			write(t, filepath.Join(m.dir, "state", StagedAgent), next+"x")
			return m.run(t, "install", Sha256([]byte(next)), Sha256([]byte(old)))
		}},
		"nothing staged":      {11, func(m agentMachine) scriptRun { return m.run(t, "install", Sha256([]byte(next)), Sha256([]byte(old))) }},
		"replaced meanwhile":  {10, func(m agentMachine) scriptRun { return m.run(t, "install", Sha256([]byte(next)), buildA) }},
		"it does not start":   {12, func(m agentMachine) scriptRun { return m.install(t, "#!/bin/sh\nexit 1\n") }},
		"it prints no unit":   {12, func(m agentMachine) scriptRun { return m.install(t, "#!/bin/sh\necho hello\n") }},
		"nothing to put back": {11, func(m agentMachine) scriptRun { return m.run(t, "restore", Sha256([]byte(old))) }},
		"somebody stopped it": {10, func(m agentMachine) scriptRun {
			write(t, filepath.Join(m.dir, "host/stopped"), "")
			return m.install(t, next)
		}},
		"a mode it has not got": {2, func(m agentMachine) scriptRun { return m.run(t, "join") }},
	} {
		t.Run(name, func(t *testing.T) {
			m := joinedAgent(t, old)
			r := c.run(m)
			eq(t, c.exit, r.exit, r.out)
			eq(t, old, readFile(t, m.program))
			eq(t, "", m.log(t))
			eq(t, 0, len(m.leftovers(t)))
		})
	}
	// Never on a machine without the agent.
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "state/nodes-agent"), 0o755); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(dir, "state", StagedAgent), next)
	eq(t, scriptRun{10, "absent"}, runHostScript(t, dir, agentSystemctl, AgentScript, "install", Sha256([]byte(next)), Sha256([]byte(old))))
	check(t, !exists(filepath.Join(dir, "host/usr")))
}

func TestTheAgentsHelper(t *testing.T) {
	fake := newScripted()
	log, _ := newLog()
	h := &dockerAgentHost{docker: fake.docker(time.Second), runnerID: "28272007-x", image: func(context.Context) string { return "img:1" }, log: log}
	sha := strings.Repeat("1", 64)
	fake.prefix("docker run", ok(sha+" "+buildA+"\n"))
	got, okay := h.ReadAgent(bg)
	check(t, okay)
	eq(t, InstalledAgent{SHA256: sha, Build: buildA}, got)
	argv := strings.Join(fake.recorded()[0], " ")
	for _, part := range []string{"--name qits-system-runner-nodes-agent-", "--privileged", "--pid=host", "--network none", ":ro"} {
		check(t, strings.Contains(strings.ReplaceAll(argv, "--network=none", "--network none"), part), part, argv)
	}
	for out, want := range map[string]InstalledAgent{"absent": {Why: "absent"}, "stopped": {Why: "stopped"}, sha + " -": {SHA256: sha, Build: sha}} {
		fake.prefix("docker run", ok(out))
		got, okay = h.ReadAgent(bg)
		eq(t, true, okay)
		eq(t, want, got)
	}
	fake.prefix("docker run", ok("no such thing"))
	_, okay = h.ReadAgent(bg)
	eq(t, false, okay)
	fake.prefix("docker run", ok(sha+" 7 1 b1"))
	look, err := h.LookAgent(bg)
	check(t, err == nil)
	eq(t, agentLook{SHA256: sha, Run: agentRun{PID: 7, Restarts: 1, Boot: "b1"}}, look)
	fake.prefix("docker run", failed(13, "systemd does not say how nodes-agent runs"))
	_, err = h.LookAgent(bg)
	check(t, err != nil && err.Error() == "exit 13, systemd does not say how nodes-agent runs", err)
	h.image = func(context.Context) string { return "" }
	check(t, !h.InstallAgent(bg, sha, sha).OK())
}

// An answer says that the old agent is back only when its program and its unit are.
func TestTheAgentScriptSaysWhenTheOldOneIsNotBack(t *testing.T) {
	old, next, crash := anAgent(buildA, "old"), anAgent(buildB, "new"), anAgent(buildB, "crash")
	const oldUnit = "[Service]\n# the old unit\n"
	for name, c := range map[string]struct {
		tool, pattern string
		restore       bool
		program       string // that is installed
		exit          int
		says          string
		left, unit    string // what is in place afterwards
		restarts      int
	}{
		"install, no space to stage":                {"cp", "*/state/*", false, next, 11, "could not stage", old, oldUnit, 0},
		"install, no space to keep the old program": {"cp", "*nodes-agent.old", false, next, 11, "could not keep the old program", old, oldUnit, 0},
		"install, no space to keep the old unit":    {"cp", "*service.old", false, next, 11, "could not keep the old program", old, oldUnit, 0},
		"install, the program is not swapped":       {"mv", "*nodes-agent.new*", false, next, 11, "could not swap", old, oldUnit, 0},
		"install, the unit is not swapped":          {"mv", "*service.new*", false, next, 11, "could not swap", old, oldUnit, 0},
		"install, the program does not come back":   {"mv", "*nodes-agent.old*", false, crash, 22, "still installed, with the old unit", crash, oldUnit, 2},
		"install, the unit does not come back":      {"mv", "*service.old*", false, crash, 22, "the old program could not be put back", crash, "# of crash", 1},
		"install, neither swapped nor back":         {"mv", "*service.new*|*nodes-agent.old*", false, next, 22, "the old program could not be put back", next, oldUnit, 0},
		"install, coming back needs no space":       {"cp", "*.old*.new", false, crash, 20, "rolled back", old, oldUnit, 2},
		"restore, it needs no space":                {"cp", "*", true, next, 0, "restored", old, oldUnit, 2},
		"restore, the program does not come back":   {"mv", "*", true, next, 22, "the old program could not be put back", next, "# of new", 1},
		"restore, only the unit comes back":         {"mv", "*nodes-agent.old*", true, next, 22, "still installed, with the old unit", next, oldUnit, 2},
		"restore, the unit does not come back":      {"mv", "*service*", true, next, 22, "the old program could not be put back", next, "# of new", 1},
	} {
		t.Run(name, func(t *testing.T) {
			m := joinedAgent(t, old)
			var r scriptRun
			if c.restore {
				eq(t, scriptRun{0, "updated"}, m.install(t, c.program))
				fails(t, m.dir, c.tool, c.pattern)
				r = m.run(t, "restore", Sha256([]byte(c.program)))
			} else {
				fails(t, m.dir, c.tool, c.pattern)
				r = m.install(t, c.program)
			}
			eq(t, c.exit, r.exit, r.out)
			check(t, strings.Contains(r.out, c.says), r.out)
			check(t, c.left == readFile(t, m.program), "the program in place is another one")
			check(t, strings.Contains(readFile(t, m.unit), c.unit), readFile(t, m.unit))
			eq(t, c.restarts, strings.Count(m.log(t), "restart nodes-agent\n"))
			eq(t, 0, len(m.leftovers(t)))
			if c.exit == agentNotStaged {
				kept, _ := filepath.Glob(filepath.Join(m.dir, "host/*/*/*/*.old"))
				eq(t, 0, len(kept), "a part of a copy is no old program")
			}
		})
	}
}

const handUnit = "[Service]\nExecStart=/usr/local/bin/nodes-agent docker\n# by hand\n"

func TestTheAgentScriptInstallsTheServiceForContainers(t *testing.T) {
	old, next := anAgent(buildA, "old"), anAgent(buildB, "new")
	m := joinedAgent(t, old)
	eq(t, scriptRun{0, "updated"}, m.install(t, next))
	eq(t, "[Service]\nExecStart=/usr/local/bin/nodes-agent docker\n# of new\n", readFile(t, m.docker))
	check(t, strings.Contains(m.log(t), "enable nodes-agent-docker\n"), m.log(t))
	eq(t, 1, strings.Count(m.log(t), "restart nodes-agent-docker\n"))
	check(t, exists(m.docker+".absent") && !exists(m.docker+".old"))
	eq(t, 0, len(m.leftovers(t)))

	// Put back with the program: gone again.
	eq(t, scriptRun{0, "restored"}, m.run(t, "restore", Sha256([]byte(next))))
	check(t, !exists(m.docker), "the unit for containers was missing before")
	check(t, strings.Contains(m.log(t), "disable --now nodes-agent-docker\n"), m.log(t))
}

func TestTheAgentScriptTakesOverAServiceForContainers(t *testing.T) {
	old, next := anAgent(buildA, "old"), anAgent(buildB, "new")
	m := joinedAgent(t, old)
	write(t, m.docker, handUnit) // a person installed it, and it runs
	eq(t, scriptRun{0, "updated"}, m.install(t, next))
	check(t, strings.Contains(readFile(t, m.docker), "# of new"), readFile(t, m.docker))
	eq(t, handUnit, readFile(t, m.docker+".old"))
	check(t, !exists(m.docker+".absent"))
	eq(t, 1, strings.Count(m.log(t), "restart nodes-agent-docker\n"))
	check(t, !strings.Contains(m.log(t), "enable"), m.log(t))

	eq(t, scriptRun{0, "restored"}, m.run(t, "restore", Sha256([]byte(next))))
	eq(t, handUnit, readFile(t, m.docker))
	eq(t, 2, strings.Count(m.log(t), "restart nodes-agent-docker\n"), "it runs, so it is restarted with its old unit")
	check(t, !strings.Contains(m.log(t), "disable"), m.log(t))
}

func TestTheAgentScriptDoesNotStartAStoppedServiceForContainers(t *testing.T) {
	m := joinedAgent(t, anAgent(buildA, "old"))
	write(t, m.docker, handUnit)
	write(t, filepath.Join(m.dir, "host/stopped-docker"), "")
	eq(t, scriptRun{0, "updated"}, m.install(t, anAgent(buildB, "new")))
	check(t, strings.Contains(readFile(t, m.docker), "# of new"), readFile(t, m.docker))
	check(t, !strings.Contains(m.log(t), "nodes-agent-docker"), m.log(t))
	eq(t, handUnit, readFile(t, m.docker+".old"))
}

func TestTheAgentScriptLeavesTheServiceForContainersOfAnAgentWithoutIt(t *testing.T) {
	next := agentWith(buildB, "new", "")
	m := joinedAgent(t, anAgent(buildA, "old"))
	eq(t, scriptRun{0, "updated"}, m.install(t, next))
	check(t, !exists(m.docker))
	eq(t, "daemon-reload\nreset-failed nodes-agent\nrestart nodes-agent\n", m.log(t))
	eq(t, 0, len(m.leftovers(t)))

	m = joinedAgent(t, anAgent(buildA, "old"))
	write(t, m.docker, handUnit)
	eq(t, scriptRun{0, "updated"}, m.install(t, next))
	eq(t, handUnit, readFile(t, m.docker))
	eq(t, scriptRun{0, "restored"}, m.run(t, "restore", Sha256([]byte(next))))
	eq(t, handUnit, readFile(t, m.docker), "nothing of it was kept, so nothing is put back")
	check(t, !strings.Contains(m.log(t), "nodes-agent-docker"), m.log(t))
}

func TestTheAgentScriptKeepsTheAgentWhenTheServiceForContainersDoesNotStayUp(t *testing.T) {
	old, next := anAgent(buildA, "old"), agentWith(buildB, "new", dockerCrash)
	m := joinedAgent(t, old)
	r := m.install(t, next)
	eq(t, scriptRun{agentDockerDown, "updated; the service for containers did not stay up and was taken off"}, r)
	eq(t, next, readFile(t, m.program), "no rollback of the agent")
	check(t, strings.Contains(readFile(t, m.unit), "# of new"))
	check(t, !exists(m.docker))
	check(t, strings.Contains(m.log(t), "disable --now nodes-agent-docker\n"), m.log(t))
	eq(t, 0, len(m.leftovers(t)))
	// It is back already: a restore of the agent leaves it.
	eq(t, scriptRun{0, "restored"}, m.run(t, "restore", Sha256([]byte(next))))
	eq(t, 1, strings.Count(m.log(t), "disable --now nodes-agent-docker\n"))

	m = joinedAgent(t, old)
	write(t, m.docker, handUnit)
	r = m.install(t, next)
	eq(t, scriptRun{agentDockerDown, "updated; the service for containers did not stay up and was put back"}, r)
	eq(t, next, readFile(t, m.program))
	check(t, strings.Contains(readFile(t, m.unit), "# of new"))
	eq(t, handUnit, readFile(t, m.docker))
	eq(t, 2, strings.Count(m.log(t), "restart nodes-agent-docker\n"), "restarted with the new unit, and again with the old one")
	check(t, !strings.Contains(m.log(t), "disable"), m.log(t))
}

func TestTheAgentScriptPutsTheServiceForContainersBackWhenItsUnitCannotBeWritten(t *testing.T) {
	next := anAgent(buildB, "new")
	m := joinedAgent(t, anAgent(buildA, "old"))
	fails(t, m.dir, "mv", "*docker.service.new*")
	r := m.install(t, next)
	eq(t, agentDockerDown, r.exit, r.out)
	eq(t, "updated; the service for containers could not be installed and was taken off", lastLine(r.out))
	eq(t, next, readFile(t, m.program))
	check(t, !exists(m.docker))
	eq(t, 0, len(m.leftovers(t)))

	m = joinedAgent(t, anAgent(buildA, "old"))
	write(t, m.docker, handUnit)
	fails(t, m.dir, "cp", "*docker.service.old")
	r = m.install(t, next)
	eq(t, agentDockerDown, r.exit, r.out)
	eq(t, handUnit, readFile(t, m.docker))
	check(t, !exists(m.docker+".old"), "a part of a copy is no old unit")
	eq(t, 0, len(m.leftovers(t)))

	// The old unit does not come back: the answer says so.
	m = joinedAgent(t, anAgent(buildA, "old"))
	write(t, m.docker, handUnit)
	fails(t, m.dir, "cp", "*docker.service.old*nodes-agent-docker.service")
	r = m.install(t, agentWith(buildB, "new", dockerCrash))
	eq(t, agentDockerDown, r.exit, r.out)
	eq(t, "updated; the service for containers did not stay up, and could not be put back", lastLine(r.out))
	eq(t, handUnit, readFile(t, m.docker+".old"), "kept for a restore")
}

func TestTheAgentsRollbackLeavesTheServiceForContainers(t *testing.T) {
	old := anAgent(buildA, "old")
	m := joinedAgent(t, old)
	write(t, m.docker, handUnit)
	write(t, m.docker+".old", "[Service]\n# of an earlier update\n") // not this one's
	eq(t, scriptRun{20, "rolled back"}, m.install(t, anAgent(buildB, "crash")))
	eq(t, old, readFile(t, m.program))
	eq(t, handUnit, readFile(t, m.docker))
	check(t, !strings.Contains(m.log(t), "nodes-agent-docker"), m.log(t))
}

func TestTheAgentScriptLooks(t *testing.T) {
	old := anAgent(buildA, "old")
	m := joinedAgent(t, old)
	look := func() agentLook {
		t.Helper()
		r := m.run(t, "look")
		eq(t, 0, r.exit)
		got, err := parseLook(r.out)
		check(t, err == nil, r.out)
		return got
	}
	got := look()
	eq(t, Sha256([]byte(old)), got.SHA256)
	eq(t, agentRun{PID: 42, Restarts: 0, Boot: got.Run.Boot}, got.Run)
	write(t, filepath.Join(m.dir, "host/restarts"), "3\n")
	eq(t, 3, look().Run.Restarts)
	write(t, filepath.Join(m.dir, "host/old-systemd"), "")
	eq(t, -1, look().Run.Restarts, "a systemd without the counter")
	write(t, filepath.Join(m.dir, "host/pid"), "0\n")
	eq(t, 0, look().Run.PID, "a real 0")

	// systemd that does not answer is no agent without a process.
	for _, c := range [][2]string{{"show-fails", ""}, {"show-fails", "Failed to connect to bus"}, {"count-fails", ""}} {
		file := filepath.Join(m.dir, "host", c[0])
		write(t, file, c[1])
		r := m.run(t, "look")
		eq(t, 13, r.exit, c)
		check(t, strings.Contains(r.out, "systemd does not say how nodes-agent runs"), r.out)
		if err := os.Remove(file); err != nil {
			t.Fatal(err)
		}
	}
	write(t, filepath.Join(m.dir, "host/stopped"), "")
	eq(t, agentLook{Why: "stopped"}, look())
	eq(t, "", m.log(t), "a look changes nothing")
	check(t, agentHelper.leftover(`running|["-c","x","sh","look"]`), "one that hangs may be removed")
	check(t, !agentHelper.leftover(`running|["-c","x","sh","mend"]`))
	for _, bad := range []string{"", "x", got.SHA256 + " 1 2", got.SHA256 + " a 2 b", got.SHA256 + " 1 b b"} {
		_, err := parseLook(bad)
		check(t, err != nil, bad)
	}
}

// The helper is killed at each rename of an update and of the way back. What it leaves is never the old program with the new
// unit, and mend makes the old pair of it, also when that is killed again.
func TestAnUpdateThatIsCutOffLeavesAPairThatFits(t *testing.T) {
	const oldUnit = "[Service]\n# the old unit\n"
	old, next, crash := anAgent(buildA, "old"), anAgent(buildB, "new"), anAgent(buildB, "crash")
	// killed ends the helper in the place of the renaming that matches.
	killed := func(t *testing.T, m agentMachine, pattern string) {
		if err := os.MkdirAll(filepath.Join(m.dir, "bin"), 0o755); err != nil {
			t.Fatal(err)
		}
		stub(t, filepath.Join(m.dir, "bin/mv"), "#!/bin/sh\ncase \"$*\" in "+pattern+") kill -9 $PPID; exit 1;; esac\nexec /bin/mv \"$@\"\n")
	}
	fits := func(t *testing.T, m agentMachine) {
		t.Helper()
		check(t, readFile(t, m.program) != old || readFile(t, m.unit) == oldUnit, "the old program with the new unit")
	}
	for name, c := range map[string]struct {
		pattern, program string
		restore          bool
	}{
		"install, before the program":  {"*nodes-agent.new*", next, false},
		"install, before the unit":     {"*service.new*", next, false},
		"way back, before the unit":    {"*service.old*", crash, false},
		"way back, before the program": {"*nodes-agent.old*", crash, false},
		"restore, before the unit":     {"*service.old*", next, true},
		"restore, before the program":  {"*nodes-agent.old*", next, true},
	} {
		t.Run(name, func(t *testing.T) {
			m := joinedAgent(t, old)
			sha := Sha256([]byte(c.program))
			if c.restore {
				eq(t, 0, m.install(t, c.program).exit)
				killed(t, m, c.pattern)
				eq(t, -1, m.run(t, "restore", sha).exit)
			} else {
				write(t, filepath.Join(m.dir, "state", StagedAgent), c.program)
				killed(t, m, c.pattern)
				eq(t, -1, m.run(t, "install", sha, Sha256([]byte(old))).exit)
			}
			fits(t, m)
			write(t, filepath.Join(m.dir, "host/systemctl.log"), "")
			eq(t, scriptRun{0, "half"}, m.run(t, "read"))
			eq(t, scriptRun{10, "half"}, m.run(t, "install", sha, Sha256([]byte(readFile(t, m.program)))), "not over a half one")

			killed(t, m, "*nodes-agent.old*")
			if m.run(t, "mend").exit == -1 {
				fits(t, m)
				eq(t, scriptRun{0, "half"}, m.run(t, "read"))
			}
			if err := os.Remove(filepath.Join(m.dir, "bin/mv")); err != nil {
				t.Fatal(err)
			}
			if m.run(t, "read").out == "half" {
				eq(t, scriptRun{0, "mended"}, m.run(t, "mend"))
			}
			eq(t, old, readFile(t, m.program))
			eq(t, oldUnit, readFile(t, m.unit))
			eq(t, scriptRun{0, Sha256([]byte(old)) + " " + buildA}, m.run(t, "read"))
			eq(t, 0, len(m.leftovers(t)))
			check(t, strings.Contains(m.log(t), "restart nodes-agent\n"), "the old program runs, not only lies there")
			eq(t, 10, m.run(t, "mend").exit, "once")
		})
	}
}

// A person has installed the agent anew after an update was cut off: that one is not touched.
func TestAMarkOfAnotherAgentIsNone(t *testing.T) {
	m := joinedAgent(t, anAgent(buildA, "by hand"))
	write(t, m.program+".swap", buildA+" "+buildB+"\n")
	write(t, m.program+".old", "older")
	eq(t, 10, m.run(t, "mend").exit)
	check(t, m.run(t, "read").out != "half")
	eq(t, scriptRun{0, "updated"}, m.install(t, anAgent(buildB, "new")))
}
