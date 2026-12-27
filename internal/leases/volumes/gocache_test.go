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
	out, err := exec.Command("/bin/sh", "-c", strings.ReplaceAll(RemoveGoDays, GoRoot, dir), "sh", "20261227", "180").CombinedOutput()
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

// Of today's compiled results those go that nobody used for GoUnused; modules
// stay, and so does a file a link in the cache points at.
func TestUnusedGoResultsAreDeleted(t *testing.T) {
	dir, outside := t.TempDir(), t.TempDir()
	write := func(path string, age time.Duration) string {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(path, time.Now(), time.Now().Add(-age)); err != nil {
			t.Fatal(err)
		}
		return path
	}
	old, young := GoUnused+2*time.Minute, GoUnused-2*time.Minute
	gone := write(filepath.Join(dir, "20261227/build/00/a-d"), old)
	stay := []string{
		write(filepath.Join(dir, "20261227/build/00/b-d"), young),
		write(filepath.Join(dir, "20261227/mod/m@v1/m.go"), old),
		write(filepath.Join(dir, "pkg/build/c-d"), old),
		write(filepath.Join(outside, "build/d"), old),
	}
	for link, to := range map[string]string{"20261228": outside, "20261227/build/01": filepath.Join(outside, "build")} {
		if err := os.Symlink(to, filepath.Join(dir, link)); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.MkdirAll(filepath.Join(dir, "20261229"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(outside, "build"), filepath.Join(dir, "20261229/build")); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("/bin/sh", "-c", strings.ReplaceAll(RemoveGoDays, GoRoot, dir), "sh", "20261227", "180").CombinedOutput(); err != nil || len(out) > 0 {
		t.Fatalf("%v: %s", err, out)
	}
	if _, err := os.Stat(gone); !os.IsNotExist(err) {
		t.Errorf("%s is still there: %v", gone, err)
	}
	for _, path := range stay {
		if _, err := os.Stat(path); err != nil {
			t.Error(err)
		}
	}
}

// A day's directory stays until GoGrace after midnight, for the steps that
// began before it. The clean-up runs once an hour, where nothing but the cache
// is mounted.
func TestTheGoCacheIsCleanedOnceAnHourAndAwayFromTheReleaseWork(t *testing.T) {
	fx := newFixture(t)
	fx.node()
	ctx := context.Background()
	fx.w.suffix = func() string { return "0a1b2c" }
	if made := fx.w.volumes.EnsureNode(ctx, fx.d.Driver, fx.w.volumes.GoCache(), deadline); !made.OK {
		t.Fatal(made.Detail)
	}
	sweep := func(day string) []string {
		return []string{"run", "--rm", "--name", "qits-system-runner-go-sweep-r1-0a1b2c", "--label", "qits.system.runner=r1",
			"--network", "none", "-v", "qits-system-runner-go-r1:/go-cache", "--entrypoint", "/bin/sh", selfImage,
			"-c", RemoveGoDays, "sh", day, "180"}
	}
	fx.advance(16*time.Hour + 59*time.Minute) // 02:59 on the 24th
	fx.w.SweepGo(ctx, deadline)
	fx.advance(59 * time.Minute)
	fx.w.SweepGo(ctx, deadline)
	eq(t, [][]string{sweep("20261223")}, fx.runs())
	fx.advance(time.Minute)
	fx.w.SweepGo(ctx, deadline)
	fx.w.SweepGo(ctx, deadline)
	eq(t, [][]string{sweep("20261223"), sweep("20261224")}, fx.runs())
	eq(t, 0, len(fx.execs()))
}

// Without the volume none is made, and nothing runs.
func TestNoGoCacheNoCleanUp(t *testing.T) {
	fx := newFixture(t)
	fx.node()
	fx.w.SweepGo(context.Background(), deadline)
	eq(t, 0, len(fx.runs()))
}
