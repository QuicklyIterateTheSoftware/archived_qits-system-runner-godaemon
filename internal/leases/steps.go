package leases

import (
	"context"
	"errors"
	"fmt"
	"path"
	"slices"
	"strconv"
	"strings"
	"time"

	"qits.wohlben.eu/qits-system-runner-godaemon/internal/runner"
)

// What runs in a release container, told from outside (qits-5338): docker top
// is the host's ps over the container's processes, so nothing enters the
// container and its step daemon is not asked.
//
// Idle, a container is docker-init, the shell that started the daemon, and the
// daemon; the shell is missing where it made way for the daemon (exec). A step
// is the daemon's own child, and the daemon starts no other; what an ended step
// leaves behind goes to docker-init, so it is none.

const (
	// stepDaemon is the command line of a release container's step daemon
	// (qits-release-service, daemontarget.StepCommand).
	stepDaemon = "/usr/local/bin/qits-release-service step-daemon"
	// hold is what keeps a container without a daemon open.
	hold = "tail -f /dev/null"
	// olderMark is in the command line of a command that a runner from before
	// qits-5338 started by docker exec. This one starts none, but such a command
	// runs on after the update, or after a rollback and an update again.
	olderMark = "qits-exec-run"
	// topColumns are the columns asked of ps; the last one may hold spaces.
	topColumns = "pid,ppid,stat,args"
	// stepLook is how long docker may take over one look.
	stepLook = 8 * time.Second
)

// What a step does is told by its command line, which holds its script: these
// are words of qits-release's scripts (qits-5511).
var (
	// personWords are of the scripts that build an image in the request's own
	// container (checkout.OwnBuildScript) or push a release's
	// (checkout.ImagePushScript). Whether a build is a release's is in the
	// step's environment, which docker top does not show: each counts as one.
	personWords = []string{"QITS_IMAGE_PUSH_LAYOUT", "QITS_IMAGE_BUILD_LAYOUT"}
	// publishWords are of the tool commands that hold the publish manifest.
	publishWords = []string{"qits-release-service publish-artifacts", "qits-release-service stage-artifacts"}
)

// running is what runs in a release container.
type running struct {
	// name is "" for nothing, and never holds any of a command line.
	name string
	// person: it builds or pushes a release image, or may; publish: it publishes.
	person, publish bool
}

type process struct {
	pid, parent int
	args        []string
}

// runsIn is what runs in container and may read through the node mirror, as a
// step. One docker call, under deadline; an error is docker, or its ps, not
// saying.
func runsIn(ctx context.Context, d *runner.Docker, container string, deadline time.Duration) (running, error) {
	ran := d.RunWithin(ctx, []string{d.Binary, "top", container, "-eo", topColumns}, deadline)
	if ran.TimedOut {
		return running{}, fmt.Errorf("docker did not say: %s (%w)", ran.Detail(), context.DeadlineExceeded)
	}
	if !ran.OK() {
		return running{}, errors.New("docker did not say: " + ran.Detail())
	}
	if ran.StdoutTruncated {
		return running{}, errors.New("docker top said too much")
	}
	seen, ok := processes(ran.Stdout)
	if !ok {
		// never the text: a command line may hold a secret
		return running{}, errors.New("docker top's answer is not understood")
	}
	return stepOf(seen), nil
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

// stepOf is runsIn for the processes seen.
func stepOf(seen []process) (r running) {
	is := func(name string, p process) {
		if r.name == "" {
			r.name = name
		}
		line := strings.Join(p.args, " ")
		says := func(word string) bool { return strings.Contains(line, word) }
		r.person = r.person || slices.ContainsFunc(personWords, says)
		r.publish = r.publish || slices.ContainsFunc(publishWords, says)
	}
	var daemons []int
	for _, p := range seen {
		if slices.Contains(p.args, olderMark) {
			is("a command of an older runner", p)
		}
		if strings.Join(p.args, " ") == stepDaemon {
			daemons = append(daemons, p.pid)
		}
	}
	for _, p := range seen {
		if len(daemons) > 0 {
			if slices.Contains(daemons, p.parent) {
				is("a step", p)
			}
			continue
		}
		// Without a daemon nobody tells a step from what one left behind: its
		// steps outlive it, and the container's first process may be the step.
		if !initial(p.args) && strings.Join(p.args, " ") != hold {
			is("a process without a step daemon", p)
		}
	}
	return r
}

// initial is docker's own first process, whose arguments are the container's command.
func initial(args []string) bool {
	return len(args) > 1 && path.Base(args[0]) == "docker-init" && args[1] == "--"
}
