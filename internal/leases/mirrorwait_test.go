package leases

import (
	"encoding/base64"
	"slices"
	"strings"
	"sync"
	"testing"

	"qits.wohlben.eu/qits-integrations-golib/docker"
	"qits.wohlben.eu/qits-system-golib/protocol"

	"qits.wohlben.eu/qits-system-runner-godaemon/internal/leases/names"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/leases/slots"
)

// qits-5510: what a container is given of the node mirror is final, so it is read after the wait.

const mirrorNpm = "http://172.30.0.1:47380/artifacts/registry/artifacts/npm/npmjs/"

// mirror is the suite's node mirror: why it waits, and the addresses it gives.
type mirror struct {
	mu     sync.Mutex
	waits  string
	values map[string]string
	before string
}

func (m *mirror) Artifacts(kind names.NodeArtifacts) map[string]string {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !kind.InEnvironment() {
		return nil
	}
	return m.values
}
func (m *mirror) GitWaits(*slots.Policy, protocol.LeaseEntry) string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.waits
}
func (m *mirror) GitObjects(*slots.Policy, protocol.LeaseEntry) (map[string]string, []docker.VolumeView) {
	return nil, nil
}
func (m *mirror) ReleaseWaits() string { return "" }
func (m *mirror) ImageBefore() string  { return m.before }

func (m *mirror) route(values map[string]string) {
	m.mu.Lock()
	m.waits, m.values = "", values
	m.mu.Unlock()
}

func withMirror(m *mirror) option { return withDeps(func(d *Deps) { d.Mirror = m }) }

func TestALeaseThatWaitedForTheMirrorIsMadeWithItsAddresses(t *testing.T) {
	const why = "the node mirror does not serve its artifacts yet"
	m := &mirror{waits: why}
	fx := newFixture(t, withMirror(m))
	fx.node.image(releaseImage)
	e := release(l1, h1)
	e.Spec.Env["QITS_NPM_PROXY_URL"] = "https://registry.qits.example.eu/artifacts/npm/npmjs/"
	for range 2 {
		if o := fx.converge(e); o.State != protocol.LeaseStarting || detail(o) != why {
			t.Fatalf("%+v %s", o, detail(o))
		}
	}
	eq(t, 0, len(fx.runsOf(lease(l1))))
	eq(t, 1, strings.Count(fx.logs.String(), "makes lease "+l1+" later"))

	m.route(map[string]string{"QITS_NPM_PROXY_URL": mirrorNpm})
	if o := fx.converge(e); !o.Running {
		t.Fatalf("%+v %s", o, detail(o))
	}
	runs := fx.runsOf(lease(l1))
	eq(t, 1, len(runs))
	if !slices.Contains(runs[0], "QITS_NPM_PROXY_URL="+mirrorNpm) {
		t.Fatal(runs[0])
	}
}

// lateMirror is routed while the lease asks whether to wait: what was read before is too old.
type lateMirror struct {
	mirror
	routed func()
}

func (m *lateMirror) GitWaits(p *slots.Policy, e protocol.LeaseEntry) string {
	m.routed()
	return m.mirror.GitWaits(p, e)
}

func TestTheAddressesAndTheRegistryTablesAreReadAfterTheWaitForTheMirror(t *testing.T) {
	const before, after = "[registry.\"docker.io\"]\n", "[registry.\"docker.io\"]\n  mirrors = [\"172.31.0.1:47381\"]\n"
	p := &plane{present: true, registries: before}
	m := &lateMirror{}
	m.routed = func() {
		m.route(map[string]string{"QITS_NPM_PROXY_URL": mirrorNpm})
		p.mu.Lock()
		p.registries = after
		p.mu.Unlock()
	}
	fx := newFixture(t, withPlane(p), withDeps(func(d *Deps) { d.Mirror = m }))
	fx.node.image(releaseImage)
	e := release(l1, h1)
	e.Spec.Env["QITS_NPM_PROXY_URL"] = "https://registry.qits.example.eu/artifacts/npm/npmjs/"
	e.Spec.Env[protocol.EnvReleaseImageBuilder] = protocol.ImageBuilderRootless
	if o := fx.converge(e); !o.Running {
		t.Fatalf("%+v %s", o, detail(o))
	}
	run := fx.runsOf(lease(l1))[0]
	if !slices.Contains(run, "QITS_NPM_PROXY_URL="+mirrorNpm) {
		t.Fatal(run)
	}
	if !slices.Contains(run, protocol.EnvReleaseBuildkitRegistryConfig+"="+base64.StdEncoding.EncodeToString([]byte(after))) {
		t.Fatal(run)
	}
}
