package pulls

import (
	"context"
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"sync/atomic"

	"qits.wohlben.eu/qits-system-runner-godaemon/internal/runner"
)

// Scope is what the images pass may look at and what it keeps. Java: LeaseImagesPass.Scope.
type Scope struct {
	// Keep is the image references kept: the current images, the mirror's and the runner's own.
	Keep map[string]bool
	// Repositories is the repositories in scope by name.
	Repositories map[string]bool
	// Prefixes is the slot image prefixes: a repository that starts with one is in scope.
	Prefixes []string
}

// NoScope is nothing in scope: no estate yet (qits-2513).
var NoScope = Scope{}

// Empty reports a scope that keeps nothing, so the pass removes nothing.
func (s Scope) Empty() bool { return len(s.Keep) == 0 }

// ScopeOfCurrent is the scope before qits-3545: the current images and their repositories only.
func ScopeOfCurrent(current []string) Scope { return ScopeOf(current, nil, nil) }

// ScopeOf is the scope for the current images, the Ack's slot prefixes and the
// platform images (the mirror's, the runner's own). NoScope while current is
// empty; blank entries are skipped. A slot prefix or platform image outside
// the platform's registry (no <host>/<namespace>/ root a slot prefix names)
// adds nothing to the scope; a platform image is kept all the same.
func ScopeOf(current, slotPrefixes, platformImages []string) Scope {
	keep := map[string]bool{}
	for _, c := range current {
		if c = strings.TrimSpace(c); c != "" {
			keep[c] = true
		}
	}
	if len(keep) == 0 {
		return NoScope
	}
	repositories := map[string]bool{}
	for image := range keep {
		repositories[Repository(image)] = true
	}
	var roots, prefixes []string
	for _, p := range slotPrefixes {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		if root, ok := Root(p); ok {
			roots = append(roots, root)
			prefixes = append(prefixes, p)
		}
	}
	for _, image := range platformImages {
		image = strings.TrimSpace(image)
		if image == "" {
			continue
		}
		keep[image] = true
		repository := Repository(image)
		for _, root := range roots {
			if strings.HasPrefix(repository, root) {
				repositories[repository] = true
				break
			}
		}
	}
	return Scope{Keep: keep, Repositories: repositories, Prefixes: prefixes}
}

// Covers reports a repository named in scope, or one a slot prefix names: the
// prefix itself, or below it at a name boundary; a prefix ending in - or / is
// a partial name and covers what starts with it.
func (s Scope) Covers(repository string) bool {
	if s.Repositories[repository] {
		return true
	}
	for _, p := range s.Prefixes {
		if repository == p {
			return true
		}
		partial := strings.HasSuffix(p, "-") || strings.HasSuffix(p, "/")
		if partial && strings.HasPrefix(repository, p) || !partial && strings.HasPrefix(repository, p+"/") {
			return true
		}
	}
	return false
}

// ImagesPass removes the platform images this node no longer needs: in scope,
// not kept (by reference or id), and no container, running or stopped, was
// created from. docker image rm without -f; never a prune. <none> rows are
// removed by id unless the id has a tag. Java: LeaseImagesPass.
type ImagesPass struct {
	docker *runner.Docker
	scope  func() Scope
	log    *slog.Logger
	queued atomic.Bool
}

// NewImagesPass is the pass over scope (NoScope until an estate has been taken).
func NewImagesPass(scope func() Scope, d *runner.Docker, log *slog.Logger) *ImagesPass {
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	return &ImagesPass{docker: d, scope: scope, log: log}
}

// Name is the pass's name.
func (p *ImagesPass) Name() string { return "lease-images" }

// Run is one housekeeping pass; it logs what it could not do and never fails.
func (p *ImagesPass) Run(ctx context.Context) error {
	p.Sweep(ctx)
	return nil
}

var _ runner.HousekeepingPass = (*ImagesPass)(nil)

