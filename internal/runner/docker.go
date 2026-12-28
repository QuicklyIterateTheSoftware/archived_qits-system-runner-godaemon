package runner

import (
	"context"
	"errors"
	"regexp"
	"strconv"
	"strings"
	"time"

	"qits.wohlben.eu/qits-integrations-golib/docker"

	"qits.wohlben.eu/qits-system-runner-godaemon/internal/identity"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/settings"
)

// DockerResult is one docker command's answer. Java: RunnerDocker.Result.
type DockerResult struct {
	ExitCode        int
	Stdout          string
	Stderr          string
	TimedOut        bool
	StdoutTruncated bool
}

// OK is exit 0 and no timeout.
func (r DockerResult) OK() bool { return r.ExitCode == 0 && !r.TimedOut }

// Detail is stderr, or stdout when stderr is blank, stripped.
func (r DockerResult) Detail() string {
	t := r.Stderr
	if strings.TrimSpace(t) == "" {
		t = r.Stdout
	}
	return strings.TrimSpace(t)
}

// RunSeparateFunc is the process seam under Docker: integrations-golib's
// docker.RunSeparate in production, a fake in tests.
type RunSeparateFunc func(ctx context.Context, argv []string, deadline time.Duration) docker.Separated

// Docker is the runner's docker. Java: RunnerDocker.
type Docker struct {
	Binary       string
	Deadline     time.Duration
	PullDeadline time.Duration
	// Driver is integrations-golib's ContainersDriver under the runner's label namespace.
	Driver docker.ContainersDriver
	// Argv builds belted command lines for Binary.
	Argv docker.Argv
	// Namespace is the driver's label namespace, "qits.system.runner.".
	Namespace docker.LabelNamespace
	// Memory is a running container's memory, told by the docker engine
	// without entering the container (enginestats.go); a fake sets its own.
	Memory func(ctx context.Context, container string) (ContainerMemory, error)
	run    RunSeparateFunc
}

// NewDocker is the production docker for s.
func NewDocker(s settings.Settings) *Docker {
	ns := docker.MustLabelNamespace(identity.DriverNamespace())
	group := docker.NewDockerSocketGroup("")
	return &Docker{
		Binary:       s.DockerBinary,
		Deadline:     s.DockerTimeout,
		PullDeadline: s.PullTimeout,
		Driver:       docker.NewDriver(s.DockerBinary, ns, group.Value),
		Argv:         docker.Argv{Binary: s.DockerBinary},
		Namespace:    ns,
		Memory:       newEngine(docker.DockerSocket).memory,
		run: func(ctx context.Context, argv []string, deadline time.Duration) docker.Separated {
			return docker.RunSeparate(ctx, argv, nil, nil, deadline, docker.StdoutCap)
		},
	}
}

// NewFakeDocker is a Docker whose commands run fn instead of a process.
func NewFakeDocker(binary string, deadline time.Duration, fn RunSeparateFunc) *Docker {
	return &Docker{Binary: binary, Deadline: deadline, PullDeadline: deadline,
		Argv: docker.Argv{Binary: binary}, Namespace: docker.MustLabelNamespace(identity.DriverNamespace()), run: fn,
		Memory: func(context.Context, string) (ContainerMemory, error) {
			return ContainerMemory{}, errors.New("this fake docker has no engine")
		}}
}

// Run is argv under the default deadline.
func (d *Docker) Run(ctx context.Context, argv []string) DockerResult {
	return d.RunWithin(ctx, argv, d.Deadline)
}

// RunWithin is argv under deadline. A timeout answers -1 with "docker <a b>
// did not answer within Ns"; a process that could not start answers -1 with
// "could not run <binary>: ...", as the Java does.
func (d *Docker) RunWithin(ctx context.Context, argv []string, deadline time.Duration) DockerResult {
	if deadline <= 0 {
		deadline = d.Deadline
	}
	a := d.run(ctx, argv, deadline)
	if a.TimedOut {
		words := argv[1:min(len(argv), 3)]
		return DockerResult{ExitCode: -1, Stdout: a.Stdout, TimedOut: true, StdoutTruncated: a.StdoutTruncated,
			Stderr: "docker " + strings.Join(words, " ") + " did not answer within " + strconv.FormatInt(int64(deadline/time.Second), 10) + "s"}
	}
	stderr, exit := a.StderrTail, a.ExitCode
	notStarted := exit == 127 && a.Stdout == "" && strings.HasPrefix(stderr, "cannot start ")
	if (exit == -1 && a.Stdout == "") || notStarted {
		exit = -1
		stderr = "could not run " + argv[0] + ": " + stderr
	}
	return DockerResult{ExitCode: exit, Stdout: a.Stdout, Stderr: stderr, StdoutTruncated: a.StdoutTruncated}
}

// Answer is what a docker command's result says about the object it was asked for.
type Answer int

const (
	// AnswerError is docker's own "I could not": the object may be there.
	AnswerError Answer = iota
	// AnswerOK is exit 0 in time.
	AnswerOK
	// AnswerAbsent is docker's word that there is no such object.
	AnswerAbsent
	// AnswerNone is no answer: the deadline passed, docker is not reachable or still busy.
	AnswerNone
)

// absent is docker's words for an object it does not have, as moby and
// docker/cli spell them (qits-5560): "No such image: x", "No such container: x",
// "get x: no such volume", "network x not found", "no such object: x", and
// "volume x not found" of a swarm manager. A name docker cannot parse is one no
// image has. Never a bare "not found" ("content digest … not found" is a broken
// image), nor a bare "no such" ("connect: no such file or directory" is a
// docker that is down).
var absent = regexp.MustCompile(`no such (object|container|image|volume|network)\b` +
	`|\b(volume|network) \S+ not found` +
	`|invalid reference format`)

// Answer reads the result of a command about one object; for several see OnlyAbsent.
func (r DockerResult) Answer() Answer {
	detail := r.Detail()
	switch {
	case r.OK():
		return AnswerOK
	case r.TimedOut || r.ExitCode == -1 || DockerSilent(detail):
		return AnswerNone
	case absent.MatchString(strings.ToLower(detail)):
		return AnswerAbsent // before DockerUnsettled, whose words hold "no such container"
	case DockerUnsettled(detail):
		return AnswerNone
	}
	return AnswerError
}

// Absent reports whether docker said that there is no such object. A docker
// that did not answer never says so.
func Absent(r DockerResult) bool { return r.Answer() == AnswerAbsent }

// OnlyAbsent reports whether a command about several objects failed for
// nothing but objects that are not there: every line of stderr says so.
func (r DockerResult) OnlyAbsent() bool {
	if !Absent(r) || strings.TrimSpace(r.Stderr) == "" {
		return false
	}
	for line := range strings.Lines(r.Stderr) {
		if line = strings.TrimSpace(line); line != "" && !absent.MatchString(strings.ToLower(line)) {
			return false
		}
	}
	return true
}
