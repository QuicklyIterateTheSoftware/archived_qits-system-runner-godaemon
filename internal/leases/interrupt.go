package leases

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"qits.wohlben.eu/qits-system-golib/protocol"

	"qits.wohlben.eu/qits-system-runner-godaemon/internal/leases/containers"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/leases/slots"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/runner"
)

// What a reset of the node mirror interrupts (qits-5511): the containers of
// RELEASE leases, a request's and the preparer. The lease stays; its container
// is made anew. qits-release finds the commands that ran in it lost, and runs
// them again. A push of a release image is not run again by itself, so a
// command that publishes ends first. Nothing else is ever interrupted.

// Interruptible is a release container that a reset may have made anew.
type Interruptible struct{ LeaseID, ContainerID, What string }

// interruptible reports whether s is a release container of the newest estate
// that runs, or is on its way out.
func (d *Domain) interruptible(s containers.Seen) bool {
	entry, listed := d.entryOf(s.LeaseID)
	return listed && s.SlotType == string(protocol.SlotRelease) && entry.SlotType == protocol.SlotRelease &&
		(s.Running() || d.goes(s))
}

// goes reports whether s is to be removed already: its lease has ended, or it is being replaced.
func (d *Domain) goes(s containers.Seen) bool {
	entry, listed := d.entryOf(s.LeaseID)
	return listed && (entry.Desired != protocol.DesiredRunning || d.launcher.Replacing(s.LeaseID, s.ID))
}

func whatOf(s containers.Seen) string {
	if s.SlotType == "" {
		return "lease " + s.LeaseID
	}
	what := strings.ToLower(strings.ReplaceAll(s.SlotType, "_", " ")) + " lease " + s.LeaseID
	if !s.Running() {
		what += " (" + s.Status + ")"
	}
	return what
}

// Never is which of the containers named mounting are not to be interrupted,
// each as it is told to a person.
func (d *Domain) Never(ctx context.Context, mounting []string) ([]string, error) {
	if len(mounting) == 0 {
		return nil, nil
	}
	seen, err := d.containers.List(ctx)
	if err != nil {
		return nil, err
	}
	by := d.byName(seen)
	var never []string
	for _, name := range mounting {
		s, ours := by[name]
		switch {
		case !ours:
			never = append(never, "container "+name)
		case !d.interruptible(s):
			never = append(never, whatOf(s)+" in "+name)
		}
	}
	return never, nil
}

func (d *Domain) byName(seen []containers.Seen) map[string]containers.Seen {
	by := map[string]containers.Seen{}
	for _, s := range seen {
		if name, err := d.names.Container(s.LeaseID); err == nil {
			by[name] = s
		}
	}
	return by
}

// Readers is the release containers to interrupt before the node mirror goes:
// those named mounting, and those in which a command runs, which may read
// through it. first is what is to end by itself before that, "" for nothing;
// what docker does not say counts as such.
func (d *Domain) Readers(ctx context.Context, mounting []string) (first string, readers []Interruptible, err error) {
	if d.execs.Starting() {
		first = "a command starts"
	}
	if d.beginning.Load() > 0 {
		first = "an image build begins"
	}
	wait := func(why string) {
		if first == "" {
			first = why
		}
	}
	seen, err := d.containers.List(ctx)
	if err != nil {
		return "", nil, err
	}
	by := d.byName(seen)
	mounts := map[string]bool{}
	for _, name := range mounting {
		if s, ok := by[name]; ok {
			mounts[s.LeaseID] = true
		}
	}
	add := func(s containers.Seen) {
		what := "release lease " + s.LeaseID
		if entry, _ := d.entryOf(s.LeaseID); slots.For(entry) == slots.Preparer {
			what = "the release preparer (lease " + s.LeaseID + ")"
		}
		readers = append(readers, Interruptible{LeaseID: s.LeaseID, ContainerID: s.ID, What: what})
	}
	for _, s := range seen {
		if d.interruptible(s) && d.goes(s) {
			if s.Running() || mounts[s.LeaseID] {
				add(s) // nothing in it is waited for
			}
			continue
		}
		if !s.Running() {
			continue
		}
		switch d.typeOf(s) {
		case protocol.SlotImageBuild:
			wait("image build " + s.LeaseID + " runs")
		case protocol.SlotRelease, "":
			all, publish, err := d.execs.Recorded(ctx, s.ID)
			runs := len(all) > 0 || err != nil
			if !runs { // what nobody recorded, told from outside as Busy does
				what, unsaid := d.execs.Reads(ctx, s.ID)
				runs = what != "" || unsaid != nil
			}
			if len(publish) > 0 {
				wait("command " + publish[0] + " in lease " + s.LeaseID + " publishes")
			} else if err != nil {
				wait("it is not known what runs in lease " + s.LeaseID + ": " + err.Error())
			}
			if d.interruptible(s) && (mounts[s.LeaseID] || runs) {
				add(s)
			}
		}
	}
	slices.SortFunc(readers, func(a, b Interruptible) int { return strings.Compare(a.LeaseID, b.LeaseID) })
	return first, readers, nil
}

// Interrupt has each of readers' containers made anew, on its lease's lane.
// The mark outlives the runner, so the next one goes on with it.
func (d *Domain) Interrupt(readers []Interruptible) {
	ids := make([]runner.LeaseID, 0, len(readers))
	for _, r := range readers {
		if d.launcher.Replace(r.LeaseID, r.ContainerID) {
			d.log.Warn(fmt.Sprintf("system-runner interrupts %s for a reset of its node mirror: its container is made anew,"+
				" and what ran in it runs again", r.What))
		}
		ids = append(ids, runner.LeaseID(r.LeaseID))
	}
	if len(ids) > 0 && d.env.Kick != nil {
		d.env.Kick(ids...)
	}
}
