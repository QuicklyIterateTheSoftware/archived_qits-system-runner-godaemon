package nodemirror

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"time"
)

// What the step daemons are told of the mirror (qits-5518). A step starts in
// its container without asking the runner, so the runner writes what
// ReleaseWaits says to the routing volume, which every release container
// mounts read-only at slots.NodeMirrorTarget: ReleaseWaitsFile is empty, or
// {"reason":"<text>","until":"<RFC 3339, UTC>"}. A step waits while there is a
// reason and until is ahead, so a runner that died stops no step for good.
// StoppedFile is the time (RFC 3339 with nanoseconds, UTC) just before the
// mirror was last stopped: a step that ran then and failed may have failed for that.
//
// Every write is a helper container, so a file that says it already is left
// alone. One that fails is warned of, once per cause, and holds nothing up.

const (
	ReleaseWaitsFile = "release-waits"
	ReleaseWaitsEnv  = "QITS_NODE_RELEASE_WAITS"
	ReleaseWaitsArg0 = "qits-node-release-waits"
	StoppedFile      = "mirror-stopped"
	StoppedEnv       = "QITS_NODE_MIRROR_STOPPED"
	StoppedArg0      = "qits-node-mirror-stopped"

	// NotServedFor is how far ahead until is while the mirror does not serve;
	// the passes move it on.
	NotServedFor = 5 * time.Minute
	// TellWithin bounds each docker call of such a write: the mirror's end comes after it.
	TellWithin = 30 * time.Second
)

var (
	ReleaseWaitsTold = RoutingFile{ReleaseWaitsFile, ReleaseWaitsEnv, ReleaseWaitsArg0, WriteScript(ReleaseWaitsEnv, ReleaseWaitsFile)}
	StoppedTold      = RoutingFile{StoppedFile, StoppedEnv, StoppedArg0, WriteScript(StoppedEnv, StoppedFile)}

	// anyID is what differs in one cause between two tries: a helper's name, a container's id.
	anyID = regexp.MustCompile(`\b[0-9a-f]{6,64}\b`)
)

// told is what this process last wrote to ReleaseWaitsFile; a pass's own.
type told struct {
	// known: the last write worked, so the file says reason and until.
	known bool
	// tried: this process wrote it, or may have: a write that failed too.
	tried  bool
	reason string
	until  time.Time
	// since is when a reason was first written, until the file is emptied.
	since time.Time
	// said is the causes warned of, by file, since its last write that worked.
	said map[string]map[string]bool
}

// releaseWaitsUntil is ReleaseWaits, and until when a step waits for it at
// most: the hold's end by the clock, or NotServedFor from now while the mirror
// does not serve. Both hold once a hold has the mirror unrouted; the later one counts.
// Before the routing is decided it is not known that the mirror does not serve, so only a hold counts.
func (a *Area) releaseWaitsUntil(now time.Time) (reason string, until time.Time) {
	if a.decided {
		if reason = a.ReleaseWaitsFor(a.current()); reason != "" {
			until = now.Add(NotServedFor)
		}
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	for _, h := range []struct {
		since time.Time
		most  time.Duration
	}{{a.hold.since, a.hold.most}, {a.hold.reset, HoldMax + HoldGrace}} { // a reset has its own hold (qits-5511)
		if !a.within(h.since, h.most) {
			continue
		}
		reason = HoldWaits
		if end := h.since.Add(h.most); end.After(until) {
			until = end
		}
	}
	return reason, until
}

// tellWaits brings ReleaseWaitsFile to what holds now: written when the reason
// changed, or when the file has less than half of the time there is to give:
// so also right before the stop, as the swap may take longer than its hold. The end of a pass also writes over what a helper that timed out may write late.
// Before the routing is decided only a hold of this process is told, and taken back: what the runner
// before left there ends by its own until (qits-5623).
// Once it is empty again the log says how long the steps were told to wait (qits-5579).
func (a *Area) tellWaits(ctx context.Context, passEnds bool) {
	now := a.env.Clock()
	reason, until := a.releaseWaitsUntil(now)
	a.mu.Lock()
	again := passEnds && a.writeAgain[ReleaseWaitsFile] > 0
	a.mu.Unlock()
	t := &a.told
	if reason == "" && !a.decided && !t.tried {
		return
	}
	fresh := reason == "" || t.until.Sub(now) >= until.Sub(now)/2
	if t.known && t.reason == reason && fresh && !again {
		return
	}
	content := ""
	if reason != "" {
		wire, _ := json.Marshal(struct { // two strings: it cannot fail
			Reason string `json:"reason"`
			Until  string `json:"until"`
		}{reason, until.UTC().Format(time.RFC3339)})
		content = string(wire)
	}
	t.tried = true
	t.known = a.tell(ctx, ReleaseWaitsTold, content)
	if !t.known {
		return
	}
	written := a.env.Clock()
	switch {
	case reason != "" && t.since.IsZero():
		t.since = written
	case reason == "" && !t.since.IsZero():
		if t.until.Before(written) {
			written = t.until // the steps went on by the file's own time
		}
		a.log.Info(fmt.Sprintf("system-runner's release steps no longer wait for its node mirror, %s after they were told to",
			written.Sub(t.since).Round(time.Second)))
		t.since = time.Time{}
	}
	t.reason, t.until = reason, until
	if again {
		a.mu.Lock()
		if a.writeAgain[ReleaseWaitsFile]--; a.writeAgain[ReleaseWaitsFile] <= 0 {
			delete(a.writeAgain, ReleaseWaitsFile)
		}
		a.mu.Unlock()
	}
}

// end is remove of the mirror just seen, its time written first when it may serve.
func (a *Area) end(ctx context.Context, seen Seen) bool {
	if up(seen) {
		a.tell(ctx, StoppedTold, a.env.Clock().UTC().Format(time.RFC3339Nano))
	}
	return a.remove(ctx)
}

// tell writes content to f; false, warned of once per cause, when it could not.
func (a *Area) tell(ctx context.Context, f RoutingFile, content string) bool {
	if a.helper(ctx) == "" {
		a.log.Debug("system-runner writes no " + f.File + ": it has no image of its own to write with")
		return false
	}
	within := TellWithin
	if d := a.docker.Deadline; d > 0 && d < within {
		within = d
	}
	why := a.put(ctx, f, content, within)
	if why == "" {
		delete(a.told.said, f.File)
		return true
	}
	if cause := anyID.ReplaceAllString(why, ""); !a.told.said[f.File][cause] {
		if a.told.said == nil {
			a.told.said = map[string]map[string]bool{}
		}
		if a.told.said[f.File] == nil {
			a.told.said[f.File] = map[string]bool{}
		}
		a.told.said[f.File][cause] = true
		a.log.Warn(why + "; release steps do not know of the node mirror's end meanwhile")
	}
	return false
}
