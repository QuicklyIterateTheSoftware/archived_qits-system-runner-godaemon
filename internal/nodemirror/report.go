package nodemirror

import (
	"context"
	"fmt"
	"os"
	"regexp"
	"strings"
	"sync"
	"time"

	"qits.wohlben.eu/qits-system-golib/protocol"

	"qits.wohlben.eu/qits-system-runner-godaemon/internal/identity"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/leases/names"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/runner"
)

// Checks is "nodeMirror": read-only, one docker inspect and no container
// (qits-4386 part 3), always ok. Java: TargetHealthChecks.nodeMirror.
func (a *Area) Checks() []runner.HealthCheck {
	return []runner.HealthCheck{runner.HealthCheckFunc{CheckName: "nodeMirror", Fn: func(ctx context.Context) runner.CheckResult {
		return a.Check(ctx, a.current())
	}}}
}

// Check is the nodeMirror check for cfg.
func (a *Area) Check(ctx context.Context, cfg *protocol.NodeMirror) runner.CheckResult {
	data := a.Report(ctx, cfg)
	option := "off"
	if data["option"] == true {
		option = "on"
	}
	detail := "node mirror " + option + ", " + data["container"].(string) + " " + data["state"].(string) +
		", git routed to " + data["routing"].(string)
	if arts := data["artifacts"].(map[string]any); arts["on"] == true {
		if arts["routed"] == true {
			detail += ", artifacts routed to the mirror"
		} else {
			detail += ", artifacts not routed"
		}
	}
	if images := data["images"].(map[string]any); images["on"] == true {
		if images["ready"] == true {
			detail += ", images ready"
		} else {
			detail += ", images not ready"
		}
		if images["builder"] == true {
			detail += ", the builder pulls through it"
		} else {
			detail += ", not in the builder's toml"
		}
	}
	if data["manager"] == "agent" {
		detail += ", run by the agent of nodes-control"
	}
	if failed, ok := data["failedImage"].(map[string]any); ok {
		detail += fmt.Sprintf(", %s did not serve, %s: the image before runs until %s", failed["image"], failed["why"], failed["until"])
	}
	if waits, ok := data["replacement"].(map[string]any); ok {
		detail += fmt.Sprintf(", to be replaced since %s in an idle moment, steps go on until %s, now %s", waits["since"], waits["until"], waits["waits"])
	}
	if hold, ok := data["hold"].(map[string]any); ok {
		detail += fmt.Sprintf(", to be stopped since %s, no release step and no image build starts while %s", hold["since"], hold["waits"])
	}
	if waits, ok := data["resetWaits"].(map[string]any); ok {
		for _, option := range []string{"git", "artifacts", "images"} {
			if w, ok := waits[option].(map[string]any); ok {
				detail += fmt.Sprintf(", the reset of its %s is not done since %s: %s", option, w["since"], w["waits"])
			}
		}
	}
	return runner.CheckResult{OK: true, Detail: detail, Data: data}
}

