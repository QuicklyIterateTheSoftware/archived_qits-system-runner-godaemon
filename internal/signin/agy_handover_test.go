package signin

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/qits-system-golib/protocol"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/settings"
)

func agyReadOutput(fileName, text string) string {
	return fileName + "\n" + sha256Of(text) + "\n" + text
}

func TestAgyHandOverAdoptsAndWritesPlaceholder(t *testing.T) {
	n := newNode(settings.ExternalVolumes{})
	door := &fakeDoor{putStatus: 204, getStatus: 200, getBody: `{"held":true,"usable":true}`}
	h := NewAgyHandOver(n.docker, n.helpers, n.volumes, n.names, door, func(context.Context) string { return "" },
		func() time.Time { return handOverNow }, n.log)

	raw := `{"auth_method":"consumer","id_token_email":"me@example.test","token":{"access_token":"real-agy-acc","refresh_token":"real-agy-ref","token_type":"Bearer","expires_in":3599,"expiry":"2026-12-25T15:00:00Z"}}`
	n.answerFor("run", ModeRead, 0, agyReadOutput(AgyTokenUnified, raw), "")
	n.answerFor("run", ModeWrite, 0, "", "")

	if got := h.HandOver(context.Background(), testImage); got != KindPlaceholder {
		t.Fatalf("HandOver = %s, want PLACEHOLDER", got)
	}
	if len(door.puts) != 1 || door.puts[0].mode != ModeAdopt {
		t.Fatalf("expected 1 adopt PUT, got %+v", door.puts)
	}
	if !strings.Contains(door.puts[0].body, `"accessToken":"real-agy-acc"`) ||
		!strings.Contains(door.puts[0].body, `"refreshToken":"real-agy-ref"`) ||
		!strings.Contains(door.puts[0].body, `"idTokenEmail":"me@example.test"`) {
		t.Fatalf("unexpected PUT body: %s", door.puts[0].body)
	}
	// Verify placeholder written to container env contains no real tokens.
	joined := strings.Join(n.fake.Joined(), "\n")
	if !strings.Contains(joined, Placeholder) || strings.Contains(joined, "real-agy-acc") || strings.Contains(joined, "real-agy-ref") {
		t.Fatalf("unexpected docker write args: %s", joined)
	}
}

func TestAgyHandOverEgressPresence(t *testing.T) {
	n := newNode(settings.ExternalVolumes{})
	door := &fakeDoor{getStatus: 200, getBody: `{"held":true,"usable":true,"lastRefreshError":null}`}
	h := NewAgyHandOver(n.docker, n.helpers, n.volumes, n.names, door, nil, nil, n.log)
	if got := h.EgressPresence(context.Background()); got != protocol.LoginPresent {
		t.Fatalf("want PRESENT, got %s", got)
	}
	door.getBody = `{"held":true,"usable":false,"lastRefreshError":"the token endpoint answered 400"}`
	if got := h.EgressPresence(context.Background()); got != protocol.LoginAbsent {
		t.Fatalf("want ABSENT on refresh error, got %s", got)
	}
	door.getBody = `{"held":false,"usable":false}`
	if got := h.EgressPresence(context.Background()); got != protocol.LoginAbsent {
		t.Fatalf("want ABSENT when not held, got %s", got)
	}
}

func TestAgyHandOverReplace(t *testing.T) {
	n := newNode(settings.ExternalVolumes{})
	door := &fakeDoor{putStatus: 204}
	h := NewAgyHandOver(n.docker, n.helpers, n.volumes, n.names, door, nil, nil, n.log)
	raw := `{"auth_method":"consumer","token":{"access_token":"new-acc","refresh_token":"new-ref","expiry":"2026-12-25T15:00:00Z"}}`
	n.answerFor("run", ModeRead, 0, agyReadOutput(AgyTokenUnified, raw), "")
	n.answerFor("run", ModeWrite, 0, "", "")

	if errMsg := h.Replace(context.Background(), testImage, n.names.AgySignInHome(), func() bool { return false }); errMsg != "" {
		t.Fatalf("unexpected Replace error: %s", errMsg)
	}
	if len(door.puts) != 1 || door.puts[0].mode != ModeReplace {
		t.Fatalf("expected 1 replace PUT, got %+v", door.puts)
	}
}