// SweepSoon runs one Sweep on a goroutine of its own, coalesced: while one is
// queued another ask adds nothing (qits-4266, after a pull on a NODE target;
// the caller decides the scope). Never blocks.
func (p *ImagesPass) SweepSoon(ctx context.Context, image string) {
	if !p.queued.CompareAndSwap(false, true) {
		return
	}
	go func() {
		p.queued.Store(false)
		if ctx.Err() != nil {
			return
		}
		if removed := p.Sweep(ctx); removed > 0 {
			p.log.Info(fmt.Sprintf("system-runner removed %d superseded platform image(s) after pulling %s", removed, image))
		}
	}()
}

// Sweep is the pass itself; it answers how many images it removed. It lists
// first, then reads what to keep: an image whose pull ends meanwhile is either
// not listed or known as named (qits-5560). What to keep is read again before
// each removal, as an estate can come meanwhile (qits-5611); when that is not
// possible the rest stays. A named image docker could not look up keeps every
// image of its repository; a docker that does not answer keeps all.
func (p *ImagesPass) Sweep(ctx context.Context) int {
	if p.scope().Empty() {
		return 0
	}
	listed := p.docker.Run(ctx, p.docker.Argv.ImageLsFormat("{{.Repository}}:{{.Tag}}|{{.ID}}"))
	if !listed.OK() || listed.StdoutTruncated {
		p.log.Warn(fmt.Sprintf("system-runner could not list the node's images: %s", listed.Detail()))
		return 0
	}
	warned := map[string]bool{}
	now, ok := p.needed(ctx, warned)
	if !ok {
		return 0
	}
	var rows []imageRow
	var tagged []string
	for _, line := range strings.Split(listed.Stdout, "\n") {
		fields := strings.Split(strings.TrimSpace(line), "|")
		if len(fields) < 2 {
			continue
		}
		ref, id := strings.TrimSpace(fields[0]), strings.TrimSpace(fields[1])
		if strings.LastIndex(ref, ":") <= 0 || id == "" {
			continue
		}
		rows = append(rows, imageRow{ref, id})
		if !strings.HasSuffix(ref, ":<none>") {
			tagged = append(tagged, id)
		}
	}
	removed := 0
	for _, r := range rows {
		if now.keeps(r) {
			continue
		}
		untagged := strings.HasSuffix(r.ref, ":<none>")
		if untagged && anySame(r.id, tagged) || p.used(ctx, r) {
			continue
		}
		if now, ok = p.needed(ctx, warned); !ok {
			p.log.Warn("system-runner stopped removing old platform images: it could not read again which ones are needed; the rest stays")
			break
		}
		if !now.keeps(r) && p.remove(ctx, r, untagged) {
			removed++
		}
	}
	if removed > 0 {
		p.log.Info(fmt.Sprintf("system-runner removed %d old platform image(s)", removed))
	}
	return removed
}

// imageRow is one listed image: <repository>:<tag> and its id.
type imageRow struct{ ref, id string }

// neededImages is what the node is told to use at one moment.
type neededImages struct {
	scope Scope
	// ids is the ids of the kept images that are here.
	ids []string
	// unread is the repositories of the kept images docker could not look up.
	unread map[string]bool
}

// keeps reports an image out of scope, or one that is or may be needed.
func (n neededImages) keeps(r imageRow) bool {
	repository := r.ref[:strings.LastIndex(r.ref, ":")]
	return repository == "<none>" || !n.scope.Covers(repository) || n.unread[repository] ||
		n.scope.Keep[r.ref] || anySame(r.id, n.ids)
}

