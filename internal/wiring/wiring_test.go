package wiring

import (
	"context"
	"log/slog"
	"slices"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/qits-system-golib/protocol"

	"qits.wohlben.eu/qits-system-runner-godaemon/internal/buildplane"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/housekeeping"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/leases"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/leases/fakedocker"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/runner"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/selfupdate"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/settings"
)

// the real leases area offers what housekeeping protects
var _ interface{ ProtectedImages() ([]string, bool) } = (*leases.Domain)(nil)

type protectingLeases struct {
	*leases.Stub
}

func (protectingLeases) ProtectedImages() ([]string, bool) {
	return []string{"mirror:1", "probe:1"}, true
}

// Housekeeping's ordered image cleanup keeps every image the leases area knows
// the node needs: the node mirror's and the sign-in probe's among them. Java: SystemRunnerDomain.protectedImages.
func TestHousekeepingProtectsTheLeasesAreasKeptImages(t *testing.T) {
	opts := housekeepingOptions(protectingLeases{})
	if opts.ProtectedImages == nil {
		t.Fatal("ProtectedImages is not wired")
	}
	if got, known := opts.ProtectedImages(); !known || !slices.Equal(got, []string{"mirror:1", "probe:1"}) {
		t.Fatalf("protected %v", got)
	}
}

// qits-5199, qits-5338: the mirror and the leases as wired: a new mirror waits
// for the step that runs in a release container.
func TestTheMirrorsReplacementWaitsForTheReleaseSteps(t *testing.T) {
	const lease = "8273c743-e0bb-4d93-90d4-391aa10d9151"
	fake := fakedocker.New()
	fake.Func(func(args []string) (fakedocker.Answer, bool) {
		out := ""
		switch last := args[len(args)-1]; {
		case args[0] == "ps":
			out = "c1|running|" + lease + "\n"
		case args[0] == "inspect" && strings.Contains(last, "mirror"):
			out = "0123456789abcdef|running|healthy\n"
		case args[0] == "inspect":
			out = "c1|running|0|" + lease + "|RELEASE|h|m|false|null|0|net |1073741824\n"
		case args[0] == "top":
			out = "PID PPID STAT COMMAND\n7 1 Sl /usr/local/bin/qits-release-service step-daemon\n9 7 Ss bash -c make\n"
		case fakedocker.Key(args) == "network-inspect":
			out = "127.0.0.1\n"
		default:
			return fakedocker.Answer{}, false
		}
		return fakedocker.Answer{Out: out}, true
	})
	env := runner.Env{Settings: settings.Settings{RunnerID: "r1", StateDir: t.TempDir(), Slots: 1},
		Docker: fake.Docker(time.Second), Log: slog.New(slog.DiscardHandler)}
	nm := newNodeMirror(env, buildplane.NewStub(env), nil)
	defer nm.Stop()
	l := newLeases(env, nm)
	defer l.Close()
	useReaders(nm, l)

	word := func(s string) *string { return &s }
	nm.Converge(t.Context(), protocol.Ack{NodeMirror: &protocol.NodeMirror{Git: true, Image: word("r.example/mirror:2"),
		ClientID: word("c"), ClientSecret: word("s"), TokenURL: word("https://idp.example"), GithostURL: word("https://githost.example/git"),
		EventsURL: word("https://events.example"), ProjectsURL: word("https://projects.example")}})
	if len(fake.CallsOf("top")) == 0 {
		t.Fatalf("nobody asked what runs: %v", fake.Calls())
	}
	if n := len(fake.CallsOf("stop")); n != 0 {
		t.Fatalf("the mirror was stopped under a release step: %v", fake.Calls())
	}
}

// qits-5496: the builder's pass is housekeeping's only one; over the real leases area it has a builder to clean.
func TestHousekeepingIsWiredToTheLeasesArea(t *testing.T) {
	opts := housekeepingOptions(&leases.Domain{})
	if opts.CleanBuilder == nil || opts.ProtectedImages == nil || opts.WorkVolumes == nil {
		t.Fatalf("a seam of the leases area is not wired: %+v", opts)
	}
}

// began writes down what the first Ack starts.
type began struct {
	selfupdate.SelfUpdate
	housekeeping.Housekeeping
	calls []string
}

func (b *began) RemovePredecessors(context.Context) { b.calls = append(b.calls, "predecessors") }
func (b *began) Start(context.Context)              { b.calls = append(b.calls, "housekeeping") }

// qits-5496: without the start the builder is never cleaned by itself.
func TestTheFirstAckStartsTheHousekeepingAfterThePredecessorsAreGone(t *testing.T) {
	b := &began{}
	lifecycle{su: b, hk: b}.FirstAck(t.Context())
	if !slices.Equal(b.calls, []string{"predecessors", "housekeeping"}) {
		t.Fatalf("the first Ack started %v", b.calls)
	}
}