// One sign-in is for every target: a volume without a login gets the placeholder.
func TestAgyHandOverOnATargetWithoutALogin(t *testing.T) {
	const good = `{"held":true,"usable":true,"lastRefreshError":null}`
	for name, c := range map[string]struct {
		body   string
		write  int
		want   Kind
		writes bool
	}{
		"held":          {good, 0, KindPlaceholder, true},
		"not written":   {good, 1, KindMissing, true},
		"not held":      {`{"held":false}`, 0, KindMissing, false},
		"not refreshed": {`{"held":true,"usable":false,"lastRefreshError":"it answered 401"}`, 0, KindMissing, false},
	} {
		t.Run(name, func(t *testing.T) {
			n := newNode(settings.ExternalVolumes{})
			door := &fakeDoor{getStatus: 200, getBody: c.body}
			h := NewAgyHandOver(n.docker, n.helpers, n.volumes, n.names, door, nil, nil, n.log)
			n.answerFor("run", ModeRead, MissingExit, "", "")
			n.answerFor("run", ModeWrite, c.write, "", "")
			if got := h.HandOver(context.Background(), testImage); got != c.want {
				t.Errorf("HandOver = %s, want %s", got, c.want)
			}
			if wrote := strings.Contains(strings.Join(n.fake.Joined(), "\n"), Placeholder); wrote != c.writes || len(door.puts) != 0 {
				t.Errorf("wrote %v, puts %d", wrote, len(door.puts))
			}
		})
	}
}

// A placeholder that agy does not read is rewritten, on whatever node it lies, and until then the login does not read
// PRESENT (qits-5626). The forms are those with which agy 1.6.4 started signed out, or in.
func TestAPlaceholderThatAgyDoesNotReadIsMended(t *testing.T) {
	const token = `{"access_token":"` + Placeholder + `","refresh_token":"` + Placeholder + `","token_type":"Bearer","expiry":"2100-01-01T00:00:00Z"}`
	const held = `{"held":true,"usable":true,"authMethod":"gcp","idTokenEmail":"me@example.test","lastRefreshError":null}`
	for name, c := range map[string]struct {
		file, door string
		write      int
		writes     bool
		want       protocol.LoginPresence
	}{
		"good":                  {`{"auth_method":"consumer","id_token_email":"me@example.test","token":` + token + `}`, held, 0, false, protocol.LoginPresent},
		"flat":                  {token, held, 0, true, protocol.LoginPresent},
		"no auth_method":        {`{"token":` + token + `}`, held, 0, true, protocol.LoginPresent},
		"another auth_method":   {`{"auth_method":"unified","token":` + token + `}`, held, 0, true, protocol.LoginPresent},
		"not to be written":     {`{"auth_method":"unified","token":` + token + `}`, held, 1, true, protocol.LoginAbsent},
		"egress holds none":     {`{"auth_method":"unified","token":` + token + `}`, `{"held":false}`, 0, true, protocol.LoginAbsent},
		"no email":              {`{"auth_method":"consumer","token":` + token + `}`, held, 0, true, protocol.LoginPresent},
		"no email, not written": {`{"auth_method":"consumer","token":` + token + `}`, held, 1, true, protocol.LoginPresent},
		"no email known":        {`{"auth_method":"consumer","token":` + token + `}`, `{"held":true}`, 0, false, protocol.LoginPresent},
		"holds no token":        {`{"auth_method":"consumer","token":{}}`, held, 0, false, protocol.LoginAbsent},
		"cannot be read":        {`{"auth_method":`, held, 0, false, protocol.LoginUnknown},
	} {
		t.Run(name, func(t *testing.T) {
			n := newNode(settings.ExternalVolumes{})
			door := &fakeDoor{getStatus: 200, getBody: c.door}
			p := n.probe(nil, handOverNow)
			p.SetAgyHandOver(NewAgyHandOver(n.docker, n.helpers, n.volumes, n.names, door, nil, nil, n.log))
			n.answerFor("run", ModeRead, 0, agyReadOutput(AgyTokenLegacy, c.file), "")
			n.answerFor("run", ModeWrite, c.write, "", "")
			if got := p.agyState(context.Background(), testImage, true); got != c.want {
				t.Errorf("agy reads %s, want %s", got, c.want)
			}
			ran := strings.Join(n.fake.Joined(), "\n")
			wrote := strings.Contains(ran, AgyContentEnv+"={")
			if wrote != c.writes || len(door.puts) != 0 {
				t.Fatalf("wrote %v, puts %d", wrote, len(door.puts))
			}
			if wrote && (!strings.Contains(ran, `"auth_method":"consumer"`) || !strings.Contains(ran, AgyExpectEnv+"="+sha256Of(c.file))) {
				t.Fatalf("wrote another form, or over a changed file: %s", ran)
			}
			if wrote && c.door == held && !strings.Contains(ran, `"id_token_email":"me@example.test"`) {
				t.Fatalf("wrote no account: %s", ran)
			}
		})
	}
}

