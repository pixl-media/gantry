package api

import (
	"context"
	"errors"

	"github.com/pixl-media/gantry/agent/internal/docker"
	"github.com/pixl-media/gantry/agent/internal/inventory"
	"github.com/pixl-media/gantry/agent/internal/stacks"
)

// InventoryReader reads the inventory for external clients. (InventoryService
// is the spec's name for a service in it.)
type InventoryReader interface {
	Get(ctx context.Context) (inventory.Inventory, error)
}

// inventorySchemaVersion is the version of the inventory's contract; the
// spec (getInventory) says what changes it.
const inventorySchemaVersion = 1

func (h *handlers) GetInventory(ctx context.Context, _ GetInventoryRequestObject) (GetInventoryResponseObject, error) {
	if h.cfg.Inventory == nil {
		return nil, errors.New("no inventory configured")
	}
	inv, err := h.cfg.Inventory.Get(ctx)
	if err != nil {
		return nil, err
	}
	resp := GetInventory200JSONResponse{
		SchemaVersion:   inventorySchemaVersion,
		AgentVersion:    h.cfg.Version,
		DockerAvailable: inv.DockerAvailable,
		Scan: InventoryScan{
			Status:    InventoryScanStatus(inv.Status()),
			StartedAt: inv.StartedAt,
			Problems:  make([]InventoryProblem, 0, len(inv.Problems)),
		},
		Host:   InventoryHost{Id: nonEmpty(inv.HostID), Name: nonEmpty(inv.HostName)},
		Stacks: make([]InventoryStack, 0, len(inv.Stacks)),
	}
	for _, p := range inv.Problems {
		resp.Scan.Problems = append(resp.Scan.Problems, InventoryProblem{
			Code: InventoryProblemCode(p.Code), Stack: nonEmpty(p.Stack),
		})
	}
	for _, s := range inv.Stacks {
		resp.Stacks = append(resp.Stacks, toInventoryStack(s))
	}
	return resp, nil
}

// toInventoryStack copies what the contract names, field by field: the
// source also has labels and more, which stay here.
func toInventoryStack(s stacks.InventoryStack) InventoryStack {
	out := InventoryStack{
		Name:       s.Name,
		Management: InventoryManagement(s.Management),
		Status:     StackStatus(s.Status),
		Services:   make([]InventoryService, 0, len(s.Services)),
	}
	for _, svc := range s.Services {
		service := InventoryService{Name: svc.Name, Containers: make([]InventoryContainer, 0, len(svc.Containers))}
		for _, c := range svc.Containers {
			service.Containers = append(service.Containers, toInventoryContainer(c))
		}
		out.Services = append(out.Services, service)
	}
	return out
}

func toInventoryContainer(c docker.Container) InventoryContainer {
	out := InventoryContainer{
		Id:     c.ID,
		Name:   c.Name,
		Image:  c.Image,
		State:  InventoryContainerState(c.State),
		Health: InventoryContainerHealth(c.Health),
	}
	if !out.State.Valid() {
		out.State = InventoryContainerStateUnknown
	}
	if !out.Health.Valid() {
		out.Health = InventoryContainerHealthNone
	}
	return out
}
