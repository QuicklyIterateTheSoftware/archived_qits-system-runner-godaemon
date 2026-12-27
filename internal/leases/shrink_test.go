package leases

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/qits-integrations-golib/docker"

	"qits.wohlben.eu/qits-system-runner-godaemon/internal/runner"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/testexec"
)

// The look before a smaller limit with its real scripts (qits-4348): docker
// exec runs the command itself on this machine, with dash and with bash as
// the container's sh, and the cgroup's files are the test's.

const idleLimit = int64(128) << 20

type shrinkBench struct {
	t       *testing.T
	dir, cg string
	now     time.Time
	// hangs, breaks: docker exec does
	hangs, breaks bool
	top           docker.Separated
	looks         int
	s             *shrinks
}

func looked(t *testing.T, fn func(t *testing.T, b *shrinkBench)) {
	for _, shell := range []string{"/bin/dash", "/bin/bash"} {
		t.Run(filepath.Base(shell), func(t *testing.T) {
			t.Parallel()
			if _, err := os.Stat(shell); err != nil {
				t.Skip(shell + " is not here")
			}
			dir := t.TempDir()
			b := &shrinkBench{t: t, dir: dir, cg: filepath.Join(dir, "cgroup"), now: time.Now(), top: docker.Separated{Stdout: topIdle}}
			b.must(os.MkdirAll(b.cg, 0o755))
			b.must(os.MkdirAll(filepath.Join(dir, "bin"), 0o755))
			d := runner.NewFakeDocker("docker", 20*time.Second, func(ctx context.Context, argv []string, deadline time.Duration) docker.Separated {
				if argv[1] == "top" {
					return b.top
				}
				eq(t, []string{"docker", "exec", "c1", "sh", "-c"}, argv[:5])
				b.looks++
				if b.breaks {
					return docker.Separated{ExitCode: 1, StderrTail: "docker broke"}
				}
				if b.hangs {
					return docker.Separated{ExitCode: -1, TimedOut: true}
				}
				path := "PATH=" + filepath.Join(dir, "bin") + ":" + os.Getenv("PATH")
				return docker.RunSeparate(ctx, append([]string{"env", path, shell}, argv[4:]...), nil, nil, deadline, docker.StdoutCap)
			})
			b.s = newShrinks(d, func() time.Time { return b.now }, slog.New(slog.NewTextHandler(io.Discard, nil)), stepLook)
			b.s.cgroup, b.s.syncFile, b.s.work = b.cg, filepath.Join(dir, "sync"), dir
			fn(t, b)
		})
	}
}

func (b *shrinkBench) must(err error) {
	b.t.Helper()
	if err != nil {
		b.t.Fatal(err)
	}
}

// memory is a container with these MiB in use, in page cache and in cache not yet written.
func (b *shrinkBench) memory(current, file, dirty int64) {
	b.t.Helper()
	b.must(os.WriteFile(filepath.Join(b.cg, "memory.current"), []byte(strconv.FormatInt(current<<20, 10)+"\n"), 0o644))
	b.stat("memory.stat", file, dirty)
}

func (b *shrinkBench) stat(name string, file, dirty int64) {
	b.t.Helper()
	b.must(os.WriteFile(filepath.Join(b.cg, name), fmt.Appendf(nil,
		"anon 1\ninactive_file %d\nactive_file 0\nfile_dirty %d\nfile_writeback 0\nslab_reclaimable %d\n",
		file<<20, dirty<<20, int64(20)<<20), 0o644))
}

func (b *shrinkBench) why(kept, clear bool) string {
	if w := b.s.Look(context.Background(), release(l1, h1), "c1", idleLimit, kept, clear).waits; w != nil {
		return w.Why
	}
	return ""
}

