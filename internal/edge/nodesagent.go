package edge

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"qits.wohlben.eu/qits-system-runner-godaemon/internal/runner"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/statefile"
)

// The node's nodes-agent follows the released one (qits-5018), as qits-node-tunnel does, with these differences:
//
//   - The control service of the nodes says when: it lets one node update after the other, the platform host last, and
//     stops at the first failure. Its contract is docs/contract.md, section 12, of nodes-control-goservice.
//   - What counts is the program's build, which a release that does not change the agent leaves as it was.
//   - The systemd unit is swapped with the program, and so is the unit of its service for containers, nodes-agent-docker,
//     which is installed where it is missing. When that service does not stay up, the new agent stays and the update counts.
//   - An update counts only when systemd has not restarted the new agent for AgentProof (qits-5502): systemd's watchdog ends
//     one that hangs after 30 s at the earliest. The control service lets the next node go on once this runner names the new
//     build, so until then the runner does not ask at all.
//   - An agent that stays up but does not reach the control service is put back too, if the one before it did, and only
//     while this runner reaches the service itself all the time: an outage of the service puts nothing back.
//
// A machine without the agent is left alone, and so is an agent that somebody stopped. Never in the same round as a change of
// qits-node-tunnel: see hostTurn.

const (
	// AgentFirst is the first round's delay after Start.
	AgentFirst = 3 * time.Minute
	// AgentEvery is the delay between two rounds.
	AgentEvery = 5 * time.Minute
	// AgentReadEvery is how long what was read of the host counts.
	AgentReadEvery = 30 * time.Minute
	// AgentProof is how long systemd must not have restarted a new agent, from its start.
	AgentProof = 90 * time.Second
	// AgentLookEvery is how often the runner looks meanwhile.
	AgentLookEvery = 10 * time.Second
	// agentUp is how long an installation has watched the new agent already, at the least.
	agentUp = 10 * time.Second
	// agentGap is the time between two looks from which on the machine slept, or docker did not answer.
	agentGap = AgentLookEvery + time.Minute
	// AgentReports is how long a new agent has to report, while the runner reaches the control service.
	AgentReports = 2 * time.Minute
	// AgentWatch bounds each of the two waits in one round; the next round goes on with it.
	AgentWatch = 5 * time.Minute
	// AgentAskEvery is how often the runner asks meanwhile.
	AgentAskEvery = 10 * time.Second
	// agentTries is how often an offer is tried that changes nothing, or that ends without a known result.
	agentTries = 3
)

// agentState is what outlives the runner.
type agentState struct {
	// Failed is the offer that is not tried again.
	Failed *AgentFailure `json:"failed,omitempty"`
	// Installing is the offer that is not settled yet.
	Installing *agentOffer `json:"installing,omitempty"`
}

type agentOffer struct {
	OfferedAt    time.Time `json:"offeredAt"`
	Version      string    `json:"version"`
	Build        string    `json:"build"`
	SHA256       string    `json:"sha256"`
	ExpectReport bool      `json:"expectReport"`
	Tries        int       `json:"tries"`
	// Run is the new agent's run that a look is compared with; nil when not known.
	Run *agentRun `json:"run,omitempty"`
	// LookedAt is when Run was seen last: also the next round and the next runner tell by it that the machine slept.
	LookedAt time.Time `json:"lookedAt,omitzero"`
	// Proven is set once systemd has left it alone for AgentProof.
	Proven bool `json:"proven,omitempty"`
	// Back is why the old one is to be put back, from before that begins.
	Back string `json:"back,omitempty"`
}

// NodesAgent keeps the node's nodes-agent current.
type NodesAgent struct {
	target   string
	platform string // linux-amd64
	stateDir string
	host     AgentHost
	service  AgentService // nil when no URL derives
	// platformHost says whether this is the platform's own machine.
	platformHost func(ctx context.Context) bool
	turn         *hostTurn
	now          func() time.Time
	pause        Pause
	log          *slog.Logger

	mu     sync.Mutex
	ctx    context.Context
	cancel context.CancelFunc
	begun  bool

	// Only the round touches these.
	installed InstalledAgent
	readAt    time.Time
	said      string
	blind     bool // the last look did not work
}