// The sign-in asks without mending: a placeholder that agy does not read is no login, so it goes on.
func TestASignInDoesNotStopAtAPlaceholderThatAgyDoesNotRead(t *testing.T) {
	n := newNode(settings.ExternalVolumes{})
	p := n.probe(nil, handOverNow)
	p.SetAgyHandOver(NewAgyHandOver(n.docker, n.helpers, n.volumes, n.names, &fakeDoor{getStatus: 200, getBody: `{"held":true}`}, nil, nil, n.log))
	n.answerFor("run", ModeRead, 0, agyReadOutput(AgyTokenLegacy, `{"token":{"access_token":"`+Placeholder+`"}}`), "")
	if got := p.AgyState(context.Background(), testImage); got != protocol.LoginAbsent {
		t.Fatalf("agy reads %s", got)
	}
}

// agy 1.6.4 starts signed out with a good placeholder while its marker of a unified session is there (qits-5626).
func TestAMarkerOfAUnifiedSessionBesideThePlaceholderIsRemoved(t *testing.T) {
	const held = `{"held":true,"usable":true,"idTokenEmail":"me@example.test"}`
	good := agyPlaceholderFor(AgyCredential{idTokenEmail: "me@example.test"})
	for name, c := range map[string]struct {
		unified    string // what is in AgyTokenUnified, "" is no file
		marked     bool
		want       protocol.LoginPresence
		markerGone bool
	}{
		"no marker":              {"", false, protocol.LoginPresent, true},
		"a marker":               {"", true, protocol.LoginPresent, true},
		"a login that it is for": {`{"auth_method":"x"}`, true, protocol.LoginAbsent, false},
	} {
		t.Run(name, func(t *testing.T) {
			home := t.TempDir()
			dir := filepath.Join(home, ".gemini", "antigravity-cli")
			put := func(name, text string) {
				if err := errors.Join(os.MkdirAll(dir, 0o700), os.WriteFile(filepath.Join(dir, name), []byte(text), 0o600)); err != nil {
					t.Fatal(err)
				}
			}
			run := func(mode string, env ...string) string {
				cmd := exec.Command("bash", "-c", AgyCredentialScript, AgyCredentialScriptName, mode)
				cmd.Env = append([]string{"HOME=" + home, "PATH=" + os.Getenv("PATH")}, env...)
				out, err := cmd.Output()
				if err != nil {
					t.Fatal(mode, err)
				}
				return string(out)
			}
			put(AgyTokenLegacy, good)
			if c.marked {
				put(AgyUnifiedSession, "")
			}
			if c.unified != "" {
				put(AgyTokenUnified, c.unified)
			}
			n := newNode(settings.ExternalVolumes{})
			p := n.probe(nil, handOverNow)
			p.SetAgyHandOver(NewAgyHandOver(n.docker, n.helpers, n.volumes, n.names, &fakeDoor{getStatus: 200, getBody: held}, nil, nil, n.log))
			n.answerFor("run", ModeRead, 0, run(ModeRead), "")
			n.answerFor("run", ModeWrite, 0, "", "")
			if got := p.agyState(context.Background(), testImage, true); got != c.want {
				t.Errorf("agy reads %s, want %s", got, c.want)
			}
			if strings.Contains(strings.Join(n.fake.Joined(), "\n"), AgyContentEnv+"={") {
				run(ModeWrite, AgyContentEnv+"="+good, AgyExpectEnv+"="+sha256Of(good))
			}
			if _, err := os.Stat(filepath.Join(dir, AgyUnifiedSession)); os.IsNotExist(err) != c.markerGone {
				t.Errorf("the marker: %v", err)
			}
			if c.unified != "" {
				if held, _ := os.ReadFile(filepath.Join(dir, AgyTokenUnified)); string(held) != c.unified {
					t.Error("the login beside it was touched")
				}
			}
		})
	}
}

