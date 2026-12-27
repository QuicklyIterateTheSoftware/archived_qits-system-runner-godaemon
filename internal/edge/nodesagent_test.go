package edge

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/qits-system-runner-godaemon/internal/runner"
)

var newAgent = []byte("a new agent")

// agentNode is a node and the control service in one, on a clock that only a pause moves.
type agentNode struct {
	at       time.Time
	on       InstalledAgent
	unread   bool
	result   runner.DockerResult // of an installation
	restored runner.DockerResult
	did      []string
	asked    []AgentAsk
	answer   func(n *agentNode, ask AgentAsk) (AgentAnswer, error)
	program  []byte
	loads    int
	dir      string
	paused   func(n *agentNode)
	agent    *NodesAgent
	log      *logBuffer
	turn     *hostTurn

	run    agentRun // of the agent on the machine
	looked int
	look   func(n *agentNode) bool // before each look; false when the machine does not answer
	mended runner.DockerResult
}

func (n *agentNode) LookAgent(context.Context) (agentLook, error) {
	n.looked++
	n.at = n.at.Add(time.Second)
	if n.look != nil && !n.look(n) {
		return agentLook{}, fmt.Errorf("exit 125, container %d is no container", n.looked)
	}
	if n.on.Why != "" {
		return agentLook{Why: n.on.Why}, nil
	}
	return agentLook{SHA256: n.on.SHA256, Run: n.run}, nil
}
func (n *agentNode) MendAgent(context.Context) runner.DockerResult {
	n.did = append(n.did, "mend")
	n.on = InstalledAgent{SHA256: buildA, Build: buildA}
	return n.mended
}

// started is a start by hand: systemd counts from 0.
func (n *agentNode) started() { n.run = agentRun{PID: n.run.PID + 1, Boot: "b1"} }

// restarts is a restart by systemd.
func (n *agentNode) restarts() { n.run.PID++; n.run.Restarts++ }

func (n *agentNode) ReadAgent(context.Context) (InstalledAgent, bool) { return n.on, !n.unread }
func (n *agentNode) InstallAgent(_ context.Context, sha, installed string) runner.DockerResult {
	n.did = append(n.did, "install")
	if installed != n.on.SHA256 {
		return failed(agentMoved, "moved")
	}
	if n.result.OK() || n.result.ExitCode == agentDockerDown {
		n.on = InstalledAgent{SHA256: sha, Build: buildB}
		n.started()
		result := n.result
		result.Stdout = fmt.Sprintf("started %d %d %s\n", n.run.PID, n.run.Restarts, n.run.Boot) + result.Stdout
		n.at = n.at.Add(20 * time.Second) // both units
		return result
	}
	return n.result
}
func (n *agentNode) UseOff(context.Context) runner.DockerResult { panic("only an admin asks for it") }
func (n *agentNode) RestoreAgent(context.Context, string) runner.DockerResult {
	n.did = append(n.did, "restore")
	if n.restored.OK() {
		n.on = InstalledAgent{SHA256: buildA, Build: buildA}
		n.started()
	}
	return n.restored
}
func (n *agentNode) Ask(_ context.Context, target string, ask AgentAsk) (AgentAnswer, error) {
	if target != "the-target" {
		return AgentAnswer{}, errors.New("another target")
	}
	n.asked = append(n.asked, ask)
	return n.answer(n, ask)
}
func (n *agentNode) Program(context.Context, string) ([]byte, error) {
	n.loads++
	if n.program == nil {
		return nil, errors.New("no download")
	}
	return n.program, nil
}

var offered = time.Date(2026, 12, 24, 9, 0, 0, 0, time.UTC)

