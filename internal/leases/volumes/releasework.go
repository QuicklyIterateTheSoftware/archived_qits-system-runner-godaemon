package volumes

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"time"

	"qits.wohlben.eu/qits-integrations-golib/docker"
	"qits.wohlben.eu/qits-system-golib/protocol"

	"qits.wohlben.eu/qits-system-runner-godaemon/internal/identity"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/leases/names"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/runner"
)

// ReleaseWorkPurpose is the release work volume's purpose: qits-system-runner-release-work-<id8>.
const ReleaseWorkPurpose = "release-work"

// Root is where the keeper mounts the release work volume.
const Root = protocol.PreparerWorkDir

// Mkdir is `sh -c Mkdir sh <key> [git]` in the keeper: the request's directory, never
// through a symlink; with git (qits-3510) its git directory too. Under umask 0 a new
// directory is 0777 from the start, so another user's git init cannot find it 0755
// before the chmod (qits-5239).
const Mkdir = "set -e\n" +
	"umask 0\n" +
	"chown 0:0 " + Root +
	"\nchmod 0755 " + Root +
	"\nd=" + Root + "/$1\n" +
	"if [ -L \"$d\" ]; then echo \"$d is a symlink\" >&2; exit 1; fi\n" +
	"mkdir -p \"$d\"\n" +
	"chmod 0777 \"$d\"\n" +
	"if [ \"${2:-}\" = " + names.ReleaseGit + " ]; then\n" +
	"  g=$d/" + names.ReleaseGit + "\n" +
	"  if [ -L \"$g\" ]; then echo \"$g is a symlink\" >&2; exit 1; fi\n" +
	"  mkdir -p \"$g\"\n" +
	"  chmod 0777 \"$g\"\n" +
	"fi\n"

// ReleaseWork is the target's release work (qits-3601): where the standing
// preparer reaches every request's checkout, while a request's own lease
// reaches its own alone. One volume per target holds one directory per
// request; a request's work volume is a local volume bound to its directory.
// The directories are made, moved away and removed by `docker exec` in the
// keeper, one standing container from the runner's own image (keeper.go), and
// a bound volume by `docker volume create` (qits-5028): no container starts or
// exits for either. They were short root helpers, each an exit that cost a sync of
// the upper filesystem on ZFS. How a purge removes one is in purged.go.
//
// Every request volume the estate holds is bound, also on a node whose first
// preparer is yet to come (BindsHeld, qits-4724). One made for a lease alone
// is bound only while the estate has a preparer, or on a node where one ran
// (Binds, qits-3956). A plain one made earlier stays plain.
//
// Concurrency: the sets below sit behind one short mutex; ensure and remove of
// one work key are serialised by a lock of that key's own, never one of the
// node, so a slow exec of one request never holds another's. The keeper is
// looked at and made behind a mutex of its own, held for no exec.
type ReleaseWork struct {
	targetID string
	docker   *runner.Docker
	volumes  *Volumes
	ownImage func() string
	log      *slog.Logger
	now      func() time.Time
	// KillDeadline bounds the background kill of an exec that timed out.
	KillDeadline time.Duration
	// suffix is the random part of an entry of Purged; tests make it fixed.
	suffix func() string
	// killed, when set, is told each background kill's end (tests).
	killed func(pattern string, r runner.DockerResult)

	keeperMu    sync.Mutex
	keeperImage string
	keeperAt    time.Time

	mu       sync.Mutex
	active   bool
	ran      bool
	unsure   string
	madeKeys map[string]bool
	plain    map[string]bool
	keys     map[string]*keyLock
	// halfRemoved: a purge an older runner began in place left /work/<key>
	// half removed (before qits-5456); Ensure moves it away.
	halfRemoved map[string]bool
	// moved: a purge moved the directory away, or may have, so the volume may
	// be there without it; Ensure makes it again.
	moved map[string]bool
	// removing: docker was asked to remove the volume and may do so after its
	// deadline; Ensure asks after the volume every time.
	removing map[string]bool
	// holds counts, per key, the Ensures that found or made its volume, and
	// purgeAt is that count when its purge began (Purging): a purge that is
	// overtaken by a new hold removes nothing of it (qits-4383).
	holds   map[string]uint64
	purgeAt map[string]uint64
	// warned is what warnOnce last said, by subject.
	warned map[string]string
	// unlisted: Purged may hold entries that left lacks. So it is at the start.
	unlisted bool
	// goSwept is when SweepGo last deleted; SweepGo's alone.
	goSwept time.Time
	// storesSwept is when SweepStores last looked; SweepStores' alone.
	storesSwept time.Time
	// left is the listed entries that are not deleted yet; Sweep's alone.
	left []string
}

