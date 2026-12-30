package edge

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"log/slog"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"

	"qits.wohlben.eu/qits-integrations-golib/docker"

	"qits.wohlben.eu/qits-system-runner-godaemon/internal/identity"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/runner"
)

const (
	// RolledBack is the helper's exit when the new file or binary did not stay up and the old one is back.
	RolledBack = 20
	// NotPutBack is the helper's exit when the old one could not be put back, or not whole.
	NotPutBack = 22
)

// Bearer is the runner's own access token.
type Bearer func(ctx context.Context) (string, error)

// Pause waits d unless ctx ends first; the seam a test skips.
type Pause func(ctx context.Context, d time.Duration) error

func sleep(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

var (
	sha256Hex = regexp.MustCompile(`^[0-9a-f]{64}$`)
	dnsLabel  = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]*[a-z0-9])?$`)
	appName   = regexp.MustCompile(`^[a-z][a-z0-9-]*$`)
	digits    = regexp.MustCompile(`^[0-9]+$`)
)

// briefDigest is "sha256:" and the first 12 hex digits.
func briefDigest(digest string) string {
	if len(digest) > 12 {
		digest = digest[:12]
	}
	return "sha256:" + digest
}

// Sha256 is the hex SHA-256 of b.
func Sha256(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// ApplicationURL is application's base on the edge, derived from the runner's
// server URL: https://system.qits.example.eu -> https://<application>.qits.example.eu/<application>.
// "" unless the URL is https and its host is system. followed by a parent of
// at least three DNS labels.
func ApplicationURL(hostURL, application string) string {
	if hostURL == "" || !appName.MatchString(application) {
		return ""
	}
	u, err := url.Parse(strings.TrimSpace(hostURL))
	if err != nil || !strings.EqualFold(u.Scheme, "https") || u.Hostname() == "" || u.Opaque != "" {
		return ""
	}
	host := strings.ToLower(u.Hostname())
	labels := strings.Split(host, ".")
	if len(labels) < 4 || labels[0] != "system" {
		return ""
	}
	for _, l := range labels {
		if !dnsLabel.MatchString(l) {
			return ""
		}
	}
	if digits.MatchString(labels[len(labels)-1]) {
		return ""
	}
	port := ""
	if p := u.Port(); p != "" {
		port = ":" + p
	}
	return "https://" + application + host[strings.Index(host, "."):] + port + "/" + application
}

// hostHelper is a kind of helper on the host: one name, one script.
type hostHelper struct {
	purpose string
	script  string
	reads   []string // the modes that change nothing on the host
}

var noImage = runner.DockerResult{ExitCode: 1, Stderr: "no image of its own"}

func (h hostHelper) argv(a docker.Argv, runnerID, image string, args ...string) ([]string, error) {
	return a.HostRun(docker.HostRunRemovedSpec(image).
		Name(identity.MustNodeName(runnerID, h.purpose)).
		Label(identity.OwnerLabel(), runnerID).
		Privileged().
		PidHost().
		Network("none").
		Volume(identity.StateVolume(runnerID) + ":/state:ro").
		Entrypoint("/bin/sh").
		Args(append([]string{"-c", h.script, "sh"}, args...)...).
		Build())
}

func (h hostHelper) leftover(stateAndArgs string) bool {
	state, args, ok := strings.Cut(strings.TrimSpace(stateAndArgs), "|")
	if !ok {
		return false
	}
	switch state {
	case "created", "exited", "dead":
		return true
	case "running":
		return slices.ContainsFunc(h.reads, func(read string) bool { return strings.HasSuffix(args, `"`+read+`"]`) })
	}
	return false
}

// run is one helper's run; when a leftover holds its name, that is
// removed and it runs again. Removed by its id, and by force only when it is
// a read. A read that docker did not answer in time has its leftover removed
// in the background, the same way (qits-4386); a run that changes the host is
// never cut off.
func (h hostHelper) run(ctx context.Context, d *runner.Docker, runnerID, image string, log *slog.Logger, args ...string) runner.DockerResult {
	argv, err := h.argv(d.Argv, runnerID, image, args...)
	if err != nil {
		return runner.DockerResult{ExitCode: 1, Stderr: err.Error()}
	}
	ran := d.Run(ctx, argv)
	if ran.TimedOut && slices.Contains(h.reads, args[0]) {
		go h.removeLeftover(context.WithoutCancel(ctx), d, runnerID, log)
	}
	if ran.OK() || ran.TimedOut || !strings.Contains(ran.Detail(), "is already in use") {
		return ran
	}
	if !h.removeLeftover(ctx, d, runnerID, log) {
		return ran
	}
	return d.Run(ctx, argv)
}

func (h hostHelper) removeLeftover(ctx context.Context, d *runner.Docker, runnerID string, log *slog.Logger) bool {
	name := identity.MustNodeName(runnerID, h.purpose)
	inspect, err := d.Argv.InspectTypeContainerFormat(name, "{{.Id}}|{{.State.Status}}|{{json .Args}}")
	if err != nil {
		return false
	}
	holds := d.Run(ctx, inspect)
	id, rest, cut := strings.Cut(strings.TrimSpace(holds.Stdout), "|")
	if !holds.OK() || !cut || !h.leftover(rest) {
		return false
	}
	if _, err := docker.RequireReference(id); err != nil {
		return false
	}
	if log != nil {
		log.Info("system-runner removes the leftover " + name + " before its next run")
	}
	rm := []string{d.Binary, "rm", id}
	if strings.HasPrefix(rest, "running|") {
		rm = []string{d.Binary, "rm", "-f", id}
	}
	d.Run(ctx, rm)
	return true
}