func TestAShrinkNeverGoesBelowTheMemoryTheKernelCannotReclaim(t *testing.T) {
	looked(t, func(t *testing.T, b *shrinkBench) {
		b.memory(900, 800, 0)
		eq(t, "", b.why(false, false)) // page cache is no reason
		b.memory(900, 800, 100)
		eq(t, strconv.FormatInt(180<<20, 10)+" bytes in use cannot be reclaimed", b.why(false, false))
		b.memory(900, 300, 0) // a tmpfs file, or a process
		eq(t, strconv.FormatInt(580<<20, 10)+" bytes in use cannot be reclaimed", b.why(false, false))
	})
}

func TestASmallerLimitLeavesAMarginAndAnIdleContainerStillFits(t *testing.T) {
	looked(t, func(t *testing.T, b *shrinkBench) {
		for _, mib := range []int64{4, 96} {
			b.memory(mib+20, 0, 0)
			eq(t, "", b.why(false, false))
		}
		b.memory(97+20, 0, 0)
		if b.why(false, false) == "" {
			t.Fatal("31 MiB free is too little")
		}
	})
}

func TestPagesNotYetWrittenAreWrittenWhenTheyAloneHoldAShrink(t *testing.T) {
	looked(t, func(t *testing.T, b *shrinkBench) {
		b.memory(900, 860, 400)
		b.stat("clean", 860, 0)
		synced := filepath.Join(b.dir, "synced")
		b.must(testexec.Write(filepath.Join(b.dir, "bin", "sync"), []byte("#!/bin/sh\necho \"$*\" >> "+synced+"\nsleep 1\ncat "+
			filepath.Join(b.cg, "clean")+" > "+filepath.Join(b.cg, "memory.stat")+"\n"), 0o755))
		if _, err := os.Stat(synced); b.why(false, false) == "" || err == nil {
			t.Fatal("an estate's look does not wait for a sync")
		}
		eq(t, "", b.why(true, true))
		got, err := os.ReadFile(synced)
		b.must(err)
		eq(t, "-f "+b.dir+"\n", string(got))
	})
}

func TestALookThatFailsIsAReasonNotToShrink(t *testing.T) {
	looked(t, func(t *testing.T, b *shrinkBench) {
		b.breaks = true
		eq(t, "what runs in it could not be read: docker broke", b.why(false, false))
		b.breaks, b.top = false, docker.Separated{ExitCode: 1, StderrTail: "no such container"}
		if w := b.why(true, false); !strings.Contains(w, "could not be read") {
			t.Fatal(w)
		}
		eq(t, "", b.why(false, false)) // who runs is asked only of a limit that may have been kept
	})
}

func TestALookThatHangsIsGivenUpAndItsLeaseIsLeftAloneForAWhile(t *testing.T) {
	looked(t, func(t *testing.T, b *shrinkBench) {
		b.hangs = true
		for _, rest := range []time.Duration{30, 60, 120, 240, 300, 300} {
			before := b.looks
			if w := b.why(false, false); !strings.Contains(w, "could not be read") {
				t.Fatal(w)
			}
			b.now = b.now.Add(rest*time.Second - time.Millisecond)
			eq(t, "the last look into it timed out", b.why(false, false))
			eq(t, before+1, b.looks) // docker is not asked again yet
			b.now = b.now.Add(time.Millisecond)
		}
		b.hangs = false
		eq(t, "", b.why(false, false))
		// a docker top that hangs counts too, from the beginning
		b.top = docker.Separated{ExitCode: -1, TimedOut: true}
		b.why(true, false)
		eq(t, "the last look into it timed out", b.why(true, false))
		b.s.Retain(map[string]bool{})
		eq(t, "", b.why(false, false))
	})
}

func TestALookIsGoodForAMomentOnly(t *testing.T) {
	looked(t, func(t *testing.T, b *shrinkBench) {
		look := b.s.Look(context.Background(), release(l1, h1), "c1", idleLimit, true, false)
		b.now = b.now.Add(lookValid + time.Millisecond)
		set := 0
		eq(t, &ShrinkWait{Why: "the look into it is too old", ByWork: true}, b.s.Set(look, func() { set++ }))
		b.now = b.now.Add(-time.Second)
		eq(t, (*ShrinkWait)(nil), b.s.Set(look, func() { set++ }))
		eq(t, 1, set)
	})
}
