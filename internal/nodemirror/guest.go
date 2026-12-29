package nodemirror

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"qits.wohlben.eu/qits-integrations-golib/docker"
	"qits.wohlben.eu/qits-system-golib/protocol"

	"qits.wohlben.eu/qits-system-runner-godaemon/internal/buildplane"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/identity"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/leases/volumes"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/runner"
)

// The agent of nodes-control may run the mirror of the node in this runner's
// place (nodes-18): the same container name, addresses and kept data. One of
// the two manages it at a time, and docker's objects say which, so it holds
// over a restart of either, and without a service between them:
//
//   - The claim is a container with AgentLabel, named as the mirror, or that
//     with AgentNext or AgentBefore. While there is one, this runner is a guest:
//     it makes, starts, stops, replaces and resets no mirror and tells the
//     release steps nothing (tell.go), which the agent does. It goes on routing
//     its leases to the mirror that runs, and keeps its own wanted image here,
//     for the way back.
//   - The routing files of the workspaces are the agent's too when the claim has
//     RoutesLabel (nodes-80): it empties them before it stops the mirror. An agent
//     from before does not write them, so a guest goes on with it there.
//   - The answer is the volume GuestPurpose, whose labels name this runner's
//     version and the claim. The agent touches this runner's mirror only after
//     it: a pass that began before the claim is over then.
//   - The hold is the volume HoldPurpose, whose label says until when: the agent
//     is about to replace the mirror. No image build begins, and the routing stays.
//
// The way back needs no word: once the agent's containers are gone, the next
// look starts this runner's mirror. A runner from before this one leaves the
// agent's container alone too, as one that is not its own (buildplane.Foreign).
// docs/contract.md of nodes-control-goservice, "The mirror of a node", has the agent's side.

const (
	// AgentLabel is on each mirror container of the agent, its value what the container was made as.
	AgentLabel = "qits.nodes.mirror"
	// RoutesLabel is on the same containers of an agent that writes the routing files.
	RoutesLabel = "qits.nodes.mirror.routes"
	// AgentNext and AgentBefore end the names of the one that is to come, and of the one that was.
	AgentNext, AgentBefore = "-next", "-before"
	GuestPurpose           = "mirror-guest"
	// ClaimLabel is the ID of the container that the answer is to.
	ClaimLabel  = "qits.nodes.mirror.claim"
	HoldPurpose = "mirror-hold"
	// UntilLabel is the end of a hold, RFC 3339.
	UntilLabel = "qits.nodes.mirror.until"
	// HoldAhead is how far ahead the end of a hold may be to count.
	HoldAhead = 15 * time.Minute

	guestResets = "the agent of nodes-control runs the node mirror: reset it there, or switch it back first"
)

// guest is what this runner knows of an agent that has the mirror. on is under Area.mu, the rest is a pass's own.
type guest struct {
	on bool
	// routes: the agent writes the routing files.
	routes bool
	// looked: docker has said once whose the mirror is.
	looked bool
	// stamp is the mirror last seen.
	stamp string
	// answered is the claim that the answer names.
	answered string
}

func (a *Area) isGuest() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.guest.on
}

// agentRoutes is whether the agent writes the routing files, and not this runner.
func (a *Area) agentRoutes() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.guest.on && a.guest.routes
}

// claim is the ID of the agent's container that asks for an answer: the one to come before the one that
// runs, "" for none; routes whether its agent writes the routing files. known is false when docker did not say.
func (a *Area) claim(ctx context.Context) (id string, routes, known bool) {
	argv, err := a.docker.Argv.PsFiltered(true, []string{docker.LabelPresent(AgentLabel)}, "{{.ID}}|{{.Names}}|{{.Label \""+RoutesLabel+"\"}}")
	asked := a.run(ctx, argv, err)
	if !asked.OK() || asked.StdoutTruncated {
		return "", false, false
	}
	ids := map[string]string{}
	for _, line := range strings.Split(asked.Stdout, "\n") {
		if f := strings.Split(strings.TrimSpace(line), "|"); len(f) > 1 {
			ids[f[1]] = f[0]
			routes = routes || len(f) > 2 && f[2] != "" && f[2] != "<no value>"
		}
	}
	for _, name := range []string{a.container + AgentNext, a.container, a.container + AgentBefore} {
		if ids[name] != "" {
			return ids[name], routes, true
		}
	}
	return "", false, true
}

