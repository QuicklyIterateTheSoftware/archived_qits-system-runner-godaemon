package execs

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"testing"

	"qits.wohlben.eu/qits-system-golib/protocol"
)

// qits-5511: a reset ends what runs, but lets a command that publishes end.
func TestTheRecordsTellTheCommandsThatPublishOfBothKindsApart(t *testing.T) {
	shells(t, func(t *testing.T, h *harness) {
		h.execs.d.Steps = filepath.Join(h.dir, "steps")
		reads := func() (all, publish []string) {
			t.Helper()
			all, publish, err := h.execs.Recorded(context.Background(), "c1")
			must(t, err)
			slices.Sort(all)
			slices.Sort(publish)
			return all, publish
		}
		all, _ := reads()
		eq(t, []string(nil), all)

		status(t, protocol.StatusOK, h.start("builds", nil, "sleep", "300"))
		status(t, protocol.StatusOK, h.start("pushes", map[string]string{"QITS_IMAGE_PUSH_LAYOUT": "/work/l"}, "sleep", "300"))
		pid := func(id string) string { return strconv.Itoa(h.pidIn(h.ed(id) + "/pid")) }
		step := func(key, pid string) {
			must(t, os.MkdirAll(filepath.Join(h.execs.d.Steps, key), 0o755))
			if pid != "" {
				h.writeFile(filepath.Join(h.execs.d.Steps, key, "pid"), pid+" 1789\n")
			}
		}
		step("step-1-1", pid("builds"))
		step("step-2-1", pid("pushes"))
		step("step-3-1", "")
		step("step-4-1", "999999999")
		step("step-5-1", pid("builds"))
		h.writeFile(filepath.Join(h.execs.d.Steps, "step-5-1", "exit"), "0\n")

		all, publish := reads()
		eq(t, []string{"builds", "pushes", "step-1-1", "step-2-1", "step-3-1"}, all)
		eq(t, []string{"pushes", "step-2-1", "step-3-1"}, publish)
		h.cancel("builds")
		h.cancel("pushes")
	})
}
