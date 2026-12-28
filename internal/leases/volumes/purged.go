package volumes

import (
	"context"
	"fmt"
	"regexp"
	"strings"
	"time"

	"qits.wohlben.eu/qits-system-runner-godaemon/internal/leases/names"
)

// The purge of a request's directory (qits-5456). qits-system allows a new
// hold as soon as an inventory lacks the volume, and a step only asks whether
// /work/<key> is a directory. So the directory is renamed out of the way
// before docker is asked to remove the volume, and deleted last: whenever the
// volume is not listed, the old directory is not at /work/<key> either.
// docker's own volume list is the only state this needs, so a restart of the
// runner loses nothing.

// Purged is where a purge moves a request's directory, as <key>.<6 hex>. It is
// no work key, which begins with a letter or a digit; and no key holds a '.',
// so an entry names its key.
const Purged = Root + "/.purged"

var purgedEntry = regexp.MustCompile(`^([a-z0-9][a-z0-9-]{0,99})\.[0-9a-f]{6}$`)

const purgedNoLink = "p=" + Purged + "\n" +
	"if [ -L \"$p\" ]; then echo \"$p is a symlink\" >&2; exit 1; fi\n"

// Move is `sh -c Move sh <key> <entry>` in the keeper: the request's directory
// renamed to Purged/<entry>, "moved" when there was one. Never into an entry
// that is there, which mv would do with a directory; a symlink under the key's
// name is moved itself.
const Move = "set -e\n" + purgedNoLink +
	"d=" + Root + "/$1\n" +
	"t=$p/$2\n" +
	"if [ ! -e \"$d\" ] && [ ! -L \"$d\" ]; then exit 0; fi\n" +
	"umask 022\n" +
	"mkdir -p \"$p\"\n" +
	"chown 0:0 \"$p\"\n" +
	"chmod 0755 \"$p\"\n" +
	"if [ -e \"$t\" ] || [ -L \"$t\" ]; then echo \"$t is there already\" >&2; exit 1; fi\n" +
	"mv -- \"$d\" \"$t\"\n" +
	"echo moved\n"

// List is `sh -c List sh` in the keeper: the entries of Purged, one a line.
const List = purgedNoLink +
	"if [ -d \"$p\" ]; then ls -1A \"$p\"; fi\n"

// Remove is `sh -c Remove sh <entry>` in the keeper: a moved directory, gone.
const Remove = purgedNoLink + "rm -rf -- \"$p/$1\"\n"

