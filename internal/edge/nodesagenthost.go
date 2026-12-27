package edge

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"

	"qits.wohlben.eu/qits-system-runner-godaemon/internal/runner"
)

// AgentPurpose is the helper's name purpose: qits-system-runner-nodes-agent-<id8>.
const AgentPurpose = "nodes-agent"

// StagedAgent is where the staged program sits below the state directory.
const StagedAgent = "nodes-agent/nodes-agent"

// The helper's exits, beside 0, RolledBack and NotPutBack.
const (
	agentMoved      = 10 // absent, stopped or replaced meanwhile: nothing was done
	agentNotStaged  = 11 // could not prepare: nothing was changed
	agentNoProgram  = 12 // the new program prints no unit: nothing was changed
	agentBothFailed = 21 // the old one is back and does not stay up either
	// agentDockerDown: the new agent is installed and up, but its service for containers did not stay up, or its unit could
	// not be installed; that unit is back as it was, from what was kept beside it on the host, or the answer says that it
	// is not.
	agentDockerDown = 23
)

// AgentScript is the helper's script; $1 is the mode.
//
//   - read: "absent", "stopped", or "<sha256> <build>" of the installed program ("-" when it names no build);
//     "half" when an update was cut off in the middle: the next step is mend;
//   - look: "absent", "stopped", "half", or "<sha256> <main PID> <NRestarts, - when systemd has none> <boot id>",
//     or exit 13 when systemd does not say;
//   - install <sha256 of the staged one> <sha256 of the installed one>: swaps the program and its systemd unit, which
//     the new program prints, and puts both back when the new one does not stay up. The old ones stay as .old. It says
//     "started <main PID> <NRestarts> <boot id>" of right after the restart, for whoever compares it with a later look;
//   - restore <sha256 of the installed one>: puts the .old ones back;
//   - mend: ends an update that was cut off, with the old ones;
//   - use-off: "nodes-agent use off" on the host, which takes the routes of the shared networks away until an admin begins a
//     new trial, and nothing else (nodes-15). Also for an agent that is stopped or half updated. Exit 14 when it did not work.
//
// nodes-agent.swap beside the program is there from before the first change until the new or the old pair is up. It has the
// SHA-256 of both programs. When a read finds it, the helper itself was ended in between: a crash of the runner does not end
// a helper. Until somebody mends that, the new program is there with the old unit, never the old program with the new unit,
// whose watchdog would end it again and again. So an install changes the program first, and the way back the unit first.
//
// The same program runs the service for containers, nodes-agent-docker.service, whose unit the new program prints with
// "unit docker". Once the new agent is up, install writes that unit too, where it is missing or another one, and keeps what
// was there before beside it on the host, as the program's unit keeps its .old: nodes-agent-docker.service.old, or
// nodes-agent-docker.service.absent when there was none; systemd loads neither. The state directory is mounted
// read-only, and nothing here writes under it. It starts the service only when it was missing or running. When it does
// not stay up, the new agent stays, the unit for containers is taken off again or the old one is put back, and the exit
// is 23. A program that prints no such unit leaves it alone. restore, and the rollback of an install, put it back with
// the program. "nodes-agent uninstall" of nodes-control removes nodes-agent.service.old, but not yet
// nodes-agent-docker.service.old or .absent.
//
// The old ones come back by renaming, which needs no space, and an answer says that they are back only when both are.
//
// An agent that a person stopped stays as it is: it is never started here, and neither is a service for containers that a
// person stopped. The state with the agent's keys is neither read nor written. QITS_HOST_ROOT and QITS_STAGE are for tests.
const AgentScript = `set -u
H=${QITS_HOST_ROOT:-/proc/1/root}
S=${QITS_STAGE:-/state}
U=nodes-agent
B=$H/usr/local/bin/nodes-agent
F=$H/etc/systemd/system/$U.service
DU=nodes-agent-docker
D=$H/etc/systemd/system/$DU.service
K=$D.old
A=$D.absent
W=$B.swap
no() { echo "$1"; case "$2" in read|look) exit 0 ;; esac; exit 10; }
[ -f "$F" ] && [ -f "$B" ] || no absent "$1"
host() { nsenter -t 1 -m -u -i -n -p -- "$@"; }
if [ "$1" = use-off ]; then host /usr/local/bin/nodes-agent use off 2>&1 || exit 14; exit 0; fi
sum() { sha256sum "$1" | cut -d' ' -f1; }
running() {
  case "$(host systemctl is-active "$1" 2>/dev/null)" in
    active|activating|reloading|deactivating|failed) return 0 ;;
  esac
  return 1
}
running "$U" || no stopped "$1"
# half: the last update was cut off. A mark that names another program is of one that a person has replaced since.
half() { [ -f "$W" ] && grep -qF "$(sum "$B")" "$W"; }
case "$1" in read|look|install) if half; then no half "$1"; fi ;; esac
# state is the main PID of $U, how often systemd restarted it since the last start by hand, and the boot. It
# fails when systemd does not say the PID: only a 0 of its own means that there is no process.
state() {
  p=$(host systemctl show -p MainPID --value "$U") && n=$(host systemctl show -p NRestarts --value "$U") || p=
  case "$p" in ''|*[!0-9]*) echo "systemd does not say how $U runs" >&2; return 1 ;; esac
  i=$(cat /proc/sys/kernel/random/boot_id 2>/dev/null)
  echo "$p ${n:--} ${i:--}"
}
if [ "$1" = look ]; then r=$(state) || exit 13; echo "$(sum "$B") $r"; exit 0; fi
if [ "$1" = read ]; then
  b=$(tr -cs 'a-z0-9:-' '\n' < "$B" | grep -Eo 'nodes-agent-build:[0-9a-f]{64}' | head -n 1 | cut -d: -f2)
  echo "$(sum "$B") ${b:--}"; exit 0
fi
# up restarts the unit $1, and says whether it stays up.
up() {
  host systemctl daemon-reload || return 1
  host systemctl reset-failed "$1" 2>/dev/null
  host systemctl restart "$1" || return 1
  [ "$1" != "$U" ] || first=$(state)
  sleep 3; a=$(host systemctl show -p MainPID --value "$1")
  sleep 7; b=$(host systemctl show -p MainPID --value "$1")
  [ "$(host systemctl is-active "$1")" = active ] && [ -n "$a" ] && [ "$a" != 0 ] && [ "$a" = "$b" ]
}
# dback puts the unit for containers back as $K or $A beside it say, and forgets them; $1 is 1 when it is to be
# restarted, 0 when not, "" when it is while it runs. It fails when the unit could not be put back.
dback() {
  if [ -f "$K" ]; then
    cp -p "$K" "$D" && host systemctl daemon-reload || return 1
    r=$1
    if [ -z "$r" ]; then
      if running "$DU"; then r=1; else r=0; fi
    fi
    [ "$r" = 0 ] || host systemctl restart "$DU" || return 1
  elif [ -f "$A" ]; then
    if [ -e "$D" ]; then
      host systemctl disable --now "$DU" && rm -f "$D" && host systemctl daemon-reload || return 1
    fi
  fi
  rm -f "$K" "$A"
}
clean() { rm -f "$B.new" "$F.new"; }
# back ends the helper: $1 is what went wrong, $2 the exit when the old one is back and up, $3 what it says then.
back() {
  if [ -f "$F.old" ] && ! mv -f "$F.old" "$F"; then
    rm -f "$W"
    echo "$1, and the old program could not be put back: the new one is still installed"; exit 22
  fi
  if [ -f "$B.old" ] && ! mv -f "$B.old" "$B"; then
    up "$U" # the new program with the old unit, which it can run with
    dback "" || echo "the unit for containers could not be put back"
    rm -f "$W"
    echo "$1, and the old program could not be put back: the new one is still installed, with the old unit"; exit 22
  fi
  if up "$U"; then s=$3 e=$2; else s="$1; the old program was put back and does not stay up either" e=21; fi
  dback "" || s="$s; the unit for containers could not be put back"
  rm -f "$W"
  echo "$s"; exit "$e"
}
if [ "$1" = mend ]; then
  half || { echo "nothing to mend"; exit 10; }
  clean
  back "the update was cut off" 0 mended
fi
if [ "$1" = restore ]; then
  [ "$(sum "$B")" = "$2" ] || { echo "the installed program is not $2 any more"; exit 10; }
  [ -f "$B.old" ] && [ -f "$F.old" ] || { echo "the old program is not kept"; exit 11; }
  echo "$2 $(sum "$B.old")" > "$W" || rm -f "$W" # without space for the mark it goes on
  back "the new agent did not work" 0 restored
fi
[ "$1" = install ] || { echo "unknown mode $1"; exit 2; }
[ "$(sum "$B")" = "$3" ] || { echo "the installed program is not $3 any more"; exit 10; }
# What an earlier install kept of the unit for containers is not this one's.
rm -f "$K" "$A" || { echo "could not forget the unit for containers of an earlier update"; exit 11; }
cp "$S/nodes-agent/nodes-agent" "$B.new" && chmod 0755 "$B.new" || { clean; echo "could not stage $B.new"; exit 11; }
[ "$(sum "$B.new")" = "$2" ] || { clean; echo "the staged program is not $2"; exit 11; }
if ! host /usr/local/bin/nodes-agent.new unit > "$F.new" 2>/dev/null \
  || ! grep -qx 'ExecStart=/usr/local/bin/nodes-agent run' "$F.new"; then
  clean; echo "the new program does not start on this machine, or its unit could not be written"; exit 12
fi
chmod 0644 "$F.new" && cp -p "$B" "$B.old" && cp -p "$F" "$F.old" || { clean; rm -f "$B.old" "$F.old"; echo "could not keep the old program"; exit 11; }
echo "$2 $3" > "$W" || { clean; rm -f "$B.old" "$F.old" "$W"; echo "could not mark the update"; exit 11; }
mv -f "$B.new" "$B" || { clean; rm -f "$B.old" "$F.old" "$W"; echo "could not swap the program"; exit 11; }
if ! mv -f "$F.new" "$F"; then # nothing was restarted yet
  clean
  if mv -f "$B.old" "$B"; then rm -f "$F.old" "$W"; echo "could not swap the unit"; exit 11; fi
  rm -f "$W"
  echo "could not swap the unit, and the old program could not be put back: the new one is still installed"; exit 22
fi
up "$U" || back "the new agent did not stay up" 20 "rolled back"
rm -f "$W"
echo "started $first"
# The service for containers: the same program, its own unit. The new agent stays, whatever becomes of it.
if ! host /usr/local/bin/nodes-agent unit docker > "$D.new" 2>/dev/null \
  || ! grep -qx 'ExecStart=/usr/local/bin/nodes-agent docker' "$D.new"; then
  rm -f "$D.new"; echo updated; exit 0
fi
if [ -f "$D" ]; then
  if running "$DU"; then w=1; else w=0; fi # 0: a person stopped it
  cp -p "$D" "$K" && rm -f "$A" || k=no
else
  w=1
  : > "$A" && rm -f "$K" || k=no
fi
if [ "${k:-}" = no ]; then
  rm -f "$D.new" "$K" "$A"
  echo "updated; the service for containers did not get its new unit, as its old one could not be kept"; exit 23
fi
why="could not be installed"
if chmod 0644 "$D.new" && mv -f "$D.new" "$D" && host systemctl daemon-reload; then
  [ "$w" = 0 ] && { echo updated; exit 0; }
  if [ -f "$A" ] && ! host systemctl enable "$DU"; then
    :
  elif up "$DU"; then
    echo updated; exit 0
  else
    why="did not stay up"
  fi
fi
rm -f "$D.new"
if [ -f "$A" ]; then did="was taken off" didnot="could not be taken off"; else did="was put back" didnot="could not be put back"; fi
if dback "$w"; then
  echo "updated; the service for containers $why and $did"
else
  echo "updated; the service for containers $why, and $didnot"
fi
exit 23
`