// Report is the check's data: {option, container, state, health, stamp,
// configuredStamp, gateway, routing, artifacts, images, resets}, plus probe
// {git, artifacts}: the last probe of each part, reached, unreachable or
// unknown (timed out). routing is mirror, githost, unreachable, unwritten, or
// unknown (timed out) while the last git probe timed out and the file names
// no mirror. A mirror that is to go while something reads through it has
// replacement {since, until, waits}: until when it holds nothing up, and what for. An
// image that did not serve is failedImage {image, until, why}: when it is tried again.
// While release steps and image builds wait for the mirror's end there is hold
// {since, waits}: since when, and what for. A reset that is asked for and not
// done is in resetWaits, by git, artifacts and images: {generation, since, waits}.
func (a *Area) Report(ctx context.Context, cfg *protocol.NodeMirror) map[string]any {
	seen := a.Mirror(ctx)
	wanted := off()
	if cfg != nil {
		wanted = *cfg
	}
	applied := a.Applied()
	gateway := a.ImageCacheGateway(&wanted)
	a.mu.Lock()
	defer a.mu.Unlock()
	last := a.built
	data := map[string]any{
		"option":    wanted.Git,
		"container": a.container,
		"state":     seen.State(),
		"health":    nilIfEmpty(seen.Health),
		"stamp":     nilIfEmpty(seen.Stamp),
	}
	data["configuredStamp"], data["gateway"] = nil, nil
	if last != nil {
		data["configuredStamp"], data["gateway"] = last.Stamp, last.Gateway
	}
	written, writtenArts := a.written, a.writtenArts
	if a.guest.on && a.guest.routes { // the agent writes them; what this runner knows is where its own leases go
		arts := a.leaseArtifacts["QITS_MAVEN_REPOSITORY_URL"]
		written, writtenArts = &a.leaseGit, &arts
	}
	switch {
	case written == nil && a.gitReach.last != unknownTimedOut:
		data["routing"] = "unwritten"
	case written != nil && *written != "":
		data["routing"] = "mirror"
	case a.gitReach.last == unknownTimedOut:
		data["routing"] = unknownTimedOut
	case a.gitReach.unreachable:
		data["routing"] = "unreachable"
	default:
		data["routing"] = "githost"
	}
	key := ""
	runs := a.ofLocked(seen.Stamp) // the kept mirror while the wanted one's image is not here (qits-5049)
	if runs != nil {
		key = runs.Stamp + "@" + runs.Gateway
	}
	current := runs != nil && runs.Stamp == seen.Stamp && seen.Healthy()
	data["artifacts"] = map[string]any{
		"on":     wanted.Artifacts,
		"ready":  wanted.Artifacts && current && key == a.artifactsReach.reachedFor,
		"routed": writtenArts != nil && *writtenArts != "",
	}
	var buildGateway any
	if last != nil && last.BuildGateway != "" {
		buildGateway = last.BuildGateway
	}
	data["images"] = map[string]any{
		"on":           wanted.Images,
		"ready":        wanted.Images && current && runs.BuildGateway != "",
		"buildGateway": buildGateway,
		"volume":       a.imagesVolume,
		"builder":      gateway != "" && wanted.Images,
	}
	data["probe"] = map[string]any{"git": nilIfEmpty(a.gitReach.last), "artifacts": nilIfEmpty(a.artifactsReach.last)}
	data["resets"] = map[string]any{"git": applied.Git, "artifacts": applied.Artifacts, "images": applied.Images}
	if a.guest.on {
		data["manager"] = "agent"
	}
	if len(a.resetWaits) > 0 {
		waits := map[string]any{}
		for option, w := range a.resetWaits {
			waits[resetNames[option]] = map[string]any{"generation": w.generation, "since": w.since.UTC().Format(time.RFC3339), "waits": w.why}
		}
		data["resetWaits"] = waits
	}
	if t := a.trial; !t.until.IsZero() {
		data["failedImage"] = map[string]any{"image": t.image, "until": t.until.UTC().Format(time.RFC3339), "why": t.why}
	}
	if w := &a.wait; !w.since.IsZero() && w.waits != "" {
		data["replacement"] = map[string]any{"since": w.since.UTC().Format(time.RFC3339),
			"until": w.until.UTC().Format(time.RFC3339), "waits": w.waits}
	}
	if a.holdingLocked() {
		since, waits := a.hold.since, a.wait.waits
		if !a.within(since, a.hold.most) {
			since, waits = a.hold.reset, a.hold.resetWaits
		}
		data["hold"] = map[string]any{"since": since.UTC().Format(time.RFC3339), "waits": waits}
	}
	return data
}

func nilIfEmpty(s string) any {
	if s == "" {
		return nil
	}
	return s
}

// --- NodeImages, the runner's own image ----------------------------------------------------------