// Purging begins the purge of workKey, before docker is asked to remove its
// volume: its directory is moved away. False when the volume must stay, which
// the next estate tries again: still says no more, the key was held anew
// meanwhile, a container (also a stopped one) mounts the volume, docker does
// not say, or the move failed. docker's own refusal of a mounted volume comes
// too late here, after the move.
//
// All of it is behind the key's lock, so no Ensure comes between the questions
// and the move. From here on no preparer command enters the directory, and a
// hold of the key wins over the rest of the purge (Remove, qits-4383).
func (w *ReleaseWork) Purging(ctx context.Context, workKey string, still func() bool, deadline time.Duration) bool {
	w.mu.Lock()
	at := w.holds[workKey]
	w.mu.Unlock()
	unlock := w.lock(workKey)
	defer unlock()
	volume, err := w.volumes.Work(workKey)
	if err != nil {
		w.warnOnce(workKey, "system-runner could not purge "+workKey+": "+err.Error())
		return false
	}
	if w.heldSince(workKey, at) || !still() {
		w.log.Info("system-runner keeps " + volume + ": it was held again while its purge began")
		return false
	}
	if why := w.begin(ctx, workKey, volume, nil, deadline); why != "" {
		w.warnOnce(workKey, "system-runner did not purge "+volume+": "+why)
		return false
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	delete(w.warned, workKey)
	w.purgeAt[workKey] = w.holds[workKey]
	return true
}

// begin is what a purge and the removal of a leftover volume (leftovers.go)
// share, under the key's lock: no container mounts volume, and the directory of
// workKey is moved away. last, when given, is asked after docker's answers,
// directly before anything is changed. "" when docker may be asked to remove
// the volume, else why it stays.
func (w *ReleaseWork) begin(ctx context.Context, workKey, volume string, last func() string, deadline time.Duration) string {
	if why := w.mounted(ctx, volume, deadline); why != "" {
		return why
	}
	there, err := Exists(ctx, w.docker, w.Volume(), deadline) // without it there is no directory to move
	if err != nil {
		return err.Error()
	}
	if last != nil {
		if why := last(); why != "" {
			return why
		}
	}
	if why := w.takeAway(ctx, workKey, there, deadline); why != "" {
		return why
	}
	w.set(w.removing, workKey, true)
	return ""
}

// takeAway forgets that workKey is made and, when the release work volume is
// there, moves its directory away. "" or why not.
func (w *ReleaseWork) takeAway(ctx context.Context, workKey string, there bool, deadline time.Duration) string {
	w.mu.Lock()
	delete(w.madeKeys, workKey)
	delete(w.plain, workKey)
	w.moved[workKey] = there // also when the move fails: one that timed out may have been made
	w.mu.Unlock()
	if there {
		if why := w.moveAway(ctx, workKey, deadline); why != "" {
			return "could not move the release work directory " + workKey + " away: " + why
		}
	}
	return ""
}

// mounted is why volume may not be removed: the containers that mount it, or
// that docker did not say. "" when none does.
func (w *ReleaseWork) mounted(ctx context.Context, volume string, deadline time.Duration) string {
	argv, err := w.docker.Argv.PsFiltered(true, []string{"volume=" + volume}, "{{.Names}}")
	if err != nil {
		return err.Error()
	}
	r := w.docker.RunWithin(ctx, argv, deadline)
	if !r.OK() {
		return "docker could not say whether a container mounts it: " + names.Brief(r.Detail())
	}
	if by := strings.Fields(r.Stdout); len(by) > 0 {
		return "a container mounts it: " + strings.Join(by, ", ")
	}
	return ""
}

// moveAway moves the directory of workKey into Purged, under the key's lock;
// "" when nothing is at its place any more, else why not. No directory is
// nothing to move.
func (w *ReleaseWork) moveAway(ctx context.Context, workKey string, deadline time.Duration) string {
	image := w.ownImage()
	if image == "" {
		return noImage
	}
	entry := workKey + "." + w.suffix()
	r := w.inKeeper(ctx, image, Move, deadline, workKey, entry)
	w.mu.Lock()
	w.unlisted = true // also after a failure: one that timed out may have been made
	w.mu.Unlock()
	if !r.OK() {
		// without the entry's random part, so the same cause reads the same each time
		return names.Brief(strings.ReplaceAll(r.Detail(), entry, workKey))
	}
	w.set(w.halfRemoved, workKey, false)
	if strings.TrimSpace(r.Stdout) == "moved" {
		w.log.Info("system-runner moved the release work directory " + workKey + " to " + Purged + "/" + entry)
	}
	return ""
}

// Sweep deletes the directories purges moved away, those an earlier runner
// left too. It holds no key's lock, so a new hold never waits for a deletion.
// An entry goes only when docker, asked just then, has no work volume of its
// key: one it refused to remove, or does not answer for, keeps its data. What
// is not deleted is tried again by the next Sweep.
//
// Called at every estate, so an idle one asks docker nothing: the entries are
// listed once after the start and after each move, and one that is left costs
// a look at its volume. Never two at once: it is one lane's.
func (w *ReleaseWork) Sweep(ctx context.Context, deadline time.Duration) {
	w.mu.Lock()
	list := w.unlisted
	w.mu.Unlock()
	image := w.ownImage()
	if (!list && len(w.left) == 0) || image == "" {
		return
	}
	if list && !w.list(ctx, image, deadline) {
		return
	}
	var left []string
	for _, entry := range w.left {
		if ctx.Err() != nil || !w.deleted(ctx, image, entry, list, deadline) {
			left = append(left, entry)
		}
	}
	w.left = left
}

// list reads the entries of Purged into left; false when they are not known.
// A node without the release work volume has none, and gets neither the volume
// nor a keeper for the question.
func (w *ReleaseWork) list(ctx context.Context, image string, deadline time.Duration) bool {
	w.mu.Lock()
	w.unlisted = false // before the listing: a move after it is listed next time
	w.mu.Unlock()
	fail := func(why string) bool {
		w.mu.Lock()
		w.unlisted = true
		w.mu.Unlock()
		w.warnOnce(Purged, "system-runner could not list the purged release work directories: "+why)
		return false
	}
	there, err := Exists(ctx, w.docker, w.Volume(), deadline)
	if err != nil {
		return fail(err.Error())
	}
	var out string
	if there {
		r := w.inKeeper(ctx, image, List, deadline)
		if !r.OK() {
			return fail(names.Brief(r.Detail()))
		}
		out = r.Stdout
	}
	w.settled(Purged)
	w.left = nil
	for _, entry := range strings.Split(out, "\n") {
		if entry = strings.TrimSpace(entry); entry == "" {
			continue
		}
		if !purgedEntry.MatchString(entry) {
			w.warnOnce(entry, fmt.Sprintf("system-runner leaves %q in %s alone: no purge of its own made it", entry, Purged))
			continue
		}
		w.left = append(w.left, entry)
	}
	return true
}

// deleted reports whether entry is gone from Purged. One whose volume is
// still there is kept; when it was just listed, that volume may be without its
// directory (a runner that ended between the move and the removal), so the
// next Ensure makes that again.
func (w *ReleaseWork) deleted(ctx context.Context, image, entry string, listed bool, deadline time.Duration) bool {
	workKey := purgedEntry.FindStringSubmatch(entry)[1]
	failed := func(why string) bool {
		w.warnOnce(entry, "system-runner could not delete the purged release work directory "+entry+": "+why)
		return false
	}
	volume, err := w.volumes.Work(workKey)
	if err != nil {
		return failed(err.Error())
	}
	there, err := Exists(ctx, w.docker, volume, deadline)
	if err != nil {
		return failed(err.Error())
	}
	if there {
		if listed {
			w.set(w.moved, workKey, true)
		}
		return false
	}
	w.storeOut(ctx, image, workKey, entry, deadline)
	if r := w.inKeeper(ctx, image, Remove, deadline, entry); !r.OK() {
		return failed(names.Brief(r.Detail()))
	}
	w.settled(entry)
	w.log.Info("system-runner deleted the purged release work directory " + entry)
	return true
}

// warnOnce logs msg unless it is the last thing said about the same subject:
// a purge is tried with every estate, and says a cause that stays once.
func (w *ReleaseWork) warnOnce(about, msg string) {
	w.mu.Lock()
	said := w.warned[about] == msg
	w.warned[about] = msg
	w.mu.Unlock()
	if !said {
		w.log.Warn(msg)
	}
}

// settled forgets what warnOnce said about a subject.
func (w *ReleaseWork) settled(about string) {
	w.mu.Lock()
	delete(w.warned, about)
	w.mu.Unlock()
}