// NewNodesAgent follows the agent of the target on this node.
func NewNodesAgent(target, platform, stateDir string, host AgentHost, service AgentService, platformHost func(context.Context) bool,
	turn *hostTurn, now func() time.Time, pause Pause, log *slog.Logger) *NodesAgent {
	if pause == nil {
		pause = sleep
	}
	a := &NodesAgent{target: target, platform: platform, stateDir: stateDir, host: host, service: service, platformHost: platformHost,
		turn: turn, now: now, pause: pause, log: log}
	a.ctx, a.cancel = context.WithCancel(context.Background())
	return a
}

// Start begins the schedule; once per process.
func (a *NodesAgent) Start() {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.begun || a.ctx.Err() != nil {
		return
	}
	a.begun = true
	if a.service == nil {
		a.log.Info("system-runner does not follow nodes-agent: no URL of the nodes' control service derives from its server URL")
		return
	}
	go func() {
		for wait := AgentFirst; a.pause(a.ctx, wait) == nil; wait = AgentEvery {
			a.RoundSafely(a.ctx)
		}
	}()
}

// Close ends the schedule. An installation under way finishes; a wait for the new agent ends, and goes on after the next start.
func (a *NodesAgent) Close() { a.cancel() }

// RoundSafely is Round, a panic logged as a failure.
func (a *NodesAgent) RoundSafely(ctx context.Context) {
	defer func() {
		if r := recover(); r != nil {
			a.say(slog.LevelWarn, fmt.Sprintf("system-runner could not follow nodes-agent: %v", r))
		}
	}()
	if !a.turn.agentBegins(a.now()) {
		return // qits-node-tunnel changes now, or has just changed
	}
	defer a.turn.agentEnds()
	a.Round(ctx)
}

// say logs a message when it is another one than the last.
func (a *NodesAgent) say(level slog.Level, message string) {
	if message != a.said {
		a.said = message
		a.log.Log(context.Background(), level, message)
	}
}

// Round is one question to the control service, and what it says to do.
func (a *NodesAgent) Round(ctx context.Context) {
	state := a.load()
	if a.readAt.IsZero() || a.now().Sub(a.readAt) >= AgentReadEvery || state.Installing != nil {
		installed, ok := a.host.ReadAgent(ctx)
		if !ok {
			a.say(slog.LevelWarn, "system-runner could not read the node's nodes-agent")
			return
		}
		if installed.Why == agentHalf {
			a.mend(ctx)
			if installed, ok = a.host.ReadAgent(ctx); !ok || installed.Why == agentHalf {
				return
			}
		}
		a.installed, a.readAt = installed, a.now()
	}
	if a.installed.Why != "" {
		a.say(slog.LevelInfo, "system-runner leaves nodes-agent alone on this node: it is "+a.installed.Why)
		return
	}
	if offer := state.Installing; offer != nil { // before any question: an answer to it could let the next node go on
		switch here := offer.SHA256 == a.installed.SHA256; {
		case offer.Back != "" && here:
			a.restore(ctx, *offer)
			return
		case offer.Back != "": // the runner was ended before it heard that the old one is back
			a.failed(ctx, *offer, offer.Back+"; it is not installed any more")
			return
		case !offer.Proven && here:
			a.settle(ctx, *offer, 0)
			return
		}
	}
	answer, err := a.ask(ctx, state)
	switch {
	case errors.Is(err, errNotANode):
		a.say(slog.LevelInfo, "system-runner leaves nodes-agent alone: the control service has no node for this target")
		return
	case err != nil:
		a.say(slog.LevelWarn, "system-runner could not ask the nodes' control service about nodes-agent: "+err.Error())
		return
	}
	switch answer.State {
	case "current":
		if state.Installing != nil && state.Installing.Build == a.installed.Build && state.Installing.ExpectReport && !answer.Confirmed {
			a.watch(ctx, state)
			return
		}
		if state != (agentState{}) {
			a.save(agentState{})
		}
		a.say(slog.LevelDebug, "system-runner's nodes-agent "+briefDigest(a.installed.Build)+" is current")
	case "wait":
		a.say(slog.LevelInfo, "system-runner waits with the update of nodes-agent: "+clip(answer.Reason))
	case "install":
		if state.Failed != nil && state.Failed.OfferedAt.Equal(*answer.OfferedAt) {
			a.say(slog.LevelWarn, "system-runner does not try nodes-agent "+clip(answer.Version)+" again until it is told to: "+state.Failed.Reason)
			return
		}
		a.install(ctx, state, answer)
	default:
		a.say(slog.LevelWarn, "system-runner does not know what the nodes' control service wants of nodes-agent")
	}
}

