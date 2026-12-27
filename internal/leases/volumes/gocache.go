package volumes

import (
	"context"
	"strconv"
	"strings"
	"time"

	"qits.wohlben.eu/qits-system-runner-godaemon/internal/identity"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/leases/names"
)

// The node's Go cache for release containers (qits-5474). A step keeps modules
// and compiled results under <yyyymmdd> of the UTC day it began on, so requests
// share them, and a day's directory goes as a whole once the day is over:
// nothing in it is ever older than a day and GoGrace.
//
// Within the day, compiled results go once nobody used them for hours: most are
// a request's own packages, which no other request can use, and they made
// 29 GB a day on a node with 234 GB.

// GoRoot is where the deleting container mounts the Go cache volume.
const GoRoot = "/go-cache"

// GoGrace is how long a day's directory outlives its day: longer than any
// step may run (2 h, qits-release's dsl.MaxTimeoutSeconds), so none loses its
// cache while it compiles.
const GoGrace = 3 * time.Hour

// GoUnused is the age at which a compiled result goes. Go renews the date of
// one it uses unless that is under an hour old, so this one was last used over
// 2 h ago: before any step that still runs began.
const GoUnused = 3 * time.Hour

// goSweepEvery is how often unused results are deleted.
const goSweepEvery = time.Hour

// goSweepDeadline bounds the deletion of a day: gigabytes of small files.
const goSweepDeadline = 10 * time.Minute

// RemoveGoDays is `sh -c RemoveGoDays sh <yyyymmdd> <minutes>`: every day's
// directory before that day, gone, each named, and of the others the compiled
// results older than the minutes. Go makes modules read-only,
// which root's rm does not mind. Whatever else is there is left alone.
const RemoveGoDays = "cd " + GoRoot + " || exit\n" +
	"for d in [0-9][0-9][0-9][0-9][0-9][0-9][0-9][0-9]; do\n" +
	"  if [ -d \"$d\" ] && [ ! -L \"$d\" ] && [ \"$d\" -lt \"$1\" ]; then rm -rf -- \"$d\" || exit; echo \"$d\"; fi\n" +
	"done\n" +
	"for d in [0-9][0-9][0-9][0-9][0-9][0-9][0-9][0-9]/build; do\n" +
	"  if [ -d \"$d\" ] && [ ! -L \"$d\" ] && [ ! -L \"${d%/build}\" ]; then find \"$d\" -xdev -type f -mmin \"+$2\" -exec rm -f -- {} + || exit; fi\n" +
	"done\n"

// SweepGo deletes the Go caches of the days that are over, and what is unused in
// today's. Called at every estate, on Sweep's lane; it asks docker once per
// goSweepEvery and start of the runner.
//
// It runs in a short container of its own that mounts nothing else, never in
// the keeper: the steps own the cache's directories, and root's rm there must
// not be able to follow a link into a request's work.
func (w *ReleaseWork) SweepGo(ctx context.Context, deadline time.Duration) {
	now := w.now()
	image, before := w.ownImage(), now.Add(-GoGrace).UTC().Format("20060102")
	if image == "" || !w.goSwept.IsZero() && now.Sub(w.goSwept) < goSweepEvery {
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
		h := NewHelpers(w.targetID, w.docker, w.log)
		h.Suffix = w.suffix
		r := h.Run(ctx, h.Removed(image, h.Name(identity.MustNodeName(w.targetID, "go-sweep"))).
			Network("none").Volume(volume+":"+GoRoot).
			Entrypoint("/bin/sh").Args("-c", RemoveGoDays, "sh", before, strconv.Itoa(int(GoUnused.Minutes()))).Build(), goSweepDeadline)
		if !r.OK() {
			fail(names.Brief(r.Detail()))
			return
		}
		if days := strings.Fields(r.Stdout); len(days) > 0 {
			w.log.Info("system-runner deleted the Go caches of " + strings.Join(days, ", "))
		}
	}
	w.settled(volume)
	w.goSwept = now
}