// offers is the control service's usual answer: the new build for whoever has another one.
func offers(confirmed bool) func(*agentNode, AgentAsk) (AgentAnswer, error) {
	return func(_ *agentNode, ask AgentAsk) (AgentAnswer, error) {
		if ask.Installed == buildB {
			return AgentAnswer{State: "current", Confirmed: confirmed}, nil
		}
		at := offered
		return AgentAnswer{State: "install", Version: "2", Build: buildB, SHA256: Sha256(newAgent), OfferedAt: &at, ExpectReport: true}, nil
	}
}

func newAgentNode(t *testing.T) *agentNode {
	n := &agentNode{at: offered, on: InstalledAgent{SHA256: buildA, Build: buildA}, program: newAgent, answer: offers(true), dir: t.TempDir(), turn: &hostTurn{}}
	n.restart()
	return n
}

// restart is a new runner on the same node.
func (n *agentNode) restart() {
	log, buf := newLog()
	n.log = buf
	n.agent = NewNodesAgent("the-target", "linux-amd64", n.dir, n, n, func(context.Context) bool { return true }, n.turn,
		func() time.Time { return n.at }, func(ctx context.Context, d time.Duration) error {
			n.at = n.at.Add(d)
			if n.paused != nil {
				n.paused(n)
			}
			return ctx.Err()
		}, log)
}

func (n *agentNode) round() {
	n.agent.RoundSafely(n.agent.ctx)
	n.at = n.at.Add(AgentEvery)
}

func TestAChangedAgentIsInstalled(t *testing.T) {
	n := newAgentNode(t)
	n.round()
	eq(t, []string{"install"}, n.did)
	eq(t, AgentAsk{Platform: "linux-amd64", Installed: buildA, PlatformHost: true}, n.asked[0])
	eq(t, buildB, n.asked[len(n.asked)-1].Installed)
	check(t, !exists(filepath.Join(n.dir, StagedAgent)), "the staged program is removed")
	n.round()
	n.round()
	eq(t, []string{"install"}, n.did, "a release without a change restarts nothing")
	eq(t, 1, n.loads)
}

func TestAProofThatHeldIsLogged(t *testing.T) {
	const proof = "system-runner's proof of nodes-agent 2 took "
	n := newAgentNode(t)
	n.run = agentRun{PID: 41, Boot: "b1"}
	n.round()
	n.round()
	eq(t, 1, strings.Count(n.log.String(), proof), n.log.String())
	check(t, strings.Contains(n.log.String(), proof+"1m31s: before MainPID 42, NRestarts 0, after MainPID 42, NRestarts 0"), n.log.String())

	// a person restarts it in the middle: the proof takes longer, and is of another process
	n = newAgentNode(t)
	n.run = agentRun{PID: 41, Boot: "b1"}
	looks := 0
	n.paused = func(n *agentNode) {
		if looks++; looks == 3 {
			n.started()
		}
	}
	n.round()
	check(t, strings.Contains(n.log.String(), "before MainPID 42, NRestarts 0, after MainPID 43, NRestarts 0"), n.log.String())

	// one that did not hold is told as put back, and not as proven
	n = newAgentNode(t)
	n.paused = func(n *agentNode) { n.restarts() }
	n.round()
	eq(t, 0, strings.Count(n.log.String(), proof), n.log.String())
	eq(t, "MainPID 7, NRestarts not known", agentRun{PID: 7, Restarts: -1}.String())
}

