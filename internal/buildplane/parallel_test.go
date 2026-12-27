package buildplane_test

import (
	"fmt"
	"runtime"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/qits-system-golib/protocol"

	"qits.wohlben.eu/qits-system-runner-godaemon/internal/buildplane"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/leases/fakedocker"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/runner"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/settings"
)

// qits-5447: a release node reports one slot; its builder still runs several
// builds at once, and more slots than CPUs still count.
func TestTheBuilderRunsAStepForEachCPUOnANodeOfOneSlot(t *testing.T) {
	a, err := buildplane.New(runner.Env{Settings: settings.Settings{RunnerID: "r1", Slots: 1, StateDir: t.TempDir()},
		Runner: settings.Runner{Buildkit: settings.Buildkit{Image: settings.DefaultBuildkitImage}},
		Docker: fakedocker.New().Docker(5 * time.Second)}, nil)
	if err != nil {
		t.Fatal(err)
	}
	cpus := runtime.NumCPU()
	for _, c := range []struct{ slots, want int }{{0, cpus}, {1, cpus}, {cpus + 5, cpus + 5}} {
		a.OnAck(t.Context(), protocol.Ack{Slots: c.slots})
		if want := fmt.Sprintf("max-parallelism = %d\n", c.want); !strings.Contains(a.Plane().Toml(), want) {
			t.Errorf("%d slots: no %q in %s", c.slots, want, a.Plane().Toml())
		}
	}
}
