package leases

import (
	"context"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/qits-integrations-golib/docker"

	"qits.wohlben.eu/qits-system-runner-godaemon/internal/runner"
)

// qits-5338: a step of a container's step daemon, told by docker top. The
// process trees are those of qits-release's daemon under `ps -eo pid,ppid,stat,args`.

const (
	topTitles = "PID   PPID   STAT   COMMAND\n"
	first     = "100   90   Ss   /sbin/docker-init -- /bin/sh -c cd /work || exit exec 2>&1 exec tail -f /dev/null\n"
	starter   = "110   100   S   bash -c /usr/local/bin/qits-release-service step-daemon; exec tail -f /dev/null\n"
	daemon    = "111   110   Sl   /usr/local/bin/qits-release-service step-daemon\n"
	heldOpen  = "110   100   S   tail -f /dev/null\n"
	waiting   = topTitles + first + starter + daemon
	execd     = "111   100   Sl   /usr/local/bin/qits-release-service step-daemon\n"
	aStep     = "120   111   Ss   /usr/bin/bash -c set -eu # x .sleep 7 & sleep 4 echo done\n"
	itsChild  = "121   120   S   sleep 7\n"
	leftover  = "121   100   S   sleep 7\n"
	noDaemons = "a process without a step daemon"
	older     = "a command of an older runner"
)

func topOf(t *testing.T, answer docker.Separated) (running, error) {
	t.Helper()
	d := runner.NewFakeDocker("docker", time.Second, func(_ context.Context, argv []string, deadline time.Duration) docker.Separated {
		eq(t, []string{"docker", "top", "c1", "-eo", "pid,ppid,stat,args"}, argv)
		eq(t, stepLook, deadline)
		return answer
	})
	return runsIn(context.Background(), d, "c1", stepLook)
}

func TestWhatRunsInAContainerIsToldByItsProcesses(t *testing.T) {
	for name, c := range map[string]struct{ top, want string }{
		"a step":                             {waiting + aStep + itsChild, "a step"},
		"a daemon in its shell's place":      {topTitles + first + execd, ""},
		"a step of such a daemon":            {topTitles + first + execd + aStep, "a step"},
		"what a step of such a one left":     {topTitles + first + execd + leftover, ""},
		"a step listed before its daemon":    {topTitles + aStep + first + starter + daemon, "a step"},
		"an idle daemon":                     {waiting, ""},
		"what an ended step left behind":     {waiting + leftover, ""},
		"an ended step not yet waited for":   {waiting + "120   111   Zs   [bash] <defunct>\n", ""},
		"a step whose first thread ended":    {waiting + "120   111   Zsl   [java] <defunct>\n", "a step"},
		"a look of an older runner":          {waiting + "130   90   Ss   sh -c p=$1; id=$2 qits-exec /tmp/qits-exec. e0\n", ""},
		"an older runner's command":          {waiting + "130   100   Ss   sh -c d=$1 qits-exec-run /tmp/qits-exec.e1 /work  make\n", older},
		"one that such a runner starts":      {waiting + "130   90   Ss   sh -c inner=$1 setsid sh -c \"$inner\" qits-exec-run \"$d\" \"$wd\"\n", older},
		"a held container without a daemon":  {topTitles + first + heldOpen, ""},
		"a step that outlived its daemon":    {topTitles + first + heldOpen + "120   100   Ss   /usr/bin/bash -c set -eu\n", noDaemons},
		"a dead daemon's shell, still there": {topTitles + first + starter + "111   110   Z   [qits-release-se] <defunct>\n", noDaemons},
		"a container that is itself a step":  {topTitles + first + "110   100   S   bash -c ./mvnw verify\n", noDaemons},
	} {
		t.Run(name, func(t *testing.T) {
			got, err := topOf(t, docker.Separated{Stdout: c.top})
			if err != nil {
				t.Fatal(err)
			}
			eq(t, running{name: c.want}, got)
		})
	}
}

func TestATopThatDoesNotSayIsAnErrorWithoutACommandLine(t *testing.T) {
	for name, a := range map[string]docker.Separated{
		"refused":      {ExitCode: 1, StderrTail: "ps: unrecognized option: e"},
		"no answer":    {ExitCode: -1, TimedOut: true},
		"silence":      {},
		"no process":   {Stdout: topTitles},
		"other titles": {Stdout: strings.Replace(waiting, "PPID", "USER", 1)},
		"a torn line":  {Stdout: waiting + "TOKEN=hush and more\n"},
		"a short line": {Stdout: waiting + "120\n"},
		"cut off":      {Stdout: waiting, StdoutTruncated: true},
	} {
		t.Run(name, func(t *testing.T) {
			got, err := topOf(t, a)
			if err == nil || got != (running{}) || strings.Contains(err.Error(), "hush") {
				t.Fatal(got, err)
			}
		})
	}
}

// qits-5511: what a reset waits for is told by the step's script, which docker
// top prints on one line; the words are those of qits-release.
func TestAStepsScriptTellsWhetherItPublishes(t *testing.T) {
	const push = "layout=${QITS_IMAGE_PUSH_LAYOUT:?}"
	for name, c := range map[string]struct {
		top  string
		want running
	}{
		"an image push":        {waiting + "120 111 Ss /usr/bin/bash -c set -euo pipefail " + push + " want=x\n", running{name: "a step", person: true}},
		"an image build":       {waiting + "120 111 Ss /bin/sh -c rm -rf -- \"$root/$QITS_IMAGE_BUILD_LAYOUT\" || true\n", running{name: "a step", person: true}},
		"a publish":            {waiting + "120 111 Ssl qits-release-service publish-artifacts\n", running{name: "a step", publish: true}},
		"a stage":              {waiting + "120 111 Ss bash -c exec qits-release-service stage-artifacts\n", running{name: "a step", publish: true}},
		"a check":              {waiting + "120 111 Ssl qits-release-service check-outputs\n", running{name: "a step"}},
		"the second of two":    {waiting + aStep + "130 111 Ss bash -c " + push + "\n", running{name: "a step", person: true}},
		"what a push left":     {waiting + "130 100 S bash -c " + push + "\n", running{}},
		"an older runner's":    {waiting + "130 100 Ss sh -c d=$1 qits-exec-run /tmp/qits-exec.e1 /work  bash -c " + push + "\n", running{name: older, person: true}},
		"without a daemon too": {topTitles + first + heldOpen + "120 100 Ss bash -c " + push + "\n", running{name: noDaemons, person: true}},
	} {
		t.Run(name, func(t *testing.T) {
			got, err := topOf(t, docker.Separated{Stdout: c.top})
			if err != nil {
				t.Fatal(err)
			}
			eq(t, c.want, got)
		})
	}
}
