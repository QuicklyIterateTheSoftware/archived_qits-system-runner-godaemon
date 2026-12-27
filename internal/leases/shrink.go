package leases

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"sync"
	"time"

	"qits.wohlben.eu/qits-system-golib/protocol"

	"qits.wohlben.eu/qits-system-runner-godaemon/internal/leases/names"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/runner"
)

// The look before a container's memory limit goes down (qits-4348). On cgroup
// v2 a limit below the memory in use that the kernel cannot reclaim gets
// processes killed. That memory is the whole container's, whoever started its
// processes: a release step of the step daemon (qits-5338), one that a step
// left behind, or a person's terminal. The docker engine tells it, so nothing
// enters the container: a release runs without docker exec from outside.

const (
	// lookDeadline is how long docker may take over one look before a smaller limit.
	lookDeadline = 8 * time.Second
	// shrinkBackoff is how long a lease whose look timed out is left alone, doubled up to shrinkBackoffMax.
	shrinkBackoff    = 30 * time.Second
	shrinkBackoffMax = 5 * time.Minute
	// lookValid is how old a look may be and still allow a smaller limit.
	lookValid = 5 * time.Second
	// ShrinkMargin is what must stay free below a smaller limit (qits-4348).
	ShrinkMargin = int64(32) << 20
)

// ShrinkWait is why a smaller memory limit waits (qits-4348). ByWork: it
// waits only for a step that runs or for pages the kernel writes, which is no
// fault. Java: LeaseLauncher.ShrinkWait.
type ShrinkWait struct {
	Why    string
	ByWork bool
}

// shrinkLook is what a look before a smaller limit found: why the limit waits
// (nil: it may go down), and when it was.
type shrinkLook struct {
	waits *ShrinkWait
	at    time.Time
}

// backoff is a lease's looks that timed out since the last answer.
type backoff struct {
	timeouts int
	notAfter time.Time
}

// shrinks looks into containers before their memory limit goes down.
type shrinks struct {
	targetID string
	docker   *runner.Docker
	now      func() time.Time
	log      *slog.Logger
	deadline time.Duration
	stepLook time.Duration

	mu       sync.Mutex
	backoffs map[string]backoff
	// blind: the engine gives this node's figures for no container, and that was warned of.
	blind bool
}

func newShrinks(targetID string, docker *runner.Docker, now func() time.Time, log *slog.Logger, stepLook time.Duration) *shrinks {
	return &shrinks{targetID: targetID, docker: docker, now: now, log: log, deadline: lookDeadline, stepLook: stepLook,
		backoffs: map[string]backoff{}}
}

// Look reports whether container's memory limit may go down to wanted bytes
// now (qits-4348): not while the memory the kernel cannot drop, and
// ShrinkMargin above it, is more than that. A look that fails is a reason too,
// and one that timed out keeps the next ones away for a while (shrinkBackoff).
// Pages not written yet count as in use; the kernel writes them within about
// half a minute (vm.dirty_expire_centisecs), so waiting for them alone is no
// fault. When the container may have kept a larger limit, a step that runs in
// a RELEASE lease (steps.go) is a reason as well: it may have started under
// that limit, which nobody notes. Every docker call has a deadline.
func (s *shrinks) Look(ctx context.Context, entry protocol.LeaseEntry, container string, wanted int64, kept bool) shrinkLook {
	at := s.now()
	if s.backedOff(entry.LeaseID) {
		return shrinkLook{waits: &ShrinkWait{Why: "the last look into it timed out"}, at: at}
	}
	need, unwritten, err := s.memory(ctx, entry.LeaseID, container)
	switch {
	case err != nil:
		return shrinkLook{waits: &ShrinkWait{Why: "its memory in use could not be read: " + names.Brief(err.Error())}, at: at}
	case need+ShrinkMargin > wanted:
		wait := &ShrinkWait{Why: strconv.FormatInt(need, 10) + " bytes in use cannot be reclaimed"}
		if need-unwritten+ShrinkMargin <= wanted {
			wait.Why += " before the kernel wrote " + strconv.FormatInt(unwritten, 10) + " of them to disk"
			wait.ByWork = true
		}
		return shrinkLook{waits: wait, at: at}
	case kept && entry.SlotType == protocol.SlotRelease:
		return shrinkLook{waits: s.step(ctx, entry.LeaseID, container), at: at}
	}
	return shrinkLook{at: at}
}

