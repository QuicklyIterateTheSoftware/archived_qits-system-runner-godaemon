package leases

import (
	"context"
	"slices"
	"strings"

	"qits.wohlben.eu/qits-system-golib/protocol"
)

// The leases half of a purge (Java: SystemRunnerDomain.purge), for the
// housekeeping area's housekeeping.WorkVolumes.

// WorkVolumeOf is the work volume a lease of entry mounts; false when its work
// key names none.
func (d *Domain) WorkVolumeOf(entry protocol.LeaseEntry) (string, bool) {
	v, err := d.launcher.WorkVolumeOf(entry)
	if err != nil || v == "" {
		return "", false
	}
	return v, true
}

// ReleaseWorkPurged removes a RELEASE request's bound git volume once its
// volume was purged (qits-3510). Any other work key is left alone.
func (d *Domain) ReleaseWorkPurged(ctx context.Context, workKey string) {
	if !strings.HasPrefix(workKey, protocol.ReleaseWorkKeyPrefix) {
		return
	}
	d.releaseWork.Remove(ctx, d.env.Docker.Driver, workKey, d.env.Docker.Deadline)
}

// StillPurged reports whether the newest estate still purges volume and holds
// its work key no more (qits-4383): the purge's list is an older estate's.
func (d *Domain) StillPurged(volume string) bool {
	e := d.latest()
	if e == nil || !slices.Contains(e.Purges, volume) {
		return false
	}
	for _, key := range e.WorkVolumes {
		if held, err := d.volumes.Work(key); err == nil && held == volume {
			return false
		}
	}
	return true
}

// ReleaseWorkPurging moves the directory of a request away before its volume
// is removed (qits-5456); false when the volume must stay for now.
func (d *Domain) ReleaseWorkPurging(ctx context.Context, volume, workKey string) bool {
	return d.releaseWork.Purging(ctx, workKey, func() bool { return d.StillPurged(volume) }, d.env.Docker.Deadline)
}

// SweepPurged deletes the directories the purges moved away (qits-5456).
func (d *Domain) SweepPurged(ctx context.Context) {
	d.releaseWork.Sweep(ctx, d.env.Docker.Deadline)
}

// SweepGoCache deletes the node's Go caches of past days (qits-5474) and the
// pnpm stores nobody uses (qits-5495).
func (d *Domain) SweepGoCache(ctx context.Context) {
	d.releaseWork.SweepGo(ctx, d.env.Docker.Deadline)
	d.releaseWork.SweepStores(ctx, d.env.Docker.Deadline)
}

// ReleaseWorkKept is said when docker refused to remove a request's volume.
func (d *Domain) ReleaseWorkKept(workKey string) {
	if strings.HasPrefix(workKey, protocol.ReleaseWorkKeyPrefix) {
		d.releaseWork.Kept(workKey)
	}
}
