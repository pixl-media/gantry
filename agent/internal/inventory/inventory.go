// Package inventory reads what external clients may know about the host: its
// Compose projects with their services and containers, and whether that is
// all of them. Concurrent requests share one scan, so that clients, who may
// have only the inventory token, can't make the agent start any number of
// Compose processes.
package inventory

import (
	"context"
	"sync"
	"time"

	"github.com/pixl-media/gantry/agent/internal/docker"
	"github.com/pixl-media/gantry/agent/internal/stacks"
)

// scanTimeout limits a scan. Stacks whose services Compose hasn't read by
// then are reported as a problem.
const scanTimeout = time.Minute

// Status tells whether an inventory is complete. Only then does a missing
// entry mean that it doesn't exist.
type Status string

const (
	Complete          Status = "complete"
	Incomplete        Status = "incomplete"
	DockerUnavailable Status = "docker_unavailable"
)

// Problems that concern Docker rather than the stacks.
const (
	ProblemDockerUnavailable stacks.ProblemCode = "docker_unavailable"
	ProblemContainersUnknown stacks.ProblemCode = "containers_unknown"
	ProblemHostIDUnknown     stacks.ProblemCode = "host_id_unknown"
)

// StackSource reads the stacks; stacks.Manager implements it.
type StackSource interface {
	Inventory(ctx context.Context) stacks.Inventory
}

// HostSource tells about the Docker host; docker.Client implements it.
type HostSource interface {
	Info(ctx context.Context) (docker.Info, error)
}

// Inventory is the result of a scan.
type Inventory struct {
	StartedAt       time.Time
	DockerAvailable bool
	HostID          string // "" if unknown
	HostName        string // "" if unknown
	Stacks          []stacks.InventoryStack
	Problems        []stacks.Problem // empty exactly if Status is Complete
}

// Status tells whether the inventory is complete.
func (i Inventory) Status() Status {
	switch {
	case !i.DockerAvailable:
		return DockerUnavailable
	case len(i.Problems) > 0:
		return Incomplete
	default:
		return Complete
	}
}

// Manager reads inventories.
type Manager struct {
	stacks StackSource
	host   HostSource
	now    func() time.Time

	mu      sync.Mutex
	running *scan
}

type scan struct {
	done   chan struct{}
	result Inventory
}

// New returns a Manager that reads from s and h.
func New(s StackSource, h HostSource) *Manager {
	return &Manager{stacks: s, host: h, now: time.Now}
}

// Get returns the inventory, from the scan that is running or else a new
// one. The scan isn't canceled when a caller gives up; that is the only
// error.
func (m *Manager) Get(ctx context.Context) (Inventory, error) {
	m.mu.Lock()
	run := m.running
	if run == nil {
		run = &scan{done: make(chan struct{})}
		m.running = run
		go m.scan(run)
	}
	m.mu.Unlock()

	select {
	case <-run.done:
		return run.result, nil
	case <-ctx.Done():
		return Inventory{}, ctx.Err()
	}
}

func (m *Manager) scan(run *scan) {
	ctx, cancel := context.WithTimeout(context.Background(), scanTimeout)
	defer cancel()
	inv := Inventory{StartedAt: m.now().UTC()}
	var (
		wg      sync.WaitGroup
		info    docker.Info
		infoErr error
		found   stacks.Inventory
	)
	wg.Go(func() { info, infoErr = m.host.Info(ctx) })
	wg.Go(func() { found = m.stacks.Inventory(ctx) })
	wg.Wait()

	if infoErr == nil {
		inv.HostID, inv.HostName = info.ID, info.Name
	}
	inv.DockerAvailable = infoErr == nil || found.ContainersListed
	switch {
	case !inv.DockerAvailable:
		inv.Problems = append(inv.Problems, stacks.Problem{Code: ProblemDockerUnavailable})
	case !found.ContainersListed:
		inv.Problems = append(inv.Problems, stacks.Problem{Code: ProblemContainersUnknown})
	}
	if inv.DockerAvailable && inv.HostID == "" {
		inv.Problems = append(inv.Problems, stacks.Problem{Code: ProblemHostIDUnknown})
	}
	inv.Problems = append(inv.Problems, found.Problems...)
	inv.Stacks = found.Stacks

	run.result = inv
	m.mu.Lock()
	m.running = nil
	m.mu.Unlock()
	close(run.done)
}
