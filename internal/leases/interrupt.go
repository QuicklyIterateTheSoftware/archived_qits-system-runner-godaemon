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
// them again. A build or push of a release image may need a person for that, so
// it ends first, and so does what publishes. Nothing else is ever interrupted.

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
	return listed && (entry.Desired != protocol.DesiredRunning || d.launcher.Replacing(s.LeaseID, s.ID) ||
		!s.Running() && d.launcher.Interrupted(s.LeaseID, s.ID))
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

// Reading is what may read through the node mirror before a reset, or mounts what it takes away.
type Reading struct {
	// Blocked is what is never interrupted, or cannot be now: it is waited for without a limit.
	Blocked []string
	// Person is a build or push of a release image: cut off, it is a person who reruns it.
	Person string
	// First is what else is to end by itself first; what docker does not say counts as such.
	First string
	// Go is the release containers to interrupt.
	Go []Interruptible
}

// Readers is the Reading now. mounting is the names of the containers that
// mount what goes; the others count only while a mirror runs.
func (d *Domain) Readers(ctx context.Context, mounting []string, mirror bool) (r Reading, err error) {
	first := func(at *string, why string) {
		if *at == "" {
			*at = why
		}
	}
	if d.execs.Starting() {
		first(&r.First, "a command starts")
	}
	if d.beginning.Load() > 0 {
		first(&r.First, "an image build begins")
	}
	seen, err := d.containers.List(ctx)
	if err != nil {
		return Reading{}, err
	}
	by := d.byName(seen)
	mounts := map[string]bool{}
	for _, name := range mounting {
		if s, ok := by[name]; ok {
			mounts[s.LeaseID] = true
		}
	}
	for _, s := range seen {
		if !mirror && !mounts[s.LeaseID] {
			continue
		}
		entry, _ := d.entryOf(s.LeaseID)
		interruptible := Interruptible{LeaseID: s.LeaseID, ContainerID: s.ID, What: "release lease " + s.LeaseID}
		if entry.LeaseID != "" && slots.For(entry) == slots.Preparer {
			interruptible.What = "the release preparer (lease " + s.LeaseID + ")"
		}
		if d.interruptible(s) && d.goes(s) {
			if s.Running() || mounts[s.LeaseID] {
				r.Go = append(r.Go, interruptible) // nothing in it is waited for
			}
			continue
		}
		if !s.Running() {
			continue
		}
		switch d.typeOf(s) {
		case protocol.SlotImageBuild:
			first(&r.Person, "image build "+s.LeaseID+" runs")
		case protocol.SlotRelease, "":
			recorded, err := d.execs.Recorded(ctx, s.ID)
			runs := len(recorded.All) > 0 || err != nil
			if !runs { // what nobody recorded, told from outside as Busy does
				what, unsaid := d.execs.Reads(ctx, s.ID)
				runs = what != "" || unsaid != nil
			}
			if !runs && !mounts[s.LeaseID] {
				continue
			}
			if !d.interruptible(s) {
				r.Blocked = append(r.Blocked, whatOf(s)+", in which a command runs or may run")
				continue
			}
			if waits := d.launcher.successorWaits(ctx, entry); waits != "" {
				r.Blocked = append(r.Blocked, interruptible.What+", as "+waits)
				continue
			}
			switch {
			case len(recorded.Person) > 0:
				first(&r.Person, "command "+recorded.Person[0]+" in lease "+s.LeaseID+" builds or pushes a release image")
			case len(recorded.Publish) > 0:
				first(&r.First, "command "+recorded.Publish[0]+" in lease "+s.LeaseID+" publishes")
			case err != nil:
				first(&r.First, "it is not known what runs in lease "+s.LeaseID+": "+err.Error())
			}
			r.Go = append(r.Go, interruptible)
		}
	}
	slices.SortFunc(r.Go, func(a, b Interruptible) int { return strings.Compare(a.LeaseID, b.LeaseID) })
	return r, nil
}

// Interrupt has each of readers' containers made anew, on its lease's lane.
func (d *Domain) Interrupt(readers []Interruptible) {
	ids := make([]runner.LeaseID, 0, len(readers))
	for _, r := range readers {
		if d.launcher.Interrupt(r.LeaseID, r.ContainerID) {
			d.log.Warn(fmt.Sprintf("system-runner interrupts %s for a reset of its node mirror: its container is made anew,"+
				" and what ran in it runs again", r.What))
		}
		ids = append(ids, runner.LeaseID(r.LeaseID))
	}
	if len(ids) > 0 && d.env.Kick != nil {
		d.env.Kick(ids...)
	}
}

// Spare has the containers that were to go for a reset, and have not begun to, stay.
func (d *Domain) Spare() { d.launcher.Spare() }