// Somebody may sign in to agy between the read and the write: that login stays (qits-5626).
func TestALoginMadeSinceTheReadIsNotTakenAway(t *testing.T) {
	const held = `{"held":true,"usable":true,"idTokenEmail":"me@example.test"}`
	const real = `{"auth_method":"consumer","token":{"access_token":"made-up","refresh_token":"made-up"}}`
	standIn := agyPlaceholderFor(AgyCredential{idTokenEmail: "me@example.test"})
	for name, c := range map[string]struct {
		legacy        string // "" is no file
		marked, there bool   // the marker, and a unified login, when it is read
		wrote         bool
	}{
		"no file yet":                         {"", false, false, true},
		"a marker beside the stand-in":        {standIn, true, false, true},
		"a real login":                        {real, false, false, true},
		"a real login beside the unified one": {real, true, true, false},
	} {
		t.Run(name, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), ".gemini", "antigravity-cli")
			put := func(name, text string) {
				if err := errors.Join(os.MkdirAll(dir, 0o700), os.WriteFile(filepath.Join(dir, name), []byte(text), 0o600)); err != nil {
					t.Fatal(err)
				}
			}
			run := func(mode string, env ...string) (string, int) {
				cmd := exec.Command("bash", "-c", AgyCredentialScript, AgyCredentialScriptName, mode)
				cmd.Env = append([]string{"HOME=" + filepath.Dir(filepath.Dir(dir)), "PATH=" + os.Getenv("PATH")}, env...)
				out, _ := cmd.Output()
				return string(out), cmd.ProcessState.ExitCode()
			}
			if c.legacy != "" {
				put(AgyTokenLegacy, c.legacy)
			}
			if c.marked {
				put(AgyUnifiedSession, "")
			}
			if c.there {
				put(AgyTokenUnified, "new")
			}
			n := newNode(settings.ExternalVolumes{})
			door := &fakeDoor{putStatus: 204, getStatus: 200, getBody: held}
			h := NewAgyHandOver(n.docker, n.helpers, n.volumes, n.names, door, nil, nil, n.log)
			out, code := run(ModeRead)
			n.answerFor("run", ModeRead, code, out, "")
			n.answerFor("run", ModeWrite, 0, "", "")
			got := h.HandOver(context.Background(), testImage)
			ran := strings.Join(n.fake.Joined(), "\n")
			if wrote := strings.Contains(ran, AgyContentEnv+"={"); wrote != c.wrote {
				t.Fatalf("wrote %v, %s", wrote, got)
			}
			if !c.wrote {
				if got != KindUnfit || len(door.puts) != 0 {
					t.Fatalf("%s, puts %d", got, len(door.puts))
				}
				return
			}
			if !strings.Contains(ran, AgyAloneEnv+"=1") {
				t.Fatal("it writes whatever is there by now")
			}
			put(AgyTokenUnified, "new")
			env := []string{AgyContentEnv + "=" + standIn, AgyAloneEnv + "=1"}
			if c.legacy != "" {
				env = append(env, AgyExpectEnv+"="+sha256Of(c.legacy))
			}
			if _, code := run(ModeWrite, env...); code != ChangedExit {
				t.Fatalf("exit %d", code)
			}
			if there, _ := os.ReadFile(filepath.Join(dir, AgyTokenUnified)); string(there) != "new" {
				t.Fatal("the new login is gone")
			}
			if there, _ := os.ReadFile(filepath.Join(dir, AgyTokenLegacy)); string(there) != c.legacy {
				t.Fatal("the file changed")
			}
			if left, _ := filepath.Glob(filepath.Join(dir, "*.qits-egress.*")); len(left) != 0 {
				t.Fatal(left)
			}
		})
	}
}
