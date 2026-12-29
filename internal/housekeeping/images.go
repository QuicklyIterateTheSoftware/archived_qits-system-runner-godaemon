package housekeeping

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"regexp"
	"strings"

	"qits.wohlben.eu/qits-system-runner-godaemon/internal/identity"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/runner"
)

// RunnerImages tells which image this process's container runs. The runner
// removes no image of its own: the node's agent does (qits-5496).
type RunnerImages struct {
	docker *runner.Docker
	self   string
	log    *slog.Logger
}

// NewRunnerImages is that of the process in container self ("" is not in one).
func NewRunnerImages(d *runner.Docker, self string, log *slog.Logger) *RunnerImages {
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	return &RunnerImages{docker: d, self: self, log: log}
}

// OwnImageID is the full id of the image this process's container runs; false when it cannot be told.
func (r *RunnerImages) OwnImageID(ctx context.Context) (string, bool) {
	if r.self == "" || !safeName(r.self) {
		return "", false
	}
	answered := r.docker.Run(ctx, r.docker.Argv.SwarmContainerInspect(r.self, "{{.Image}}"))
	id := ""
	if answered.OK() {
		id = strings.TrimSpace(answered.Stdout)
	}
	if id == "" {
		why := answered.Detail()
		if answered.OK() {
			why = "docker answered nothing"
		}
		r.log.Warn(fmt.Sprintf("%s cannot tell which image it runs (%s); it does not protect it by its id", identity.LogName, why))
		return "", false
	}
	return id, true
}

// --- which container this process runs in (Java: the toolkit's SelfContainer) -----------------

var (
	mountedID = regexp.MustCompile(`/containers/([0-9a-f]{64})/(?:hostname|hosts|resolv\.conf)\s`)
	shortID   = regexp.MustCompile(`^[0-9a-f]{12,64}$`)
)

// DetectSelf is this process's container id from /proc/self/mountinfo, then
// HOSTNAME when it looks like an id; "" when it is not in a docker container.
func DetectSelf() string {
	mountinfo, _ := os.ReadFile("/proc/self/mountinfo")
	return SelfFrom(string(mountinfo), os.Getenv("HOSTNAME"))
}

// SelfFrom is DetectSelf's pure half.
func SelfFrom(mountinfo, hostname string) string {
	if m := mountedID.FindStringSubmatch(mountinfo); m != nil {
		return m[1]
	}
	if h := strings.TrimSpace(hostname); shortID.MatchString(h) {
		return h
	}
	return ""
}
