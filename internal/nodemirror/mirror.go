package nodemirror

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log/slog"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"qits.wohlben.eu/qits-integrations-golib/docker"
	"qits.wohlben.eu/qits-system-golib/protocol"

	"qits.wohlben.eu/qits-system-runner-godaemon/internal/buildplane"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/identity"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/leases"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/leases/names"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/leases/volumes"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/runner"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/settings"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/statefile"
)

// The node mirror (git qits-3003, artifacts qits-3004, images qits-3005) and
// the routing files that point the node's leases at it. Java: NodeMirrorPlane;
// its class comment is the specification. What differs, by qits-4386:
//
//   - The reachability probe starts no container: the runner asks the mirror
//     over the network from its own process (an HTTP GET of
//     http://<gateway>:47380/ready..., 5 s), where the Java ran a
//     `docker run --rm --network <lease network> wget`. A probe that timed out
//     says nothing about the mirror: while the mirror's own health check says
//     healthy it is taken as reached (unless the last real answer was a
//     refusal), so nothing waits for it, and the check
//     reports "unknown (timed out)".
//   - Every helper container (the routing writer, the state opener) gets a
//     unique per-call name <base>-<6 hex> under the owner label, and one that
//     timed out is removed in the background (volumes.Helpers); its file is
//     written again at the next look.
//   - The release containers are told when their steps wait for the mirror, and
//     when it was stopped, by two more files of the routing volume (qits-5518, tell.go).
//   - A replacement's image is on the node before the old mirror is touched
//     (qits-5049): it is pulled beside the passes, which go on looking at and
//     routing the old mirror, and one that cannot be had leaves it as it is.
//   - A healthy mirror is stopped once no release step and no image build runs (qits-5199, hold.go).
//   - A new image that does not serve goes, and the one before comes back (qits-5569, trial.go).
//
// Converge runs on the node/mirror lane and on the area's own look ticker,
// one at a time (its own lock, which no lease lane takes). What leases read
// (Artifacts, GitWaits, GitObjects, ReleaseWaits) takes only a short lock.

const (
	Mirror           = "mirror"
	StatePurpose     = "mirror-git"
	OldStatePurpose  = "mirror-state" // docker's own volume, before GitDirectory
	ArtifactsPurpose = "mirror-artifacts"
	ImagesPurpose    = "mirror-images"
	NodeGitPurpose   = "node-git"
	Writer           = "node-git-write"
	Prober           = "mirror-probe"
	StampLabelSuffix = "mirror"
	ResetsFile       = "node-mirror-resets.json"
	Port             = 47380
	ImagesPort       = buildplane.ImagesPort
	// LeftHelperLooks is how many looks rewrite a file after its writer timed out.
	LeftHelperLooks = 3
	ProbeTimeout    = 5 * time.Second
	DataDir         = "/var/lib/qits-mirror-node"
	ArtifactsDir    = "/var/lib/qits-mirror-node-artifacts"
	ImagesDir       = "/var/lib/qits-mirror-node-images"
	Ready           = "/ready"
	ReadyGit        = "/ready/git"
	ReadyArtifacts  = "/ready/artifacts"
	MemoryBytes     = int64(512 * 1024 * 1024)
	WriterTarget    = "/node-git"
	File            = "gitconfig"
	ContentEnv      = "QITS_NODE_GITCONFIG"
	WriterArg0      = "qits-node-gitconfig"
	ArtifactsFile   = "artifacts.env"
	ArtifactsEnv    = "QITS_NODE_ARTIFACTS_ENV"
	ArtifactsArg0   = "qits-node-artifacts-env"
	OpenerTarget    = "/state"
	OpenerArg0      = "qits-node-git-open"
	OpenScript      = "chmod 0755 " + OpenerTarget + "\n"
	NodePrefix      = "QITS_NODE_"

	EnvClientID       = "QITS_MIRROR_NODE_CLIENT_ID"
	EnvClientSecret   = "QITS_MIRROR_NODE_CLIENT_SECRET"
	EnvTokenURL       = "QITS_MIRROR_NODE_TOKEN_URL"
	EnvGithostURL     = "QITS_MIRROR_NODE_GITHOST_URL"
	EnvEventsURL      = "QITS_MIRROR_NODE_EVENTS_URL"
	EnvProjectsURL    = "QITS_MIRROR_NODE_PROJECTS_URL"
	EnvDataDir        = "QITS_MIRROR_NODE_DATA_DIR"
	EnvBindAddress    = "QITS_MIRROR_NODE_BIND_ADDRESS"
	EnvPort           = "QITS_MIRROR_NODE_PORT"
	EnvGit            = "QITS_MIRROR_NODE_GIT"
	EnvArtifacts      = "QITS_MIRROR_NODE_ARTIFACTS"
	EnvRegistryURL    = "QITS_MIRROR_NODE_REGISTRY_URL"
	EnvMirrorURL      = "QITS_MIRROR_NODE_MIRROR_URL"
	EnvArtifactsDir   = "QITS_MIRROR_NODE_ARTIFACTS_DIR"
	EnvGoModulePrefix = "QITS_MIRROR_NODE_GO_MODULE_PREFIX"
	EnvImages         = "QITS_MIRROR_NODE_IMAGES"
	EnvImageMirrorURL = "QITS_MIRROR_NODE_IMAGE_MIRROR_URL"
	EnvImagesBind     = "QITS_MIRROR_NODE_IMAGES_BIND_ADDRESS"
	EnvImagesPort     = "QITS_MIRROR_NODE_IMAGES_PORT"
	EnvImagesDir      = "QITS_MIRROR_NODE_IMAGES_DIR"
	LookEvery         = 15 * time.Second
	unknownTimedOut   = "unknown (timed out)"
)

var (
	githostURL     = regexp.MustCompile(`^https://[A-Za-z0-9.-]+(:[0-9]{1,5})?(/[A-Za-z0-9._~-]+)*/?$`)
	goModulePrefix = regexp.MustCompile(`^[a-z0-9-]+(\.[a-z0-9-]+)+(/[A-Za-z0-9._~-]+)*/?$`)
)

// WriteScript writes $<env> to /node-git/<file> whole. Java: NodeMirrorPlane.writeScript.
func WriteScript(env, file string) string {
	return "set -e\n" + "umask 022\n" + "chmod 0755 /node-git\n" +
		"printf '%s' \"$" + env + "\" > /node-git/" + file + ".tmp\n" +
		"chmod 0644 /node-git/" + file + ".tmp\n" +
		"mv -f /node-git/" + file + ".tmp /node-git/" + file + "\n"
}

// RoutingFile is one of the routing volume's files: the two below, and what tell.go tells the release steps.
type RoutingFile struct{ File, ContentEnv, Arg0, Script string }

