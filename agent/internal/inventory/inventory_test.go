package inventory

import (
	"context"
	"errors"
	"slices"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/pixl-media/gantry/agent/internal/docker"
	"github.com/pixl-media/gantry/agent/internal/stacks"
)

type fakeStacks struct {
	inv     stacks.Inventory
	calls   atomic.Int32
	started chan struct{} // if set, gets a value when a scan starts
	release chan struct{} // if set, Inventory waits for it
}

func (f *fakeStacks) Inventory(context.Context) stacks.Inventory {
	f.calls.Add(1)
	if f.started != nil {
		f.started <- struct{}{}
	}
	if f.release != nil {
		<-f.release
	}
	return f.inv
}

type fakeHost struct {
	info docker.Info
	err  error
}

func (f fakeHost) Info(context.Context) (docker.Info, error) { return f.info, f.err }

var (
	host = docker.Info{ID: "engine", Name: "docker-host-1"}
	shop = stacks.InventoryStack{Name: "shop", Management: stacks.Managed, Status: stacks.StatusRunning}
)

func codes(problems []stacks.Problem) []stacks.ProblemCode {
	var out []stacks.ProblemCode
	for _, p := range problems {
		out = append(out, p.Code)
	}
	return out
}

func TestStatus(t *testing.T) {
	problem := stacks.Problem{Code: stacks.ProblemServicesUnknown, Stack: "shop"}
	tests := []struct {
		name            string
		stacks          stacks.Inventory
		host            fakeHost
		want            Status
		dockerAvailable bool
		problems        []stacks.ProblemCode
	}{
		{"complete", stacks.Inventory{ContainersListed: true, Stacks: []stacks.InventoryStack{shop}}, fakeHost{info: host}, Complete, true, nil},
		{"empty", stacks.Inventory{ContainersListed: true}, fakeHost{info: host}, Complete, true, nil},
		{"a stack's problem", stacks.Inventory{ContainersListed: true, Problems: []stacks.Problem{problem}}, fakeHost{info: host},
			Incomplete, true, []stacks.ProblemCode{stacks.ProblemServicesUnknown}},
		{"Docker down", stacks.Inventory{}, fakeHost{err: errors.New("connection refused")},
			DockerUnavailable, false, []stacks.ProblemCode{ProblemDockerUnavailable}},
		{"Docker down, and a stack's problem", stacks.Inventory{Problems: []stacks.Problem{problem}}, fakeHost{err: errors.New("connection refused")},
			DockerUnavailable, false, []stacks.ProblemCode{ProblemDockerUnavailable, stacks.ProblemServicesUnknown}},
		{"containers not listed", stacks.Inventory{}, fakeHost{info: host},
			Incomplete, true, []stacks.ProblemCode{ProblemContainersUnknown}},
		{"host unknown", stacks.Inventory{ContainersListed: true}, fakeHost{err: errors.New("timeout")},
			Incomplete, true, []stacks.ProblemCode{ProblemHostIDUnknown}},
		{"no engine ID", stacks.Inventory{ContainersListed: true}, fakeHost{info: docker.Info{Name: "docker-host-1"}},
			Incomplete, true, []stacks.ProblemCode{ProblemHostIDUnknown}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			inv, err := New(&fakeStacks{inv: tt.stacks}, tt.host).Get(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			if inv.Status() != tt.want || inv.DockerAvailable != tt.dockerAvailable {
				t.Errorf("status = %s, dockerAvailable = %v, want %s, %v", inv.Status(), inv.DockerAvailable, tt.want, tt.dockerAvailable)
			}
			if got := codes(inv.Problems); !slices.Equal(got, tt.problems) {
				t.Errorf("problems = %v, want %v", got, tt.problems)
			}
			if inv.StartedAt.IsZero() {
				t.Error("startedAt is missing")
			}
		})
	}
}

func TestHost(t *testing.T) {
	inv, _ := New(&fakeStacks{inv: stacks.Inventory{ContainersListed: true}}, fakeHost{info: host}).Get(context.Background())
	if inv.HostID != "engine" || inv.HostName != "docker-host-1" {
		t.Errorf("host = %q, %q", inv.HostID, inv.HostName)
	}
}

func TestConcurrentRequestsShareAScan(t *testing.T) {
	src := &fakeStacks{
		inv:     stacks.Inventory{ContainersListed: true, Stacks: []stacks.InventoryStack{shop}},
		started: make(chan struct{}, 2),
		release: make(chan struct{}),
	}
	m := New(src, fakeHost{info: host})

	// One caller starts the scan and gives up; that doesn't end it.
	ctx, cancel := context.WithCancel(context.Background())
	gaveUp := make(chan error)
	go func() {
		_, err := m.Get(ctx)
		gaveUp <- err
	}()
	<-src.started
	cancel()
	if err := <-gaveUp; !errors.Is(err, context.Canceled) {
		t.Errorf("canceled caller: err = %v", err)
	}

	// Others join the running scan. An already-ended context shows that
	// they don't wait for anything before joining it.
	var wg sync.WaitGroup
	for range 5 {
		wg.Go(func() {
			if _, err := m.Get(ctx); !errors.Is(err, context.Canceled) {
				t.Errorf("err = %v", err)
			}
		})
	}
	wg.Wait()
	if n := src.calls.Load(); n != 1 {
		t.Errorf("%d scans, want 1", n)
	}

	// A result isn't kept: the next request after it scans again.
	close(src.release)
	inv, err := m.Get(context.Background())
	if err != nil || len(inv.Stacks) != 1 {
		t.Errorf("inventory = %+v, %v", inv, err)
	}
	before := src.calls.Load()
	for src.calls.Load() == before {
		if _, err := m.Get(context.Background()); err != nil {
			t.Fatal(err)
		}
		select {
		case <-src.started:
		default:
		}
	}
}
