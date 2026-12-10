package stacks

import (
	"cmp"
	"context"
	"slices"

	"github.com/pixl-media/gantry/agent/internal/docker"
)

// Problem is something an inventory couldn't read, so entries may be
// missing from it. It deliberately carries no error text: that could quote
// paths or lines of .env files.
type Problem struct {
	Code  ProblemCode
	Stack string // "" if it isn't about a single stack
}

// ProblemCode is part of the inventory's contract (InventoryProblem in
// api/openapi.yaml), which explains the codes.
type ProblemCode string

const (
	ProblemStacksDirUnavailable    ProblemCode = "stacks_dir_unavailable"
	ProblemStackUnreadable         ProblemCode = "stack_unreadable"
	ProblemServicesUnknown         ProblemCode = "services_unknown"
	ProblemInvalidProjectName      ProblemCode = "invalid_project_name"
	ProblemContainerWithoutService ProblemCode = "container_without_service"
)

// Management tells whether gantry manages a stack.
type Management string

const (
	Managed           Management = "managed"
	External          Management = "external"
	ManagementUnknown Management = "unknown" // the agent couldn't look
)

// Inventory is all stacks on the host with their services and containers.
type Inventory struct {
	Stacks []InventoryStack // sorted by name
	// ContainersListed is false if Docker didn't list its containers; then
	// there are only managed stacks, without containers.
	ContainersListed bool
	// Problems, except that containers weren't listed.
	Problems []Problem
}

// InventoryStack is a stack in an Inventory.
type InventoryStack struct {
	Name       string
	Management Management
	Status     Status
	Services   []Service
}

// Inventory returns all stacks. Unlike List it has no error: whatever
// couldn't be read is a Problem, and the rest is returned.
func (m *Manager) Inventory(ctx context.Context) Inventory {
	var inv Inventory
	problem := func(code ProblemCode, stack string) {
		inv.Problems = append(inv.Problems, Problem{Code: code, Stack: stack})
	}

	found, err := m.scan("")
	// A missing directory counts too: it may be a file system that isn't
	// mounted, and its stacks didn't go away.
	dirUnavailable := err != nil || found.dirMissing
	if dirUnavailable {
		problem(ProblemStacksDirUnavailable, "")
	}
	for _, name := range found.unreadable {
		problem(ProblemStackUnreadable, name)
	}

	snap := m.merge(ctx, "", found)
	inv.ContainersListed = snap.dockerAvailable
	if snap.invalidProjects {
		problem(ProblemInvalidProjectName, "")
	}
	inv.Stacks = make([]InventoryStack, 0, len(snap.stacks))
	for _, st := range snap.stacks {
		management := External
		switch {
		case st.managed:
			management = Managed
		case dirUnavailable || slices.Contains(found.unreadable, st.name):
			management = ManagementUnknown
		}
		if st.servicesUnknown {
			problem(ProblemServicesUnknown, st.name)
		}
		if slices.ContainsFunc(st.containers, func(c docker.Container) bool {
			return c.Labels[docker.LabelService] == ""
		}) {
			problem(ProblemContainerWithoutService, st.name)
		}
		inv.Stacks = append(inv.Stacks, InventoryStack{
			Name:       st.name,
			Management: management,
			Status:     st.summary(snap.dockerAvailable).Status,
			Services:   st.servicesWithContainers(),
		})
	}
	slices.SortFunc(inv.Problems, func(a, b Problem) int {
		return cmp.Or(cmp.Compare(a.Code, b.Code), cmp.Compare(a.Stack, b.Stack))
	})
	return inv
}
