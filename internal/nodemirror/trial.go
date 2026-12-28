package nodemirror

import (
	"context"
	"fmt"
	"strings"
	"time"

	"qits.wohlben.eu/qits-system-golib/protocol"

	"qits.wohlben.eu/qits-system-runner-godaemon/internal/leases/names"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/statefile"
)

// A new image is tried in the place of the one that serves (qits-5569): both
// write the same volumes and answer at the same addresses, so the old mirror
// is gone before the new one runs. One that cannot be started, or is not
// healthy within TrialMax, goes once the image before is on the node, and that
// one serves again. The new one is tried again after TrialPause, or at once
// when another image is wanted.
//
// The image before is the one that served last (qits-5645): also when its
// mirror is down at the swap, and, by ServedFile, after a restart of the
// runner. Only a change of the image alone has a way back: a mirror of the
// configuration before may have a client that is gone.

const (
	// TrialMax is how long a new image may take to be healthy. Its health check runs every 15 seconds, and
	// on a calm node it took 28 to 29 seconds until it was routed.
	TrialMax = 90 * time.Second
	// TrialPause is how long one that failed is not tried again: each try holds the steps.
	TrialPause = time.Hour
	// SwapLook is the look's interval from the start of a mirror until it is routed, for TrialMax at most:
	// no step starts meanwhile.
	SwapLook = 2 * time.Second
	// BackTries is how often an image that was down when it was replaced gets TrialMax to serve again, TrialPause
	// apart, while neither serves: what keeps both down may end.
	BackTries = 3
)

// trial is the image that is tried, or failed; written by a pass alone, under Area.mu.
type trial struct {
	image, before string
	// began is when its mirror was started, or first seen when docker said it was not, until it is healthy.
	began time.Time
	// until is set for one that failed: the image before runs until then. why is what happened.
	until time.Time
	why   string
	// doubt: the image before did not serve when it was replaced, and has not since.
	doubt bool
	// lost is how often such an image did not serve either: after BackTries it is given up. The tried one has
	// TrialPause from the first time on.
	lost int
	// looked is the last look at such an image while it has its TrialMax.
	looked time.Time
}

func (a *Area) setTrial(t trial) {
	a.mu.Lock()
	a.trial = t
	a.mu.Unlock()
}

// imageToRun is cfg, with the image before instead of one that failed.
func (a *Area) imageToRun(cfg protocol.NodeMirror, seen Seen) protocol.NodeMirror {
	t := a.trial
	if t.doubt && !t.until.IsZero() && seen.Healthy() { // the image before serves
		t.doubt, t.lost = false, 0
		a.setTrial(t)
	}
	switch {
	case t.image != "" && t.image != str(cfg.Image) && t.began.IsZero():
		a.setTrial(trial{}) // another one is wanted
	case t.until.IsZero():
	case t.doubt && a.backLate():
		a.noWayBack(t, "it was "+seen.State())
	case a.env.Clock().Before(t.until):
		cfg.Image = &t.before
	default:
		a.setTrial(trial{})
	}
	return cfg
}

// backLate is whether the image before had its TrialMax, of which each look
// counts LookEvery at most: a longer one was docker's silence.
func (a *Area) backLate() bool {
	t, now := a.trial, a.env.Clock()
	if silent := now.Sub(t.looked) - LookEvery; silent > 0 {
		t.until = t.until.Add(silent)
	}
	t.looked = now
	a.setTrial(t)
	return now.Sub(t.until.Add(-TrialPause)) >= TrialMax
}

// moreTime begins the image before's TrialMax anew: docker said nothing, so
// nobody knows how it does.
func (a *Area) moreTime() {
	if t := a.trial; t.doubt && !t.until.IsZero() {
		t.looked = a.env.Clock()
		t.until = t.looked.Add(TrialPause)
		a.setTrial(t)
	}
}

