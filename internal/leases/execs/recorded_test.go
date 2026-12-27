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
		reads := func() Recorded {
			t.Helper()
			r, err := h.execs.Recorded(context.Background(), "c1")
			must(t, err)
			slices.Sort(r.All)
			slices.Sort(r.Person)
			slices.Sort(r.Publish)
			return r
		}
		eq(t, []string(nil), reads().All)

		status(t, protocol.StatusOK, h.start("builds", nil, "sleep", "300"))
		status(t, protocol.StatusOK, h.start("pushes", map[string]string{"QITS_IMAGE_PUSH_LAYOUT": "/work/l"}, "sleep", "300"))
		status(t, protocol.StatusOK, h.start("images", map[string]string{"QITS_IMAGE_BUILD_LAYOUT": "l"}, "sleep", "300"))
		status(t, protocol.StatusOK, h.start("publishes", map[string]string{"QITS_PUBLISH_MANIFEST_1": "{}"}, "sleep", "300"))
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

		eq(t, Recorded{
			All:     []string{"builds", "images", "publishes", "pushes", "step-1-1", "step-2-1", "step-3-1"},
			Person:  []string{"images", "pushes", "step-2-1"},
			Publish: []string{"publishes", "step-3-1"},
		}, reads())
		for _, id := range []string{"builds", "images", "publishes", "pushes"} {
			h.cancel(id)
		}
	})
}
