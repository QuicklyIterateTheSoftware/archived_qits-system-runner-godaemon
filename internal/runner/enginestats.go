package runner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
)

// ContainerMemory is what the kernel counts for a container's cgroup v2, in
// bytes: all of it (memory.current), and of memory.stat the page cache, the
// part of that which is not written yet, and the reclaimable slab.
type ContainerMemory struct {
	Usage, File, Unwritten, SlabReclaimable int64
}

// engine asks the docker engine what the docker CLI does not say: `docker
// stats` prints the usage less inactive_file alone (qits-5338). It dials the
// socket the install script mounts, the one the CLI in the runner's image uses.
type engine struct{ client *http.Client }

func newEngine(socket string) *engine {
	return &engine{client: &http.Client{Transport: &http.Transport{
		DisableKeepAlives: true,
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return new(net.Dialer).DialContext(ctx, "unix", socket)
		},
	}}}
}

// memory is one container's memory now. An error when the engine does not
// give every figure: a container that does not run, or a cgroup v1 host.
//
// one-shot answers the counters as they are; an engine older than API 1.41
// ignores it and takes a second or two. The version is the engine's own, told
// by its ping, as a path without one is deprecated.
func (e *engine) memory(ctx context.Context, container string) (ContainerMemory, error) {
	header, _, err := e.get(ctx, "/_ping")
	if err != nil {
		return ContainerMemory{}, err
	}
	version := header.Get("Api-Version")
	if version == "" {
		return ContainerMemory{}, errors.New("the docker engine does not say its API version")
	}
	_, body, err := e.get(ctx, "/v"+url.PathEscape(version)+"/containers/"+url.PathEscape(container)+"/stats?stream=false&one-shot=true")
	if err != nil {
		return ContainerMemory{}, err
	}
	var answer struct {
		Memory struct {
			Usage int64            `json:"usage"`
			Stats map[string]int64 `json:"stats"`
		} `json:"memory_stats"`
	}
	if err := json.Unmarshal(body, &answer); err != nil {
		return ContainerMemory{}, fmt.Errorf("the docker engine's stats are not understood: %w", err)
	}
	stats := answer.Memory.Stats
	for _, key := range []string{"active_file", "inactive_file", "file_dirty", "file_writeback", "slab_reclaimable"} {
		if _, ok := stats[key]; !ok {
			return ContainerMemory{}, errors.New("the docker engine's stats have no " + key)
		}
	}
	if answer.Memory.Usage <= 0 {
		return ContainerMemory{}, errors.New("the docker engine's stats have no memory usage")
	}
	return ContainerMemory{Usage: answer.Memory.Usage, File: stats["active_file"] + stats["inactive_file"],
		Unwritten: stats["file_dirty"] + stats["file_writeback"], SlabReclaimable: stats["slab_reclaimable"]}, nil
}

func (e *engine) get(ctx context.Context, path string) (http.Header, []byte, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://docker"+path, nil)
	if err != nil {
		return nil, nil, err
	}
	response, err := e.client.Do(request)
	if err != nil {
		return nil, nil, err
	}
	defer response.Body.Close()
	body, err := io.ReadAll(io.LimitReader(response.Body, 1<<20))
	if err != nil {
		return nil, nil, err
	}
	if response.StatusCode != http.StatusOK {
		return nil, nil, fmt.Errorf("the docker engine answered %d: %s", response.StatusCode, strings.TrimSpace(string(body)))
	}
	return response.Header, body, nil
}