var (
	GitRouting       = RoutingFile{File, ContentEnv, WriterArg0, WriteScript(ContentEnv, File)}
	ArtifactsRouting = RoutingFile{ArtifactsFile, ArtifactsEnv, ArtifactsArg0, WriteScript(ArtifactsEnv, ArtifactsFile)}
)

// NodeName is a variable as artifacts.env spells it: QITS_ becomes QITS_NODE_.
func NodeName(variable string) string {
	return NodePrefix + strings.TrimPrefix(variable, "QITS_")
}

// Seen is the mirror container as docker sees it now. Java: NodeMirrorPlane.Mirror.
type Seen struct {
	Presence                      buildplane.Presence
	Stamp, Status, Health, Detail string
}

// State is absent, healthy, starting, unhealthy, unknown or foreign.
func (s Seen) State() string {
	switch s.Presence {
	case buildplane.Absent:
		return "absent"
	case buildplane.Unknown:
		return "unknown"
	case buildplane.Foreign:
		return "foreign"
	}
	if s.Status != "running" {
		return "unhealthy"
	}
	switch s.Health {
	case "healthy":
		return "healthy"
	case "starting":
		return "starting"
	}
	return "unhealthy"
}

// Healthy is State() == healthy.
func (s Seen) Healthy() bool { return s.State() == "healthy" }

// Runs is whether it may be read through, healthy or not.
func (s Seen) Runs() bool {
	return s.Presence == buildplane.Present && s.Status != "exited" && s.Status != "created" && s.Status != "dead"
}

// KV is one environment entry in the mirror's fixed order.
type KV struct{ Key, Value string }

// Desired is the container the configuration asks for. Java: NodeMirrorPlane.Desired.
type Desired struct {
	Spec         docker.ContainerSpec
	Env          []KV
	Gateway      string
	BuildGateway string
	Stamp        string
}

// reach is one reachability question and its answer.
type reach struct {
	what       string
	reachedFor string
	// refusedFor is the build and gateway a real probe last refused, "" otherwise:
	// only a real answer decides what a later timeout means.
	refusedFor  string
	unreachable bool
	// last is the last probe's outcome: reached, unreachable, unknown (timed out), "" none.
	last string
}

func (r *reach) forget() { r.reachedFor, r.unreachable, r.last = "", false, "" }

// Plane is what the mirror takes of the build plane: its network, made the
// builder's way, and the replan before each routing. buildplane.Area.
type Plane interface {
	BuildNetwork() string
	EnsureNetwork(ctx context.Context) string
	Recache()
}

// Registry pulls an image under the session's registry login. signin's
// leases.Registry port; "" on success.
type Registry interface {
	PullImage(ctx context.Context, image string) string
}

// ProbeAnswer is one reachability probe's answer.
type ProbeAnswer struct {
	OK, TimedOut bool
	Detail       string
}

// Options are the area's seams; every zero field has its production value.
type Options struct {
	// Plane is the build plane (its network, Recache); nil derives the network alone.
	Plane Plane
	// Registry pulls the mirror's image; nil is a plain docker pull under the pull deadline.
	Registry Registry
	// HelperImage is the image the writer runs; nil reads the runner's own (OwnImage).
	HelperImage func(ctx context.Context) string
	// Probe asks url from this process; nil is HTTPProbe.
	Probe func(ctx context.Context, url string) ProbeAnswer
	// Helpers replaces the helper runner (tests).
	Helpers *volumes.Helpers
	// LookEvery is the look's interval; 0 is LookEvery, negative is none (tests).
	LookEvery time.Duration
	// AskAgain is when a lease docker did not answer for is looked at again
	// (qits-4677); 0 is AskAgainAfter, negative is never (tests).
	AskAgain time.Duration
	// CopyWithin bounds the copy of the old git volume; 0 for CopyDeadline.
	CopyWithin time.Duration
}

// Area is the ported node mirror. Java: NodeMirrorPlane, NodeImages, NodeGitObjectsView.
type Area struct {
	env       runner.Env
	log       *slog.Logger
	docker    *runner.Docker
	targetID  string
	network   *leases.Network
	plane     Plane
	registry  Registry
	helper    func(ctx context.Context) string
	probe     func(ctx context.Context, url string) ProbeAnswer
	helpers   *volumes.Helpers
	resetsAt  string
	lookEvery time.Duration
	askAgain  time.Duration

	container, stateVolume, artifactsVolume, imagesVolume, nodeGitVolume string
	oldVolume, guestVolume, holdVolume                                   string
	writer, prober, imagesNetwork                                        string

	// converging is held by one convergence at a time: never by a lease lane.
	converging sync.Mutex

	// mu guards everything below that a lease or the check reads.
	mu             sync.Mutex
	config         *protocol.NodeMirror
	resets         *protocol.NodeMirrorResets
	acked          bool
	built          *Desired
	kept           *Desired // still runs while built is another one (qits-5049); after a restart known by its stamp alone
	gitReach       reach
	artifactsReach reach
	written        *string
	writtenArts    *string
	leaseArtifacts map[string]string
	leaseGit       string
	stateOpen      bool
	applied        *protocol.NodeMirrorResets
	// writeAgain counts the looks a file is written again after a writer that
	// timed out, which docker may still run and which may write over a newer content.
	writeAgain      map[string]int
	timedOutHelpers map[string]bool
	// waited is what the leases not made yet wait for, until each is there (qits-5510).
	waited map[needs]bool
	engine *int
	// asked is what docker answered a lease not made yet, by lease id (qits-4677).
	asked   map[string]*asking
	readers Readers
	hold    hold
	wait    wait
	trial   trial
	served  served // a pass's own, as is unsaved: ServedFile does not have it
	unsaved bool
	made    time.Time // when the mirror was last started
	guest   guest
	// resetWaits is each reset that is asked for and not done, by option.
	resetWaits map[string]resetWait

	// converge-only state
	refused       *protocol.NodeMirror
	foreignWarned bool
	tries         map[string]*resetTry // the resets that are not done, by volume
	oldGone       bool                 // oldVolume is known to be gone
	copyFailed    bool                 // the copy of oldVolume took too long once
	copyWithin    time.Duration
	noRoom        bool // there was no room to copy oldVolume
	told          told
	pulling       *pulling
	damaged       damaged
	// decided: this process has once decided the routing. Until then the files are the runner's before it (route, tellWaits).
	decided bool

	stop     chan struct{}
	stopOnce sync.Once
	looping  sync.Once
}

var _ NodeMirror = (*Area)(nil)