func (a *NodesAgent) ask(ctx context.Context, state agentState) (AgentAnswer, error) {
	return a.service.Ask(ctx, a.target, AgentAsk{Platform: a.platform, Installed: a.installed.Build, PlatformHost: a.platformHost(ctx), Failed: state.Failed})
}

func (a *NodesAgent) install(ctx context.Context, state agentState, answer AgentAnswer) {
	offer := agentOffer{OfferedAt: *answer.OfferedAt, Version: clip(answer.Version), Build: answer.Build, SHA256: answer.SHA256, ExpectReport: answer.ExpectReport, Tries: 1}
	if state.Installing != nil && state.Installing.OfferedAt.Equal(offer.OfferedAt) {
		offer.Tries = state.Installing.Tries + 1
	}
	if offer.Tries > agentTries { // each of them ended with a result that is not known
		a.failed(ctx, offer, "the update did not come to an end on this machine")
		return
	}
	program, err := a.service.Program(ctx, a.platform)
	if err != nil {
		a.say(slog.LevelWarn, "system-runner could not download nodes-agent "+offer.Version+": "+err.Error())
		return
	}
	if got := Sha256(program); got != offer.SHA256 { // a newer release may have come in between
		a.say(slog.LevelWarn, fmt.Sprintf("system-runner refuses a nodes-agent whose digest %s is not the offered %s", briefDigest(got), briefDigest(offer.SHA256)))
		return
	}
	// Known before the change: whoever comes after a crash settles it.
	if !a.save(agentState{Installing: &offer}) {
		return
	}
	staged := filepath.Join(a.stateDir, StagedAgent)
	if err := statefile.WriteAtomic(staged, program, 0o644); err != nil {
		a.say(slog.LevelWarn, "system-runner could not stage nodes-agent: "+err.Error())
		return
	}
	defer func() { _ = os.Remove(staged) }()
	a.log.Info(fmt.Sprintf("system-runner updates nodes-agent from %s to %s (%s)", briefDigest(a.installed.Build), briefDigest(offer.Build), offer.Version))
	offer.LookedAt = a.now()
	result := a.host.InstallAgent(context.WithoutCancel(ctx), offer.SHA256, a.installed.SHA256)
	a.readAt = time.Time{}
	switch {
	case result.OK() || result.ExitCode == agentDockerDown:
		a.log.Info(fmt.Sprintf("system-runner installed nodes-agent %s (%s)", offer.Version, briefDigest(offer.Build)))
		if result.ExitCode == agentDockerDown { // the agent is up; its service for containers is as it was before
			a.log.Warn(fmt.Sprintf("system-runner updated nodes-agent to %s, but its service for containers did not stay up: %s",
				offer.Version, clip(lastLine(result.Stdout))))
		}
		a.installed = InstalledAgent{SHA256: offer.SHA256, Build: offer.Build}
		offer.Run = startedRun(result.Stdout)
		a.save(agentState{Installing: &offer})
		a.settle(ctx, offer, agentUp)
	case result.ExitCode == RolledBack:
		a.failed(ctx, offer, "the new agent did not stay up; the old one was put back")
	case result.ExitCode == agentBothFailed:
		a.failed(ctx, offer, "the new agent did not stay up; the old one was put back and does not stay up either")
	case result.ExitCode == NotPutBack:
		a.failed(ctx, offer, notBack(result, "the old program"))
	case result.ExitCode == agentNoProgram:
		a.failed(ctx, offer, "the new program does not start on this machine, or its unit could not be written; nothing was changed")
	case result.ExitCode == agentPaused: // it counts as no try
		a.say(slog.LevelInfo, "system-runner updates nodes-agent after the pause of qits-node-tunnel")
		a.save(state)
	case result.ExitCode == agentMoved:
		a.say(slog.LevelInfo, "system-runner did not update nodes-agent: "+clip(result.Detail()))
		a.save(agentState{})
	case result.ExitCode == agentNotStaged && offer.Tries >= agentTries:
		a.failed(ctx, offer, "the new agent could not be put on this machine: "+clip(result.Detail()))
	default:
		// Not known: the next round reads the host again.
		a.say(slog.LevelWarn, fmt.Sprintf("system-runner could not update nodes-agent to %s: exit %d, %s", offer.Version, result.ExitCode, clip(result.Detail())))
	}
}

