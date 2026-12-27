package volumes

import (
	"context"
	"errors"
	"maps"
	"sort"
	"strconv"
	"strings"
	"time"

	"qits.wohlben.eu/qits-integrations-golib/docker"

	"qits.wohlben.eu/qits-system-runner-godaemon/internal/leases/names"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/runner"
)

// What a request left on the node and no estate names (qits-5464): a volume
// that appeared after its purge, or a directory whose purge failed half way
// before qits-5456. Which of them may go, and when, is decided by the leases
// area (leases/leftovers.go); here is how they are found and removed.
//
// A purge has a row at qits-system, which refuses a new hold while it is
// purged. A leftover has none, so a hold may come at any moment. That is why
// its removal holds the key's lock from the last question to the last
// `docker volume rm`: an Ensure waits for it, and then makes everything anew.

// LeftoverKind is what a leftover is.
type LeftoverKind string

const (
	// LeftoverVolume is a request's work volume; its directory and its git volume go with it.
	LeftoverVolume LeftoverKind = "volume"
	// LeftoverFolder is a directory of the release work volume whose work volume does not exist.
	LeftoverFolder LeftoverKind = "folder"
	// LeftoverGit is a request's git volume whose work volume does not exist.
	LeftoverGit LeftoverKind = "git volume"
)

// Leftover is one thing a request left.
type Leftover struct {
	Kind    LeftoverKind
	WorkKey string
	// Name is the volume, or the directory in the keeper.
	Name string
	// Made is when a volume was created or a directory last changed; zero when that is not known.
	Made time.Time
}

func (l Leftover) String() string { return string(l.Kind) + " " + l.Name }

// Folders is `sh -c Folders sh` in the keeper: "<mtime epoch> <name>" of every
// directory rel-* of the release work, never a symlink. A name that is no key
// is not printed, so none can look like a line of another. The time is empty
// when stat does not give one.
const Folders = "cd " + Root + " || exit 1\n" +
	"for d in rel-*; do\n" +
	"  case \"$d\" in *[!a-z0-9-]*) continue ;; esac\n" +
	"  if [ -L \"$d\" ] || [ ! -d \"$d\" ]; then continue; fi\n" +
	"  t=$(stat -c %Y \"$d\" 2>/dev/null) || t=\n" +
	"  echo \"$t $d\"\n" +
	"done\n"

// Holds is how often each key was held so far.
func (w *ReleaseWork) Holds() map[string]uint64 {
	w.mu.Lock()
	defer w.mu.Unlock()
	return maps.Clone(w.holds)
}

// Leftovers is every request volume of own (the volumes with the runner's owner
// label), every directory of a request without a volume, and every git volume
// of own without one, whose key is not named; of any age, sorted. An
// error when docker or the keeper did not answer one of the questions: then
// nothing is known. A node without the release work volume is given neither it
// nor a keeper for the question.
func (w *ReleaseWork) Leftovers(ctx context.Context, own map[string]bool, named func(workKey string) bool,
	deadline time.Duration) ([]Leftover, error) {
	var out []Leftover
	// without reports whether docker has no work volume of key, whatever its label
	without := func(key string) (bool, error) {
		volume, err := w.volumes.Work(key)
		if err != nil {
			return false, err
		}
		if own[volume] {
			return false, nil
		}
		there, err := Exists(ctx, w.docker, volume, deadline)
		return !there && err == nil, err
	}
	for name := range own {
		kind := LeftoverVolume
		key, ok := w.volumes.names.WorkKeyOf(name)
		if ok {
			ok = w.volumes.names.IsRequestKey(key)
		} else {
			kind = LeftoverGit
			key, ok = w.volumes.names.WorkGitKeyOf(name)
		}
		if !ok || named(key) {
			continue
		}
		if kind == LeftoverGit {
			if alone, err := without(key); err != nil {
				return nil, err
			} else if !alone {
				continue
			}
		}
		made, there, err := w.created(ctx, name, deadline)
		if err != nil {
			return nil, err
		}
		if there {
			out = append(out, Leftover{Kind: kind, WorkKey: key, Name: name, Made: made})
		}
	}
	folders, err := w.folders(ctx, deadline)
	if err != nil {
		return nil, err
	}
	for key, made := range folders {
		if named(key) {
			continue
		}
		if alone, err := without(key); err != nil {
			return nil, err
		} else if alone {
			out = append(out, Leftover{Kind: LeftoverFolder, WorkKey: key, Name: Root + "/" + key, Made: made})
		}
	}
	for _, l := range out {
		if l.Made.IsZero() {
			w.warnOnce("leftover "+l.String(), "system-runner keeps the "+l.String()+", which no estate names: its age is not known")
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].String() < out[j].String() })
	return out, nil
}

// created is when docker made the volume name, zero when it says no time that
// can be read; there false when there is no such volume.
func (w *ReleaseWork) created(ctx context.Context, name string, deadline time.Duration) (at time.Time, there bool, err error) {
	argv, err := w.docker.Argv.VolumeInspectFormat(name, "{{.CreatedAt}}")
	if err != nil {
		return time.Time{}, false, err
	}
	r := w.docker.RunWithin(ctx, argv, deadline)
	if !r.OK() {
		if !r.TimedOut && names.Absent(r.Detail()) {
			return time.Time{}, false, nil
		}
		return time.Time{}, false, errors.New("docker could not say when the volume " + name + " was created: " + names.Brief(r.Detail()))
	}
	at, err = time.Parse(time.RFC3339Nano, strings.TrimSpace(r.Stdout))
	if err != nil || at.Unix() <= 0 {
		return time.Time{}, true, nil
	}
	return at, true, nil
}