type keyLock struct {
	mu    sync.Mutex
	users int
}

// NewReleaseWork is the release work of v's target; ownImage is the runner's
// own image, "" while docker has not said it yet.
func NewReleaseWork(d *runner.Docker, v *Volumes, ownImage func() string, log *slog.Logger) *ReleaseWork {
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	if ownImage == nil {
		ownImage = func() string { return "" }
	}
	return &ReleaseWork{targetID: v.TargetID(), docker: d, volumes: v, ownImage: ownImage, log: log,
		now: time.Now, KillDeadline: KillDeadline, suffix: randomSuffix,
		madeKeys: map[string]bool{}, plain: map[string]bool{}, keys: map[string]*keyLock{},
		halfRemoved: map[string]bool{}, moved: map[string]bool{}, removing: map[string]bool{},
		holds: map[string]uint64{}, purgeAt: map[string]uint64{}, warned: map[string]string{}, unlisted: true}
}

// lock serialises the work of one key.
func (w *ReleaseWork) lock(key string) func() {
	w.mu.Lock()
	k := w.keys[key]
	if k == nil {
		k = &keyLock{}
		w.keys[key] = k
	}
	k.users++
	w.mu.Unlock()
	k.mu.Lock()
	return func() {
		k.mu.Unlock()
		w.mu.Lock()
		k.users--
		if k.users == 0 {
			delete(w.keys, key)
		}
		w.mu.Unlock()
	}
}

// gitLock serialises the bound git volume of one key: its removal by a purge
// and its making by EnsureGit. Taken after the key's lock, never before it.
func (w *ReleaseWork) gitLock(key string) func() { return w.lock("\x00git/" + key) }

// Kept is said when docker refused to remove the volume a purge asked it to:
// it stays, and is not asked after again. Its directory was moved away.
func (w *ReleaseWork) Kept(workKey string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	delete(w.removing, workKey)
	delete(w.purgeAt, workKey)
}

// NotListed is said when docker did not list the volume of workKey: what is
// known of it may be from before a removal docker finished late (qits-4383),
// so the next Ensure asks docker again.
func (w *ReleaseWork) NotListed(workKey string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	delete(w.madeKeys, workKey)
	delete(w.plain, workKey)
}

// heldSince reports whether workKey was held since its count was at.
func (w *ReleaseWork) heldSince(workKey string, at uint64) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.holds[workKey] != at
}

func (w *ReleaseWork) held(workKey string, made bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if made {
		w.madeKeys[workKey] = true
	} else {
		w.plain[workKey] = true
	}
	w.holds[workKey]++
}

// Active reports whether the latest estate has a running preparer.
func (w *ReleaseWork) Active() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.active
}

// SetActive is set by each estate.
func (w *ReleaseWork) SetActive(active bool) {
	w.mu.Lock()
	w.active = active
	w.mu.Unlock()
}

// Volume is qits-system-runner-release-work-<id8>.
func (w *ReleaseWork) Volume() string { return identity.MustNodeName(w.targetID, ReleaseWorkPurpose) }

// EnsureRoot makes the release work volume, owner-labelled; idempotent.
func (w *ReleaseWork) EnsureRoot(ctx context.Context, driver docker.ContainersDriver, deadline time.Duration) docker.OpResult {
	return w.volumes.EnsureNode(ctx, driver, w.Volume(), deadline)
}

