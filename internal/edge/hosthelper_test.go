package edge

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/qits-system-runner-godaemon/internal/testexec"
)

func stub(t *testing.T, path, text string) {
	t.Helper()
	if err := testexec.Write(path, []byte(text), 0o755); err != nil {
		t.Fatal(err)
	}
}

type scriptRun struct {
	exit int
	out  string
}

// runHostScript runs a helper's script; a program of the host, given by its path, is taken from the stand-in.
func runHostScript(t *testing.T, dir, systemctl, script string, args ...string) scriptRun {
	t.Helper()
	if runtime.GOOS != "linux" {
		t.Skip("the helper's script runs on linux")
	}
	bin := filepath.Join(dir, "bin")
	if err := os.MkdirAll(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	stub(t, filepath.Join(bin, "sleep"), "#!/bin/sh\nexit 0\n")
	stub(t, filepath.Join(bin, "nsenter"), "#!/bin/sh\nwhile [ \"$1\" != -- ]; do shift; done\nshift\ncase \"$1\" in /*) p=\"$QITS_HOST_ROOT$1\"; shift; exec \"$p\" \"$@\";; esac\nexec \"$@\"\n")
	stub(t, filepath.Join(bin, "systemctl"), systemctl)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "/bin/sh", append([]string{"-c", script, "sh"}, args...)...)
	cmd.Env = append(os.Environ(),
		"QITS_HOST_ROOT="+filepath.Join(dir, "host"),
		"QITS_STAGE="+filepath.Join(dir, "state"),
		"PATH="+bin+":"+os.Getenv("PATH"))
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	err := cmd.Run()
	exit := 0
	if ee, ok := err.(*exec.ExitError); ok {
		exit = ee.ExitCode()
	} else if err != nil {
		t.Fatal(err)
	}
	return scriptRun{exit: exit, out: strings.TrimSpace(out.String())}
}

// fails makes a tool of a helper's script under dir fail when its arguments match a pattern of the shell. A copy that fails
// leaves a part, as on a full disk.
func fails(t *testing.T, dir, tool, pattern string) {
	t.Helper()
	bin := filepath.Join(dir, "bin")
	if err := os.MkdirAll(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	part := ""
	if tool == "cp" {
		part = "for to; do :; done; echo part > \"$to\"; "
	}
	stub(t, filepath.Join(bin, tool), "#!/bin/sh\ncase \"$*\" in "+pattern+") "+part+"echo no space left >&2; exit 1;; esac\nexec /bin/"+tool+" \"$@\"\n")
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func exists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting")
		}
		time.Sleep(5 * time.Millisecond)
	}
}