var agentHelper = hostHelper{purpose: AgentPurpose, script: AgentScript, reads: []string{"read", "look"}}

// useOffHelper has a name of its own, so that an update of the agent does not keep it waiting.
var useOffHelper = hostHelper{purpose: "nodes-use-off", script: AgentScript}

// InstalledAgent is the agent on the host.
type InstalledAgent struct {
	// Why is "" for an agent that runs, else why it is left alone: "absent" or "stopped". agentHalf is for MendAgent.
	Why string
	// SHA256 is the program's, and Build what it says it was made of, or its SHA256 when it says nothing.
	SHA256, Build string
}

// agentHalf is of an update whose helper was ended in the middle.
const agentHalf = "half"

// agentRun is a run of the agent, as systemd tells it.
type agentRun struct {
	PID int `json:"pid"` // 0 while there is no process
	// Restarts is how often systemd itself restarted it since the last start by hand; -1 when this systemd does not say.
	Restarts int    `json:"restarts"`
	Boot     string `json:"boot"`
}

// String is the run in systemd's words.
func (r agentRun) String() string {
	restarts := "not known"
	if r.Restarts >= 0 {
		restarts = strconv.Itoa(r.Restarts)
	}
	return fmt.Sprintf("MainPID %d, NRestarts %s", r.PID, restarts)
}

