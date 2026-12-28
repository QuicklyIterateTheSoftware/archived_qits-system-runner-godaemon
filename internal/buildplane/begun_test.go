package buildplane_test

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/qits-system-runner-godaemon/internal/buildplane"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/leases/fakedocker"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/settings"
)

// qits-5338: builds whose begin and end the runner is told, maybe twice.

const (
	begun   = "l1/build/step-1-1"
	address = "tcp://" + kBuilder + ":1234"
)

func all(string) bool { return true }

func (f *keeperFixture) begin(t *testing.T, want string) {
	t.Helper()
	if got, why := f.Begin(context.Background(), begun, "rel-1", "svc", lease1); got != want || (got == "") == (why == "") {
		t.Fatalf("answered %q (%s), want %q", got, why, want)
	}
}

func (f *keeperFixture) reload(t *testing.T) {
	t.Helper()
	p, err := buildplane.NewPlane("r1", f.fake.Docker(time.Minute), nil, settings.Buildkit{Image: settings.DefaultBuildkitImage}, 1, nil)
	if err != nil {
		t.Fatal(err)
	}
	f.restart(p, t)
}

func (f *keeperFixture) records(t *testing.T) int {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(f.dir, buildplane.KeeperFile))
	if err != nil {
		t.Fatal(err)
	}
	return strings.Count(string(b), `"exec":"`+begun+`"`)
}

func (f *keeperFixture) calls(prefix string) (n int) {
	for _, call := range f.fake.Joined() {
		if strings.HasPrefix(call, prefix) {
			n++
		}
	}
	return n
}

func TestABeginAskedAgainAnswersTheAddressAgainUntilTheBuildEnded(t *testing.T) {
	f := newKeeper(t)
	f.begin(t, address)
	f.begin(t, address)
	f.reload(t)
	f.begin(t, address)
	if n := f.records(t); n != 1 {
		t.Fatalf("%d records", n)
	}
	if n := f.calls("network connect --gw-priority -1 " + shared + " " + lease1); n != 3 {
		t.Fatalf("connected %d times", n)
	}
	f.Finish(context.Background(), begun)
	f.begin(t, "")
	f.End(context.Background(), begun)
	f.begin(t, "")
}

func TestABeginThatFailsForgetsOnlyABuildThatNeverJoined(t *testing.T) {
	f := newKeeper(t)
	fail := func(code int) { f.fake.AnswerFor("network-connect", lease1, code, "", "no such network") }
	fail(1)
	f.begin(t, "")
	if f.records(t) != 0 {
		t.Fatal("a build that never joined stays on record")
	}
	fail(0)
	f.begin(t, address)
	fail(1)
	f.begin(t, "")
	f.reload(t)
	f.begin(t, "")
	if !f.Runs(begun) {
		t.Fatal("a build that may run is forgotten")
	}
}

// Two begins of one build at once: one record, which stays when either joined.
func TestTwoBeginsAtOnceMakeOneRecordThatStaysWhenOneJoined(t *testing.T) {
	for name, fails := range map[string][]bool{
		"both join": {false, false}, "the first fails": {true, false}, "the last fails": {false, true}, "both fail": {true, true},
	} {
		t.Run(name, func(t *testing.T) {
			f := newKeeper(t)
			// Each waits in its look at the builder until both are on record;
			// the plane lets one look at a time, so the second is let on by its record alone.
			looks, goOn := make(chan struct{}, 2), make(chan struct{})
			connects := make(chan bool, 2)
			for _, fail := range fails {
				connects <- fail
			}
			f.fake.Func(func(argv []string) (fakedocker.Answer, bool) {
				switch {
				case slices.Contains(argv, "connect") && slices.Contains(argv, lease1):
					if <-connects {
						return fakedocker.Answer{Code: 1, Err: "no such network"}, true
					}
				case argv[0] == "volume":
					looks <- struct{}{}
					<-goOn
				}
				return fakedocker.Answer{}, false
			})
			done := make(chan string, 2)
			ask := func() { a, _ := f.Begin(context.Background(), begun, "rel-1", "svc", lease1); done <- a }
			go ask()
			<-looks
			go ask()
			for until := time.Now().Add(5 * time.Second); f.Beginning(begun) < 2; time.Sleep(time.Millisecond) {
				if time.Now().After(until) {
					t.Fatal("the second is not on its way")
				}
			}
			close(goOn)
			joined := 0
			for range 2 {
				if <-done != "" {
					joined++
				}
			}
			want := min(1, joined)
			if n := f.records(t); n != want || f.Runs(begun) != (want == 1) {
				t.Fatalf("%d records after %d joined", n, joined)
			}
		})
	}
}

