package volumes

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/qits-system-runner-godaemon/internal/leases/names"
)

// The listing in a real shell, on a temporary directory as /work (qits-5464).
func TestTheFoldersOfRequestsAreListedWithTheirAge(t *testing.T) {
	root, outside := t.TempDir(), t.TempDir()
	at := time.Unix(1765309260, 0)
	for _, name := range []string{"rel-qaged-rr-4", "rel-old", "home", "ws-42", ".purged", "rel-UP", "rel-a b", "rel-*", "rel-$(id)",
		"rel-a\n100 rel-forged", "-rel-x"} {
		dir := filepath.Join(root, name)
		if err := os.MkdirAll(filepath.Join(dir, "in"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(dir, at, at); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(root, "rel-file"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(root, "rel-link")); err != nil {
		t.Fatal(err)
	}
	out, err := shOut(t, onDir(Folders, root))
	lines := strings.Split(strings.TrimSpace(out), "\n")
	slices.Sort(lines)
	if err != nil || !slices.Equal(lines, []string{"1765309260 rel-old", "1765309260 rel-qaged-rr-4"}) {
		t.Fatalf("%q %v", out, err)
	}
	if out, err := shOut(t, onDir(Folders, t.TempDir())); err != nil || out != "" {
		t.Fatalf("none: %q %v", out, err)
	}
	if _, err := shOut(t, onDir(Folders, filepath.Join(root, "missing"))); err == nil {
		t.Fatal("a directory that cannot be read is no answer")
	}
}

func TestTheRequestOfAGitVolumeIsReadFromItsName(t *testing.T) {
	n := names.New("r1")
	for name, want := range map[string]string{
		gitVol: key,
		work:   "",
		"qits-system-runner-work-rel-a-git-git-r1": "", // of a request whose own volume reads as a git volume
		"qits-system-runner-work-rel-git-r1":       "",
		"qits-system-runner-work-ws-42-git-r1":     "",
		strings.TrimSuffix(gitVol, "r1") + "r2":    "",
	} {
		if got, ok := n.WorkGitKeyOf(name); got != want || ok != (want != "") {
			t.Fatal(name, got, ok)
		}
	}
}
