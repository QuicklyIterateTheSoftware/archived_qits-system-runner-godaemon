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
// healthy within TrialMax, goes, and the image before serves again. It is
// tried again after TrialPause, or at once when another image is wanted.
//
// Only a change of the image alone has a way back: a mirror of the
// configuration before may have a client that is gone. The memory is this
// process's: a runner that restarts within the trial keeps the new mirror.

const (
	// TrialMax is how long a new image may take to be healthy.
	TrialMax = 40 * time.Second
	// TrialPause is how long one that failed is not tried again: each try holds the steps.
	TrialPause = time.Hour
	// SwapLook is the look's interval from the start of a mirror until it is routed, for SwapMax at most:
	// no step starts meanwhile.
	SwapLook = 2 * time.Second
)

// trial is the image that is tried, or failed; written by a pass alone, under Area.mu.
type trial struct {
	image, before string
	// began is when its mirror was started, until it is healthy.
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

// imageBefore is the image to go back to when cfg's does not serve: that of
// the mirror seen, when nothing but the image is to change and it serves; ""
// when there is none.
func (a *Area) imageBefore(ctx context.Context, cfg protocol.NodeMirror, seen Seen, gateway, buildGateway string) string {
	argv, err := a.docker.Argv.InspectTypeContainerFormat(a.container, "{{.Config.Image}}")
	ran := a.run(ctx, argv, err)
	image := strings.TrimSpace(ran.Stdout)
	if !ran.OK() || image == "" {
		return ""
	}
	cfg.Image = &image
	if a.Desired(cfg, gateway, buildGateway).Stamp != seen.Stamp {
		return ""
	}
	if a.trial.image == image {
		return a.trial.before // it has not served itself yet
	}
	if !seen.Healthy() {
		return ""
	}
	return image
}

// tryOut creates the mirror cfg asks for; before is what comes back when it
// does not serve, "" for nothing.
func (a *Area) tryOut(ctx context.Context, cfg protocol.NodeMirror, built Desired, before, gateway, buildGateway string) {
	image := str(cfg.Image)
	if before == "" && a.trial.image == image && a.trial.until.IsZero() {
		before = a.trial.before // its container went within the trial
	}
	why := a.create(ctx, cfg, built)
	if before == "" || before == image {
		return
	}
	a.setTrial(trial{image: image, before: before, began: a.env.Clock()})
	if why != "" {
		a.fallBack(ctx, cfg, gateway, buildGateway, why)
	}
}

// tried ends the trial of a mirror that is healthy: "", also while it has time
// left; else why it failed.
func (a *Area) tried(seen Seen) string {
	if a.trial.began.IsZero() {
		return ""
	}
	if seen.Healthy() {
		a.setTrial(trial{})
		return ""
	}
	if took := a.env.Clock().Sub(a.trial.began); took >= TrialMax {
		return fmt.Sprintf("it was %s after %s", seen.State(), took.Round(time.Second))
	}
	return ""
}

// fallBack starts a mirror of the image before; the one that was tried is gone.
func (a *Area) fallBack(ctx context.Context, cfg protocol.NodeMirror, gateway, buildGateway, why string) {
	t := a.trial
	cfg.Image = &t.before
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
	if a.lookEvery > SwapLook && !made.IsZero() && a.env.Clock().Sub(made) < SwapMax && a.ReleaseWaitsFor(a.current()) != "" {
		return SwapLook
	}
	return a.lookEvery
}