// Binds reports whether a request's work volume is made bound: while the
// estate has a preparer, and on a node where one ran before (qits-3956). One
// whose docker cannot say makes none for now (Unsure) and is asked again.
func (w *ReleaseWork) Binds(ctx context.Context) bool {
	binds, _ := w.BindsWhy(ctx)
	return binds
}

// BindsWhy is Binds, and why it is no answer ("" when it is one): its caller's
// own, never what another lane's call left (qits-4383).
func (w *ReleaseWork) BindsWhy(ctx context.Context) (bool, string) {
	w.mu.Lock()
	if w.active || w.ran {
		w.unsure = ""
		w.mu.Unlock()
		return true, ""
	}
	w.mu.Unlock()
	ran, err := Exists(ctx, w.docker, w.Volume(), 0)
	w.mu.Lock()
	defer w.mu.Unlock()
	if err != nil {
		w.unsure = err.Error()
		return false, w.unsure
	}
	w.unsure = ""
	w.ran = w.ran || ran
	return ran, ""
}

// BindsHeld reports whether a request volume the estate holds is made bound:
// where Binds says so, and on a node whose first preparer is yet to come
// (qits-4724). While the runner does not know its own image, none is made.
func (w *ReleaseWork) BindsHeld(ctx context.Context) bool {
	binds, _ := w.BindsHeldWhy(ctx)
	return binds
}

// BindsHeldWhy is BindsHeld, and why it is no answer, as BindsWhy.
func (w *ReleaseWork) BindsHeldWhy(ctx context.Context) (bool, string) {
	binds, unsure := w.BindsWhy(ctx)
	if binds {
		return true, ""
	}
	if unsure == "" && w.ownImage() == "" {
		unsure = "docker did not say yet which image system-runner runs from"
		w.mu.Lock()
		w.unsure = unsure
		w.mu.Unlock()
	}
	return unsure == "", unsure
}

// Unsure is why the last Binds, of any caller, was no answer; "" when it was one.
func (w *ReleaseWork) Unsure() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.unsure
}

// Made reports whether the directory of workKey is made.
func (w *ReleaseWork) Made(workKey string) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.madeKeys[workKey]
}

func (w *ReleaseWork) set(m map[string]bool, key string, on bool) {
	w.mu.Lock()
	if on {
		m[key] = true
	} else {
		delete(m, key)
	}
	w.mu.Unlock()
}

func (w *ReleaseWork) has(m map[string]bool, key string) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return m[key]
}

func (w *ReleaseWork) mountpoint(ctx context.Context) (string, string) {
	argv, err := w.docker.Argv.VolumeInspectFormat(w.Volume(), "{{.Mountpoint}}")
	if err != nil {
		return "", err.Error()
	}
	r := w.docker.Run(ctx, argv)
	mp := strings.TrimSpace(r.Stdout)
	if !r.OK() || !strings.HasPrefix(mp, "/") {
		return "", "docker did not say where " + w.Volume() + " is: " + names.Brief(r.Detail())
	}
	return mp, ""
}

const noImage = "system-runner knows no image of its own to make the release work directory with"

// Ensure makes the work volume of workKey, bound to its directory in the
// release work volume. Nothing when it exists already, bound or plain.
// "" when it is there, else why not.
func (w *ReleaseWork) Ensure(ctx context.Context, driver docker.ContainersDriver, workKey string, deadline time.Duration) string {
	unlock := w.lock(workKey)
	defer unlock()
	// while docker may still finish a removal it did not answer, it is asked every time
	if !w.has(w.removing, workKey) && !w.has(w.moved, workKey) {
		if bound := w.has(w.madeKeys, workKey); bound || w.has(w.plain, workKey) {
			w.held(workKey, bound) // counted too: a purge that waits for the key's lock sees it
			return ""
		}
	}
	name, err := w.volumes.Work(workKey)
	if err != nil {
		return err.Error()
	}
	device, there, err := w.device(ctx, name)
	if err != nil {
		return err.Error()
	}
	if there {
		bound := strings.HasSuffix(device, "/"+workKey)
		if bound && w.has(w.moved, workKey) {
			if why := w.directoryAgain(ctx, workKey, deadline); why != "" {
				return why
			}
		}
		w.held(workKey, bound)
		return ""
	}
	w.set(w.madeKeys, workKey, false)
	w.set(w.plain, workKey, false)
	if root := w.EnsureRoot(ctx, driver, deadline); !root.OK {
		return "docker could not create the volume " + w.Volume() + ": " + names.Brief(root.Detail)
	}
	image := w.ownImage()
	if image == "" {
		return noImage
	}
	mp, why := w.mountpoint(ctx)
	if why != "" {
		return why
	}
	if why := w.purgeOver(ctx, workKey, deadline); why != "" {
		return why
	}
	if why := w.makeDirectory(ctx, image, workKey, deadline); why != "" {
		return why
	}
	if why := w.bind(ctx, name, mp+"/"+workKey, workKey, deadline); why != "" {
		return why
	}
	w.set(w.removing, workKey, false) // that removal is over: this is another volume
	w.held(workKey, true)
	w.log.Info("system-runner made the work volume " + name + ", bound to " + w.Volume() + "/" + workKey)
	return ""
}

