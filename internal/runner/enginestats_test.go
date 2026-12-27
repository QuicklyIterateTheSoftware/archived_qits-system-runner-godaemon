package runner

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// v2Stats is an engine's one-shot answer on a cgroup v2 host, cut to a few keys.
const v2Stats = `{"name":"/c1","id":"abc","read":"2026-12-27T10:00:00Z","preread":"0001-01-01T00:00:00Z",
 "cpu_stats":{"online_cpus":8},"memory_stats":{"usage":943718400,"limit":2147483648,"stats":{"active_file":104857600,
 "anon":1048576,"file":838860800,"file_dirty":52428800,"file_writeback":1048576,"inactive_file":734003200,
 "shmem":0,"slab_reclaimable":20971520}}}`

// engineAt serves an engine on a unix socket, as the runner dials it.
func engineAt(t *testing.T, stats http.HandlerFunc) *engine {
	t.Helper()
	dir, err := os.MkdirTemp("", "engine") // t.TempDir can be too long for a socket
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	socket := filepath.Join(dir, "s")
	l, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /_ping", func(w http.ResponseWriter, _ *http.Request) { w.Header().Set("Api-Version", "1.47") })
	mux.HandleFunc("GET /v1.47/containers/{id}/stats", stats)
	s := httptest.NewUnstartedServer(mux)
	s.Listener = l
	s.Start()
	t.Cleanup(s.Close)
	return newEngine(socket)
}

func TestAContainersMemoryIsReadFromTheEngineInOneShot(t *testing.T) {
	var asked string
	e := engineAt(t, func(w http.ResponseWriter, r *http.Request) {
		asked = r.PathValue("id") + "?" + r.URL.RawQuery
		fmt.Fprint(w, v2Stats)
	})
	got, err := e.memory(t.Context(), "c1")
	if err != nil {
		t.Fatal(err)
	}
	if want := (ContainerMemory{Usage: 900 << 20, File: 800 << 20, Unwritten: 51 << 20, SlabReclaimable: 20 << 20}); got != want {
		t.Fatalf("%+v", got)
	}
	if asked != "c1?stream=false&one-shot=true" {
		t.Fatal(asked)
	}
}

func TestWhatTheEngineDoesNotSayIsAnError(t *testing.T) {
	for name, c := range map[string]struct {
		code       int
		body, want string
		nodeWide   bool
	}{
		"a container that stopped": {200, `{"name":"/c1","id":"abc","read":"0001-01-01T00:00:00Z","memory_stats":{}}`, "does not run", false},
		"cgroup v1": {200, `{"read":"2026-12-27T10:00:00Z","memory_stats":{"usage":6537216,"stats":{"active_file":1,"inactive_file":1,"dirty":0}}}`,
			"have no file_dirty", true},
		"no memory": {200, `{"read":"2026-12-27T10:00:00Z","memory_stats":{}}`, "have no active_file", true},
		"no usage":  {200, strings.Replace(v2Stats, `"usage":943718400,`, "", 1), "have no memory usage", true},
		"no JSON":   {200, "<html>", "not understood", false},
		"no such":   {404, `{"message":"No such container: c1"}`, "No such container: c1", false},
		"an error":  {500, `{"message":"cgroup went away"}`, "answered 500", false},
	} {
		t.Run(name, func(t *testing.T) {
			e := engineAt(t, func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(c.code)
				fmt.Fprint(w, c.body)
			})
			if got, err := e.memory(t.Context(), "c1"); err == nil || !strings.Contains(err.Error(), c.want) || isNodeWide(err) != c.nodeWide {
				t.Fatalf("%+v %v", got, err)
			}
		})
	}
	if _, err := newEngine(filepath.Join(t.TempDir(), "none")).memory(t.Context(), "c1"); !isNodeWide(err) {
		t.Fatal("no socket", err)
	}
}

func isNodeWide(err error) bool { return errors.As(err, new(NodeWide)) }

func TestAnEngineThatHangsIsATimeout(t *testing.T) {
	e := engineAt(t, func(_ http.ResponseWriter, r *http.Request) { <-r.Context().Done() })
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	if _, err := e.memory(ctx, "c1"); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal(err)
	}
}