// mend ends an update whose helper was ended in the middle. The offer stays, and is tried again.
func (a *NodesAgent) mend(ctx context.Context) {
	result := a.host.MendAgent(context.WithoutCancel(ctx))
	if result.OK() {
		a.log.Warn("system-runner put the old nodes-agent back whole: its update was cut off")
		return
	}
	a.log.Warn(fmt.Sprintf("system-runner could not put the old nodes-agent back whole after an update that was cut off: exit %d, %s", result.ExitCode, clip(result.Detail())))
}

// settle ends the update to an agent that is installed and has stayed up for so long.
func (a *NodesAgent) settle(ctx context.Context, offer agentOffer, stayed time.Duration) {
	if !a.prove(ctx, &offer, stayed) {
		return
	}
	offer.Proven = true
	if offer.ExpectReport {
		a.save(agentState{Installing: &offer})
		a.watch(ctx, agentState{Installing: &offer})
		return
	}
	a.save(agentState{})
	a.log.Info("system-runner updated nodes-agent to " + offer.Version + ": it stays up")
	_, _ = a.ask(ctx, agentState{}) // so that the next node need not wait for the next round
}

// prove reports whether systemd has left the new agent alone for AgentProof, and puts the old one back when it has not. Else
// it is not known yet, and the next round goes on. It needs nothing but this machine.
//
// The time begins anew when a person restarts the agent, after a boot, and after agentGap without a look, in which the machine
// may have slept: what systemd did about a watchdog then says nothing about the agent, and a bad one shows again.
func (a *NodesAgent) prove(ctx context.Context, offer *agentOffer, stayed time.Duration) bool {
	began := a.now()
	last, down := began, 0
	watched := stayed   // the installation's part of the proof
	before := offer.Run // what the installation started, or an earlier round saw last
	for a.now().Sub(began) < AgentWatch {
		look, err := a.host.LookAgent(ctx)
		now := a.now()
		if ctx.Err() != nil {
			return false
		}
		if err != nil && !a.blind { // once, and not by its text: docker's names a container
			a.log.Warn("system-runner could not look at nodes-agent " + offer.Version + ", whose update waits for that: " + clip(err.Error()))
		}
		a.blind = err != nil
		if err == nil {
			if look.Why != "" || look.SHA256 != offer.SHA256 {
				a.readAt = time.Time{} // a person has stopped or replaced it
				return false
			}
			// The clock of the wall too: the other one may stand still while a machine sleeps.
			gap := max(now.Sub(offer.LookedAt), now.Round(0).Sub(offer.LookedAt.Round(0)))
			since := now.Sub(last)
			last, offer.LookedAt = now, now
			run := look.Run
			if run.PID == 0 {
				down++
			} else {
				down = 0
			}
			switch {
			case gap >= agentGap:
				offer.Run, stayed, down = nil, 0, 0
			case offer.Run != nil && run.restartedSince(*offer.Run):
				a.putBack(ctx, *offer, "systemd restarted the new agent within 90 seconds")
				return false
			case down > 1: // systemd starts it again after 2 s, or not at all
				a.putBack(ctx, *offer, "the new agent ended within 90 seconds")
				return false
			}
			if before == nil && run.PID != 0 {
				before = &run
			}
			switch {
			case run.PID == 0: // between two runs: the next look tells
			case offer.Run == nil || run.PID != offer.Run.PID || run.Boot != offer.Run.Boot:
				offer.Run, stayed = &run, 0
			default:
				offer.Run = &run
				if stayed += min(since, 2*AgentLookEvery); stayed >= AgentProof {
					a.log.Info(fmt.Sprintf("system-runner's proof of nodes-agent %s took %s: before %s, after %s",
						offer.Version, (watched + now.Sub(began)).Round(time.Second), before, run))
					return true
				}
			}
			a.save(agentState{Installing: offer})
		}
		if a.pause(ctx, min(AgentLookEvery, max(AgentProof-stayed, time.Second))) != nil {
			return false
		}
	}
	if a.blind {
		return false // said already
	}
	a.say(slog.LevelWarn, "system-runner cannot tell yet whether nodes-agent "+offer.Version+" stays up; it goes on with it in the next round")
	return false
}

