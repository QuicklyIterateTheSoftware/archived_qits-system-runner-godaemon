package volumes

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// The pnpm store's scripts in a real shell, on a temporary directory as /work (qits-5495).

func write(t *testing.T, text string, path ...string) string {
	t.Helper()
	f := filepath.Join(path...)
	if err := os.MkdirAll(filepath.Dir(f), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(f, []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
	return f
}

func link(t *testing.T, from string, path ...string) {
	t.Helper()
	to := filepath.Join(path...)
	if err := os.MkdirAll(filepath.Dir(to), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(from, to); err != nil {
		t.Fatal(err)
	}
}

func glob(t *testing.T, path ...string) []string {
	t.Helper()
	found, err := filepath.Glob(filepath.Join(path...))
	if err != nil {
		t.Fatal(err)
	}
	return found
}

func same(t *testing.T, a, b string) bool {
	t.Helper()
	x, err := os.Stat(a)
	if err != nil {
		t.Fatal(err)
	}
	y, err := os.Stat(b)
	if err != nil {
		t.Fatal(err)
	}
	return os.SameFile(x, y)
}

func runs(t *testing.T, want, script, root string, args ...string) {
	t.Helper()
	if out, err := shOut(t, onDir(script, root), args...); err != nil || out != want {
		t.Fatalf("%q %v, want %q", out, err, want)
	}
}

func TestAStoreIsHandedFromRequestToRequestWithoutWhatWasNotUsed(t *testing.T) {
	root := t.TempDir()
	store := filepath.Join(root, ".pnpm", "qlana", "v11")
	files := func(at string) string { return filepath.Join(at, "cache", "pnpm", "v11", "files") }

	// The first request finds no store, and installs a and b.
	first := filepath.Join(root, "rel-qlana-rr-1")
	if err := os.Mkdir(first, 0o777); err != nil {
		t.Fatal(err)
	}
	runs(t, "", StoreIn, root, "rel-qlana-rr-1", "qlana")
	if isThere(first, "cache") {
		t.Fatal("nothing to link, nothing made")
	}
	for _, f := range []string{"aa", "bb"} {
		link(t, write(t, f, files(first), "00", f), first, "fold", "node_modules", f)
	}
	write(t, "index", first, "cache", "pnpm", "v11", "index.db")
	runs(t, "moved\n", Move, root, "rel-qlana-rr-1", "rel-qlana-rr-1.0123ab")
	runs(t, "kept\n", StoreOut, root, "rel-qlana-rr-1.0123ab", "qlana")
	runs(t, "", Remove, root, "rel-qlana-rr-1.0123ab")
	if !isThere(store, "files", "00", "aa") || !isThere(store, "files", "00", "bb") {
		t.Fatal("the store has what the request installed")
	}

	// The second one starts with it, uses a and downloads c.
	second := filepath.Join(root, "rel-qlana-rr-2")
	if err := os.Mkdir(second, 0o777); err != nil {
		t.Fatal(err)
	}
	write(t, "half", root, ".pnpm", ".in.rel-qlana-rr-2.1", "pnpm", "left") // by one that was cut off
	runs(t, "linked\n", StoreIn, root, "rel-qlana-rr-2", "qlana")
	if isThere(second, "cache", "pnpm", "left") || len(glob(t, root, ".pnpm", ".in.*")) != 1 {
		t.Fatal("made anew, and moved whole")
	}
	if !same(t, filepath.Join(files(second), "00", "aa"), filepath.Join(store, "files", "00", "aa")) {
		t.Fatal("a package is linked")
	}
	if same(t, filepath.Join(second, "cache", "pnpm", "v11", "index.db"), filepath.Join(store, "index.db")) {
		t.Fatal("the index is a copy: pnpm writes it")
	}
	for _, d := range []string{"cache", "cache/pnpm", "cache/pnpm/v11"} {
		if fi, err := os.Stat(filepath.Join(second, d)); err != nil || fi.Mode().Perm() != 0o777 {
			t.Fatal("the step's user writes in ", d, fi, err)
		}
	}
	runs(t, "", StoreIn, root, "rel-qlana-rr-2", "qlana") // again: nothing is touched
	link(t, filepath.Join(files(second), "00", "aa"), second, "fold", "node_modules", "aa")
	link(t, write(t, "cc", files(second), "00", "cc"), second, "fold", "node_modules", "cc")
	runs(t, "moved\n", Move, root, "rel-qlana-rr-2", "rel-qlana-rr-2.0123ab")
	runs(t, "kept\n", StoreOut, root, "rel-qlana-rr-2.0123ab", "qlana")
	runs(t, "", Remove, root, "rel-qlana-rr-2.0123ab")
	if !isThere(store, "files", "00", "aa") || !isThere(store, "files", "00", "cc") || !isThere(store, "index.db") {
		t.Fatal("the store has what the last request used")
	}
	if isThere(store, "files", "00", "bb") || isThere(root, ".pnpm", ".old") {
		t.Fatal("what it did not use is gone")
	}
}

func TestARequestThatInstalledNothingLeavesTheStoreAlone(t *testing.T) {
	root := t.TempDir()
	kept := write(t, "a", root, ".pnpm", "qlana", "v11", "files", "00", "aa")
	if err := os.Mkdir(filepath.Join(root, "rel-qlana-rr-3"), 0o777); err != nil {
		t.Fatal(err)
	}
	runs(t, "linked\n", StoreIn, root, "rel-qlana-rr-3", "qlana")
	runs(t, "moved\n", Move, root, "rel-qlana-rr-3", "rel-qlana-rr-3.0123ab")
	runs(t, "", StoreOut, root, "rel-qlana-rr-3.0123ab", "qlana")
	runs(t, "", StoreOut, root, "rel-qlana-rr-4.0123ab", "qlana") // no such directory
	if _, err := os.Stat(kept); err != nil {
		t.Fatal(err)
	}
}

func TestStoresAreNeverReachedThroughALink(t *testing.T) {
	root, other := t.TempDir(), t.TempDir()
	if err := os.Symlink(other, filepath.Join(root, ".pnpm")); err != nil {
		t.Fatal(err)
	}
	for script, args := range map[string][]string{StoreIn: {"rel-qlana-rr-1", "qlana"}, StoreOut: {"rel-qlana-rr-1.0123ab", "qlana"}, StoresUnused: {"1440"}} {
		if out, err := shOut(t, onDir(script, root), args...); err == nil || !strings.Contains(out, "is a symlink") {
			t.Fatal(out, err)
		}
	}
}

func TestAStoreNobodyUsedForADayGoes(t *testing.T) {
	root := t.TempDir()
	runs(t, "", StoresUnused, root, "1440")
	write(t, "a", root, ".pnpm", "qlana", "v11", "files", "00", "aa")
	write(t, "a", root, ".pnpm", "qidpf", "v11", "files", "00", "aa")
	old := time.Now().Add(-25 * time.Hour)
	write(t, "half", root, ".pnpm", ".in.rel-qlana-rr-2.1", "pnpm", "left")
	for _, name := range []string{"qidpf", ".in.rel-qlana-rr-2.1"} {
		if err := os.Chtimes(filepath.Join(root, ".pnpm", name), old, old); err != nil {
			t.Fatal(err)
		}
	}
	if out, err := shOut(t, onDir(StoresUnused, root), "1440"); err != nil || strings.Count(out, "\n") != 2 {
		t.Fatal(out, err)
	}
	if isThere(root, ".pnpm", "qidpf") || isThere(root, ".pnpm", ".in.rel-qlana-rr-2.1") || !isThere(root, ".pnpm", "qlana", "v11", "files", "00", "aa") {
		t.Fatal("the old one alone")
	}
}

func TestAStoreIsNamedByTheRequestsOfItsRepository(t *testing.T) {
	for key, want := range map[string]string{"rel-qlana-rr-220": "qlana", "rel-qlana-rr-": "", "rel-x": "", "ws-1": "", "rel-../x-rr-1": ""} {
		if got := storeOf(key); got != want {
			t.Errorf("%s: %q, want %q", key, got, want)
		}
	}
}

func TestAStoreThatCannotBeLinkedHoldsNoRequestUp(t *testing.T) {
	fx := newFixture(t)
	fx.requestVolumeAbsent()
	fx.f.AnswerFor("exec", "qrels", 1, "", "no space left on device")
	fx.made(t)
	eq(t, inKeeper(StoreIn, key, "qrels"), fx.execs()[len(fx.execs())-1])
	if !fx.w.Made(key) || fx.w.warned[Stores+"/qrels"] == "" {
		t.Fatal("the request goes on, and the log says why its packages are downloaded")
	}
}

func TestThePurgeHandsTheStoreOnBeforeItDeletes(t *testing.T) {
	fx := newFixture(t)
	fx.requestVolumeAbsent()
	fx.w.SetActive(true)
	if !fx.w.deleted(context.Background(), selfImage, entry, false, deadline) {
		t.Fatal("deleted")
	}
	execs := fx.execs()
	eq(t, [][]string{inKeeper(StoreOut, entry, "qrels"), inKeeper(Remove, entry)}, execs[len(execs)-2:])
}