func TestTheAgentIsLeftAlone(t *testing.T) {
	for _, why := range []string{"absent", "stopped"} {
		n := newAgentNode(t)
		n.on = InstalledAgent{Why: why}
		n.round()
		n.round()
		eq(t, 0, len(n.asked)+len(n.did)+n.loads, why)
		n.on = InstalledAgent{SHA256: buildA, Build: buildA} // a person joins it, or starts it again
		n.at = n.at.Add(AgentReadEvery)
		n.round()
		eq(t, []string{"install"}, n.did, why)
	}
	for name, answer := range map[string]func(*agentNode, AgentAsk) (AgentAnswer, error){
		"no node there": func(*agentNode, AgentAsk) (AgentAnswer, error) { return AgentAnswer{}, errNotANode },
		"not reachable": func(*agentNode, AgentAsk) (AgentAnswer, error) { return AgentAnswer{}, errors.New("no route") },
		"not its turn":  func(*agentNode, AgentAsk) (AgentAnswer, error) { return AgentAnswer{State: "wait", Reason: "nas"}, nil },
		"a new word":    func(*agentNode, AgentAsk) (AgentAnswer, error) { return AgentAnswer{State: "dance"}, nil },
	} {
		n := newAgentNode(t)
		n.answer = answer
		n.round()
		eq(t, 0, len(n.did)+n.loads, name)
	}
	n := newAgentNode(t)
	n.unread = true
	n.round()
	eq(t, 0, len(n.asked))
}

func TestAnAgentThatDoesNotStayUpIsNotTriedAgain(t *testing.T) {
	n := newAgentNode(t)
	n.result = failed(RolledBack, "rolled back")
	n.round()
	eq(t, []string{"install"}, n.did)
	last := n.asked[len(n.asked)-1]
	check(t, last.Failed != nil && last.Failed.OfferedAt.Equal(offered) && strings.Contains(last.Failed.Reason, "did not stay up"), "it is told at once")
	n.restart()
	n.round()
	n.round()
	eq(t, []string{"install"}, n.did, "nor by the next runner")

	// An admin says to try again: a new offer.
	offered = offered.Add(time.Hour)
	defer func() { offered = offered.Add(-time.Hour) }()
	n.result = ok("updated")
	n.round()
	eq(t, []string{"install", "install"}, n.did)
	n.round()
	check(t, n.asked[len(n.asked)-1].Failed == nil, "the failure is over")
}

// The new agent is up, but its service for containers is not: installed all the same, and watched as such.
func TestAnAgentWhoseServiceForContainersDoesNotStayUpIsInstalled(t *testing.T) {
	const said = "updated; the service for containers did not stay up and was taken off"
	n := newAgentNode(t)
	n.result = runner.DockerResult{ExitCode: agentDockerDown, Stdout: said + "\n", Stderr: "Job failed\n"}
	n.round()
	eq(t, []string{"install"}, n.did)
	eq(t, buildB, n.asked[len(n.asked)-1].Installed)
	check(t, n.asked[len(n.asked)-1].Failed == nil, "not reported as failed")
	eq(t, agentState{}, n.agent.load())
	check(t, strings.Contains(n.log.String(), "level=WARN msg=\"system-runner updated nodes-agent to 2, but its service for containers did not stay up: "+said+"\""), n.log.String())
	check(t, strings.Contains(n.log.String(), "it reaches the control service"), "confirmed like any other")
	check(t, !strings.Contains(n.log.String(), "could not update"), n.log.String())
	n.round()
	eq(t, []string{"install"}, n.did)

	// One that does not reach the control service is put back as any other.
	n = newAgentNode(t)
	n.answer = offers(false)
	n.result = runner.DockerResult{ExitCode: agentDockerDown, Stdout: said}
	n.round()
	eq(t, []string{"install", "restore"}, n.did)

	// One that is silent by nature is not watched; the next node need not wait.
	n = newAgentNode(t)
	n.answer = func(n *agentNode, ask AgentAsk) (AgentAnswer, error) {
		a, err := offers(false)(n, ask)
		a.ExpectReport = false
		return a, err
	}
	n.result = runner.DockerResult{ExitCode: agentDockerDown, Stdout: said}
	n.round()
	eq(t, []string{"install"}, n.did)
	eq(t, buildB, n.asked[len(n.asked)-1].Installed)
	eq(t, agentState{}, n.agent.load())
}