// ensureImage is "" when image is here (already, or pulled now), else why not.
// Never a pull of an image that is already here. Java: NodeImages.ensure.
func (a *Area) ensureImage(ctx context.Context, image string) string {
	if a.Present(ctx, image) {
		return ""
	}
	return a.pullImage(ctx, image)
}

// pulling is the pull of a replacement's image, on a goroutine of its own.
type pulling struct {
	image  string
	cancel context.CancelFunc
	// done is closed when the pull ended; why, read after it, is "" for one that worked.
	done chan struct{}
	why  string
	// said is the causes logged for this image.
	said map[string]bool
	// seen is when a pass first saw the end of a damaged image's pull.
	seen time.Time
}

func (p *pulling) over() bool {
	select {
	case <-p.done:
		return true
	default:
		return false
	}
}

const (
	// DamagedLooks is how many errors of docker's own in a row, the first at least DamagedFor ago, have an
	// image count as not here: the looks are 2 s apart after a swap, so neither is enough alone.
	DamagedLooks = 3
	DamagedFor   = time.Minute
	// DamagedPause is the time from the end of such an image's pull to its next one, while the error stays.
	DamagedPause = 5 * time.Minute
)

// damaged counts docker's own errors about one image, as "content digest … not found" (qits-5623).
type damaged struct {
	image string
	since time.Time // the first one
	looks int
}

// lasts is whether answer about image is one more such error, and they have
// lasted. Any other answer begins the count anew, silence too.
func (d *damaged) lasts(image string, answer runner.Answer, clock func() time.Time) bool {
	if answer != runner.AnswerError {
		*d = damaged{}
		return false
	}
	now := clock()
	if d.image != image {
		*d = damaged{image: image, since: now}
	}
	d.looks++
	return d.looks >= DamagedLooks && now.Sub(d.since) >= DamagedFor
}

// clientPort is the runner's own port in a network error, another one at every attempt.
var clientPort = regexp.MustCompile(`:[0-9]+->`)

// replacementHere is whether cfg's image is on the node, asked before the old
// mirror is touched (qits-5049). While it is not, one pull of it runs beside
// the passes, started again by the first pass after it failed; a pull of an
// image no longer wanted ends. Never waits for a pull. What starts one is
// docker's word that there is no such image, or an error of its own that lasts:
// the image is damaged, and its pull is repeated after DamagedPause only
// (qits-5623). Until it has lasted, and whenever docker is silent, nothing
// changes (qits-5579).
func (a *Area) replacementHere(ctx context.Context, cfg protocol.NodeMirror) bool {
	image, last := str(cfg.Image), a.pulling
	if last != nil && last.image != image {
		last.cancel()
		a.pulling, last = nil, nil
	}
	over := last != nil && last.over() // before docker is asked, so that its answer is of after the pull
	argv, err := a.docker.Argv.ImageInspectFormat(image, "{{.Id}}")
	asked := a.run(ctx, argv, err)
	lasts := a.damaged.lasts(image, asked.Answer(), a.env.Clock)
	if !asked.OK() && !runner.Absent(asked) && !lasts {
		a.unanswered()
		a.log.Warn(fmt.Sprintf("system-runner does not know whether its node mirror's image %s is here: %s", image, names.Brief(asked.Detail())))
		return false
	}
	if asked.OK() {
		if last != nil && len(last.said) > 0 {
			a.log.Info(fmt.Sprintf("system-runner has its node mirror's image %s now", image))
		}
		if over {
			a.pulling = nil // it did its work: a damage that comes later has its own
		}
		return true
	}
	said := map[string]bool{}
	again := "at every look"
	if lasts {
		again = "every " + minutes(DamagedPause)
	}
	switch {
	case last == nil && lasts:
		a.log.Info(fmt.Sprintf("system-runner pulls its node mirror's image %s, as docker cannot read the one it has; the mirror that runs stays until it can: %s",
			image, names.Brief(asked.Detail())))
	case last == nil:
		a.log.Info(fmt.Sprintf("system-runner pulls its node mirror's image %s; the mirror that runs stays until it is here", image))
	case !over:
		return false
	default:
		said = last.said
		why := last.why
		if why == "" {
			why = "docker does not have it after its pull"
			if lasts {
				why = "docker cannot read it after its pull: " + asked.Detail()
			}
		}
		why = names.Brief(redact(why, cfg))
		if cause := clientPort.ReplaceAllString(why, "->"); !said[cause] {
			said[cause] = true
			a.log.Warn(fmt.Sprintf("system-runner could not pull its node mirror's image %s, so the mirror that runs stays"+
				" and it tries again %s: %s", image, again, why))
		}
		if lasts {
			now := a.env.Clock()
			if last.seen.IsZero() {
				last.seen = now
			}
			if now.Sub(last.seen) < DamagedPause {
				return false
			}
		}
	}
	a.pulling = a.startPull(image, said)
	return false
}

