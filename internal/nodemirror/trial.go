package nodemirror

import (
	"context"
	"fmt"
	"strings"
	"time"

	"qits.wohlben.eu/qits-system-golib/protocol"

	"qits.wohlben.eu/qits-system-runner-godaemon/internal/leases/names"
)

// A new image is tried in the place of the one that serves (qits-5569): both
// write the same volumes and answer at the same addresses, so the old mirror
// is gone before the new one runs. One that cannot be started, or is not
// healthy within TrialMax, goes once the image before is on the node, and that
// one serves again. The new one is tried again after TrialPause, or at once
// when another image is wanted.
//
// Only a change of the image alone has a way back: a mirror of the
// configuration before may have a client that is gone. The memory is this
// process's: a runner that restarts within the trial keeps the new mirror.

const (
	// TrialMax is how long a new image may take to be healthy. Its health check runs every 15 seconds, and
	// on a calm node it took 28 to 29 seconds until it was routed.
	TrialMax = 90 * time.Second
	// TrialPause is how long one that failed is not tried again: each try holds the steps.
	TrialPause = time.Hour
	// SwapLook is the look's interval from the start of a mirror until it is routed, for TrialMax at most:
	// no step starts meanwhile.
	SwapLook = 2 * time.Second
)

// trial is the image that is tried, or failed; written by a pass alone, under Area.mu.
type trial struct {
	image, before string
	// began is when its mirror was started, or first seen when docker said it was not, until it is healthy.
	began time.Time
	// until is set for one that failed: the image before runs until then. why is what happened.
	until time.Time
	why   string
}

func (a *Area) setTrial(t trial) {
	a.mu.Lock()
	a.trial = t
	a.mu.Unlock()
}

// imageToRun is cfg, with the image before instead of one that failed.
func (a *Area) imageToRun(cfg protocol.NodeMirror) protocol.NodeMirror {
	t := a.trial
	switch {
	case t.image != "" && t.image != str(cfg.Image) && t.began.IsZero():
		a.setTrial(trial{}) // another one is wanted
	case t.until.IsZero():
	case a.env.Clock().Before(t.until):
		cfg.Image = &t.before
	default:
		a.setTrial(trial{})
	}
	return cfg
}

// ImageBefore is the image the node may go back to, for the image cleanups to keep; "" for none.
func (a *Area) ImageBefore() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.trial.before
}

// back is cfg with the image before the one that is tried.
func (a *Area) back(cfg protocol.NodeMirror) protocol.NodeMirror {
	before := a.trial.before
	cfg.Image = &before
	return cfg
}

// imageBefore is the image to go back to when cfg's does not serve: that of
// the mirror seen, when nothing but the image is to change and it serves; ""
// when there is none. known is false when docker did not say.
func (a *Area) imageBefore(ctx context.Context, cfg protocol.NodeMirror, seen Seen, gateway, buildGateway string) (before string, known bool) {
	argv, err := a.docker.Argv.InspectTypeContainerFormat(a.container, "{{.Config.Image}}")
	ran := a.run(ctx, argv, err)
	image := strings.TrimSpace(ran.Stdout)
	if !ran.OK() || image == "" {
		return "", false
	}
	cfg.Image = &image
	if a.Desired(cfg, gateway, buildGateway).Stamp != seen.Stamp {
		return "", true
	}
	if a.trial.image == image {
		return a.trial.before, true // it has not served itself yet
	}
	if !seen.Healthy() {
		return "", true
	}
	return image, true
}

// tryOut creates the mirror cfg asks for; before is what comes back when it
// does not serve, "" for nothing.
func (a *Area) tryOut(ctx context.Context, cfg protocol.NodeMirror, built Desired, before, gateway, buildGateway string) {
	image := str(cfg.Image)
	if before == "" && a.trial.image == image && a.trial.until.IsZero() {
		before = a.trial.before // its container went within the trial
	}
	if before == "" || before == image {
		if a.trial.until.IsZero() {
			a.setTrial(trial{}) // taken back during its trial: this one is not judged by the other's clock
		}
		a.create(ctx, cfg, built)
		return
	}
	a.setTrial(trial{image: image, before: before}) // before the create: from here on nothing but this keeps the image before
	why := a.create(ctx, cfg, built)
	a.setTrial(trial{image: image, before: before, began: a.env.Clock()})
	if why != "" {
		a.fallBack(ctx, cfg, gateway, buildGateway, why)
	}
}

// tried ends the trial of a mirror that is healthy: "", also while it has time
// left; else why it failed.
func (a *Area) tried(seen Seen) string {
	t := a.trial
	if t.before == "" || !t.until.IsZero() {
		return ""
	}
	if t.began.IsZero() { // docker said that its start had failed (qits-5579)
		t.began = a.env.Clock()
		a.setTrial(t)
	}
	if seen.Healthy() {
		a.setTrial(trial{})
		return ""
	}
	if took := a.env.Clock().Sub(t.began); took >= TrialMax {
		return fmt.Sprintf("it was %s after %s", seen.State(), took.Round(time.Second))
	}
	return ""
}

// fallBack starts a mirror of the image before; the one that was tried is gone.
func (a *Area) fallBack(ctx context.Context, cfg protocol.NodeMirror, gateway, buildGateway, why string) {
	t := a.trial
	cfg = a.back(cfg)
	built := a.Desired(cfg, gateway, buildGateway)
	a.setBuilt(&built)
	a.settle()
	if failed := a.create(ctx, cfg, built); failed != "" {
		a.setTrial(trial{image: t.image, before: t.before}) // the next pass tries the wanted one, then this one again
		return
	}
	until := a.env.Clock().Add(TrialPause)
	a.setTrial(trial{image: t.image, before: t.before, until: until, why: names.Brief(why)})
	a.log.Warn(fmt.Sprintf("system-runner's node mirror runs %s again: %s did not serve, %s; it is not tried again before %s",
		t.before, t.image, names.Brief(why), until.UTC().Format(time.RFC3339)))
}

// untilLook is the time to the next look.
func (a *Area) untilLook() time.Duration {
	a.mu.Lock()
	made := a.made
	a.mu.Unlock()
	if a.lookEvery > SwapLook && !made.IsZero() && a.env.Clock().Sub(made) < TrialMax && a.ReleaseWaitsFor(a.current()) != "" {
		return SwapLook
	}
	return a.lookEvery
}
