package execs

import (
	"context"
	"errors"
	"path"
	"slices"
	"strconv"
	"strings"
)

// What runs in a release container, told from outside (qits-5338): docker top
// is the host's ps over the container's processes, so nothing enters the
// container and its step daemon is not asked.
//
// Idle, a container is docker-init, the shell that started the daemon, and the
// daemon. A step is the daemon's own child, and the daemon starts no other;
// what an ended step leaves behind goes to docker-init, so it is none.

const (
	// StepDaemon is the command line of a release container's step daemon
	// (qits-release-service, daemontarget.StepCommand).
	StepDaemon = "/usr/local/bin/qits-release-service step-daemon"
	// hold is what keeps a container without a daemon open.
	hold = "tail -f /dev/null"
	// runMark is in the command line of a command of this runner (Start).
	runMark = "qits-exec-run"
	// topColumns are the columns asked of ps; the last one may hold spaces.
	topColumns = "pid,ppid,stat,args"
)

type process struct {
	pid, parent int
	args        []string
}

// Reads is what runs in container and may read through the node mirror: "exec
// <id>", "a step", or "" for nothing. One docker call, under the look's
// deadline; an error is docker, or its ps, not saying.
func (e *Execs) Reads(ctx context.Context, container string) (string, error) {
	argv := []string{e.d.Docker.Binary, "top", container, "-eo", topColumns}
	ran := e.d.Docker.RunWithin(ctx, argv, e.look)
	if !ran.OK() {
		return "", errors.New("docker did not say: " + ran.Detail())
	}
	if ran.StdoutTruncated {
		return "", errors.New("docker top said too much")
	}
	seen, ok := processes(ran.Stdout)
	if !ok {
		// never the text: a command line may hold a secret
		return "", errors.New("docker top's answer is not understood")
	}
	return e.reads(seen), nil
}

// processes reads docker top; false when it is not whole. Zombies are left out.
func processes(out string) ([]process, bool) {
	lines := strings.Split(strings.TrimSpace(out), "\n")
	if head := strings.Fields(lines[0]); len(head) != 4 || head[0] != "PID" || head[1] != "PPID" {
		return nil, false
	}
	var seen []process
	for _, line := range lines[1:] {
		f := strings.Fields(line)
		if len(f) < 3 {
			return nil, false
		}
		pid, err := strconv.Atoi(f[0])
		parent, err2 := strconv.Atoi(f[1])
		if err != nil || err2 != nil {
			return nil, false
		}
		// one with threads left ("l") still runs
		if strings.ContainsAny(f[2][:1], "ZX") && !strings.Contains(f[2], "l") {
			continue
		}
		seen = append(seen, process{pid: pid, parent: parent, args: f[3:]})
	}
	return seen, len(seen) > 0 // a container that runs has a process
}

func (e *Execs) reads(seen []process) string {
	var daemons []int
	for _, p := range seen {
		if id, ok := e.execOf(p.args); ok {
			return strings.TrimSpace("exec " + id)
		}
		if strings.Join(p.args, " ") == StepDaemon {
			daemons = append(daemons, p.pid)
		}
	}
	for _, p := range seen {
		if len(daemons) > 0 {
			if slices.Contains(daemons, p.parent) {
				return "a step"
			}
			continue
		}
		// Without a daemon nobody tells a step from what one left behind: its
		// steps outlive it, and the container's first process may be the step.
		if !initial(p.args) && strings.Join(p.args, " ") != hold {
			return "a process without a step daemon"
		}
	}
	return ""
}

// initial is docker's own first process, whose arguments are the container's command.
func initial(args []string) bool {
	return len(args) > 1 && path.Base(args[0]) == "docker-init" && args[1] == "--"
}

// execOf is the command whose shell args are, "" when it is only just starting.
func (e *Execs) execOf(args []string) (id string, ok bool) {
	for i, a := range args {
		if a != runMark {
			continue
		}
		ok = true
		if i+1 < len(args) {
			if at, is := strings.CutPrefix(args[i+1], e.d.Base); is {
				id = at
			}
		}
	}
	return id, ok
}