// Set runs set when look still allows it, else answers why not (qits-4348).
func (s *shrinks) Set(look shrinkLook, set func()) *ShrinkWait {
	if look.waits != nil {
		return look.waits
	}
	if s.now().Sub(look.at) > lookValid {
		return &ShrinkWait{Why: "the look into it is too old", ByWork: true}
	}
	set()
	return nil
}

// step is why a step in container keeps a limit that it may have started under; nil when none runs.
func (s *shrinks) step(ctx context.Context, leaseID, container string) *ShrinkWait {
	what, err := runsIn(ctx, s.docker, container, s.stepLook)
	if errors.Is(err, context.DeadlineExceeded) {
		s.timedOut(leaseID, s.stepLook)
	}
	switch {
	case err != nil:
		return &ShrinkWait{Why: "what runs in it could not be read: " + err.Error()}
	case what.name != "":
		return &ShrinkWait{Why: what.name + " runs in it and may have started under a larger limit", ByWork: true}
	}
	return nil
}

// memory is what of container's memory the kernel cannot reclaim, all but the
// page cache that is written and the reclaimable slab, and how much of that is
// pages not yet written.
func (s *shrinks) memory(ctx context.Context, leaseID, container string) (need, unwritten int64, err error) {
	within, cancel := context.WithTimeout(ctx, s.deadline)
	defer cancel()
	m, err := s.docker.Memory(within, container)
	if errors.Is(err, context.DeadlineExceeded) {
		s.timedOut(leaseID, s.deadline)
	}
	if err != nil {
		s.unable(err)
		return 0, 0, err
	}
	s.mu.Lock()
	s.blind = false
	delete(s.backoffs, leaseID)
	s.mu.Unlock()
	unwritten = min(m.Unwritten, m.File)
	return max(m.Usage-(m.File-unwritten)-m.SlabReclaimable, 0), unwritten, nil
}

// unable warns that no limit of this node goes down as the engine gives no
// figures: once, and again only after a look had worked. The warning of a held
// shrink (holdShrink) is one lease's and does not say so. An engine that is
// only slow is no such case.
func (s *shrinks) unable(err error) {
	if !errors.As(err, new(runner.NodeWide)) || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return
	}
	s.mu.Lock()
	warned := s.blind
	s.blind = true
	s.mu.Unlock()
	if !warned {
		s.log.Warn(fmt.Sprintf("system-runner of target %s lowers no memory limit on this node until the docker engine says what its containers use: %s",
			s.targetID, names.Brief(err.Error())))
	}
}

func (s *shrinks) backedOff(leaseID string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	b, ok := s.backoffs[leaseID]
	return ok && s.now().Before(b.notAfter)
}

func (s *shrinks) timedOut(leaseID string, deadline time.Duration) {
	s.mu.Lock()
	b := s.backoffs[leaseID]
	rest := min(shrinkBackoff<<min(b.timeouts, 10), shrinkBackoffMax)
	s.backoffs[leaseID] = backoff{timeouts: b.timeouts + 1, notAfter: s.now().Add(rest)}
	s.mu.Unlock()
	s.log.Warn(fmt.Sprintf("system-runner's look into lease %s did not answer within %ds; the next one is in %ds",
		leaseID, int(deadline/time.Second), int(rest/time.Second)))
}

// Retain forgets the leases that no longer run.
func (s *shrinks) Retain(running map[string]bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for id := range s.backoffs {
		if !running[id] {
			delete(s.backoffs, id)
		}
	}
}