func TestAnAgentThatDoesNotReachTheServiceIsPutBack(t *testing.T) {
	n := newAgentNode(t)
	n.answer = offers(false)
	n.round()
	eq(t, []string{"install", "restore"}, n.did)
	eq(t, buildA, n.on.Build)
	check(t, n.asked[len(n.asked)-1].Failed != nil)
	n.round()
	eq(t, []string{"install", "restore"}, n.did)
}

func TestAnOldAgentThatIsNotBackIsReportedAsSuch(t *testing.T) {
	const said = "the new agent did not stay up, and the old program could not be put back: the new one is still installed"
	last := func(n *agentNode) string {
		f := n.asked[len(n.asked)-1].Failed
		if f == nil {
			t.Fatal("the control service was not told")
		}
		return f.Reason
	}
	n := newAgentNode(t)
	n.result = runner.DockerResult{ExitCode: NotPutBack, Stdout: "a word before\n" + said + "\n", Stderr: "mv: no\n"}
	n.round()
	eq(t, said, last(n))

	n = newAgentNode(t)
	n.answer = offers(false)
	n.restored = runner.DockerResult{ExitCode: NotPutBack, Stdout: said, Stderr: "mv: no\n"}
	n.round()
	eq(t, "the new agent did not reach the control service, which this machine's runner did: "+said, last(n))
	check(t, !strings.Contains(last(n), "was put back"))

	n = newAgentNode(t)
	n.result = failed(NotPutBack, "")
	n.round()
	eq(t, "the old program could not be put back", last(n))
}

func TestAnOutagePutsNothingBack(t *testing.T) {
	n := newAgentNode(t)
	down := false
	n.answer = func(n *agentNode, ask AgentAsk) (AgentAnswer, error) {
		if down {
			return AgentAnswer{}, errors.New("no route")
		}
		return offers(false)(n, ask)
	}
	n.paused = func(n *agentNode) { down = n.agent.load().Installing.Proven }
	n.round()
	for range 5 {
		n.round()
	}
	eq(t, []string{"install"}, n.did)

	// Reached only now and then: never two minutes without a break.
	i := 0
	n.paused = func(*agentNode) { i++; down = i%6 == 0 }
	down = false
	n.round()
	eq(t, []string{"install"}, n.did)

	// The runner is replaced meanwhile. The service is back, and has heard of the agent.
	n.restart()
	n.paused, n.answer = nil, offers(true)
	n.round()
	eq(t, []string{"install"}, n.did)
	eq(t, agentState{}, n.agent.load())
}

func TestTheNextRunnerGoesOnWithTheWatch(t *testing.T) {
	n := newAgentNode(t)
	n.answer = offers(false)
	n.paused = func(n *agentNode) {
		if n.agent.load().Installing.Proven {
			n.agent.Close()
		}
	}
	n.round()
	eq(t, []string{"install"}, n.did)
	n.paused = nil
	n.restart()
	n.round()
	eq(t, []string{"install", "restore"}, n.did)
}

func TestAnAgentThatWasSilentBeforeIsNotJudgedByItsSilence(t *testing.T) {
	n := newAgentNode(t)
	n.answer = func(n *agentNode, ask AgentAsk) (AgentAnswer, error) {
		a, err := offers(false)(n, ask)
		a.ExpectReport = false
		return a, err
	}
	n.round()
	n.round()
	eq(t, []string{"install"}, n.did)
}

func TestWhatCannotBeInstalled(t *testing.T) {
	n := newAgentNode(t)
	n.program = []byte("another program")
	n.round()
	n.program = nil
	n.round()
	eq(t, 0, len(n.did), "no other program than the offered one")
	eq(t, agentState{}, n.agent.load())

	// Nothing changed on the host: again, but not for ever.
	n = newAgentNode(t)
	n.result = failed(agentNotStaged, "no space left")
	for range 6 {
		n.round()
	}
	eq(t, []string{"install", "install", "install"}, n.did)
	check(t, strings.Contains(n.agent.load().Failed.Reason, "no space left"))

	// An installation without a known end.
	n = newAgentNode(t)
	n.result = timedOut()
	for range 6 {
		n.round()
	}
	eq(t, []string{"install", "install", "install"}, n.did)
	check(t, n.agent.load().Failed != nil)

	n = newAgentNode(t)
	n.result = failed(agentNoProgram, "")
	n.round()
	n.round()
	eq(t, []string{"install"}, n.did)

	// Replaced by a person since it was read.
	n = newAgentNode(t)
	n.result = failed(agentMoved, "moved")
	n.round()
	check(t, n.agent.load().Failed == nil)
}