// putBack decides that the old agent comes back, and keeps that: a runner that is ended meanwhile must not install the new
// one again.
func (a *NodesAgent) putBack(ctx context.Context, offer agentOffer, why string) {
	offer.Back = why
	a.save(agentState{Installing: &offer})
	a.restore(ctx, offer)
}

// watch waits until the control service has heard of the new agent, and puts the old one back when it does not although this
// runner reached the service for AgentReports without a break.
func (a *NodesAgent) watch(ctx context.Context, state agentState) {
	offer := *state.Installing
	var reached time.Time // since when, without a break; zero when not
	for began := a.now(); a.now().Sub(began) < AgentWatch; {
		answer, err := a.ask(ctx, state)
		switch {
		case ctx.Err() != nil:
			return
		case err != nil:
			reached = time.Time{}
		case answer.State != "current" || answer.Confirmed:
			a.save(agentState{})
			if answer.Confirmed {
				a.log.Info("system-runner updated nodes-agent to " + offer.Version + ": it reaches the control service")
			}
			return
		case reached.IsZero():
			reached = a.now()
		case a.now().Sub(reached) >= AgentReports:
			a.putBack(ctx, offer, "the new agent did not reach the control service, which this machine's runner did")
			return
		}
		if a.pause(ctx, AgentAskEvery) != nil {
			return
		}
	}
	a.say(slog.LevelWarn, "system-runner cannot tell whether nodes-agent "+offer.Version+" reaches the control service, as it does not reach it itself; nothing is put back")
}

func (a *NodesAgent) restore(ctx context.Context, offer agentOffer) {
	result := a.host.RestoreAgent(context.WithoutCancel(ctx), offer.SHA256)
	a.readAt = time.Time{}
	why := offer.Back + "; the old one was put back"
	switch {
	case result.OK():
		a.failed(ctx, offer, why)
	case result.ExitCode == agentBothFailed:
		a.failed(ctx, offer, why+" and does not stay up either")
	case result.ExitCode == NotPutBack:
		a.failed(ctx, offer, offer.Back+": "+notBack(result, "the old program"))
	case result.ExitCode == agentMoved: // a person stopped or replaced it: the next round reads which
		a.say(slog.LevelInfo, "system-runner did not put nodes-agent back: "+clip(result.Detail()))
	case result.ExitCode == agentNotStaged:
		a.failed(ctx, offer, offer.Back+"; the old one is not kept")
	default:
		a.say(slog.LevelWarn, fmt.Sprintf("system-runner could not put nodes-agent back: exit %d, %s", result.ExitCode, clip(result.Detail())))
	}
}

// notBack is the helper's own sentence about an old one that is not back (NotPutBack): the last line that it said, or
// that old could not be put back. What a tool said on the way is on stderr.
func notBack(result runner.DockerResult, old string) string {
	said := strings.TrimSpace(result.Stdout)
	if said = strings.TrimSpace(said[strings.LastIndex(said, "\n")+1:]); said == "" {
		return old + " could not be put back"
	}
	return said
}