// restartedSince reports whether systemd has restarted the agent since the earlier run. A person's restart sets the counter to
// 0, and so does a boot. Without the counter any other process counts.
func (r agentRun) restartedSince(earlier agentRun) bool {
	switch {
	case r.Boot != earlier.Boot:
		return false
	case r.Restarts >= 0 && earlier.Restarts >= 0:
		return r.Restarts > earlier.Restarts
	}
	return r.PID != 0 && r.PID != earlier.PID
}

// agentLook is what a look at the installed agent finds.
type agentLook struct {
	Why    string // as InstalledAgent
	SHA256 string
	Run    agentRun
}

// AgentHost is the node's side of the agent; the seam a test scripts.
type AgentHost interface {
	// ReadAgent is the installed agent; ok is false when the host cannot be read.
	ReadAgent(ctx context.Context) (agent InstalledAgent, ok bool)
	// InstallAgent installs the staged program sha256 in the place of the installed one: the helper's result.
	InstallAgent(ctx context.Context, sha256, installed string) runner.DockerResult
	// LookAgent is how the installed agent runs; the error says why that is not known.
	LookAgent(ctx context.Context) (agentLook, error)
	// MendAgent ends an update that was cut off, with the old agent: the helper's result.
	MendAgent(ctx context.Context) runner.DockerResult
	// RestoreAgent puts the kept program back in the place of the installed one: the helper's result.
	RestoreAgent(ctx context.Context, installed string) runner.DockerResult
	// UseOff takes the routes of the shared networks away: the helper's result.
	UseOff(ctx context.Context) runner.DockerResult
}