// EnsurePlain is Volumes.EnsureWork for a request's volume that is not bound
// (Binds), behind the key's lock and counted as a hold, so that the removal of
// a leftover (leftovers.go) never runs beside it (qits-5464).
func (w *ReleaseWork) EnsurePlain(ctx context.Context, driver docker.ContainersDriver, workKey string, deadline time.Duration) docker.OpResult {
	unlock := w.lock(workKey)
	defer unlock()
	made := w.volumes.EnsureWork(ctx, driver, workKey, deadline)
	if made.OK {
		w.mu.Lock()
		w.holds[workKey]++
		w.mu.Unlock()
	}
	return made
}

// makeDirectory makes the directory of workKey in the keeper. "" or why not.
func (w *ReleaseWork) makeDirectory(ctx context.Context, image, workKey string, deadline time.Duration) string {
	if r := w.inKeeper(ctx, image, Mkdir, deadline, workKey); !r.OK() {
		return "could not make the release work directory " + workKey + ": " + names.Brief(r.Detail())
	}
	w.set(w.moved, workKey, false)
	w.storeIn(ctx, image, workKey, deadline)
	return ""
}

// directoryAgain makes the directory of a volume that is there although a
// purge moved its directory away (qits-5456), once no move of it is at work.
func (w *ReleaseWork) directoryAgain(ctx context.Context, workKey string, deadline time.Duration) string {
	image := w.ownImage()
	if image == "" {
		return noImage
	}
	if key, why := w.purgeInKeeper(ctx, workKey); why != "" {
		return why
	} else if key != "" {
		return "the release work keeper " + w.Keeper() + " still purges the release work directory " + workKey
	}
	return w.makeDirectory(ctx, image, workKey, deadline)
}

// purgeOver is "" when nothing of an earlier purge of workKey is left
// (qits-4383): nothing at work on its directory in the keeper, no helper an
// older runner left that still deletes in it, and no half of a checkout, which
// is moved away and never deleted in place (qits-5456).
func (w *ReleaseWork) purgeOver(ctx context.Context, workKey string, deadline time.Duration) string {
	if why := w.helpersOver(ctx, workKey, deadline); why != "" {
		return why
	}
	key, why := w.purgeInKeeper(ctx, workKey)
	if why != "" {
		return why
	}
	if key != "" {
		w.set(w.halfRemoved, workKey, true)
		return "the release work keeper " + w.Keeper() + " still purges the release work directory " + workKey
	}
	if w.has(w.halfRemoved, workKey) {
		if why := w.moveAway(ctx, workKey, deadline); why != "" {
			return "could not finish the purge of the release work directory " + workKey + ": " + why
		}
	}
	return ""
}