// New is the node mirror of env's target.
func New(env runner.Env, o Options) (*Area, error) {
	id := env.Settings.RunnerID
	log := env.Logger(area)
	network, err := leases.NewNetwork(id, env.Docker)
	if err != nil {
		return nil, err
	}
	a := &Area{env: env, log: log, docker: env.Docker, targetID: id, network: network, plane: o.Plane,
		registry: o.Registry, helper: o.HelperImage, probe: o.Probe, helpers: o.Helpers,
		resetsAt: filepath.Join(env.Settings.StateDir, ResetsFile), lookEvery: o.LookEvery,
		askAgain: o.AskAgain, asked: map[string]*asking{}, waited: map[needs]bool{}, leaseArtifacts: map[string]string{},
		writeAgain: map[string]int{}, resetWaits: map[string]resetWait{}, tries: map[string]*resetTry{}, timedOutHelpers: map[string]bool{},
		copyWithin: o.CopyWithin, gitReach: reach{what: "git"}, artifactsReach: reach{what: "artifacts"}, stop: make(chan struct{})}
	a.served = a.readServed()
	if a.helper == nil {
		own := &ownImage{docker: env.Docker}
		a.helper = own.get
	}
	if a.probe == nil {
		a.probe = HTTPProbe
	}
	if a.helpers == nil {
		a.helpers = volumes.NewHelpers(id, env.Docker, log)
	}
	if a.lookEvery == 0 {
		a.lookEvery = LookEvery
	}
	if a.askAgain == 0 {
		a.askAgain = AskAgainAfter
	}
	names := []*string{&a.container, &a.stateVolume, &a.artifactsVolume, &a.imagesVolume, &a.nodeGitVolume,
		&a.writer, &a.prober, &a.oldVolume, &a.guestVolume, &a.holdVolume}
	for i, purpose := range []string{Mirror, StatePurpose, ArtifactsPurpose, ImagesPurpose, NodeGitPurpose, Writer, Prober, OldStatePurpose, GuestPurpose, HoldPurpose} {
		n, err := owned(id, purpose)
		if err != nil {
			return nil, err
		}
		*names[i] = n
	}
	if a.plane != nil {
		a.imagesNetwork = a.plane.BuildNetwork()
	} else {
		bn, err := buildplane.NamesOf(id)
		if err != nil {
			return nil, err
		}
		a.imagesNetwork = bn.Network
		p, err := buildplane.NewPlane(id, env.Docker, log, settings.Buildkit{}, 1, nil)
		if err != nil {
			return nil, err
		}
		a.plane = ownPlane{p}
	}
	return a, nil
}

type ownPlane struct{ p *buildplane.Plane }

func (o ownPlane) BuildNetwork() string                     { return o.p.Names().Network }
func (o ownPlane) EnsureNetwork(ctx context.Context) string { return o.p.EnsureNetwork(ctx) }
func (o ownPlane) Recache()                                 {}

func owned(targetID, purpose string) (string, error) {
	name, err := identity.NodeName(targetID, purpose)
	if err != nil {
		return "", err
	}
	if buildplane.PlatformNames[name] || !strings.HasPrefix(name, identity.NamePrefix+"-") {
		return "", fmt.Errorf("%s is not this runner's to create", name)
	}
	return name, nil
}

// Container is qits-system-runner-mirror-<id8>.
func (a *Area) Container() string { return a.container }

// StateVolume is the git state volume, which is GitDirectory.
func (a *Area) StateVolume() string { return a.stateVolume }

// ArtifactsVolume is the artifacts cache (qits-3004).
func (a *Area) ArtifactsVolume() string { return a.artifactsVolume }

// ImagesVolume is the image cache (qits-3005).
func (a *Area) ImagesVolume() string { return a.imagesVolume }

// NodeGitVolume is the routing volume.
func (a *Area) NodeGitVolume() string { return a.nodeGitVolume }

// StampLabel is qits.system.runner.mirror.
func StampLabel() string { return identity.DriverNamespace() + StampLabelSuffix }

// Written is what this process last wrote to the git routing file; nil before.
func (a *Area) Written() *string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.written
}

// WrittenArtifacts is what this process last wrote to artifacts.env; nil before.
func (a *Area) WrittenArtifacts() *string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.writtenArts
}

// LeaseGit is the git base a RELEASE lease created now gets, "" for none.
func (a *Area) LeaseGit() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.leaseGit
}

// LeaseArtifacts is the artifacts values a RELEASE lease created now gets.
func (a *Area) LeaseArtifacts() map[string]string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return copyMap(a.leaseArtifacts)
}

// Teardown is the mirror's containers, then its volumes: the dispatcher puts
// the volumes last.
func (a *Area) Teardown() []runner.TeardownItem {
	items := []runner.TeardownItem{{Kind: runner.TeardownContainer, Name: a.container},
		{Kind: runner.TeardownContainer, Name: a.writer}, {Kind: runner.TeardownContainer, Name: a.prober}}
	a.mu.Lock()
	for _, n := range sortedKeys(a.timedOutHelpers) {
		items = append(items, runner.TeardownItem{Kind: runner.TeardownContainer, Name: n})
	}
	a.mu.Unlock()
	for _, v := range []string{a.stateVolume, a.oldVolume, a.artifactsVolume, a.imagesVolume, a.nodeGitVolume} {
		items = append(items, runner.TeardownItem{Kind: runner.TeardownVolume, Name: v})
	}
	return a.guestTeardown(items)
}

// Stop ends the look.
func (a *Area) Stop() { a.stopOnce.Do(func() { close(a.stop) }) }

// Converge brings the mirror to the Ack's nodeMirror after any reset its
// nodeMirrorResets asks for, then the routing; nil mirror is off. From the
// first Ack on it is also done at every look (LookEvery), as the Java domain
// converged the mirror at every look. Never panics.
func (a *Area) Converge(ctx context.Context, ack protocol.Ack) {
	a.mu.Lock()
	a.config, a.resets, a.acked = ack.NodeMirror, ack.NodeMirrorResets, true
	a.mu.Unlock()
	a.converging.Lock()
	a.convergeLocked(ctx)
	a.converging.Unlock()
	if a.lookEvery > 0 {
		a.looping.Do(func() { go a.look() })
	}
}

func (a *Area) look() {
	for {
		t := time.NewTimer(a.untilLook())
		select {
		case <-a.stop:
			t.Stop()
			return
		case <-t.C:
		}
		if !a.converging.TryLock() {
			continue // a convergence runs: it is the look
		}
		ctx, cancel := context.WithCancel(context.Background())
		go func() {
			select {
			case <-a.stop:
				cancel()
			case <-ctx.Done():
			}
		}()
		a.convergeLocked(ctx)
		cancel()
		a.converging.Unlock()
	}
}

