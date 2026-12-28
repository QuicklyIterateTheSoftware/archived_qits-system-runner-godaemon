package nodemirror_test

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/qits-system-runner-godaemon/internal/leases/fakedocker"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/nodemirror"
)

// The swap of a node's mirror, simulated second by second with a docker that is silent from some moment on
// (qits-5579). What it asserts are limits, no exact seconds.

// sim is a node whose docker calls take time, whose mirrors need time to be healthy and whose steps obey release-waits.
type sim struct {
	f       *fixture
	n       *node
	c       *readers
	t0      time.Time
	file    string // release-waits as it is on the volume
	ready   map[string]time.Duration
	started time.Time
	silent  func(key string, args []string) bool
	hang    time.Duration
	only    string // the one call done all the same, "" for all
	effect  bool   // a call docker did not answer was done all the same
	step    []time.Duration
	ends    []time.Time
	starts  []time.Time
	cut     int // steps the mirror was stopped under
	longest int // seconds in one go in which no step started
	run     int // the same, now
	events  []string
}

func newSim(t *testing.T, steps ...time.Duration) *sim {
	f, n, c := busy(t)
	f.tick = 0
	s := &sim{f: f, n: n, c: c, t0: f.now(), ready: map[string]time.Duration{newImg: 28 * time.Second, mirrorImg: 28 * time.Second},
		step: steps, ends: make([]time.Time, len(steps)), starts: make([]time.Time, len(steps))}
	s.started = s.t0.Add(-time.Hour)
	f.fake.Func(s.docker)
	c.set("")
	s.sample()
	f.a.UseReaders(&simReaders{readers: c, s: s})
	return s
}

// simReaders answers what runs at the end of its look.
type simReaders struct {
	*readers
	s *sim
}

func (r *simReaders) Busy(context.Context) string {
	s := r.s
	if s.silent != nil && s.silent("busy", nil) {
		s.pass(s.hang)
		return "docker did not say what runs"
	}
	s.pass(200 * time.Millisecond)
	return s.busy()
}

func (s *sim) at() time.Duration { return s.f.now().Sub(s.t0) }
func (s *sim) say(what string) {
	s.events = append(s.events, fmt.Sprintf("%v %s", s.at().Round(time.Second), what))
}

func (s *sim) busy() string {
	now := s.f.now()
	for i, e := range s.ends {
		if e.After(now) {
			return fmt.Sprintf("a step runs in lane %d", i)
		}
	}
	return ""
}

func (s *sim) told() bool {
	if s.file == "" {
		return false
	}
	var w struct{ Reason, Until string }
	_ = json.Unmarshal([]byte(s.file), &w)
	u, _ := time.Parse(time.RFC3339, w.Until)
	return w.Reason != "" && u.After(s.f.now())
}

func (s *sim) pass(d time.Duration) {
	for d >= time.Second {
		s.f.goOn(time.Second)
		s.sample()
		d -= time.Second
	}
	s.f.goOn(d)
}

func (s *sim) sample() {
	if s.told() {
		if s.run == 0 {
			s.say("steps refused")
		}
		s.run++
		s.longest = max(s.longest, s.run)
	} else {
		if s.run > 0 {
			s.say(fmt.Sprintf("steps go on after %ds", s.run))
		}
		s.run = 0
		now := s.f.now()
		for i := range s.ends {
			if !s.ends[i].After(now) {
				s.starts[i], s.ends[i] = now, now.Add(s.step[i])
			}
		}
	}
	s.f.a.ReleaseWaits() // hangs if a pass holds the lock over a docker call
}

func (s *sim) healthy() bool {
	r, ok := s.ready[s.n.image]
	return ok && s.f.now().Sub(s.started) >= r
}