// helpersOver is "" when no purge helper of workKey is at work: one a runner
// from before qits-5028 ran as a container of its own, left on a node that
// rolled over mid-purge. A helper is found by what it mounts and the key it
// was given, whatever its name; never a container with the lease label, nor
// the keeper. One that ended is removed, and what it purged counts as half
// removed.
func (w *ReleaseWork) helpersOver(ctx context.Context, workKey string, deadline time.Duration) string {
	argv, err := w.docker.Argv.PsFiltered(true,
		[]string{docker.LabelFilter(identity.OwnerLabel(), w.targetID), "volume=" + w.Volume()},
		"{{.ID}}|{{.State}}|{{.Label \""+identity.WorkLabel()+"\"}}|{{.Label \""+identity.KeeperLabel()+"\"}}")
	if err != nil {
		return err.Error()
	}
	listed := w.docker.RunWithin(ctx, argv, deadline)
	if !listed.OK() {
		return "docker could not say whether " + workKey + " is still being purged: " + names.Brief(listed.Detail())
	}
	for _, line := range strings.Split(listed.Stdout, "\n") {
		fields := strings.Split(strings.TrimSpace(line), "|")
		if len(fields) < 3 || strings.TrimSpace(fields[2]) != "" {
			continue // a lease's own container
		}
		if len(fields) > 3 && strings.TrimSpace(fields[3]) != "" {
			continue // the keeper, which purgeInKeeper looks into
		}
		id := fields[0]
		ia, err := w.docker.Argv.InspectTypeContainerFormat(id, "{{json .Args}}")
		if err != nil {
			continue
		}
		args := w.docker.RunWithin(ctx, ia, w.inspectDeadline())
		if !args.OK() {
			if !args.TimedOut && names.Absent(args.Detail()) {
				continue
			}
			return "docker did not say what the helper " + id + " does in " + w.Volume() + ": " + names.Brief(args.Detail())
		}
		if !strings.Contains(args.Stdout, `"`+workKey+`"`) || !strings.Contains(args.Stdout, "rm -rf") {
			continue // another request's, or no purge
		}
		w.set(w.halfRemoved, workKey, true)
		if fields[1] == "running" {
			return "the helper " + id + " still purges the release work directory " + workKey
		}
		ra, err := w.docker.Argv.RmReferences([]string{id})
		if err != nil {
			return err.Error()
		}
		gone := w.docker.RunWithin(ctx, ra, deadline)
		if !gone.OK() && (gone.TimedOut || !names.Absent(gone.Detail())) {
			return "the helper that purged the release work directory " + workKey + " may still run: " + names.Brief(gone.Detail())
		}
	}
	return ""
}

// bind makes the volume name bound to device, labelled as EnsureWork labels
// one (qits-5028: docker volume create, it was a helper's mount). "" or why not.
func (w *ReleaseWork) bind(ctx context.Context, name, device, workKey string, deadline time.Duration) string {
	argv, err := BoundVolumeCreate(w.docker.Argv, name, device, []docker.KeyValue{
		{Key: identity.OwnerLabel(), Value: w.targetID},
		{Key: identity.DriverNamespace() + WorkKeyLabelSuffix, Value: workKey}})
	if err != nil {
		return "docker could not create the volume " + name + ": " + err.Error()
	}
	if r := w.docker.RunWithin(ctx, argv, deadline); !r.OK() {
		return "docker could not create the volume " + name + ": " + names.Brief(r.Detail())
	}
	return ""
}

// EnsureGit makes the bound git volume of workKey (qits-3510): <key>/git made
// in the keeper every time, and the volume bound to it when it is
// not there. One bound elsewhere is refused. Only after Ensure made the work
// volume bound. "" when it is there, else why not.
func (w *ReleaseWork) EnsureGit(ctx context.Context, driver docker.ContainersDriver, workKey string, deadline time.Duration) string {
	unlock := w.lock(workKey)
	defer unlock()
	unlockGit := w.gitLock(workKey)
	defer unlockGit()
	if !w.has(w.madeKeys, workKey) {
		return "the work volume of " + workKey + " is not bound into " + w.Volume() + ", so its git store cannot be mounted read-only"
	}
	name, err := w.volumes.WorkGit(workKey)
	if err != nil {
		return err.Error()
	}
	image := w.ownImage()
	if image == "" {
		return noImage
	}
	mp, why := w.mountpoint(ctx)
	if why != "" {
		return why
	}
	if r := w.inKeeper(ctx, image, Mkdir, deadline, workKey, names.ReleaseGit); !r.OK() {
		return "could not make the git directory of " + workKey + ": " + names.Brief(r.Detail())
	}
	device := mp + "/" + workKey + "/" + names.ReleaseGit
	bound, there, err := w.device(ctx, name)
	if err != nil {
		return err.Error()
	}
	if there {
		if bound == device {
			return ""
		}
		return "the volume " + name + " is not bound to " + device + ", so it is not mounted"
	}
	if why := w.bind(ctx, name, device, workKey, deadline); why != "" {
		return why
	}
	w.log.Info("system-runner made the git volume " + name + ", bound to " + w.Volume() + "/" + workKey + "/" + names.ReleaseGit)
	return ""
}

