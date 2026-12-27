package volumes

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// The script itself: past days go, read-only modules with them; today and
// whatever is no day's directory stay.
func TestTheGoCachesOfPastDaysAreDeleted(t *testing.T) {
	dir := t.TempDir()
	for _, d := range []string{"20261225/mod", "20261226/build", "20261227/build", "pkg/mod", "2026122"} {
		if err := os.MkdirAll(filepath.Join(dir, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink("pkg", filepath.Join(dir, "20261224")); err != nil {
		t.Fatal(err)
	}
	out, err := exec.Command("/bin/sh", "-c", strings.ReplaceAll(RemoveGoDays, GoRoot, dir), "sh", "20261227").CombinedOutput()
	if err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	eq(t, "20261225\n20261226\n", string(out))
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var left []string
	for _, e := range entries {
		left = append(left, e.Name())
	}
	eq(t, []string{"2026122", "20261224", "20261227", "pkg"}, left)
}

// A day's directory stays until GoGrace after midnight, for the steps that
// began before it; it is deleted once, where nothing but the cache is mounted.
func TestADaysGoCacheIsDeletedOnceAndAwayFromTheReleaseWork(t *testing.T) {
	fx := newFixture(t)
	fx.node()
	ctx := context.Background()
	fx.w.suffix = func() string { return "0a1b2c" }
	fx.w.SweepGo(ctx, deadline)
	eq(t, 0, len(fx.runs())) // no volume: none is made, and nothing runs
	if made := fx.w.volumes.EnsureNode(ctx, fx.d.Driver, fx.w.volumes.GoCache(), deadline); !made.OK {
		t.Fatal(made.Detail)
	}
	fx.advance(16*time.Hour + 59*time.Minute) // 02:59 on the 24th
	fx.w.SweepGo(ctx, deadline)
	eq(t, 0, len(fx.runs()))
	fx.advance(time.Minute)
	fx.w.SweepGo(ctx, deadline)
	fx.w.SweepGo(ctx, deadline)
	eq(t, [][]string{{"run", "--rm", "--name", "qits-system-runner-go-sweep-r1-0a1b2c", "--label", "qits.system.runner=r1",
		"--network", "none", "-v", "qits-system-runner-go-r1:/go-cache", "--entrypoint", "/bin/sh", selfImage,
		"-c", RemoveGoDays, "sh", "20261224"}}, fx.runs())
	eq(t, 0, len(fx.execs()))
}