// needed reads the scope and looks its images up; false while the scope is
// empty or docker does not answer, and then nothing may be removed. warned is
// the images this Sweep has already warned about.
func (p *ImagesPass) needed(ctx context.Context, warned map[string]bool) (neededImages, bool) {
	now := neededImages{scope: p.scope(), unread: map[string]bool{}}
	if now.scope.Empty() {
		return now, false
	}
	keep := make([]string, 0, len(now.scope.Keep))
	for k := range now.scope.Keep {
		keep = append(keep, k)
	}
	sort.Strings(keep)
	for _, image := range keep {
		argv, err := p.docker.Argv.ImageInspectFormat(image, "{{.Id}}")
		if err != nil {
			p.warnOnce(warned, image, fmt.Sprintf("system-runner ignored an image reference: %s", err.Error()))
			continue
		}
		r := p.docker.Run(ctx, argv)
		switch id := strings.TrimSpace(r.Stdout); {
		case r.OK() && id != "":
			now.ids = append(now.ids, id)
		case runner.Absent(r):
		case r.Answer() == runner.AnswerNone:
			p.log.Warn(fmt.Sprintf("system-runner removes no old platform image: docker did not say which image %s is: %s", image, r.Detail()))
			return now, false
		default:
			now.unread[Repository(image)] = true
			p.warnOnce(warned, image, fmt.Sprintf("system-runner keeps every image of %s: it could not look up %s: %s", Repository(image), image, r.Detail()))
		}
	}
	return now, true
}

func (p *ImagesPass) warnOnce(warned map[string]bool, image, message string) {
	if !warned[image] {
		warned[image] = true
		p.log.Warn(message)
	}
}

func anySame(id string, ids []string) bool {
	for _, o := range ids {
		if SameImage(id, o) {
			return true
		}
	}
	return false
}

// used reports an image a container was created from, or one docker could not say it of.
func (p *ImagesPass) used(ctx context.Context, r imageRow) bool {
	argv, err := p.docker.Argv.PsAncestor(r.id)
	if err != nil {
		p.log.Warn(fmt.Sprintf("system-runner ignored an image reference: %s", err.Error()))
		return true
	}
	users := p.docker.Run(ctx, argv)
	if !users.OK() {
		p.log.Warn(fmt.Sprintf("system-runner left %s: could not ask which containers use it", r.ref))
		return true
	}
	return strings.TrimSpace(users.Stdout) != ""
}

func (p *ImagesPass) remove(ctx context.Context, r imageRow, untagged bool) bool {
	argv, err := p.docker.Argv.ImageRmRefs([]string{r.ref})
	if untagged {
		argv, err = p.docker.Argv.ImageRm(r.id)
	}
	if err != nil {
		p.log.Warn(fmt.Sprintf("system-runner ignored an image reference: %s", err.Error()))
		return false
	}
	gone := p.docker.Run(ctx, argv)
	if !gone.OK() {
		p.log.Warn(fmt.Sprintf("system-runner could not remove %s: %s", r.ref, gone.Detail()))
		return false
	}
	p.log.Info(fmt.Sprintf("system-runner removed %s %s (an old platform image)", r.ref, r.id))
	return true
}

// Repository is registry/qits/workspace of registry/qits/workspace:<tag> (a digest dropped).
func Repository(image string) string {
	named := image
	if at := strings.Index(image, "@"); at >= 0 {
		named = image[:at]
	}
	colon := strings.LastIndex(named, ":")
	slash := strings.LastIndex(named, "/")
	if colon > slash {
		return named[:colon]
	}
	return named
}

// Root is <host>/<first segment>/ of a prefix; false when it has no such root.
func Root(prefix string) (string, bool) {
	first := strings.Index(prefix, "/")
	if first <= 0 {
		return "", false
	}
	second := strings.Index(prefix[first+1:], "/")
	if second <= 0 {
		return "", false
	}
	second += first + 1
	return prefix[:second+1], true
}

// SameImage compares two image ids, either possibly without sha256: or truncated.
func SameImage(a, b string) bool {
	x := strings.TrimPrefix(a, "sha256:")
	y := strings.TrimPrefix(b, "sha256:")
	return x != "" && y != "" && (strings.HasPrefix(x, y) || strings.HasPrefix(y, x))
}