// device is the device a volume is bound to ("" for a plain one), there
// false when there is no such volume; an error when docker cannot say.
func (w *ReleaseWork) device(ctx context.Context, name string) (string, bool, error) {
	argv, err := w.docker.Argv.VolumeInspectFormat(name, "{{.Name}}|{{index .Options \"device\"}}")
	if err != nil {
		return "", false, err
	}
	r := w.docker.Run(ctx, argv)
	out := strings.TrimSpace(r.Stdout)
	if r.OK() && (out == name || strings.HasPrefix(out, name+"|")) {
		return strings.TrimPrefix(out[len(name):], "|"), true, nil
	}
	if !r.OK() && !r.TimedOut && names.Absent(r.Detail()) {
		return "", false, nil
	}
	return "", false, errors.New("docker could not say whether volume " + name + " exists: " + r.Detail())
}

// Remove ends the purge of workKey after docker removed its volume: it
// removes the bound git volume. The directory was moved away before (Purging),
// and Sweep deletes it. Never fails; a failure is logged.
//
// A hold of the key since its purge began (Purging; else since this call)
// wins (qits-4383): qits-system allows a new hold once it sees the volume
// gone, and the new hold's git volume is never removed.
func (w *ReleaseWork) Remove(ctx context.Context, driver docker.ContainersDriver, workKey string, deadline time.Duration) {
	w.mu.Lock()
	at, purging := w.purgeAt[workKey]
	if !purging {
		at = w.holds[workKey]
	}
	delete(w.purgeAt, workKey)
	w.mu.Unlock()
	if why := w.removeGit(ctx, driver, workKey, deadline, at); why != "" {
		w.log.Warn("system-runner " + why)
	}
	w.forgetPurged(workKey, at)
}

// forgetPurged ends what is remembered of workKey once its volume is gone,
// unless it was held since its count was at.
func (w *ReleaseWork) forgetPurged(workKey string, at uint64) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.holds[workKey] == at { // nothing is left to ask after
		delete(w.madeKeys, workKey)
		delete(w.plain, workKey)
		delete(w.moved, workKey)
		delete(w.removing, workKey)
	}
}

// overtaken logs a purge a new hold of workKey came before, and says so.
func (w *ReleaseWork) overtaken(workKey string, at uint64) bool {
	if !w.heldSince(workKey, at) {
		return false
	}
	w.log.Info("system-runner keeps the git volume of " + workKey +
		": the key is held again since its purge began")
	return true
}

// removeGit removes the git volume of workKey, never forced, unless the key was
// held since its count was at. "" or why it could not.
func (w *ReleaseWork) removeGit(ctx context.Context, driver docker.ContainersDriver, workKey string, deadline time.Duration, at uint64) string {
	unlock := w.gitLock(workKey)
	defer unlock()
	if w.overtaken(workKey, at) {
		return ""
	}
	name, err := w.volumes.WorkGit(workKey)
	if err != nil {
		return "could not purge the git volume of " + workKey + ": " + err.Error()
	}
	gone := op(driver.RemoveVolume(ctx, name, deadline))
	if gone.OK {
		w.log.Info("system-runner purged " + name)
	} else if !names.Absent(gone.Detail) {
		return "could not purge " + name + ": " + gone.Detail
	}
	return ""
}

// argsJSON is how docker prints {{json .Args}}; tests use it.
func argsJSON(args ...string) string {
	b, _ := json.Marshal(args)
	return string(b)
}