// unfinished is whether this runner is about to stop its mirror, or has just started another one: it ends that before it makes way.
func (a *Area) unfinished() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return !a.hold.since.IsZero() || !a.hold.reset.IsZero() ||
		a.trial.image != "" && a.trial.until.IsZero() && a.within(a.made, TrialMax)
}

// visits is a guest's pass, in the place of the reset and the reconcile.
func (a *Area) visits(ctx context.Context, claim string, routes bool, cfg protocol.NodeMirror, resets protocol.NodeMirrorResets) {
	if !a.isGuest() {
		a.log.Info("system-runner leaves the node mirror to the agent of nodes-control, which claimed it, and only routes its leases to it")
		a.settle()
		a.setTrial(trial{})
		a.tries = map[string]*resetTry{}
		a.guest.stamp, a.guest.answered = "", ""
		a.mu.Lock()
		a.guest.on = true
		a.mu.Unlock()
	}
	a.mu.Lock()
	if a.guest.routes = routes; routes {
		a.written, a.writtenArts = nil, nil // whoever has the mirror next writes them anew
		clear(a.writeAgain)
	}
	a.mu.Unlock()
	done := a.Applied()
	for _, r := range []struct {
		option       string
		asked, there int64
	}{{gitOption, resets.Git, done.Git}, {artifactsOption, resets.Artifacts, done.Artifacts}, {imagesOption, resets.Images, done.Images}} {
		if r.asked > r.there {
			a.resetIs(r.option, r.asked, guestResets)
		}
	}
	if cfg.Any() && Refusal(cfg) == "" {
		if !a.knowsMirror(ctx, cfg) {
			return
		}
	} else {
		a.setBuilt(nil)
		a.settle()
	}
	a.answer(ctx, claim)
}

// knowsMirror has the networks there, whose gateways the mirror binds, and takes the mirror that runs, whoever made it, for the
// configured one. false when docker did not say.
func (a *Area) knowsMirror(ctx context.Context, cfg protocol.NodeMirror) bool {
	seen := a.Mirror(ctx)
	if seen.Presence == buildplane.Unknown {
		return false
	}
	no := a.network.Ensure(ctx)
	if no == "" && cfg.Images {
		no = a.plane.EnsureNetwork(ctx)
	}
	if no != "" {
		a.log.Warn("system-runner does not know the addresses of the node mirror: " + no)
		return false
	}
	gateway, buildGateway := a.Gateway(ctx, a.network.Name()), ""
	if cfg.Images {
		buildGateway = a.Gateway(ctx, a.imagesNetwork)
	}
	if gateway == "" || cfg.Images && buildGateway == "" {
		return false
	}
	built := a.Desired(cfg, gateway, buildGateway)
	if seen.Presence == buildplane.Present {
		built.Stamp = seen.Stamp
		if a.guest.stamp != seen.Stamp {
			a.guest.stamp = seen.Stamp
			a.mu.Lock()
			a.made = a.env.Clock() // so the looks are close until it is routed (untilLook)
			a.mu.Unlock()
		}
	}
	a.mu.Lock()
	a.built, a.kept = &built, nil
	a.mu.Unlock()
	a.replacementHere(ctx, cfg)
	return true
}

