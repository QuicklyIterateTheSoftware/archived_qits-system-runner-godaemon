package dispatch

import (
	"context"
	"testing"

	"qits.wohlben.eu/qits-system-golib/protocol"

	"qits.wohlben.eu/qits-system-runner-godaemon/internal/session"
)

// buildLeases begins an image build only when it is let go, or its ctx ends.
type buildLeases struct {
	slowLeases
	begins, goOn chan struct{}
}

func (l *buildLeases) SharesBuilder() bool { return true }

func (l *buildLeases) ImageBuild(ctx context.Context, r protocol.SharedImageBuild) protocol.ImageBuildResult {
	if r.Op == protocol.ImageBuildBegin {
		l.begins <- struct{}{}
		select {
		case <-l.goOn:
		case <-ctx.Done():
		}
	}
	return protocol.ImageBuildResult{RequestID: r.RequestID, Status: protocol.StatusOK}
}

func imageBuildFrame(op protocol.ImageBuildOp) protocol.SharedImageBuild {
	return protocol.SharedImageBuild{RequestID: string(op), Op: op, LeaseID: "a", BuildID: "step-1-1"}
}

func newBuildDispatcher(t *testing.T) (*Dispatcher, *fakeSession, *buildLeases, context.Context) {
	l := &buildLeases{begins: make(chan struct{}, 1), goOn: make(chan struct{})}
	d, s := newDispatcher(t, l)
	return d, s, l, context.Background()
}

// qits-5338: a begin may start the builder, which takes a while.
func TestASlowBeginHoldsUpItsOwnEndAndAHandOverAndNoOtherLease(t *testing.T) {
	d, s, l, ctx := newBuildDispatcher(t)
	d.OnFrame(ctx, imageBuildFrame(protocol.ImageBuildBegin), s)
	d.OnFrame(ctx, imageBuildFrame(protocol.ImageBuildEnd), s)
	<-l.begins
	if d.Quiescent() {
		t.Fatal("a hand-over would not wait for the begin")
	}
	other := imageBuildFrame(protocol.ImageBuildEnd)
	other.RequestID, other.LeaseID = "other", "b"
	d.OnFrame(ctx, other, s)
	if r := (<-s.frame).(protocol.ImageBuildResult); r.RequestID != "other" {
		t.Fatal("another lease's end waited for the begin, or the end overtook its own begin")
	}
	close(l.goOn)
	for _, want := range []string{"BEGIN", "END"} {
		if r := (<-s.frame).(protocol.ImageBuildResult); r.RequestID != want || r.Status != protocol.StatusOK {
			t.Fatal(want, r)
		}
	}
	waitFor(t, "quiescent after both", d.Quiescent)
}

func TestABeginCutByTheRunnersEndIsNoAnswerAboutTheBuilder(t *testing.T) {
	d, s, l, ctx := newBuildDispatcher(t)
	d.OnFrame(ctx, imageBuildFrame(protocol.ImageBuildBegin), s)
	<-l.begins
	d.Close(ctx)
	if r := (<-s.frame).(protocol.ImageBuildResult); r.Status != protocol.StatusFailed {
		t.Fatalf("%+v", r)
	}
	d.OnFrame(ctx, imageBuildFrame(protocol.ImageBuildEnd), s)
	if r := (<-s.frame).(protocol.ImageBuildResult); r.Status != protocol.StatusFailed {
		t.Fatalf("an end nobody wrote down: %+v", r)
	}
}

func TestTheHelloSaysThatTheRunnerSharesItsBuilder(t *testing.T) {
	d, _, _, ctx := newBuildDispatcher(t)
	if !d.Capabilities(ctx, session.HostFacts{}).SharedBuilder {
		t.Fatal("not said")
	}
}