// folders is the requests' directories by key, each with its modification time.
func (w *ReleaseWork) folders(ctx context.Context, deadline time.Duration) (map[string]time.Time, error) {
	there, err := Exists(ctx, w.docker, w.Volume(), deadline)
	if err != nil || !there {
		return nil, err
	}
	image := w.ownImage()
	if image == "" {
		return nil, errors.New(noImage)
	}
	r := w.inKeeper(ctx, image, Folders, deadline)
	if !r.OK() {
		return nil, errors.New("could not list the release work directories: " + names.Brief(r.Detail()))
	}
	out := map[string]time.Time{}
	for _, line := range strings.Split(r.Stdout, "\n") {
		epoch, key, ok := strings.Cut(line, " ")
		if !ok || !w.volumes.names.IsRequestKey(key) {
			continue
		}
		var made time.Time
		if s, err := strconv.ParseInt(epoch, 10, 64); err == nil && s > 0 {
			made = time.Unix(s, 0)
		}
		out[key] = made
	}
	return out, nil
}

// RemoveLeftover removes l, and reports whether it is gone. All of it is
// behind the key's lock. stays is why l may not go now, "" when it may; it is
// asked first, and again after docker's answers, directly before anything is
// changed. at is the key's count of Holds when l was found: one held since
// stays too. removes is said once nothing speaks against it. What fails is a
// WARN, said once per cause, and may be tried again.
func (w *ReleaseWork) RemoveLeftover(ctx context.Context, driver docker.ContainersDriver, l Leftover, at uint64,
	stays func() string, removes func(), deadline time.Duration) bool {
	unlock := w.lock(l.WorkKey)
	defer unlock()
	about := "leftover " + l.String()
	kept := "" // why the leases area keeps it, which is no failure
	may := func() string {
		if w.heldSince(l.WorkKey, at) {
			kept = "it was held again"
		} else {
			kept = stays()
		}
		return kept
	}
	why := may()
	if why == "" {
		why = w.removeLeftover(ctx, driver, l, at, func() string {
			why := may()
			if why == "" {
				removes()
			}
			return why
		}, deadline)
	}
	switch {
	case why == "":
		w.settled(about)
		return true
	case kept != "":
		w.log.Info("system-runner keeps the " + l.String() + ": " + kept)
	default:
		w.warnOnce(about, "system-runner did not remove the leftover "+l.String()+": "+why)
	}
	return false
}

// removeLeftover asks docker's questions, then last, and then removes l; under
// the key's lock. "" when it is gone, else why not.
func (w *ReleaseWork) removeLeftover(ctx context.Context, driver docker.ContainersDriver, l Leftover, at uint64,
	last func() string, deadline time.Duration) string {
	volume, err := w.volumes.Work(l.WorkKey)
	if err != nil {
		return err.Error()
	}
	git, err := w.volumes.WorkGit(l.WorkKey)
	if err != nil {
		return err.Error()
	}
	// the git volume is bound into the directory, so its user keeps every kind
	if why := w.mounted(ctx, git, deadline); why != "" {
		return "of " + git + ", " + why
	}
	if l.Kind == LeftoverVolume {
		return w.removeLeftoverVolume(ctx, driver, l.WorkKey, volume, at, last, deadline)
	}
	there, err := Exists(ctx, w.docker, volume, deadline)
	if err != nil {
		return err.Error()
	}
	if there {
		return "docker has the volume " + volume + " again"
	}
	if l.Kind == LeftoverGit {
		if why := last(); why != "" {
			return why
		}
		return w.removeGit(ctx, driver, l.WorkKey, deadline, at)
	}
	// else the keeper would make the release work volume
	if there, err = Exists(ctx, w.docker, w.Volume(), deadline); err != nil {
		return err.Error()
	}
	if why := last(); why != "" {
		return why
	}
	// moved stays set: docker may still end a create of the volume that did not answer
	return w.takeAway(ctx, l.WorkKey, there, deadline)
}

// removeLeftoverVolume is a purge without a row: Purging, the volume's removal
// and Remove as one. purgeAt is left alone, as it is the count of a purge of
// the estate, which may still be at its own removal.
func (w *ReleaseWork) removeLeftoverVolume(ctx context.Context, driver docker.ContainersDriver, workKey, volume string, at uint64,
	last func() string, deadline time.Duration) string {
	argv, err := w.docker.Argv.VolumeRm(volume)
	if err != nil {
		return err.Error()
	}
	if why := w.begin(ctx, workKey, volume, last, deadline); why != "" {
		return why
	}
	gone := w.docker.RunWithin(ctx, argv, deadline)
	if !gone.OK() && (gone.TimedOut || !names.Absent(gone.Detail())) {
		if !gone.TimedOut && !runner.DockerUnsettled(gone.Detail()) {
			w.set(w.removing, workKey, false) // refused clearly, as Kept; else docker may still remove it
		}
		return "docker could not remove it: " + names.Brief(gone.Detail())
	}
	w.log.Info("system-runner purged " + volume)
	if why := w.removeGit(ctx, driver, workKey, deadline, at); why != "" {
		w.log.Warn("system-runner " + why) // a git volume alone is a leftover of its own
	}
	w.forgetPurged(workKey, at)
	return ""
}
