package execs

import (
	"context"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/qits-integrations-golib/docker"
	"qits.wohlben.eu/qits-system-golib/protocol"

	"qits.wohlben.eu/qits-system-runner-godaemon/internal/runner"
)

// qits-5338: a step of a container's step daemon, told by docker top. The
// process trees are those of qits-release's daemon under `ps -eo pid,ppid,stat,args`.

const (
	head      = "PID   PPID   STAT   COMMAND\n"
	first     = "100   90   Ss   /sbin/docker-init -- /bin/sh -c cd /work || exit exec 2>&1 exec tail -f /dev/null\n"
	starter   = "110   100   S   bash -c /usr/local/bin/qits-release-service step-daemon; exec tail -f /dev/null\n"
	daemon    = "111   110   Sl   /usr/local/bin/qits-release-service step-daemon\n"
	held      = "110   100   S   tail -f /dev/null\n"
	waiting   = head + first + starter + daemon
	aStep     = "120   111   Ss   /usr/bin/bash -c set -eu # x .sleep 7 & sleep 4 echo done\n"
	itsChild  = "121   120   S   sleep 7\n"
	leftover  = "121   100   S   sleep 7\n"
	noDaemons = "a process without a step daemon"
)

func topOf(t *testing.T, answer docker.Separated) (string, error) {
	t.Helper()
	d := runner.NewFakeDocker("docker", time.Second, func(_ context.Context, argv []string, deadline time.Duration) docker.Separated {
		eq(t, []string{"docker", "top", "c1", "-eo", "pid,ppid,stat,args"}, argv)
		eq(t, LookDeadline, deadline)
		return answer
	})
	return New(Deps{Docker: d}).Reads(context.Background(), "c1")
}

func TestWhatRunsInAContainerIsToldByItsProcesses(t *testing.T) {
	for name, c := range map[string]struct{ top, want string }{
		"a step":                             {waiting + aStep + itsChild, "a step"},
		"a step listed before its daemon":    {head + aStep + first + starter + daemon, "a step"},
		"an idle daemon":                     {waiting, ""},
		"what an ended step left behind":     {waiting + leftover, ""},
		"an ended step not yet waited for":   {waiting + "120   111   Zs   [bash] <defunct>\n", ""},
		"a step whose first thread ended":    {waiting + "120   111   Zsl   [java] <defunct>\n", "a step"},
		"a look of the runner":               {waiting + "130   90   Ss   sh -c p=$1; id=$2 qits-exec /tmp/qits-exec. e0\n", ""},
		"a command beside an idle daemon":    {waiting + "130   100   Ss   sh -c d=$1 qits-exec-run /tmp/qits-exec.e1 /work  make\n", "exec e1"},
		"a command that starts":              {waiting + "130   90   Ss   sh -c inner=$1 setsid sh -c \"$inner\" qits-exec-run \"$d\" \"$wd\"\n", "exec"},
		"a held container without a daemon":  {head + first + held, ""},
		"a step that outlived its daemon":    {head + first + held + "120   100   Ss   /usr/bin/bash -c set -eu\n", noDaemons},
		"a dead daemon's shell, still there": {head + first + starter + "111   110   Z   [qits-release-se] <defunct>\n", noDaemons},
		"a container that is itself a step":  {head + first + "110   100   S   bash -c ./mvnw verify\n", noDaemons},
	} {
		t.Run(name, func(t *testing.T) {
			got, err := topOf(t, docker.Separated{Stdout: c.top})
			must(t, err)
			eq(t, c.want, got)
		})
	}
}

func TestATopThatDoesNotSayIsAnErrorWithoutACommandLine(t *testing.T) {
	for name, a := range map[string]docker.Separated{
		"refused":      {ExitCode: 1, StderrTail: "ps: unrecognized option: e"},
		"no answer":    {ExitCode: -1, TimedOut: true},
		"silence":      {},
		"no process":   {Stdout: head},
		"other titles": {Stdout: strings.Replace(waiting, "PPID", "USER", 1)},
		"a torn line":  {Stdout: waiting + "TOKEN=hush and more\n"},
		"a short line": {Stdout: waiting + "120\n"},
		"cut off":      {Stdout: waiting, StdoutTruncated: true},
	} {
		t.Run(name, func(t *testing.T) {
			got, err := topOf(t, a)
			if err == nil || got != "" || strings.Contains(err.Error(), "hush") {
				t.Fatal(got, err)
			}
		})
	}
}

// The mark is in the command line START gives a command's shell.
func TestACommandThatStartRanIsSeenByItsCommandLine(t *testing.T) {
	shells(t, func(t *testing.T, h *harness) {
		status(t, protocol.StatusOK, h.start("e1", nil, "sleep", "300"))
		pid := h.pidIn(h.ed("e1") + "/pid")
		b, err := os.ReadFile(fmt.Sprintf("/proc/%d/cmdline", pid))
		must(t, err)
		line := strings.NewReplacer("\x00", " ", "\n", " ").Replace(string(b))
		seen, ok := processes(waiting + fmt.Sprintf("%d 100 Ss %s\n", pid, line))
		eq(t, true, ok)
		eq(t, "exec e1", h.execs.reads(seen))
		status(t, protocol.StatusOK, h.cancel("e1"))
	})
}