func (s *sim) docker(args []string) (fakedocker.Answer, bool) {
	key := fakedocker.Key(args)
	if key == "pull" {
		return fakedocker.Answer{}, false
	}
	last := args[len(args)-1]
	off := s.silent != nil && s.silent(key, args)
	if off {
		d := s.hang
		if strings.HasPrefix(key, "run") {
			d = min(d, 30*time.Second)
		}
		s.pass(d)
		if !s.effect || s.only != "" && !strings.Contains(s.only, key) {
			return fakedocker.Answer{Code: 1, Err: "timeout"}, true
		}
	} else {
		switch {
		case key == "stop":
			s.pass(2 * time.Second)
		case key == "create" || key == "start" || strings.HasPrefix(key, "run"):
			s.pass(time.Second)
		default:
			s.pass(100 * time.Millisecond)
		}
	}
	if last == mirrorName {
		switch key {
		case "stop":
			s.say("mirror stopped")
			now := s.f.now()
			for i := range s.ends {
				if s.ends[i].After(now) {
					s.cut++
					s.say(fmt.Sprintf("CUT a step that ran for %v", now.Sub(s.starts[i]).Round(time.Second)))
					s.ends[i] = now
				}
			}
			s.n.mu.Lock()
			if s.n.stamp != "" {
				s.n.status = "exited"
			}
			s.n.mu.Unlock()
		case "start":
			s.started = s.f.now()
			s.n.mu.Lock()
			s.say("mirror started " + s.n.image[len(s.n.image)-6:])
			s.n.mu.Unlock()
		}
	}
	if strings.HasPrefix(key, "run") && contains(args, nodemirror.ReleaseWaitsArg0) {
		s.file = envOf(args, nodemirror.ReleaseWaitsEnv)
	}
	if off {
		s.n.answer(args)
		return fakedocker.Answer{Code: 1, Err: "timeout"}, true
	}
	if key == "inspect" && last == mirrorName && !contains(args, "{{.Config.Image}}") {
		s.n.mu.Lock()
		defer s.n.mu.Unlock()
		if s.n.stamp == "" {
			return fakedocker.Answer{Code: 1, Err: "Error: No such object: " + mirrorName}, true
		}
		h := "starting"
		if s.healthy() {
			h = "healthy"
		}
		return fakedocker.Answer{Out: s.n.stamp + "|" + s.n.status + "|" + h + "\n"}, true
	}
	return fakedocker.Answer{}, false
}

func (s *sim) runFor(d time.Duration) {
	for s.at() < d {
		s.f.on(bumped())
		s.pass(s.f.a.UntilLook(nodemirror.LookEvery))
	}
}

// within asserts the limits.
func (s *sim) within(t *testing.T, mayCut bool) {
	t.Helper()
	s.n.mu.Lock()
	serves := s.n.stamp != "" && s.n.status == "running" && s.healthy()
	s.n.mu.Unlock()
	if !serves || s.told() {
		t.Errorf("at the end a healthy mirror runs: %v, steps are refused: %v", serves, s.told())
	}
	if most := nodemirror.HoldMax + nodemirror.HoldGrace + s.hang; time.Duration(s.longest)*time.Second > most {
		t.Errorf("no step started for %ds in one go, more than %v", s.longest, most)
	}
	if s.cut > 0 && !mayCut {
		t.Errorf("%d steps lost their mirror", s.cut)
	}
	if t.Failed() {
		t.Log(strings.Join(s.events, "\n"))
	}
}