// failed gives an offer up, and tells the control service at once.
func (a *NodesAgent) failed(ctx context.Context, offer agentOffer, reason string) {
	state := agentState{Failed: &AgentFailure{OfferedAt: offer.OfferedAt, Reason: clip(reason)}}
	a.save(state)
	a.log.Warn("system-runner could not update nodes-agent to " + offer.Version + ": " + reason)
	if installed, ok := a.host.ReadAgent(ctx); ok && installed.Why == "" {
		a.installed, a.readAt = installed, a.now()
		_, _ = a.ask(ctx, state)
	}
}

// clip makes one printable line of at most 200 characters, which the control service takes.
func clip(s string) string {
	line := []rune(strings.Join(strings.Fields(strings.Map(func(r rune) rune {
		if r < ' ' || r > '~' {
			return ' '
		}
		return r
	}, s)), " "))
	return string(line[:min(len(line), 200)])
}

func (a *NodesAgent) stateFile() string {
	return filepath.Join(a.stateDir, "nodes-agent", "state.json")
}

// load is the state; one that cannot be read is none.
func (a *NodesAgent) load() (s agentState) {
	raw, err := os.ReadFile(a.stateFile())
	if err != nil || json.Unmarshal(raw, &s) != nil {
		return agentState{}
	}
	return s
}

func (a *NodesAgent) save(s agentState) bool {
	raw, err := json.Marshal(s)
	if err == nil {
		err = statefile.WriteAtomic(a.stateFile(), raw, 0o600)
	}
	if err != nil {
		a.say(slog.LevelWarn, "system-runner could not save the state of its nodes-agent update: "+err.Error())
	}
	return err == nil
}

// hostTurn keeps the changes of the two network services of a host apart: while one is changed, and until it has shown
// whether it works, the other one stays. qits-node-tunnel is this runner's own way to the platform.
type hostTurn struct {
	mu   sync.Mutex
	last time.Time // the end of the last change of qits-node-tunnel; of a pause it is still to come
}

// now does a pause that an admin asks for, or nothing while an update of either service runs: whoever asks does not wait for that.
func (h *hostTurn) now(do func() runner.DockerResult) (runner.DockerResult, bool) {
	if !h.mu.TryLock() {
		return runner.DockerResult{}, false
	}
	defer h.mu.Unlock()
	return do(), true
}

// agentBegins reports whether the agent may be changed now. agentEnds has to follow.
func (h *hostTurn) agentBegins(now time.Time) bool {
	if !h.mu.TryLock() {
		return false
	}
	if !h.last.IsZero() && now.Sub(h.last) < AgentEvery {
		h.mu.Unlock()
		return false
	}
	return true
}

func (h *hostTurn) agentEnds() { h.mu.Unlock() }

// nodeHost is the node's side of qits-node-tunnel.
type nodeHost interface {
	TunnelHost
	FileHost
	// PauseTunnel stops the host's unit for so many minutes, or does nothing once it is later than latest: the helper's result.
	PauseTunnel(ctx context.Context, minutes int, latest time.Time) runner.DockerResult
}

// tunnelTurn is a host whose changes of qits-node-tunnel wait until the agent's round ends: at most twice AgentWatch and an
// installation, and no longer than an installation once the agent's schedule is closed. Reads and Leave do not wait.
type tunnelTurn struct {
	nodeHost
	turn *hostTurn
	now  func() time.Time
}

func (t tunnelTurn) change(do func() runner.DockerResult) runner.DockerResult {
	t.turn.mu.Lock()
	defer t.turn.mu.Unlock()
	defer func() {
		if now := t.now(); now.After(t.turn.last) { // a try during a pause does not make its end earlier
			t.turn.last = now
		}
	}()
	return do()
}

func (t tunnelTurn) Install(ctx context.Context, sha string) runner.DockerResult {
	return t.change(func() runner.DockerResult { return t.nodeHost.Install(ctx, sha) })
}

func (t tunnelTurn) InstallTunnel(ctx context.Context, sha string) runner.DockerResult {
	return t.change(func() runner.DockerResult { return t.nodeHost.InstallTunnel(ctx, sha) })
}

func (t tunnelTurn) RestoreTunnel(ctx context.Context) runner.DockerResult {
	return t.change(func() runner.DockerResult { return t.nodeHost.RestoreTunnel(ctx) })
}