func TestTheTunnelAndTheAgentTakeTurns(t *testing.T) {
	n := newAgentNode(t)
	tunnel := tunnelTurn{nodeHost: &turnHost{during: func() { n.agent.RoundSafely(bg) }}, turn: n.turn, now: func() time.Time { return n.at }}
	for name, change := range map[string]func(){
		"Install": func() { tunnel.Install(bg, "") }, "InstallTunnel": func() { tunnel.InstallTunnel(bg, "") }, "RestoreTunnel": func() { tunnel.RestoreTunnel(bg) },
		"PauseTunnel": func() { tunnel.PauseTunnel(bg, 1) },
	} {
		change()
		n.agent.RoundSafely(bg)
		eq(t, 0, len(n.asked), "not while the tunnel changes, nor right after: "+name)
	}
	n.at = n.at.Add(AgentEvery)

	// The tunnel's change waits for the agent's round, and Close ends the wait of that.
	n.answer = offers(false)
	changed := make(chan struct{})
	n.paused = func(n *agentNode) {
		n.paused = nil
		go func() {
			(tunnelTurn{nodeHost: &turnHost{}, turn: n.turn, now: func() time.Time { return offered }}).Install(bg, "")
			close(changed)
		}()
		select {
		case <-changed:
			t.Error("the tunnel changed during the agent's round")
		case <-time.After(50 * time.Millisecond):
		}
		n.agent.Close()
	}
	n.agent.RoundSafely(n.agent.ctx)
	select {
	case <-changed:
	case <-time.After(5 * time.Second):
		t.Fatal("the tunnel waits on")
	}
}

type turnHost struct {
	nodeHost
	during func()
}

func (h *turnHost) do() runner.DockerResult {
	if h.during != nil {
		h.during()
	}
	return ok("")
}
func (h *turnHost) Install(context.Context, string) runner.DockerResult       { return h.do() }
func (h *turnHost) InstallTunnel(context.Context, string) runner.DockerResult { return h.do() }
func (h *turnHost) RestoreTunnel(context.Context) runner.DockerResult         { return h.do() }
func (h *turnHost) PauseTunnel(context.Context, int) runner.DockerResult      { return h.do() }

func TestTheURLOfTheControlService(t *testing.T) {
	for in, want := range map[string]string{
		"https://system.qits.example.eu":      "https://nodes.example.eu",
		"https://system.qits.example.eu:8443": "https://nodes.example.eu:8443",
		"http://system.qits.example.eu":       "", "https://qits.example.eu": "", "https://other.qits.example.eu": "", "": "",
	} {
		eq(t, want, NodesURL(in), in)
	}
}

