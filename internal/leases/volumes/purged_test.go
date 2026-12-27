package volumes

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// The purge's scripts in a real shell, on a temporary directory as /work (qits-5456).

func onDir(script, root string) string {
	return strings.ReplaceAll(strings.ReplaceAll(script, "chown 0:0", ":"), Root, root)
}

func shOut(t *testing.T, script string, args ...string) (string, error) {
	t.Helper()
	out, err := exec.Command("sh", append([]string{"-c", script, "sh"}, args...)...).CombinedOutput()
	return string(out), err
}

func isThere(path ...string) bool {
	_, err := os.Lstat(filepath.Join(path...))
	return err == nil
}

func TestTheMoveTakesTheDirectoryAwayAtOnceUnderAProcessThatWorksInIt(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, key)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	step := exec.Command("sh", "-c", "i=0; while :; do i=$((i+1)); echo $i >f$i; echo $i >last; sleep 0.01; done")
	step.Dir = dir
	if err := step.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = step.Process.Kill(); _ = step.Wait() }()
	waitFor(t, func() bool { return isThere(dir, "last") })

	out, err := shOut(t, onDir(Move, root), key, entry)
	if err != nil || out != "moved\n" {
		t.Fatal(out, err)
	}
	moved := filepath.Join(root, ".purged", entry)
	if isThere(dir) || !isThere(moved, "last") {
		t.Fatal("moved as one")
	}
	was, _ := os.ReadFile(filepath.Join(moved, "last"))
	waitFor(t, func() bool { // it writes on, in the moved directory
		now, _ := os.ReadFile(filepath.Join(moved, "last"))
		return len(now) > 0 && string(now) != string(was)
	})
	if isThere(dir) {
		t.Fatal("nothing comes back to the key's place")
	}
	fi, err := os.Stat(filepath.Join(root, ".purged"))
	if err != nil || fi.Mode().Perm() != 0o755 {
		t.Fatal("not writable for others", fi, err)
	}

	_ = step.Process.Kill()
	_ = step.Wait()
	time.Sleep(20 * time.Millisecond) // its last sleep
	if out, err := shOut(t, onDir(List, root)); err != nil || out != entry+"\n" {
		t.Fatal(out, err)
	}
	if out, err := shOut(t, onDir(Remove, root), entry); err != nil || isThere(moved) {
		t.Fatal(out, err)
	}
	for _, again := range []string{Move, Remove} { // done before is done
		args := []string{key, entry}
		if again == Remove {
			args = args[1:]
		}
		if out, err := shOut(t, onDir(again, root), args...); err != nil || out != "" {
			t.Fatal(out, err)
		}
	}
}

func TestTheMoveNeverGoesIntoAnEntryThatIsThereNorThroughASymlink(t *testing.T) {
	root, outside := t.TempDir(), t.TempDir()
	mk := func(path ...string) {
		if err := os.MkdirAll(filepath.Join(path...), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	mk(root, key, "in")
	mk(root, ".purged", entry)
	if out, err := shOut(t, onDir(Move, root), key, entry); err == nil || !strings.Contains(out, "is there already") {
		t.Fatal(out, err)
	}
	if !isThere(root, key, "in") || isThere(root, ".purged", entry, key) {
		t.Fatal("moved into the entry")
	}

	// a symlink under the key's name is moved itself, and its deletion leaves what it names
	mk(outside, "kept")
	link := "rel-qrels-rr-2"
	if err := os.Symlink(outside, filepath.Join(root, link)); err != nil {
		t.Fatal(err)
	}
	for _, step := range [][]string{{Move, link, link + ".0a1b2c"}, {Remove, link + ".0a1b2c"}} {
		if out, err := shOut(t, onDir(step[0], root), step[1:]...); err != nil {
			t.Fatal(out, err)
		}
	}
	if isThere(root, link) || isThere(root, ".purged", link+".0a1b2c") || !isThere(outside, "kept") {
		t.Fatal("the link goes, not what it names")
	}

	// .purged itself a symlink: nothing goes through it
	if err := os.RemoveAll(filepath.Join(root, ".purged")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(root, ".purged")); err != nil {
		t.Fatal(err)
	}
	for _, step := range [][]string{{Move, key, entry}, {Remove, "kept"}, {List}} {
		if out, err := shOut(t, onDir(step[0], root), step[1:]...); err == nil || !strings.Contains(out, "is a symlink") {
			t.Fatal(out, err)
		}
	}
	if !isThere(outside, "kept") || !isThere(root, key, "in") {
		t.Fatal("nothing is touched")
	}
}
