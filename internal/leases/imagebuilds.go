package leases

import (
	"context"
	"fmt"
	"strings"

	"qits.wohlben.eu/qits-system-golib/protocol"

	"qits.wohlben.eu/qits-system-runner-godaemon/internal/leases/names"
)

// The image builds of release leases on the node's shared builder that
// qits-release begins and ends itself (qits-5338): the build runs in the step
// daemon of the lease's container, so the runner sees neither its start nor its
// end and is told both.

// builds sets a begun build's key apart from <lease>/<exec id>, the key a runner
// from before qits-5338 wrote down for a command's build: neither id holds a slash.
const builds = "/build/"

func buildKey(leaseID, buildID string) string { return leaseID + builds + buildID }

// SharesBuilder is whether the node has a shared builder with its keeper.
func (d *Domain) SharesBuilder() bool { return d.sharedBuilds() != nil }

// ImageBuild is the one answer to an image-build frame; it never panics.
func (d *Domain) ImageBuild(ctx context.Context, r protocol.SharedImageBuild) (answer protocol.ImageBuildResult) {
	say := func(status protocol.DockerStatus, detail string) protocol.ImageBuildResult {
		return protocol.ImageBuildResult{RequestID: r.RequestID, Status: status, Detail: nonEmpty(detail)}
	}
	defer func() {
		if p := recover(); p != nil {
			d.log.Warn(fmt.Sprintf("system-runner's %s of image build %s in lease %s failed: %v", r.Op, r.BuildID, r.LeaseID, p))
			answer = say(protocol.StatusFailed, fmt.Sprintf("image build %s failed: %v", r.Op, p))
		}
	}()
	switch r.Op {
	case protocol.ImageBuildBegin:
		address, status, detail := d.beginBuild(ctx, r)
		answer = say(status, detail)
		answer.Address = nonEmpty(address)
		return answer
	case protocol.ImageBuildEnd:
		d.endBuild(ctx, r)
		return say(protocol.StatusOK, "")
	}
	return say(protocol.StatusFailed, "not an image build op: "+string(r.Op))
}

func (d *Domain) beginBuild(ctx context.Context, r protocol.SharedImageBuild) (address string, status protocol.DockerStatus, detail string) {
	// counted before the mirror is asked, so that Busy sees the begin or the begin sees the hold
	d.beginning.Add(1)
	defer d.beginning.Add(-1)
	entry, ok := d.entryOf(r.LeaseID)
	if !ok || entry.Desired != protocol.DesiredRunning || entry.SlotType != protocol.SlotRelease {
		return "", protocol.StatusNotFound, "no running RELEASE lease " + r.LeaseID + " on this target"
	}
	container, err := d.names.Container(r.LeaseID)
	if err != nil {
		return "", protocol.StatusFailed, names.Brief(err.Error())
	}
	seen, ok, err := d.containers.Inspect(ctx, container)
	if err != nil {
		return "", protocol.StatusFailed, names.Brief(err.Error())
	}
	if !ok || !seen.Running() {
		return "", protocol.StatusNotFound, "lease " + r.LeaseID + " has no running container on this target"
	}
	k, key, image := d.sharedBuilds(), buildKey(r.LeaseID, r.BuildID), deref(r.Image)
	artifacts, builder := policyOf(entry)
	why := ""
	switch {
	case k == nil:
		why = "this runner has no shared builder"
	case !builder:
		why = "its lease is no image builder"
	default:
		// One that runs waits for nothing: the mirror's hold waits for it (Busy).
		if !k.Runs(key) {
			if waits := d.mirrorWaits(); waits != nil && artifacts == names.ArtifactsLeaseNetwork {
				return "", protocol.StatusRefused, *waits
			}
			if short := k.Refusal(ctx); short != "" {
				return "", protocol.StatusRefused, short
			}
		}
		address, why = k.Begin(ctx, key, deref(entry.WorkVolume), image, container)
	}
	// Never in silence: a build that keeps to its own builder looks like any other.
	if address == "" {
		d.log.Warn(fmt.Sprintf("system-runner's image build %s in lease %s builds %s with its request's own builder: %s", r.BuildID, r.LeaseID, image, why))
		return "", protocol.StatusOK, names.Brief(why)
	}
	d.log.Info(fmt.Sprintf("system-runner's image build %s in lease %s builds %s with the shared builder", r.BuildID, r.LeaseID, image))
	return address, protocol.StatusOK, ""
}

// endBuild needs neither the lease nor its container: the keeper knows the
// build, after a restart of the runner too. What takes long goes on after it.
func (d *Domain) endBuild(ctx context.Context, r protocol.SharedImageBuild) {
	k, key := d.sharedBuilds(), buildKey(r.LeaseID, r.BuildID)
	if k == nil || !k.Finish(ctx, key) {
		return
	}
	d.bgMu.Lock() // as background: no Add once Close waits
	defer d.bgMu.Unlock()
	if d.closed.Load() {
		return // the next clean-up notes what it used
	}
	d.wg.Add(1)
	go func() {
		defer d.wg.Done()
		k.End(d.ctx, key)
	}()
}

// imageBuilds is a begun build that has not ended, or one being begun, as Busy
// says it; "" when there is none. A build whose container went is none.
func (d *Domain) imageBuilds(ctx context.Context) string {
	if d.beginning.Load() > 0 {
		return "an image build begins"
	}
	if running := d.sharedBuildsNow(ctx); len(running) > 0 {
		return running[0].String()
	}
	return ""
}

// sharedBuild is an image build begun by a frame.
type sharedBuild struct{ leaseID, buildID string }

func (b sharedBuild) String() string {
	return "image build " + b.buildID + " of lease " + b.leaseID + " runs"
}

// sharedBuildsNow is the begun builds that have not ended.
func (d *Domain) sharedBuildsNow(ctx context.Context) (running []sharedBuild) {
	k := d.sharedBuilds()
	if k == nil {
		return nil
	}
	// One of an older runner's commands is not asked for: the command itself
	// counts while it runs (steps.go), and nobody ends the build. It ends with
	// its container (buildplane.Keeper.settle).
	for _, key := range k.Building(ctx, func(key string) bool { return strings.Contains(key, builds) }) {
		leaseID, buildID, _ := strings.Cut(key, builds)
		running = append(running, sharedBuild{leaseID, buildID})
	}
	return running
}