// ConvergeNow is one convergence to the newest configuration (tests).
func (a *Area) ConvergeNow(ctx context.Context, m *protocol.NodeMirror, resets *protocol.NodeMirrorResets) {
	a.Converge(ctx, protocol.Ack{NodeMirror: m, NodeMirrorResets: resets})
}

func (a *Area) convergeLocked(ctx context.Context) {
	a.mu.Lock()
	cfg := off()
	if a.config != nil {
		cfg = *a.config
	}
	resets := protocol.NodeMirrorResets{}
	if a.resets != nil {
		resets = *a.resets
	}
	a.mu.Unlock()
	guard := func(what string, fn func()) {
		defer func() {
			if r := recover(); r != nil {
				a.log.Warn(fmt.Sprintf("system-runner could not %s: %v", what, r))
			}
		}()
		fn()
	}
	// nodes-18: before anything is changed, whose the mirror is
	claim, routes, known := a.claim(ctx)
	a.guest.looked = a.guest.looked || known
	switch {
	case !known:
		a.log.Warn("system-runner leaves its node mirror as it is: docker did not say whether the agent of nodes-control has it")
		a.unanswered()
		a.moreTime()
		if !a.guest.looked {
			return // not even the routing: it may be the agent's
		}
	case claim != "" && !a.unfinished():
		guard("leave its node mirror to the agent", func() { a.visits(ctx, claim, routes, cfg, resets) })
	default:
		guard("take its node mirror back", func() { a.leaves(ctx) })
		guard("reset its node mirror", func() { a.reset(ctx, resets) })
		guard("reconcile its node mirror", func() { a.reconcile(ctx, cfg) })
	}
	a.plane.Recache() // before route: a lease it lets go reads the builder's tables (qits-5510)
	guard("write its node's routing", func() {
		if !a.isGuest() || !a.agentHolds(ctx) { // else it is back in a moment, and the steps wait
			a.route(ctx, cfg)
		}
	})
	guard("end its node mirror's hold", a.endHold)
	// qits-4030, qits-5510: a lease that waited is made now, once nothing it needs is missing
	a.mu.Lock()
	kick := false
	for n := range a.waited {
		if a.waitsLocked(n) == "" {
			delete(a.waited, n)
			kick = true
		}
	}
	a.mu.Unlock()
	if kick && a.env.Kick != nil {
		a.env.Kick()
	}
	guard("tell its release steps of its node mirror", func() {
		if !a.isGuest() {
			a.tellWaits(ctx, true)
		}
	})
}

func off() protocol.NodeMirror { return protocol.NodeMirror{} }

// --- the reset (qits-3021) ---------------------------------------------------------------------

// Applied is the reset generations applied so far, read once from the state directory.
func (a *Area) Applied() protocol.NodeMirrorResets {
	a.mu.Lock()
	known := a.applied
	a.mu.Unlock()
	if known != nil {
		return *known
	}
	r := a.readApplied()
	a.mu.Lock()
	a.applied = &r
	a.mu.Unlock()
	return r
}

func (a *Area) readApplied() protocol.NodeMirrorResets {
	data, err := os.ReadFile(a.resetsAt)
	if os.IsNotExist(err) {
		return protocol.NodeMirrorResets{}
	}
	var r protocol.NodeMirrorResets
	if err == nil {
		r, err = parseResets(data)
	}
	if err != nil {
		a.log.Warn(fmt.Sprintf("system-runner cannot read %s, so it counts no node mirror reset as applied: %s",
			a.resetsAt, err.Error()))
		return protocol.NodeMirrorResets{}
	}
	return r
}

func parseResets(data []byte) (protocol.NodeMirrorResets, error) {
	var wire map[string]any
	if err := json.Unmarshal(data, &wire); err != nil {
		return protocol.NodeMirrorResets{}, err
	}
	gen := func(key string) (int64, error) {
		v, ok := wire[key]
		if !ok || v == nil {
			return 0, nil
		}
		f, ok := v.(float64)
		if !ok {
			return 0, fmt.Errorf("nodeMirrorResets.%s is not a number: %v", key, v)
		}
		if f != math.Trunc(f) {
			return 0, fmt.Errorf("nodeMirrorResets.%s is not a whole number: %v", key, v)
		}
		if f < 0 {
			return 0, fmt.Errorf("nodeMirrorResets.%s is negative: %v", key, v)
		}
		return int64(f), nil
	}
	var r protocol.NodeMirrorResets
	var err error
	if r.Git, err = gen("git"); err != nil {
		return r, err
	}
	if r.Artifacts, err = gen("artifacts"); err != nil {
		return r, err
	}
	if r.Images, err = gen("images"); err != nil {
		return r, err
	}
	return r, nil
}

// wire is the Java's toWire: git always, the others only when positive, in that order.
func wireResets(r protocol.NodeMirrorResets) string {
	s := `{"git":` + strconv.FormatInt(r.Git, 10)
	if r.Artifacts > 0 {
		s += `,"artifacts":` + strconv.FormatInt(r.Artifacts, 10)
	}
	if r.Images > 0 {
		s += `,"images":` + strconv.FormatInt(r.Images, 10)
	}
	return s + "}\n"
}

// The reset options, as they are logged and, by their short name, reported.
const (
	gitOption, artifactsOption, imagesOption = "git mirror", "artifacts cache", "image cache"
)

var resetNames = map[string]string{gitOption: "git", artifactsOption: "artifacts", imagesOption: "images"}

// resetWait is a reset that is not done yet: since when it is tried, and why it waits.
type resetWait struct {
	generation int64
	since      time.Time
	why        string
}

// resetIs keeps why option's reset is not done; "" when it is.
func (a *Area) resetIs(option string, generation int64, why string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	was, waited := a.resetWaits[option]
	if why == "" {
		delete(a.resetWaits, option)
		return
	}
	if !waited || was.generation != generation {
		was = resetWait{generation: generation, since: a.env.Clock()}
	}
	was.why = names.Brief(why)
	a.resetWaits[option] = was
}

func (a *Area) reset(ctx context.Context, asked protocol.NodeMirrorResets) {
	done := a.Applied()
	if asked.Git > done.Git {
		a.resetOption(ctx, gitOption, a.stateVolume, asked.Git, done.Git,
			protocol.NodeMirrorResets{Git: asked.Git, Artifacts: done.Artifacts, Images: done.Images})
	}
	done = a.Applied()
	if asked.Artifacts > done.Artifacts {
		a.resetOption(ctx, artifactsOption, a.artifactsVolume, asked.Artifacts, done.Artifacts,
			protocol.NodeMirrorResets{Git: done.Git, Artifacts: asked.Artifacts, Images: done.Images})
	}
	done = a.Applied()
	if asked.Images > done.Images {
		a.resetOption(ctx, imagesOption, a.imagesVolume, asked.Images, done.Images,
			protocol.NodeMirrorResets{Git: done.Git, Artifacts: done.Artifacts, Images: asked.Images})
	}
}

