package volumes

import (
	"context"
	"strings"
	"time"

	"qits.wohlben.eu/qits-system-runner-godaemon/internal/leases/names"
)

// The node's Go cache for release containers (qits-5474). A step keeps modules
// and compiled results under <yyyymmdd> of the UTC day it began on, so requests
// share them, and a day's directory goes as a whole once the day is over:
// nothing in it is ever older than a day and GoGrace.

// GoRoot is where the keeper mounts the Go cache volume.
const GoRoot = "/go-cache"

// GoGrace is how long a day's directory outlives its day: longer than any
// step may run (2 h, qits-release's dsl.MaxTimeoutSeconds), so none loses its
// cache while it compiles.
const GoGrace = 3 * time.Hour

// goSweepEvery is how often SweepGo looks.
const goSweepEvery = time.Hour

// RemoveGoDays is `sh -c RemoveGoDays sh <yyyymmdd>` in the keeper: every day's
// directory before that day, gone, each named. Go makes modules read-only,
// which root's rm does not mind. Whatever else is there is left alone.
const RemoveGoDays = "cd " + GoRoot + " || exit\n" +
	"for d in [0-9][0-9][0-9][0-9][0-9][0-9][0-9][0-9]; do\n" +
	"  if [ -d \"$d\" ] && [ ! -L \"$d\" ] && [ \"$d\" -lt \"$1\" ]; then rm -rf -- \"$d\" || exit; echo \"$d\"; fi\n" +
	"done\n"

// SweepGo deletes the Go caches of the days that are over. Called at every
// estate, on Sweep's lane; it asks docker once per goSweepEvery.
func (w *ReleaseWork) SweepGo(ctx context.Context, deadline time.Duration) {
	image, now := w.ownImage(), w.now()
	if image == "" || (!w.goSweptAt.IsZero() && now.Sub(w.goSweptAt) < goSweepEvery) {
		return
	}
	volume := w.volumes.GoCache()
	fail := func(why string) {
		w.warnOnce(volume, "system-runner could not delete the Go caches of past days: "+why)
	}
	there, err := Exists(ctx, w.docker, volume, deadline)
	if err != nil {
		fail(err.Error())
		return
	}
	if there {
		r := w.inKeeper(ctx, image, RemoveGoDays, deadline, now.Add(-GoGrace).UTC().Format("20060102"))
		if !r.OK() {
			fail(names.Brief(r.Detail()))
			return
		}
		if days := strings.Fields(r.Stdout); len(days) > 0 {
			w.log.Info("system-runner deleted the Go caches of " + strings.Join(days, ", "))
		}
	}
	w.settled(volume)
	w.goSweptAt = now
}