func TestTheControlServiceIsAsked(t *testing.T) {
	var status int
	var body string
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/nodes/api/nodes/t1/agent-update":
			raw, _ := io.ReadAll(r.Body)
			var ask map[string]any
			_ = json.Unmarshal(raw, &ask)
			_, failed := ask["failed"]
			if r.Method != http.MethodPost || r.Header.Get("Authorization") != "Bearer b" || r.Header.Get("Content-Type") != "application/json" || !failed {
				t.Errorf("%s %s", r.Method, raw)
			}
			if status == http.StatusFound {
				w.Header().Set("Location", "/elsewhere")
			}
			w.WriteHeader(status)
			_, _ = io.WriteString(w, body)
		case "/join/nodes-agent/linux-amd64":
			if r.Header.Get("Authorization") != "" {
				t.Error("the bearer went with the download")
			}
			_, _ = w.Write(newAgent)
		default:
			t.Error("asked for " + r.URL.Path)
		}
	}))
	defer srv.Close()
	s := NewHTTPAgentService(srv.URL, func(context.Context) (string, error) { return "b", nil })
	s.client.Transport = srv.Client().Transport
	for _, c := range []struct {
		status int
		body   string
		err    string
	}{
		{200, `{"state":"wait","version":null,"build":null,"sha256":null,"offeredAt":null,"expectReport":false,"confirmed":false,"reason":"x"}`, ""},
		{200, `{"state":"install","version":"1","build":null,"sha256":null,"offeredAt":null}`, "names no program"},
		{200, `hello`, "not the JSON"}, {404, `{"code":"unknown-node"}`, errNotANode.Error()}, {404, `no page`, "404"},
		{503, `{"code":"unavailable"}`, "503"}, {302, ``, "302"}, {200, strings.Repeat(" ", 65<<10), "more than"},
	} {
		status, body = c.status, c.body
		_, err := s.Ask(bg, "t1", AgentAsk{})
		check(t, (err == nil) == (c.err == "") && (err == nil || strings.Contains(err.Error(), c.err)), c, err)
	}
	got, err := s.Program(bg, "linux-amd64")
	check(t, err == nil && string(got) == string(newAgent))

	s.Base = strings.Replace(srv.URL, "https", "http", 1)
	_, err = s.Ask(bg, "t1", AgentAsk{})
	check(t, err != nil && strings.Contains(err.Error(), "non-https"))
}

func TestAnUnreadableStateIsNone(t *testing.T) {
	n := newAgentNode(t)
	if err := os.MkdirAll(filepath.Dir(n.agent.stateFile()), 0o700); err != nil {
		t.Fatal(err)
	}
	write(t, n.agent.stateFile(), "{")
	n.round()
	eq(t, []string{"install"}, n.did)
	eq(t, strings.Repeat("x", 200), clip("\x1b"+strings.Repeat("x", 300)))
}

// askedNew is how often the control service was told that the new build is installed, which lets the next node go on.
func (n *agentNode) askedNew() (times int) {
	for _, ask := range n.asked {
		if ask.Installed == buildB {
			times++
		}
	}
	return times
}

func TestAnAgentThatSystemdRestartsIsPutBack(t *testing.T) {
	after := func(d time.Duration, do func(n *agentNode)) func(n *agentNode) bool {
		var from time.Time
		done := false
		return func(n *agentNode) bool {
			if from.IsZero() {
				from = n.at
			}
			if !done && n.at.Sub(from) >= d {
				done = true
				do(n)
			}
			return true
		}
	}
	for name, look := range map[string]func(n *agentNode) bool{
		"at once, before the first look": after(0, (*agentNode).restarts),
		"by the watchdog":                after(40*time.Second, (*agentNode).restarts),
		"late":                           after(68*time.Second, (*agentNode).restarts),
		"looked at in between": after(40*time.Second, func(n *agentNode) {
			n.run.PID = 0
			n.look = func(n *agentNode) bool { n.run.PID, n.run.Restarts, n.look = 99, 1, nil; return true }
		}),
		"it does not come back":              after(40*time.Second, func(n *agentNode) { n.run.PID = 0 }),
		"a systemd that does not count them": after(0, func(n *agentNode) { n.run.Restarts = -1; n.run.PID++ }),
		"after a person restarted it": after(40*time.Second, func(n *agentNode) {
			n.started()
			n.look = after(40*time.Second, (*agentNode).restarts)
		}),
	} {
		t.Run(name, func(t *testing.T) {
			n := newAgentNode(t)
			n.look = look
			n.round()
			eq(t, []string{"install", "restore"}, n.did)
			eq(t, buildA, n.on.Build)
			eq(t, 0, n.askedNew(), "the next node waits")
			last := n.asked[len(n.asked)-1]
			check(t, last.Failed != nil && strings.Contains(last.Failed.Reason, "within 90 seconds; the old one was put back"), last)
			n.restart()
			n.round()
			eq(t, []string{"install", "restore"}, n.did, "not tried again")
		})
	}
}

