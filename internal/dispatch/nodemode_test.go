package dispatch

import (
	"context"
	"testing"

	"qits.wohlben.eu/qits-system-golib/protocol"

	"qits.wohlben.eu/qits-system-runner-godaemon/internal/edge"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/leases"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/runner"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/session"
)

// machineEdge is an edge that answers the modes.
type machineEdge struct{ edge.Edge }

func (machineEdge) NodeMode(_ context.Context, r protocol.Docker) protocol.DockerResult {
	return protocol.DockerResult{RequestID: r.RequestID, Status: protocol.StatusOK, Body: "by the machine: " + string(r.Op)}
}

func TestTheModesGoToTheEdge(t *testing.T) {
	five := 5
	pause := protocol.Docker{RequestID: "7a2d1c9f-3b5e-4e7c-8d2f-1b2c3d4e5f60", Op: protocol.DockerTunnelPause, Minutes: &five}
	for _, knows := range []bool{true, false} {
		d, s := newDispatcherAreas(t, func(runner.Env) leases.Leases { return &slowLeases{} }, func(a *Areas) {
			if knows {
				a.Edge = machineEdge{a.Edge}
			}
		})
		if got := d.Capabilities(context.Background(), session.HostFacts{}).NodeModes; got != knows {
			t.Error("the hello says that the runner knows them:", got)
		}
		want := protocol.StatusRefused
		if knows {
			want = protocol.StatusOK
		}
		d.OnFrame(context.Background(), pause, s)
		if r := (<-s.frame).(protocol.DockerResult); r.Status != want || knows && r.Body != "by the machine: TUNNEL_PAUSE" {
			t.Errorf("an edge that knows them (%t) answered %+v", knows, r)
		}
	}
}