// answer has the volume there that tells the agent of this runner's version, which leaves the mirror to the claim.
func (a *Area) answer(ctx context.Context, claim string) {
	if a.guest.answered == claim {
		if there, err := volumes.Exists(ctx, a.docker, a.guestVolume, a.askDeadline()); there || err != nil {
			return
		}
	}
	if kept := a.removeVolume(ctx, a.guestVolume); kept != "" {
		a.log.Warn("system-runner could not answer the agent's claim on the node mirror: " + kept)
		return
	}
	argv, err := a.docker.Argv.VolumeCreate(a.docker.Namespace, docker.VolumeSpec{Name: a.guestVolume},
		map[string]string{identity.VersionLabel(): a.env.Version, ClaimLabel: claim})
	if made := a.run(ctx, argv, err); !made.OK() {
		a.log.Warn("system-runner could not answer the agent's claim on the node mirror: " + made.Detail())
		return
	}
	a.guest.answered = claim
}

// leaves ends the visit: the mirror is this runner's again.
func (a *Area) leaves(ctx context.Context) {
	if !a.isGuest() {
		return
	}
	a.log.Info("system-runner has the node mirror back from the agent of nodes-control")
	a.removeVolume(ctx, a.guestVolume)
	a.settle()
	a.setBuilt(nil)
	a.told = told{tried: true} // the agent wrote the file since
	a.mu.Lock()
	a.guest = guest{looked: true}
	a.resetWaits = map[string]resetWait{}
	a.forgetReachesLocked()
	a.mu.Unlock()
}

// agentHolds is whether the agent is about to replace the mirror, or does it now. A hold that is not known is none.
func (a *Area) agentHolds(ctx context.Context) bool {
	argv, err := a.docker.Argv.VolumeInspectFormat(a.holdVolume, `{{index .Labels "`+UntilLabel+`"}}`)
	until, bad := time.Parse(time.RFC3339, strings.TrimSpace(a.run(ctx, argv, err).Stdout))
	now := a.env.Clock()
	return bad == nil && now.Before(until) && until.Sub(now) <= HoldAhead
}

// agents is the agent's mirror under the mirror's name; Foreign when that is not the agent's either. Docker's health
// check comes seconds after the start, so a mirror that says it is ready counts as healthy until that has said something.
func (a *Area) agents(ctx context.Context) Seen {
	argv, err := a.docker.Argv.InspectTypeContainerFormat(a.container, `{{index .Config.Labels "`+AgentLabel+
		`"}}|{{.State.Status}}|{{if .State.Health}}{{.State.Health.Status}}{{end}}`)
	inspected := a.run(ctx, argv, err)
	if !inspected.OK() {
		if buildplane.Gone(inspected) {
			return Seen{Presence: buildplane.Absent}
		}
		return Seen{Presence: buildplane.Unknown, Detail: inspected.Detail()}
	}
	parts := strings.SplitN(strings.TrimSpace(inspected.Stdout), "|", 3)
	if len(parts) != 3 || parts[0] == "" || parts[0] == "<no value>" {
		return Seen{Presence: buildplane.Foreign}
	}
	s := Seen{Presence: buildplane.Present, Stamp: parts[0], Status: parts[1], Health: strings.TrimSpace(parts[2])}
	a.mu.Lock()
	built := a.built
	a.mu.Unlock()
	if s.Status == "running" && s.Health == "starting" && built != nil && a.probe(ctx, "http://"+built.Gateway+":"+fmt.Sprint(Port)+Ready).OK {
		s.Health = "healthy"
	}
	return s
}

// guestTeardown leaves out what the agent has: its mirror, and the kept data of it.
func (a *Area) guestTeardown(items []runner.TeardownItem) []runner.TeardownItem {
	guest := a.isGuest()
	if !guest { // also a process that has not looked yet
		claim, _, known := a.claim(context.Background())
		guest = claim != "" || !known
	}
	if !guest {
		return items
	}
	agents := []string{a.container, a.stateVolume, a.artifactsVolume, a.imagesVolume, a.nodeGitVolume}
	items = slices.DeleteFunc(items, func(i runner.TeardownItem) bool { return slices.Contains(agents, i.Name) })
	return append(items, runner.TeardownItem{Kind: runner.TeardownVolume, Name: a.guestVolume})
}