func (a *Area) resetOption(ctx context.Context, option, volume string, generation, before int64,
	now protocol.NodeMirrorResets) {
	t := a.try(volume, generation)
	if len(t.said) == 0 {
		a.log.Info(fmt.Sprintf("system-runner resets its node %s: generation %d asked, %d applied", option, generation, before))
	}
	notDone := a.resetVolume(ctx, volume, t)
	a.resetIs(option, generation, notDone)
	if notDone != "" {
		if t.news(notDone) {
			if !t.until.IsZero() && notDone == t.pause() {
				a.log.Warn(fmt.Sprintf("system-runner could not reset its node %s (generation %d) and paused it; check Docker and the containers holding the volume on this node: %s",
					option, generation, notDone))
			} else {
				a.log.Info(fmt.Sprintf("system-runner could not reset its node %s yet (generation %d), it tries again"+
					" at the next look: %s", option, generation, notDone))
			}
		}
		return
	}
	unrecorded := statefile.WriteAtomic(a.resetsAt, []byte(wireResets(now)), 0o644)
	a.mu.Lock()
	a.applied = &now
	a.built = nil
	a.forgetReachesLocked()
	a.mu.Unlock()
	if unrecorded != nil {
		a.log.Warn(fmt.Sprintf("system-runner reset its node %s (generation %d) but could not record it, so a"+
			" restart resets it once more: cannot write %s: %s", option, generation, a.resetsAt, unrecorded.Error()))
		return
	}
	a.log.Info(fmt.Sprintf("system-runner reset its node %s (generation %d): %s and %s are gone", option, generation,
		a.container, volume))
}

func (a *Area) forgetReachesLocked() {
	a.gitReach.forget()
	a.artifactsReach.forget()
	a.leaseArtifacts = map[string]string{}
	a.leaseGit = ""
}

func (a *Area) resetVolume(ctx context.Context, volume string, t *resetTry) string {
	if paused := a.paused(t); paused != "" {
		return paused
	}
	seen := a.Mirror(ctx)
	if seen.Presence == buildplane.Unknown {
		a.hold.resetAsked = true // nothing is known to have changed
		return "docker did not say whether " + a.container + " exists: " + seen.Detail
	}
	if seen.Presence == buildplane.Foreign {
		return "a container named " + a.container + " is not this runner's node mirror"
	}
	all := []string{volume}
	if volume == a.stateVolume {
		all = append(all, a.oldVolume) // else the next mirror would be filled from it again
	}
	if waits := a.clears(ctx, seen, t, all...); waits != "" {
		if t.until.IsZero() {
			t.why = waits
		}
		return waits
	}
	if failed := a.wipe(ctx, seen, volume); failed != "" {
		a.resetFailed(t, failed)
		return failed
	}
	delete(a.tries, volume)
	return ""
}

// wipe takes the mirror and the volume away: "" when done, else what stopped it.
func (a *Area) wipe(ctx context.Context, seen Seen, volume string) string {
	git := volume == a.stateVolume
	if routed := a.unroute(ctx); routed != "" && !a.stopped(seen, routed) {
		return routed
	}
	if seen.Presence == buildplane.Present && !a.end(ctx, seen) {
		return a.container + " could not be removed"
	}
	if git {
		if kept := a.removeVolume(ctx, a.oldVolume); kept != "" {
			return kept
		}
	}
	if kept := a.removeVolume(ctx, volume); kept != "" || !git {
		return kept
	}
	return a.emptyDirectory(ctx) // docker removes the volume, not the directory it is
}

func (a *Area) removeVolume(ctx context.Context, volume string) string {
	argv, err := a.docker.Argv.VolumeRm(volume)
	if gone := a.run(ctx, argv, err); !gone.OK() && !names.Absent(gone.Detail()) {
		return volume + " could not be removed: " + gone.Detail()
	}
	return ""
}

// mounting is the containers that mount volume, but the mirror; why is what docker did not say.
func (a *Area) mounting(ctx context.Context, volume string) (others []string, why string) {
	argv, err := a.docker.Argv.PsFiltered(true, []string{"volume=" + volume}, "{{.Names}}")
	users := a.run(ctx, argv, err)
	if !users.OK() {
		return nil, "docker did not say which containers mount " + volume + ": " + users.Detail()
	}
	for _, line := range strings.Split(users.Stdout, "\n") {
		if n := strings.TrimSpace(line); n != "" && n != a.container {
			others = append(others, n)
		}
	}
	return others, ""
}

// unroute sends both routings back to the platform and new RELEASE leases the
// platform's URLs: "" when done, else what stopped it.
func (a *Area) unroute(ctx context.Context) string {
	a.mu.Lock()
	a.leaseArtifacts = map[string]string{}
	a.leaseGit = ""
	written, arts := a.written, a.writtenArts
	a.mu.Unlock()
	a.decided = true
	a.tellWaits(ctx, false) // before the stop: from here on it does not serve, also where no hold said so
	if a.helper(ctx) != "" {
		if written == nil || *written != "" {
			if why := a.write(ctx, GitRouting, ""); why != "" {
				return "the routing could not be sent back to githost: " + why
			}
		}
		if arts == nil || *arts != "" {
			if why := a.write(ctx, ArtifactsRouting, ""); why != "" {
				return "the artifacts routing could not be sent back to the platform: " + why
			}
		}
	}
	return ""
}

func (a *Area) stopped(seen Seen, why string) bool {
	if seen.Presence != buildplane.Present || seen.Status == "running" || seen.Status == "restarting" {
		return false
	}
	a.log.Warn(fmt.Sprintf("system-runner goes on without sending its routing back: its node mirror %s is %s and"+
		" serves nothing (%s)", a.container, seen.Status, why))
	return true
}

// --- the mirror --------------------------------------------------------------------------------