// dockerAgentHost is the production node: helpers from the runner's own image.
type dockerAgentHost struct {
	docker   *runner.Docker
	runnerID string
	image    func(ctx context.Context) string
	log      *slog.Logger
}

func (h *dockerAgentHost) help(ctx context.Context, args ...string) runner.DockerResult {
	image := h.image(ctx)
	if image == "" {
		return noImage
	}
	return agentHelper.run(ctx, h.docker, h.runnerID, image, h.log, args...)
}

func (h *dockerAgentHost) ReadAgent(ctx context.Context) (InstalledAgent, bool) {
	read := h.help(ctx, "read")
	agent, err := parseAgent(read.Stdout)
	if !read.OK() || err != nil {
		h.log.Debug("system-runner could not read the node's nodes-agent: " + read.Detail())
		return InstalledAgent{}, false
	}
	return agent, true
}

func parseAgent(out string) (InstalledAgent, error) {
	words := strings.Fields(out)
	switch {
	case len(words) == 1 && (words[0] == "absent" || words[0] == "stopped" || words[0] == agentHalf):
		return InstalledAgent{Why: words[0]}, nil
	case len(words) == 2 && sha256Hex.MatchString(words[0]) && words[1] == "-":
		return InstalledAgent{SHA256: words[0], Build: words[0]}, nil
	case len(words) == 2 && sha256Hex.MatchString(words[0]) && sha256Hex.MatchString(words[1]):
		return InstalledAgent{SHA256: words[0], Build: words[1]}, nil
	}
	return InstalledAgent{}, errors.New("not an answer of the helper")
}

func (h *dockerAgentHost) InstallAgent(ctx context.Context, sha, installed string) runner.DockerResult {
	return h.help(ctx, "install", sha, installed)
}

func (h *dockerAgentHost) RestoreAgent(ctx context.Context, installed string) runner.DockerResult {
	return h.help(ctx, "restore", installed)
}

func (h *dockerAgentHost) MendAgent(ctx context.Context) runner.DockerResult {
	return h.help(ctx, "mend")
}

func (h *dockerAgentHost) UseOff(ctx context.Context) runner.DockerResult {
	image := h.image(ctx)
	if image == "" {
		return noImage
	}
	return useOffHelper.run(ctx, h.docker, h.runnerID, image, h.log, "use-off")
}

func (h *dockerAgentHost) LookAgent(ctx context.Context) (agentLook, error) {
	read := h.help(ctx, "look")
	if !read.OK() {
		return agentLook{}, fmt.Errorf("exit %d, %s", read.ExitCode, read.Detail())
	}
	return parseLook(read.Stdout)
}

func parseLook(out string) (agentLook, error) {
	words := strings.Fields(out)
	if len(words) == 4 && sha256Hex.MatchString(words[0]) {
		if run := parseRun(words[1:]); run != nil {
			return agentLook{SHA256: words[0], Run: *run}, nil
		}
	}
	if len(words) == 1 {
		agent, err := parseAgent(out)
		return agentLook{Why: agent.Why}, err
	}
	return agentLook{}, errors.New("not an answer of the helper")
}

// parseRun reads "<main PID> <NRestarts or -> <boot id>"; nil when it is something else.
func parseRun(words []string) *agentRun {
	if len(words) != 3 {
		return nil
	}
	pid, err := strconv.Atoi(words[0])
	if err != nil {
		return nil
	}
	restarts := -1
	if words[1] != "-" {
		if restarts, err = strconv.Atoi(words[1]); err != nil {
			return nil
		}
	}
	return &agentRun{PID: pid, Restarts: restarts, Boot: words[2]}
}

// startedRun is the run that an installation says it has started; nil when it says nothing.
func startedRun(out string) *agentRun {
	for line := range strings.Lines(out) {
		if words := strings.Fields(line); len(words) > 0 && words[0] == "started" {
			return parseRun(words[1:])
		}
	}
	return nil
}