func TestASwapStaysWithinItsLimitsWheneverDockerIsSilent(t *testing.T) {
	const m = time.Minute
	const long = 6 * time.Hour // the one step that may be cut
	one := func(name string, d time.Duration, steps []time.Duration, prepare func(s *sim)) {
		t.Run(name, func(t *testing.T) {
			s := newSim(t, steps...)
			if prepare != nil {
				prepare(s)
			}
			s.runFor(d)
			s.within(t, len(steps) == 1 && steps[0] == long)
		})
	}
	one("normal swap, idle", 20*m, nil, nil)
	one("one step of 40 min, then idle moments", 60*m, []time.Duration{40 * m}, nil)
	one("short steps in a row (60 s, 45 s)", 160*m, []time.Duration{m, 45 * time.Second}, nil)
	one("a step of 6 h: limit, drain, cut", 160*m, []time.Duration{long}, nil)
	one("bad image, never healthy", 30*m, nil, func(s *sim) { delete(s.ready, newImg) })
	one("slow image, healthy after 85 s", 30*m, nil, func(s *sim) { s.ready[newImg] = 85 * time.Second })
	// the old mirror served, and is down when the new image takes its place (qits-5645)
	down := func(s *sim) {
		s.f.on(on())
		s.n.set("exited")
	}
	one("old mirror down at the swap, bad image", 50*m, nil, func(s *sim) { down(s); delete(s.ready, newImg) })

	// docker silent for 5 minutes from a moment on
	from := func(s *sim, key string, after time.Duration) {
		var began time.Time
		s.silent = func(k string, args []string) bool {
			now := s.f.now()
			if began.IsZero() {
				if s.at() < after || key != "" && (k != key || k != "busy" && args[len(args)-1] != mirrorName && k != "create") {
					return false
				}
				began = now
				s.say("docker silent from " + k)
			}
			return now.Sub(began) < 5*m
		}
	}
	short := []time.Duration{m, 45 * time.Second}
	for _, mode := range []struct {
		name   string
		hang   time.Duration
		effect bool
	}{{"refuses", 100 * time.Millisecond, false}, {"hangs 120 s", 120 * time.Second, false}, {"hangs, done late", 120 * time.Second, true}} {
		set := func(s *sim) { s.hang, s.effect = mode.hang, mode.effect }
		one("silent in the wait, "+mode.name, 160*m, short, func(s *sim) { set(s); from(s, "", max(nodemirror.IdleWait/4, 2*m)) })
		one("silent in the drain at +0.5, "+mode.name, 180*m, []time.Duration{nodemirror.IdleWait + 9*m + 30*time.Second}, func(s *sim) { set(s); from(s, "", nodemirror.IdleWait+30*time.Second) })
		one("silent in the drain at +7, "+mode.name, 180*m, []time.Duration{long}, func(s *sim) { set(s); from(s, "", nodemirror.IdleWait+7*m) })
		one("silent in the hold (looks), "+mode.name, 30*m, nil, func(s *sim) {
			set(s)
			looks := 0
			from(s, "busy", 0)
			was := s.silent
			s.silent = func(k string, a []string) bool {
				if k == "busy" {
					looks++
				}
				return looks >= 2 && was(k, a)
			}
		})
		one("silent at the stop, "+mode.name, 30*m, nil, func(s *sim) { set(s); from(s, "stop", 0) })
		one("silent at the create, "+mode.name, 30*m, nil, func(s *sim) { set(s); from(s, "create", 0) })
		one("silent at the start, "+mode.name, 30*m, nil, func(s *sim) { set(s); from(s, "start", 0) })
		one("silent in the trial, good image, "+mode.name, 30*m, nil, func(s *sim) { set(s); from(s, "", 15*time.Second) })
		one("silent in the trial, bad image, "+mode.name, 30*m, nil, func(s *sim) {
			set(s)
			delete(s.ready, newImg)
			from(s, "", 15*time.Second)
		})
		one("silent at the start, bad image, "+mode.name, 180*m, nil, func(s *sim) {
			set(s)
			s.only = "create start"
			delete(s.ready, newImg)
			from(s, "start", 0)
		})
		one("silent at the create, bad image, only it done, "+mode.name, 180*m, nil, func(s *sim) {
			set(s)
			s.only = "create start"
			delete(s.ready, newImg)
			from(s, "create", 0)
		})
		for _, bad := range []string{newImg, mirrorImg} { // the one that is never healthy
			for _, at := range []struct {
				key   string
				after time.Duration
			}{{"rm", 0}, {"create", 0}, {"start", 0}, {"", 15 * time.Second}, {"rm", m}, {"create", m}, {"start", m}, {"", 2 * m}, {"", 4 * m}} {
				one(fmt.Sprintf("old mirror down at the swap, %s bad, silent at %q after %v, %s", bad[len(bad)-6:], at.key, at.after, mode.name), 160*m, nil, func(s *sim) {
					set(s)
					down(s)
					delete(s.ready, bad)
					from(s, at.key, at.after)
				})
			}
		}
		one("silent at the create, bad image, "+mode.name, 60*m, nil, func(s *sim) {
			set(s)
			delete(s.ready, newImg)
			from(s, "create", 0)
		})
	}
}