func (a *Area) startPull(image string, said map[string]bool) *pulling {
	ctx, cancel := context.WithCancel(context.Background())
	p := &pulling{image: image, cancel: cancel, done: make(chan struct{}), said: said}
	go func() {
		select {
		case <-a.stop:
			cancel()
		case <-ctx.Done():
		}
	}()
	go func() {
		defer cancel()
		defer close(p.done)
		defer func() {
			if r := recover(); r != nil {
				p.why = fmt.Sprintf("the pull failed: %v", r)
			}
		}()
		p.why = a.pullImage(ctx, image)
	}()
	return p
}

// pullImage pulls image under the pull deadline: "" when it did, else why not.
func (a *Area) pullImage(ctx context.Context, image string) string {
	if a.registry != nil {
		return a.registry.PullImage(ctx, image)
	}
	argv, err := a.docker.Argv.Pull(image)
	if err != nil {
		return err.Error()
	}
	if pulled := a.docker.RunWithin(ctx, argv, a.docker.PullDeadline); !pulled.OK() {
		return pulled.Detail()
	}
	return ""
}

// Present is whether image is on this node; a reference the belt refuses is not.
// Java: NodeImages.present.
func (a *Area) Present(ctx context.Context, image string) bool {
	argv, err := a.docker.Argv.ImageInspectFormat(image, "{{.Id}}")
	return err == nil && a.docker.Run(ctx, argv).OK()
}

func ownerLabel() string { return identity.OwnerLabel() }

var (
	mountedID = regexp.MustCompile(`/containers/([0-9a-f]{64})/(?:hostname|hosts|resolv\.conf)\s`)
	shortID   = regexp.MustCompile(`^[0-9a-f]{12,64}$`)
)

// ownImage is the image this process's container runs, read once docker
// answered and kept; "" off a container or while docker cannot say. Java:
// NodeMirrorPlane.ownImage.
type ownImage struct {
	docker *runner.Docker
	mu     sync.Mutex
	image  string
}

func (o *ownImage) get(ctx context.Context) string {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.image != "" {
		return o.image
	}
	self := selfContainer()
	if self == "" {
		return ""
	}
	argv, err := o.docker.Argv.InspectTypeContainerFormat(self, "{{.Config.Image}}")
	if err != nil {
		return ""
	}
	r := o.docker.Run(ctx, argv)
	if image := strings.TrimSpace(r.Stdout); r.OK() && image != "" {
		o.image = image
	}
	return o.image
}

func selfContainer() string {
	mountinfo, _ := os.ReadFile("/proc/self/mountinfo")
	if m := mountedID.FindStringSubmatch(string(mountinfo)); m != nil {
		return m[1]
	}
	if h := strings.TrimSpace(os.Getenv("HOSTNAME")); shortID.MatchString(h) {
		return h
	}
	return ""
}

// OwnImage is the image this runner's container runs, "" while it cannot be
// told: the leases area's Deps.OwnImage may take it.
func (a *Area) OwnImage(ctx context.Context) string { return a.helper(ctx) }
