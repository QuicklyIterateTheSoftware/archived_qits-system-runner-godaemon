package wiring

import (
	"log/slog"
	"slices"
	"testing"
	"time"

	"qits.wohlben.eu/qits-system-golib/protocol"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/buildplane"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/leases/fakedocker"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/runner"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/selfupdate"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/settings"
)

// qits-5447: the areas as wired in production: a build that asks for the shared
// builder has it started and its container joined to it.
func TestTheRunnerGivesABuildTheSharedBuilder(t *testing.T) {
	const lease = "8273c743-e0bb-4d93-90d4-391aa10d9151"
	fake := fakedocker.New()
	fake.Func(func(args []string) (fakedocker.Answer, bool) {
		if args[0] == "inspect" {
			return fakedocker.Answer{Out: "c1|running|0|" + lease + "|RELEASE|h|m|false|null|0|net |1073741824\n"}, true
		}
		return fakedocker.Answer{}, false
	})
	env := runner.Env{Settings: settings.Settings{RunnerID: "r1", StateDir: t.TempDir(), Slots: 1},
		Docker: fake.Docker(time.Second), Log: slog.New(slog.DiscardHandler)}
	bp, err := buildplane.New(env, nil)
	if err != nil {
		t.Fatal(err)
	}
	ed := newEdge(env)
	registry := selfupdate.NewRegistryLogin(env.Docker, selfupdate.StateClient(t.TempDir()), env.Logger("registry"))
	nm := newNodeMirror(env, bp, registry)
	f := newFacts(env, newOtlp(env), bp)
	si := newSignIns(env, registry)
	l := newLeases(env, ed, f, registry, si, bp, nm)
	defer l.Close()
	defer nm.Stop()
	w, id := "rel-me", "e1"
	e := protocol.LeaseEntry{LeaseID: lease, SlotType: protocol.SlotRelease, Desired: protocol.DesiredRunning, WorkVolume: &w,
		Spec: &protocol.LeaseSpec{Image: "x", Env: map[string]string{"QITS_RELEASE_IMAGE_BUILDER": "rootless-buildkit"}}}
	if err := l.Estate(t.Context(), protocol.Estate{Leases: []protocol.LeaseEntry{e}}); err != nil {
		t.Fatal(err)
	}
	if !l.SharesBuilder() {
		t.Fatal("the hello would not say that the runner has a shared builder")
	}
	r := l.Exec(t.Context(), protocol.Exec{RequestID: "q", Op: protocol.ExecStart, LeaseID: lease, ExecID: &id, Argv: []string{"true"},
		Env: map[string]string{"QITS_IMAGE_BUILD_SHARED": "svc||Dockerfile|"}})
	// The fake docker starts no command, but the builder is up and joined by then.
	if n := len(fake.CallsOf("run")); n != 1 {
		t.Fatalf("%d builders were started, want 1: %+v", n, r)
	}
	if !slices.ContainsFunc(fake.Calls(), func(args []string) bool {
		return len(args) == 4 && args[0] == "network" && args[1] == "connect" && args[2] == "qits-system-runner-build-r1"
	}) {
		t.Fatalf("the build's container did not join the builder: %v", fake.Calls())
	}
}