// noWayBack: the image before does not serve either. The wanted one runs for
// TrialPause before the next try, and for good after the last.
func (a *Area) noWayBack(t trial, why string) {
	next := trial{image: t.image, before: t.before, doubt: true, lost: t.lost + 1}
	again := "is tried again in " + minutes(TrialPause)
	if next.lost == BackTries {
		next, again = trial{}, "is not tried again"
		a.keepServed(served{})
	}
	a.setTrial(next)
	a.log.Warn(fmt.Sprintf("system-runner's node mirror has no image that serves: %s runs again, as %s did not serve either, %s; that one %s",
		t.image, t.before, names.Brief(why), again))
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

// ServedFile keeps the served image over a restart of the runner: "<image> <stamp>".
const ServedFile = "node-mirror-served"

// served is the mirror last seen healthy: the only one there is a way back to.
type served struct{ image, stamp string }

// readServed is what ServedFile says; none when it is missing or no such line.
// wayBack takes no damaged one either: its stamp is not that of its image.
func (a *Area) readServed() (s served) {
	text, _ := statefile.In(a.env.Settings.StateDir, ServedFile).Read()
	if parts := strings.Fields(text); len(parts) == 2 {
		s = served{image: parts[0], stamp: parts[1]}
	}
	return s
}

func (a *Area) keepServed(s served) {
	a.served = s
	err := statefile.In(a.env.Settings.StateDir, ServedFile).Write(strings.TrimSpace(s.image + " " + s.stamp))
	if err != nil && !a.unsaved {
		a.log.Warn("system-runner could not record which image its node mirror served with, and tries it at every look: a restart meanwhile does not know it: " + err.Error())
	}
	a.unsaved = err != nil
}

// learn keeps the image of a healthy mirror; false when docker did not say which it is.
func (a *Area) learn(ctx context.Context, wanted string, built Desired, seen Seen) bool {
	if a.unsaved {
		a.keepServed(a.served)
	}
	if !seen.Healthy() {
		return true
	}
	image := wanted
	if seen.Stamp != built.Stamp {
		argv, err := a.docker.Argv.InspectTypeContainerFormat(a.container, "{{.Config.Image}}")
		ran := a.run(ctx, argv, err)
		if image = strings.TrimSpace(ran.Stdout); !ran.OK() || image == "" {
			return false
		}
	}
	if now := (served{image: image, stamp: seen.Stamp}); now != a.served {
		a.keepServed(now)
	}
	return true
}

// wayBack is the image that served last, when nothing but the image differs from cfg; "" for none.
func (a *Area) wayBack(cfg protocol.NodeMirror, gateway, buildGateway string) string {
	s := a.served
	if s.image == "" || s.image == str(cfg.Image) {
		return ""
	}
	cfg.Image = &s.image
	if a.Desired(cfg, gateway, buildGateway).Stamp != s.stamp {
		return ""
	}
	return s.image
}

// tryOut creates the mirror cfg asks for; before is what comes back when it
// does not serve, "" for nothing, and doubt that its mirror was not seen healthy now.
func (a *Area) tryOut(ctx context.Context, cfg protocol.NodeMirror, built Desired, before string, doubt bool, gateway, buildGateway string) {
	image := str(cfg.Image)
	if before == "" && a.trial.image == image && a.trial.until.IsZero() {
		before = a.trial.before // its container went within the trial
	}
	next := trial{image: image, before: before, doubt: doubt}
	if t := a.trial; doubt && before == t.before {
		next.doubt, next.lost = t.doubt, t.lost
		if t.lost > 0 && t.image == image {
			next.began = t.began // one that cannot be started has TrialPause in all
		}
	}
	if before == "" || before == image {
		if a.trial.until.IsZero() {
			a.setTrial(trial{}) // taken back during its trial: this one is not judged by the other's clock
		}
		a.create(ctx, cfg, built)
		return
	}
	a.setTrial(next) // before the create: from here on nothing but this keeps the image before
	why := a.create(ctx, cfg, built)
	if next.began.IsZero() {
		next.began = a.env.Clock()
	}
	a.setTrial(next)
	if why != "" && (next.lost == 0 || a.env.Clock().Sub(next.began) >= TrialPause) {
		a.fallBack(ctx, cfg, gateway, buildGateway, why)
	}
}

// tried ends the trial of a mirror that is healthy: "", also while it has time
// left; else why it failed.
func (a *Area) tried(cfg protocol.NodeMirror, seen Seen, gateway, buildGateway string) string {
	if before := a.wayBack(cfg, gateway, buildGateway); before != "" && a.trial.image == "" && !seen.Healthy() {
		a.setTrial(trial{image: str(cfg.Image), before: before, doubt: true}) // a runner before this one began it
	}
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
	most := TrialMax
	if t.lost > 0 {
		most = TrialPause
	}
	if took := a.env.Clock().Sub(t.began); took >= most {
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
	failed := a.create(ctx, cfg, built)
	if failed != "" && !t.doubt {
		a.setTrial(trial{image: t.image, before: t.before}) // the next pass tries the wanted one, then this one again
		return
	}
	now := a.env.Clock()
	until := now.Add(TrialPause)
	a.setTrial(trial{image: t.image, before: t.before, doubt: t.doubt, lost: t.lost, looked: now, until: until, why: names.Brief(why)})
	if failed != "" {
		return // the looks of its TrialMax start it again
	}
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