func TestAnEndIsKnownAfterARestartAndItsLayersStay(t *testing.T) {
	f := newKeeper(t)
	f.Pin([]string{"golang:1.27"})
	f.open["rel-1"] = true
	f.store.add("reused01", "x", f.now.Add(-time.Hour))
	f.begin(t, address)
	f.store.records[0].LastUsedAt = &f.now
	f.store.users = []string{lease1}
	if !f.Finish(context.Background(), begun) || f.Runs(begun) || f.calls("network disconnect "+shared+" ") != 1 {
		t.Fatal("not over, or not off the build network")
	}
	f.reload(t) // before End
	f.now = f.now.Add(time.Second)
	f.store.add("others01", "of another build", f.now)
	if f.Runs(begun) {
		t.Fatal("it runs again after the restart")
	}
	f.Clean(context.Background(), false)
	if f.Finish(context.Background(), begun) {
		t.Fatal("the clean-up did not make up for End")
	}
	if f.Finish(context.Background(), "l1/build/unknown") {
		t.Fatal("an unknown build has an end to work off")
	}
	f.now = f.now.Add(time.Second)
	f.store.add("later001", "x", f.now)
	f.Clean(context.Background(), false)
	if ids := f.store.ids(); !slices.Contains(ids, "reused01") || slices.Contains(ids, "later001") {
		t.Fatal(ids)
	}
}

// A clean-up that listed the store before the build was over does not take the
// list for all that the build used.
func TestAnEndDuringACleanUpWaitsForAListOfItsOwn(t *testing.T) {
	f := newKeeper(t)
	f.Pin([]string{"golang:1.27"})
	f.open["rel-1"] = true
	f.store.add("reused01", "x", f.now.Add(-time.Hour))
	f.begin(t, address)
	f.store.users = []string{lease1}
	listing := true
	f.fake.Func(func(argv []string) (fakedocker.Answer, bool) {
		if listing && slices.Contains(argv, "du") {
			listing = false
			f.now = f.now.Add(time.Second)
			f.Finish(context.Background(), begun)
			return fakedocker.Answer{Out: "[]"}, true
		}
		return fakedocker.Answer{}, false
	})
	f.Clean(context.Background(), false)
	if !f.Finish(context.Background(), begun) {
		t.Fatal("ended on a list from before its end")
	}
}

func TestTheEndOfOneBuildLeavesTheContainerToTheOther(t *testing.T) {
	f := newKeeper(t)
	f.begin(t, address)
	if a, why := f.Begin(context.Background(), "l1/e1", "rel-1", "svc", lease1); a == "" {
		t.Fatal(why)
	}
	f.Finish(context.Background(), begun)
	if f.calls("network disconnect "+shared+" ") != 0 {
		t.Fatal("the other build lost the builder")
	}
	f.End(context.Background(), "l1/e1")
	if f.calls("network disconnect "+shared+" ") != 1 {
		t.Fatal("the container stays on the build network")
	}
}

// A begin that comes while the container is being taken off joins it after that.
func TestABeginDuringAnEndJoinsAfterIt(t *testing.T) {
	f := newKeeper(t)
	f.begin(t, address)
	leaving, goOn := make(chan struct{}), make(chan struct{})
	f.fake.Func(func(argv []string) (fakedocker.Answer, bool) {
		if slices.Contains(argv, "disconnect") && slices.Contains(argv, shared) {
			close(leaving)
			<-goOn
		}
		return fakedocker.Answer{}, false
	})
	ended, joined := make(chan struct{}), make(chan struct{})
	go func() { f.Finish(context.Background(), begun); close(ended) }()
	<-leaving
	go func() {
		_, _ = f.Begin(context.Background(), "l1/build/step-2-1", "rel-1", "svc", lease1)
		close(joined)
	}()
	select {
	case <-joined:
		t.Fatal("joined before the container was off")
	case <-time.After(100 * time.Millisecond):
	}
	close(goOn)
	<-ended
	<-joined
}

func TestOnlyABuildWhoseContainerIsThereIsBuilding(t *testing.T) {
	f := newKeeper(t)
	building := func() []string { return f.Building(context.Background(), all) }
	f.begin(t, address)
	f.store.users = []string{lease1}
	if got := building(); !slices.Equal(got, []string{begun}) {
		t.Fatal(got)
	}
	if got := f.Building(context.Background(), func(string) bool { return false }); got != nil {
		t.Fatal("not asked for", got)
	}
	f.store.users = nil
	if got := building(); got != nil {
		t.Fatal("its container went", got)
	}
	f.fake.Func(func(argv []string) (fakedocker.Answer, bool) {
		return fakedocker.Answer{Code: 1, Err: "Cannot connect"}, argv[0] == "ps"
	})
	if got := building(); len(got) != 1 {
		t.Fatal("docker does not say", got)
	}
	f.Finish(context.Background(), begun)
	if got := building(); got != nil {
		t.Fatal("it is over", got)
	}
}