func (a *Area) reconcile(ctx context.Context, cfg protocol.NodeMirror) {
	why := Refusal(cfg)
	if why != "" {
		if a.refused == nil || !equalMirror(*a.refused, cfg) {
			c := cfg
			a.refused = &c
			a.log.Warn("system-runner runs no node mirror: " + why)
		}
	} else {
		a.refused = nil
	}
	seen := a.Mirror(ctx)
	if seen.Presence == buildplane.Unknown {
		a.unanswered()
		a.moreTime()
	}
	if !cfg.Any() || why != "" {
		a.settle()
		a.setBuilt(nil)
		if seen.Presence == buildplane.Present {
			if a.mayStop(ctx, seen, ChangeWait) != "" {
				return
			}
			a.log.Info(fmt.Sprintf("system-runner removes its node mirror %s: the option is off", a.container))
			if routed := a.unroute(ctx); routed != "" && !a.stopped(seen, routed) {
				a.log.Warn("system-runner keeps its node mirror until its routing is gone: " + routed)
				return
			}
			a.end(ctx, seen)
		}
		return
	}
	// A network docker does not tell of says nothing about the mirror that runs: it stays routed (qits-5579).
	if network := a.network.Ensure(ctx); network != "" {
		a.unanswered()
		a.log.Warn("system-runner runs no node mirror: " + network)
		return
	}
	gateway := a.Gateway(ctx, a.network.Name())
	if gateway == "" {
		a.unanswered()
		return
	}
	buildGateway := ""
	if cfg.Images {
		if no := a.plane.EnsureNetwork(ctx); no != "" {
			a.unanswered()
			a.log.Warn("system-runner runs no node mirror: " + no)
			return
		}
		if buildGateway = a.Gateway(ctx, a.imagesNetwork); buildGateway == "" {
			a.unanswered()
			return
		}
	}
	cfg = a.imageToRun(cfg, seen)
	built := a.Desired(cfg, gateway, buildGateway)
	a.setBuilt(&built)
	switch seen.Presence {
	case buildplane.Unknown:
		a.log.Warn(fmt.Sprintf("system-runner could not inspect its node mirror %s: %s", a.container, seen.Detail))
		return
	case buildplane.Foreign:
		a.settle()
		if !a.foreignWarned {
			a.foreignWarned = true
			a.log.Warn(fmt.Sprintf("a container named %s exists and is not this runner's node mirror; it was left alone", a.container))
		}
		return
	case buildplane.Present:
		a.foreignWarned = false
		learned := a.learn(ctx, str(cfg.Image), built, seen)
		if built.Stamp == seen.Stamp {
			failed := a.tried(cfg, seen, gateway, buildGateway)
			if failed == "" {
				a.settle()
			} else if a.replacementHere(ctx, a.back(cfg)) { // else it stays, and may serve yet
				if a.end(ctx, seen) { // nobody was sent to it
					a.fallBack(ctx, cfg, gateway, buildGateway, failed)
				}
				return
			}
			if cfg.Git && !up(seen) {
				a.prepareDirectory(ctx) // docker starts no container whose directory is gone
			}
			a.startStopped(ctx, seen)
			if cfg.Git && up(seen) {
				a.dropOldVolume(ctx, built)
			}
			return
		}
		a.keep(seen.Stamp, gateway, buildGateway)
		if !a.replacementHere(ctx, cfg) {
			a.startStopped(ctx, seen)
			return
		}
		if !learned {
			a.unanswered() // neither its patience nor its way back is known: the next look has both
			return
		}
		patience := ChangeWait
		if a.wayBack(cfg, gateway, buildGateway) != "" {
			patience = IdleWait
		}
		if a.mayStop(ctx, seen, patience) != "" {
			return
		}
		a.log.Info(fmt.Sprintf("system-runner replaces its node mirror: stamp %s, configured %s", seen.Stamp, built.Stamp))
		if routed := a.unroute(ctx); routed != "" && !a.stopped(seen, routed) {
			a.log.Warn("system-runner keeps its node mirror until its routing is gone: " + routed)
			return
		}
		a.settle() // not before: one that stays is routed on
		if !a.end(ctx, seen) {
			return
		}
	case buildplane.Absent:
		a.foreignWarned = false
		a.settle()
	}
	a.tryOut(ctx, cfg, built, a.wayBack(cfg, gateway, buildGateway), !seen.Healthy(), gateway, buildGateway)
}

func up(seen Seen) bool { return seen.Status == "running" || seen.Status == "restarting" }

func (a *Area) startStopped(ctx context.Context, seen Seen) {
	if up(seen) {
		return
	}
	argv, err := a.docker.Argv.StartByReference(a.container)
	if started := a.run(ctx, argv, err); !started.OK() {
		a.log.Warn("system-runner could not start its node mirror: " + started.Detail())
	}
}

// setBuilt is the wanted mirror; the one wanted before is kept until settle,
// for a pass that cannot inspect which of the two runs.
func (a *Area) setBuilt(d *Desired) {
	a.mu.Lock()
	if d != nil && a.kept == nil && a.built != nil && a.built.Stamp != d.Stamp {
		a.kept = a.built
	}
	a.built = d
	a.mu.Unlock()
}

// keep names the running mirror of stamp as the kept one.
func (a *Area) keep(stamp, gateway, buildGateway string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.kept == nil || a.kept.Stamp != stamp {
		a.kept = &Desired{Stamp: stamp, Gateway: gateway, BuildGateway: buildGateway}
	}
}

// ofLocked is the mirror a container of stamp was made as: the kept one, else the wanted one.
func (a *Area) ofLocked(stamp string) *Desired {
	if a.kept != nil && a.built != nil && a.kept.Stamp == stamp {
		return a.kept
	}
	return a.built
}

// settle ends the wait for a replacement's image: no mirror is kept and no pull runs.
func (a *Area) settle() {
	a.mu.Lock()
	a.kept = nil
	a.mu.Unlock()
	a.damaged = damaged{}
	if a.pulling != nil {
		a.pulling.cancel()
		a.pulling = nil
	}
}

// Refusal is why cfg cannot run; "" for one that can, and for off.
func Refusal(cfg protocol.NodeMirror) string {
	if !cfg.Any() {
		return ""
	}
	if cfg.Images {
		for _, b := range []struct {
			key string
			v   *string
		}{{"registryUrl", cfg.RegistryURL}, {"imageMirrorUrl", cfg.ImageMirrorURL}} {
			if !githostURL.MatchString(str(b.v)) {
				return "the Ack's nodeMirror." + b.key + " is not an https URL of plain characters: " + nullable(b.v)
			}
		}
	}
	required := []struct {
		key string
		v   *string
	}{{"image", cfg.Image}, {"clientId", cfg.ClientID}, {"clientSecret", cfg.ClientSecret}, {"tokenUrl", cfg.TokenURL}}
	if cfg.Git {
		required = append(required, struct {
			key string
			v   *string
		}{"eventsUrl", cfg.EventsURL}, struct {
			key string
			v   *string
		}{"projectsUrl", cfg.ProjectsURL})
	}
	for _, r := range required {
		if r.v == nil || strings.TrimSpace(*r.v) == "" || *r.v == "null" {
			return "the Ack's nodeMirror has no " + r.key
		}
	}
	if cfg.Git && (cfg.GithostURL == nil || !githostURL.MatchString(*cfg.GithostURL)) {
		return "the Ack's nodeMirror.githostUrl is not an https URL of plain characters: " + nullable(cfg.GithostURL)
	}
	if cfg.Artifacts {
		for _, b := range []struct {
			key string
			v   *string
		}{{"registryUrl", cfg.RegistryURL}, {"mirrorUrl", cfg.MirrorURL}} {
			if !githostURL.MatchString(str(b.v)) {
				return "the Ack's nodeMirror." + b.key + " is not an https URL of plain characters: " + nullable(b.v)
			}
		}
		if cfg.GoModulePrefix != nil && !goModulePrefix.MatchString(*cfg.GoModulePrefix) {
			return "the Ack's nodeMirror.goModulePrefix is not a Go module path such as qits.example.org: " + *cfg.GoModulePrefix
		}
	}
	return ""
}