func TestTheNextNodeWaitsForTheProofAndNotForLong(t *testing.T) {
	for _, report := range []bool{true, false} {
		n := newAgentNode(t)
		var told time.Time
		n.answer = func(n *agentNode, ask AgentAsk) (AgentAnswer, error) {
			if ask.Installed == buildB && told.IsZero() {
				told = n.at
			}
			a, err := offers(true)(n, ask)
			a.ExpectReport = report
			return a, err
		}
		began := n.at
		n.round()
		eq(t, []string{"install"}, n.did)
		check(t, !told.IsZero(), "told in the same round")
		took := told.Sub(began)
		check(t, took >= AgentProof && took <= 2*time.Minute, took)
		eq(t, agentState{}, n.agent.load())
	}
}

// Nothing of the proof needs the platform.
func TestABadAgentIsPutBackWithoutTheControlService(t *testing.T) {
	n := newAgentNode(t)
	n.answer = func(n *agentNode, ask AgentAsk) (AgentAnswer, error) {
		if len(n.did) > 0 {
			return AgentAnswer{}, errors.New("no route")
		}
		return offers(true)(n, ask)
	}
	n.look = func(n *agentNode) bool { n.restarts(); return true }
	n.round()
	eq(t, []string{"install", "restore"}, n.did)
	n.answer = offers(true)
	n.round()
	check(t, n.asked[len(n.asked)-1].Failed != nil, "told when it is back")
}

func TestWhatIsNoFaultOfTheNewAgent(t *testing.T) {
	for name, do := range map[string]func(n *agentNode){
		"a person restarts it": (*agentNode).started,
		"the machine sleeps, and the watchdog ends it": func(n *agentNode) {
			n.at = n.at.Add(8 * time.Hour)
			n.restarts()
		},
		"the machine boots": func(n *agentNode) { n.run = agentRun{PID: 7, Restarts: 1, Boot: "b2"} },
	} {
		t.Run(name, func(t *testing.T) {
			n := newAgentNode(t)
			var at time.Time
			n.look = func(n *agentNode) bool {
				if n.looked == 6 {
					do(n)
					at = n.at
					eq(t, 0, n.askedNew())
				}
				return true
			}
			var told time.Time
			n.answer = func(n *agentNode, ask AgentAsk) (AgentAnswer, error) {
				if ask.Installed == buildB && told.IsZero() {
					told = n.at
				}
				return offers(true)(n, ask)
			}
			n.round()
			n.round()
			eq(t, []string{"install"}, n.did)
			check(t, !at.IsZero() && told.Sub(at) >= AgentProof, "the time begins anew", told.Sub(at))
			eq(t, agentState{}, n.agent.load())
		})
	}

	// A person stops it: left alone, and the proof goes on when it is started again.
	n := newAgentNode(t)
	here := n.on
	n.look = func(n *agentNode) bool {
		if n.looked == 3 {
			here, n.on = n.on, InstalledAgent{Why: "stopped"}
		}
		return true
	}
	n.round()
	n.round()
	eq(t, []string{"install"}, n.did)
	eq(t, 0, n.askedNew())
	n.on, n.look = here, func(n *agentNode) bool { n.restarts(); return true }
	n.started()
	n.round()
	eq(t, []string{"install", "restore"}, n.did)

	// The machine sleeps between two rounds of one runner.
	n = newAgentNode(t)
	n.look = func(n *agentNode) bool { return n.looked < 3 }
	n.round()
	n.at = n.at.Add(8 * time.Hour)
	n.restarts()
	n.look = nil
	n.round()
	eq(t, []string{"install"}, n.did)
	eq(t, agentState{}, n.agent.load())

	// Looks without an answer prove nothing.
	n = newAgentNode(t)
	n.look = func(*agentNode) bool { return false }
	n.round()
	n.round()
	eq(t, []string{"install"}, n.did)
	eq(t, 0, n.askedNew())
	const warning = "could not look at nodes-agent 2, whose update waits for that: exit 125, container "
	eq(t, 1, strings.Count(n.log.String(), warning), "once, not at every look")
	check(t, strings.Contains(n.log.String(), "level=WARN msg=\"system-runner "+warning+"1 is no container"), n.log.String())
	eq(t, 1, strings.Count(n.log.String(), "level=WARN"), n.log.String())
	n.look = func(n *agentNode) bool { n.look = func(*agentNode) bool { return false }; return true }
	n.round()
	eq(t, 2, strings.Count(n.log.String(), warning), "again after one that worked")
}

