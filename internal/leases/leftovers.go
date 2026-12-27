package leases

import (
	"context"
	"fmt"
	"slices"
	"sync"
	"time"

	"qits.wohlben.eu/qits-system-golib/protocol"

	"qits.wohlben.eu/qits-system-runner-godaemon/internal/leases/names"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/leases/volumes"
)

// The look for leftovers (qits-5464). A purge removes only what an estate
// names, and qits-system deletes the row of a purged volume as soon as one
// inventory lacks it. A volume that docker was still making then, or a
// directory left without its volume, is named by no estate ever after. So the
// runner looks for them itself. It removes data nobody asked it to remove:
// whatever is not certain keeps a thing on the node.

const (
	// LeftoversEvery is how often the node is looked at for leftovers, and the
	// least time from the look that first found one to the look that removes it:
	// time for a person to read the names in the log, and two estates that agree.
	LeftoversEvery = 30 * time.Minute
	// LeftoverAge is how old a leftover is at least. What is made for a lease
	// or a hold is named by an estate long before.
	LeftoverAge = 24 * time.Hour
)

// leftovers is what the looks remember, in memory only: a restart begins anew.
type leftovers struct {
	mu     sync.Mutex
	looked bool
	last   time.Time
	// found is what the last look that got every answer found, by Leftover.String.
	found map[string]foundLeftover
	// forgot counts Forget, so that a look under way notices one.
	forgot uint64
	// warned is why the last look failed, "" when it did not.
	warned string
}

type foundLeftover struct {
	// first is when it was found first, by every look since.
	first time.Time
	// holds is how often its key had been held then.
	holds uint64
}

// ForgetLeftovers begins the search anew (qits-5464): the estate holds no work
// volume, which may be qits-system's own failure to read them.
func (d *Domain) ForgetLeftovers() {
	d.leftovers.mu.Lock()
	defer d.leftovers.mu.Unlock()
	d.leftovers.forgot++
	d.leftovers.found = nil
}

func (d *Domain) forgottenSince(forgot uint64) bool {
	d.leftovers.mu.Lock()
	defer d.leftovers.mu.Unlock()
	return d.leftovers.forgot != forgot
}

// LookForLeftovers is one look, when one is due. It asks all its questions
// first; when docker or the keeper leaves one open, it removes nothing. What it
// finds for the first time it only logs. What an earlier look found at least
// LeftoversEvery ago, and every look since, it removes.
func (d *Domain) LookForLeftovers(ctx context.Context, newest func() (protocol.Estate, bool)) {
	e, ok := newest()
	if !ok {
		return
	}
	if len(e.WorkVolumes) == 0 {
		d.ForgetLeftovers()
		return
	}
	now := d.env.Clock()
	s := &d.leftovers
	s.mu.Lock()
	if s.looked && now.Sub(s.last) < LeftoversEvery {
		s.mu.Unlock()
		return
	}
	s.looked, s.last = true, now
	forgot := s.forgot
	s.mu.Unlock()

	holds := d.releaseWork.Holds() // before the questions: a hold beside them is seen
	old, err := d.oldLeftovers(ctx, e, now)
	if err != nil {
		s.mu.Lock()
		said := s.warned == err.Error()
		s.warned = err.Error()
		s.mu.Unlock()
		if !said {
			d.log.Warn("system-runner could not look for leftovers of release requests, and removes none: " + err.Error())
		}
		return
	}

	s.mu.Lock()
	s.warned = ""
	if s.forgot != forgot {
		s.mu.Unlock()
		return
	}
	before := s.found
	s.found = map[string]foundLeftover{}
	var due []volumes.Leftover
	var first []volumes.Leftover
	for _, l := range old {
		f, known := before[l.String()]
		if !known || f.holds != holds[l.WorkKey] { // held in between: it is another find
			f = foundLeftover{first: now, holds: holds[l.WorkKey]}
			first = append(first, l)
		} else if now.Sub(f.first) >= LeftoversEvery {
			due = append(due, l)
		}
		s.found[l.String()] = f
	}
	s.mu.Unlock()
	for _, l := range first {
		d.log.Info(fmt.Sprintf("system-runner found a leftover no estate names: %s, %s; it may be removed from %s on",
			l, aged(l, now), now.Add(LeftoversEvery).UTC().Format(time.RFC3339)))
	}
	for _, l := range due {
		stays := func() string {
			e, ok := newest()
			switch {
			case ctx.Err() != nil || !ok:
				return "there is no estate now that may decide it"
			case len(e.WorkVolumes) == 0 || d.forgottenSince(forgot):
				return "an estate holds no work volume"
			case d.estateNames(e, l.WorkKey):
				return "the newest estate names it"
			}
			return ""
		}
		removes := func() {
			d.log.Info(fmt.Sprintf("system-runner removes a leftover no estate names: %s, %s", l, aged(l, now)))
		}
		if d.releaseWork.RemoveLeftover(ctx, d.env.Docker.Driver, l, holds[l.WorkKey], stays, removes, d.env.Docker.Deadline) {
			s.mu.Lock()
			delete(s.found, l.String())
			s.mu.Unlock()
		}
	}
}

// oldLeftovers is the leftovers of the node that e does not name and that are
// LeftoverAge old at now. One whose age is not known, or is in the future, is
// not among them.
func (d *Domain) oldLeftovers(ctx context.Context, e protocol.Estate, now time.Time) ([]volumes.Leftover, error) {
	own, err := d.ownVolumes(ctx)
	if err != nil {
		return nil, err
	}
	all, err := d.releaseWork.Leftovers(ctx, own, func(key string) bool { return d.estateNames(e, key) }, d.env.Docker.Deadline)
	if err != nil {
		return nil, err
	}
	return slices.DeleteFunc(all, func(l volumes.Leftover) bool {
		return l.Made.IsZero() || now.Sub(l.Made) < LeftoverAge
	}), nil
}

func aged(l volumes.Leftover, now time.Time) string {
	return fmt.Sprintf("%d h old (%s)", int(now.Sub(l.Made)/time.Hour), l.Made.UTC().Format(time.RFC3339))
}

// estateNames reports whether e has anything to do with the work key: it holds it,
// purges its volume or its git volume, or has a lease with it, whatever that
// lease's desired state. The key's git volume reads as the work volume of a
// key that ends in -git, so that key counts too.
func (d *Domain) estateNames(e protocol.Estate, key string) bool {
	volume, err := d.volumes.Work(key)
	if err != nil {
		return true
	}
	git, err := d.volumes.WorkGit(key)
	if err != nil {
		return true
	}
	isKey := func(k string) bool { return k == key || k == key+names.GitSuffix }
	isVolume := func(v string) bool { return v == volume || v == git }
	if slices.ContainsFunc(e.WorkVolumes, isKey) || slices.ContainsFunc(e.Purges, isVolume) {
		return true
	}
	for _, entry := range e.Leases {
		if entry.WorkVolume != nil && isKey(*entry.WorkVolume) { // also of a type this runner does not know
			return true
		}
		if mounts, ok := d.WorkVolumeOf(entry); ok && isVolume(mounts) { // an adopted one too
			return true
		}
	}
	return false
}