// Gateway is a network's first IPv4 gateway from one network inspect; "", logged, when none.
func (a *Area) Gateway(ctx context.Context, network string) string {
	inspected := a.docker.Run(ctx, a.docker.Argv.SwarmNetworkInspect(network, "{{range .IPAM.Config}}{{.Gateway}} {{end}}"))
	if !inspected.OK() {
		a.log.Warn(fmt.Sprintf("system-runner runs no node mirror: docker did not say %s's gateway: %s", network, inspected.Detail()))
		return ""
	}
	out := strings.TrimSpace(inspected.Stdout)
	for _, addr := range strings.Fields(out) {
		if buildplane.IPv4(addr) {
			return addr
		}
	}
	a.log.Warn(fmt.Sprintf("system-runner runs no node mirror: %s names no IPv4 gateway (%s)", network, out))
	return ""
}

// Desired is the container cfg asks for at gateway (and its image part at buildGateway).
func (a *Area) Desired(cfg protocol.NodeMirror, gateway, buildGateway string) Desired {
	env := Environment(cfg, gateway, buildGateway)
	spec := docker.ContainerSpec{Image: str(cfg.Image), ExplicitName: a.container, Network: "host",
		PullPolicy: docker.PullMissing, Security: docker.SecurityPosture{Memory: strconv.FormatInt(MemoryBytes, 10)},
		Env: map[string]string{}}
	for _, kv := range env {
		spec.Env[kv.Key] = kv.Value
	}
	if cfg.Git {
		spec.SharedMounts = append(spec.SharedMounts, docker.SharedMount{SharedName: a.stateVolume, ContainerPath: DataDir})
	}
	if cfg.Artifacts {
		spec.SharedMounts = append(spec.SharedMounts, docker.SharedMount{SharedName: a.artifactsVolume, ContainerPath: ArtifactsDir})
	}
	if cfg.Images {
		spec.SharedMounts = append(spec.SharedMounts, docker.SharedMount{SharedName: a.imagesVolume, ContainerPath: ImagesDir})
	}
	return Desired{Spec: spec, Env: env, Gateway: gateway, BuildGateway: buildGateway, Stamp: a.Stamp(spec, env, cfg)}
}

// Environment is the mirror's environment in the Java's fixed order (the
// stamp's material is in this order, so a Java runner's mirror is adopted).
func Environment(cfg protocol.NodeMirror, gateway, buildGateway string) []KV {
	var env []KV
	put := func(k, v string) {
		for i := range env {
			if env[i].Key == k {
				env[i].Value = v
				return
			}
		}
		env = append(env, KV{k, v})
	}
	put(EnvClientID, str(cfg.ClientID))
	put(EnvClientSecret, str(cfg.ClientSecret))
	put(EnvTokenURL, str(cfg.TokenURL))
	if cfg.Git {
		put(EnvGithostURL, trimSlash(str(cfg.GithostURL)))
		put(EnvEventsURL, str(cfg.EventsURL))
		put(EnvProjectsURL, str(cfg.ProjectsURL))
		put(EnvDataDir, DataDir)
	}
	put(EnvBindAddress, gateway)
	put(EnvPort, strconv.Itoa(Port))
	if cfg.Artifacts {
		put(EnvGit, strconv.FormatBool(cfg.Git))
		put(EnvArtifacts, "true")
		put(EnvRegistryURL, trimSlash(str(cfg.RegistryURL)))
		put(EnvMirrorURL, trimSlash(str(cfg.MirrorURL)))
		put(EnvArtifactsDir, ArtifactsDir)
		if cfg.GoModulePrefix != nil {
			put(EnvGoModulePrefix, *cfg.GoModulePrefix)
		}
	}
	if cfg.Images {
		put(EnvGit, strconv.FormatBool(cfg.Git))
		put(EnvImages, "true")
		put(EnvRegistryURL, trimSlash(str(cfg.RegistryURL)))
		put(EnvImageMirrorURL, trimSlash(str(cfg.ImageMirrorURL)))
		put(EnvImagesBind, buildGateway)
		put(EnvImagesPort, strconv.Itoa(ImagesPort))
		put(EnvImagesDir, ImagesDir)
	}
	return env
}

// Stamp is the stamp over everything that shapes the container; the client
// secret only as its own SHA-256.
func (a *Area) Stamp(spec docker.ContainerSpec, env []KV, cfg protocol.NodeMirror) string {
	var m strings.Builder
	m.WriteString(spec.Image + "\n")
	for _, kv := range env {
		v := kv.Value
		if kv.Key == EnvClientSecret {
			v = "sha256:" + sha(v)
		}
		m.WriteString(kv.Key + "=" + v + "\n")
	}
	m.WriteString("network=" + spec.NetworkName() + "\n")
	m.WriteString("memory=" + strconv.FormatInt(MemoryBytes, 10) + "\n")
	if cfg.Git {
		m.WriteString("state=" + a.stateVolume)
	}
	if cfg.Artifacts {
		m.WriteString("\nartifacts=" + a.artifactsVolume)
	}
	if cfg.Images {
		m.WriteString("\nimages=" + a.imagesVolume)
	}
	return sha(m.String())[:16]
}