func TestTheNextRunnerGoesOnWithTheProof(t *testing.T) {
	stop := func(t *testing.T) *agentNode {
		n := newAgentNode(t)
		n.paused = func(n *agentNode) { n.agent.Close() }
		n.round()
		eq(t, []string{"install"}, n.did)
		eq(t, 0, n.askedNew())
		n.paused = nil
		n.restart()
		return n
	}
	n := stop(t)
	n.at = n.at.Add(30*time.Second - AgentEvery) // the next runner is there soon
	n.restarts()
	n.round()
	eq(t, []string{"install", "restore"}, n.did)
	eq(t, 0, n.askedNew())

	// Nobody looked for long, and the machine may have slept: one restart in that time says nothing, one more does.
	n = stop(t)
	n.restarts()
	n.round()
	eq(t, []string{"install"}, n.did)
	eq(t, agentState{}, n.agent.load())
	n = stop(t)
	n.restarts()
	from := n.looked
	n.look = func(n *agentNode) bool {
		if n.looked == from+4 {
			n.restarts()
		}
		return true
	}
	n.round()
	eq(t, []string{"install", "restore"}, n.did)
	eq(t, 0, n.askedNew())

	n = stop(t)
	looked, began := n.looked, n.at
	n.answer = func(n *agentNode, ask AgentAsk) (AgentAnswer, error) {
		check(t, n.at.Sub(began) >= AgentProof, "asked before the proof")
		return offers(true)(n, ask)
	}
	n.round()
	check(t, n.looked > looked+5)
	eq(t, []string{"install"}, n.did)
	eq(t, agentState{}, n.agent.load())
}

// The runner is ended while the old agent is put back, and does not hear of the result.
func TestTheNextRunnerDoesNotInstallABadAgentAgain(t *testing.T) {
	for _, back := range []bool{true, false} {
		n := newAgentNode(t)
		n.look = func(n *agentNode) bool { n.restarts(); return true }
		n.restored = timedOut()
		n.round()
		if back {
			n.on = InstalledAgent{SHA256: buildA, Build: buildA}
		}
		n.restart()
		n.restored = ok("restored")
		n.round()
		want := []string{"install", "restore"}
		if !back {
			want = append(want, "restore")
		}
		eq(t, want, n.did)
		check(t, n.agent.load().Failed != nil)
		n.round()
		eq(t, want, n.did)
	}
}

func TestAnUpdateThatWasCutOffIsMendedAndTriedAgain(t *testing.T) {
	n := newAgentNode(t)
	n.result = timedOut()
	n.round()
	n.on, n.result = InstalledAgent{Why: agentHalf}, ok("updated")
	n.restart()
	n.round()
	eq(t, []string{"install", "mend", "install"}, n.did)
	eq(t, agentState{}, n.agent.load())
}
