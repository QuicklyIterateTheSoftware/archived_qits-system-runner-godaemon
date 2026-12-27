package leases

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"sync"
	"time"

	"qits.wohlben.eu/qits-system-golib/protocol"

	"qits.wohlben.eu/qits-system-runner-godaemon/internal/leases/names"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/runner"
)

// The look into a container before its memory limit goes down (qits-4348). On
// cgroup v2 a limit below the memory in use that the kernel cannot reclaim
// gets processes killed. That memory is the whole container's, whoever
// started its processes: a release step of the step daemon (qits-5338), one
// that a step left behind, or a person's terminal. Java: LeaseExecs.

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
	// cgroupDir is the container's own cgroup v2 directory.
	cgroupDir = "/sys/fs/cgroup"
	// syncFile is where a look notes, in the container, the sync it started.
	syncFile = "/tmp/qits-runner.sync"
)

// memoryScript says what of the container's memory the kernel cannot reclaim:
// all but the page cache that is written and the reclaimable slab. Java: LeaseExecs.SHRINK.
const memoryScript = `cg=$1
if [ -r "$cg/memory.current" ] && [ -r "$cg/memory.stat" ]; then
  read -r cur < "$cg/memory.current"
  file=0; unwritten=0; slab=0
  while read -r k v; do
    case $k in
      active_file|inactive_file) file=$((file + v)) ;;
      file_dirty|file_writeback) unwritten=$((unwritten + v)) ;;
      slab_reclaimable) slab=$v ;;
    esac
  done < "$cg/memory.stat"
  [ "$unwritten" -le "$file" ] || unwritten=$file
  need=$((cur - (file - unwritten) - slab))
  [ "$need" -gt 0 ] || need=0
  echo "need $need"
  echo "unwritten $unwritten"
fi
echo done
`

// writeScript writes the unwritten pages under a directory, one sync at a
// time, and waits a while for it. Java: LeaseExecs.WRITE.
const writeScript = `clock() { read -r up _ < /proc/uptime; up=${up%.*}${up#*.}; }
within() { clock; [ "$((up - from))" -lt "$(($1 * 100))" ]; }
nap() { sleep 0.2 2>/dev/null || sleep 1; }
s=$1; dir=$2; wait=$3; rp=') '
since() {
  t=
  { read -r l < "/proc/$1/stat"; } 2>/dev/null || return 0
  set -- ${l##*"$rp"}
  case $1 in Z|X) ;; *) t=${20} ;; esac
}
was=
[ -f "$s" ] && read -r was < "$s"
q=${was%%:*}
since "${q:-0}"
if [ -z "$t" ] || [ "$q:$t" != "$was" ]; then
  sync -f "$dir" </dev/null >/dev/null 2>&1 &
  q=$!
  since "$q"
  was=$q:$t
  echo "$was" > "$s"
fi
clock; from=$up
while [ -n "$t" ] && [ "$q:$t" = "$was" ] && within "$wait"; do nap; since "$q"; done
echo done
`

// ShrinkWait is why a smaller memory limit waits (qits-4348). ByWork: it
// waits only for a step that runs, which is no fault. Java: LeaseLauncher.ShrinkWait.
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
	docker   *runner.Docker
	now      func() time.Time
	log      *slog.Logger
	deadline time.Duration
	stepLook time.Duration
	// what a test puts in the place of the container's own files
	cgroup, syncFile, work string

	mu       sync.Mutex
	backoffs map[string]backoff
}

func newShrinks(docker *runner.Docker, now func() time.Time, log *slog.Logger, stepLook time.Duration) *shrinks {
	return &shrinks{docker: docker, now: now, log: log, deadline: lookDeadline, stepLook: stepLook,
		cgroup: cgroupDir, syncFile: syncFile, backoffs: map[string]backoff{}}
}

// Look reports whether container's memory limit may go down to wanted bytes
// now (qits-4348): not while the memory the kernel cannot drop, and
// ShrinkMargin above it, is more than that. A look that fails is a reason too,
// and one that timed out keeps the next ones away for a while (shrinkBackoff).
// When the container may have kept a larger limit, a step that runs in a
// RELEASE lease (steps.go) is a reason as well: it may have started under that
// limit, which nobody notes. With clear, unwritten pages that alone hold a
// RELEASE lease's limit are written. Every docker call has a deadline.
func (s *shrinks) Look(ctx context.Context, entry protocol.LeaseEntry, container string, wanted int64, kept, clear bool) shrinkLook {
	leaseID := entry.LeaseID
	if s.backedOff(leaseID) {
		return shrinkLook{waits: &ShrinkWait{Why: "the last look into it timed out"}, at: s.now()}
	}
	release := entry.SlotType == protocol.SlotRelease
	for wrote := false; ; wrote = true {
		at := s.now()
		need, unwritten, err := s.memory(ctx, leaseID, container)
		switch {
		case err != nil:
			return shrinkLook{waits: &ShrinkWait{Why: "what runs in it could not be read: " + err.Error()}, at: at}
		case need > 0 && need+ShrinkMargin > wanted:
			if clear && release && !wrote && need-unwritten+ShrinkMargin <= wanted {
				s.write(ctx, entry, container)
				continue
			}
			return shrinkLook{waits: &ShrinkWait{Why: strconv.FormatInt(need, 10) + " bytes in use cannot be reclaimed"}, at: at}
		case kept && release:
			return shrinkLook{waits: s.step(ctx, leaseID, container), at: at}
		}
		return shrinkLook{at: at}
	}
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
	case what != "":
		return &ShrinkWait{Why: what + " runs in it and may have started under a larger limit", ByWork: true}
	}
	return nil
}

// memory is what of container's memory the kernel cannot reclaim, and how
// much of that is pages not yet written.
func (s *shrinks) memory(ctx context.Context, leaseID, container string) (need, unwritten int64, err error) {
	ran := s.script(ctx, leaseID, container, memoryScript, s.cgroup)
	done := false
	for _, line := range strings.Split(ran.Stdout, "\n") {
		k, v, _ := strings.Cut(strings.TrimSpace(line), " ")
		n, _ := strconv.ParseInt(v, 10, 64)
		switch k {
		case "need":
			need = n
		case "unwritten":
			unwritten = n
		case "done":
			done = true
		}
	}
	if !ran.OK() || !done {
		return 0, 0, errors.New(names.Brief(ran.Detail()))
	}
	return need, unwritten, nil
}

func (s *shrinks) write(ctx context.Context, entry protocol.LeaseEntry, container string) {
	where := s.work
	if where == "" {
		where = names.WorkspaceTarget
		if entry.Preparer() {
			where = protocol.PreparerWorkDir
		}
	}
	s.script(ctx, entry.LeaseID, container, writeScript, s.syncFile, where, "4")
}

func (s *shrinks) script(ctx context.Context, leaseID, container, script string, args ...string) runner.DockerResult {
	argv := append([]string{s.docker.Binary, "exec", container, "sh", "-c", script, "qits-look"}, args...)
	ran := s.docker.RunWithin(ctx, argv, s.deadline)
	if ran.TimedOut {
		s.timedOut(leaseID, s.deadline)
	} else {
		s.mu.Lock()
		delete(s.backoffs, leaseID)
		s.mu.Unlock()
	}
	return ran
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