// create makes and starts the mirror: "" when it did, else why not, which it has logged.
func (a *Area) create(ctx context.Context, cfg protocol.NodeMirror, built Desired) string {
	if cfg.Git && (!a.prepareDirectory(ctx) || !a.createVolume(ctx, a.stateVolume, "state")) {
		return "its directory or its volume could not be made"
	}
	if cfg.Artifacts && !a.createVolume(ctx, a.artifactsVolume, "artifacts") {
		return "its volume could not be made"
	}
	if cfg.Images && !a.createVolume(ctx, a.imagesVolume, "images") {
		return "its volume could not be made"
	}
	if notHere := a.ensureImage(ctx, str(cfg.Image)); notHere != "" {
		a.log.Warn(fmt.Sprintf("system-runner could not pull its node mirror's image %s: %s", str(cfg.Image), names.Brief(notHere)))
		return "its image could not be pulled"
	}
	argv, err := a.docker.Argv.Create(a.docker.Namespace, a.container, built.Spec,
		map[string]string{StampLabel(): built.Stamp}, docker.ExplicitLifetime(), docker.CreateOptions{})
	if err != nil {
		a.log.Warn("system-runner runs no node mirror: " + err.Error())
		return "it could not be created"
	}
	// never logged: the argv carries the client secret
	created := a.docker.Run(ctx, argv)
	if !created.OK() {
		a.log.Warn("system-runner could not create its node mirror: " + names.Brief(redact(created.Detail(), cfg)))
		a.discard(ctx)
		return "it could not be created"
	}
	argv, err = a.docker.Argv.StartByReference(a.container)
	if started := a.run(ctx, argv, err); !started.OK() {
		a.log.Warn("system-runner could not start its node mirror: " + started.Detail())
		a.discard(ctx)
		return "it could not be started"
	}
	a.mu.Lock()
	a.made = a.env.Clock()
	a.stateOpen = false // a new container may have filled a new state volume with the image's 0750 root
	a.mu.Unlock()
	a.log.Info(fmt.Sprintf("system-runner runs its node mirror %s on the host network at %s:%d, %s's gateway",
		a.container, built.Gateway, Port, a.network.Name()))
	if cfg.Images {
		a.log.Info(fmt.Sprintf("system-runner's node mirror caches images for the builder at %s:%d, %s's gateway",
			built.BuildGateway, ImagesPort, a.imagesNetwork))
	}
	return ""
}

func redact(text string, cfg protocol.NodeMirror) string {
	if cfg.ClientSecret != nil && *cfg.ClientSecret != "" {
		return strings.ReplaceAll(text, *cfg.ClientSecret, "***")
	}
	return text
}

func (a *Area) createVolume(ctx context.Context, volume, purpose string) bool {
	spec := docker.VolumeSpec{Name: volume}
	if volume == a.stateVolume {
		spec.Directory = GitDirectory
	}
	argv, err := a.docker.Argv.VolumeCreate(a.docker.Namespace, spec,
		map[string]string{StampLabel(): purpose})
	if made := a.run(ctx, argv, err); !made.OK() {
		a.log.Warn(fmt.Sprintf("system-runner could not create %s: %s", volume, made.Detail()))
		return false
	}
	if volume != a.stateVolume {
		return true
	}
	is, known := a.namesDirectory(ctx)
	if is {
		return true
	}
	if !known {
		a.log.Warn("system-runner runs no node mirror yet: docker did not say what " + volume + " is")
		return false
	}
	// Nothing in it is needed: the directory has the repositories.
	why := a.removeVolume(ctx, volume)
	if why == "" {
		if made := a.run(ctx, argv, err); made.OK() {
			is, _ = a.namesDirectory(ctx)
		}
		if is {
			a.log.Warn(fmt.Sprintf("system-runner made %s anew: it was not %s", volume, GitDirectory))
			return true
		}
		why = "it could not be made anew"
	}
	a.log.Warn(fmt.Sprintf("system-runner runs no node mirror: %s is not %s: %s", volume, GitDirectory, why))
	return false
}

func (a *Area) remove(ctx context.Context) bool {
	argv, err := a.docker.Argv.StopByReference(a.container, 10)
	if stopped := a.run(ctx, argv, err); !stopped.OK() && !names.Absent(stopped.Detail()) {
		a.log.Warn("system-runner could not stop its node mirror: " + stopped.Detail())
	}
	argv, err = a.docker.Argv.Rm(a.container)
	if gone := a.run(ctx, argv, err); !gone.OK() && !names.Absent(gone.Detail()) {
		a.log.Warn("system-runner could not remove its node mirror: " + gone.Detail())
		return false
	}
	a.hold.asked, a.wait.asked = false, false
	return true
}

func (a *Area) discard(ctx context.Context) {
	argv, err := a.docker.Argv.Rm(a.container)
	if gone := a.run(ctx, argv, err); !gone.OK() && !names.Absent(gone.Detail()) {
		a.log.Warn(fmt.Sprintf("system-runner could not remove %s after a failed start: %s", a.container, gone.Detail()))
	}
}

// Mirror is the mirror's presence, stamp, state and health: read-only, one inspect.
func (a *Area) Mirror(ctx context.Context) Seen {
	argv, err := a.docker.Argv.InspectTypeContainerFormat(a.container, `{{index .Config.Labels "`+StampLabel()+
		`"}}|{{.State.Status}}|{{if .State.Health}}{{.State.Health.Status}}{{end}}`)
	inspected := a.run(ctx, argv, err)
	if !inspected.OK() {
		if buildplane.Gone(inspected) {
			return Seen{Presence: buildplane.Absent}
		}
		return Seen{Presence: buildplane.Unknown, Detail: inspected.Detail()}
	}
	line := strings.TrimSpace(inspected.Stdout)
	if line == "" {
		return Seen{Presence: buildplane.Absent}
	}
	parts := strings.SplitN(line, "|", 3)
	s := Seen{Stamp: parts[0]}
	if len(parts) > 1 {
		s.Status = parts[1]
	}
	if len(parts) > 2 {
		s.Health = strings.TrimSpace(parts[2])
	}
	if s.Stamp == "" || s.Stamp == "<no value>" {
		if a.isGuest() {
			return a.agents(ctx)
		}
		s.Presence, s.Stamp = buildplane.Foreign, ""
		return s
	}
	s.Presence = buildplane.Present
	return s
}

func (a *Area) run(ctx context.Context, argv []string, err error) runner.DockerResult {
	if err != nil {
		return runner.DockerResult{ExitCode: -1, Stderr: err.Error()}
	}
	return a.docker.Run(ctx, argv)
}

// --- helpers -----------------------------------------------------------------------------------

func str(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

func nullable(s *string) string {
	if s == nil {
		return "null"
	}
	return *s
}

func trimSlash(url string) string { return strings.TrimRight(url, "/") }

func sha(text string) string {
	sum := sha256.Sum256([]byte(text))
	return hex.EncodeToString(sum[:])
}

func equalMirror(x, y protocol.NodeMirror) bool {
	ps := func(m protocol.NodeMirror) []string {
		return []string{nullable(m.Image), nullable(m.ClientID), nullable(m.ClientSecret), nullable(m.TokenURL),
			nullable(m.GithostURL), nullable(m.EventsURL), nullable(m.ProjectsURL), nullable(m.RegistryURL),
			nullable(m.MirrorURL), nullable(m.ImageMirrorURL), nullable(m.GoModulePrefix),
			strconv.FormatBool(m.Git), strconv.FormatBool(m.Artifacts), strconv.FormatBool(m.Images)}
	}
	a, b := ps(x), ps(y)
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func copyMap(m map[string]string) map[string]string {
	out := make(map[string]string, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}
