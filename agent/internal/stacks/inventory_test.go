package stacks

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/pixl-media/gantry/agent/internal/docker"
)

func inventoryStack(t *testing.T, inv Inventory, name string) InventoryStack {
	t.Helper()
	for _, s := range inv.Stacks {
		if s.Name == name {
			return s
		}
	}
	t.Fatalf("stack %q not in inventory %+v", name, inv.Stacks)
	return InventoryStack{}
}

func TestInventory(t *testing.T) {
	dir := stacksDir(t, "shop", "idle")
	oneoff := ctr("shop", "migrate", "running", filepath.Join(dir, "shop"))
	oneoff.Labels[docker.LabelOneoff] = "True"
	inv := newManager(t, dir, fakeDocker{containers: []docker.Container{
		ctr("shop", "web", "running", filepath.Join(dir, "shop")),
		ctr("shop", "db", "exited", filepath.Join(dir, "shop")),
		oneoff,
		ctr("monitoring", "grafana", "running", "/srv/monitoring"),
	}}, fakeCompose{services: map[string][]string{"shop": {"db", "web"}, "idle": {"app"}}}).Inventory(context.Background())

	if !inv.ContainersListed || len(inv.Problems) != 0 {
		t.Errorf("containersListed = %v, problems = %v, want a complete inventory", inv.ContainersListed, inv.Problems)
	}
	var got []string
	for _, s := range inv.Stacks {
		got = append(got, s.Name+" "+string(s.Management)+" "+string(s.Status))
	}
	want := []string{"idle managed stopped", "monitoring external running", "shop managed partial"}
	if !slices.Equal(got, want) {
		t.Errorf("stacks = %q, want %q", got, want)
	}

	shop := inventoryStack(t, inv, "shop")
	if len(shop.Services) != 2 || shop.Services[0].Name != "db" || shop.Services[1].Name != "web" {
		t.Errorf("shop's services = %+v, want db and web (not the one-off container's)", shop.Services)
	}
	// A stopped stack keeps its services.
	idle := inventoryStack(t, inv, "idle")
	if len(idle.Services) != 1 || idle.Services[0].Name != "app" || len(idle.Services[0].Containers) != 0 {
		t.Errorf("idle's services = %+v", idle.Services)
	}
}

func TestInventoryEmpty(t *testing.T) {
	inv := newManager(t, stacksDir(t), fakeDocker{}, fakeCompose{}).Inventory(context.Background())
	if !inv.ContainersListed || len(inv.Problems) != 0 || inv.Stacks == nil || len(inv.Stacks) != 0 {
		t.Errorf("inventory = %+v, want a complete, empty one", inv)
	}
}

func TestInventoryWithoutDocker(t *testing.T) {
	inv := newManager(t, stacksDir(t, "shop"), fakeDocker{err: errors.New("connection refused")},
		fakeCompose{services: map[string][]string{"shop": {"web"}}}).Inventory(context.Background())
	if inv.ContainersListed {
		t.Error("containersListed = true without Docker")
	}
	shop := inventoryStack(t, inv, "shop")
	if shop.Status != StatusUnknown || shop.Management != Managed || len(shop.Services) != 1 {
		t.Errorf("shop = %+v", shop)
	}
}

func TestInventoryProblems(t *testing.T) {
	outside := ctr("shop", "web", "running", "/srv/shop")
	noService := ctr("shop", "", "running", "/srv/shop")
	badName := ctr("Shop.Old", "web", "running", "/srv/old")
	alsoBad := ctr("Shop.Older", "web", "running", "/srv/older")

	tests := []struct {
		name       string
		dir        func(t *testing.T) string
		containers []docker.Container
		compose    fakeCompose
		want       []Problem
		// management of the stack "shop", "" if it isn't listed
		management Management
	}{
		{
			name:    "Compose can't read the stack",
			dir:     func(t *testing.T) string { return stacksDir(t, "shop") },
			compose: fakeCompose{err: errors.New("services.web: invalid")},
			want:    []Problem{{ProblemServicesUnknown, "shop"}}, management: Managed,
		},
		{
			name: "no stacks directory",
			dir: func(t *testing.T) string {
				return filepath.Join(t.TempDir(), "missing")
			},
			containers: []docker.Container{outside},
			want:       []Problem{{ProblemStacksDirUnavailable, ""}}, management: ManagementUnknown,
		},
		{
			name: "unreadable stacks directory",
			dir: func(t *testing.T) string {
				dir := stacksDir(t, "shop")
				lock(t, dir)
				return dir
			},
			containers: []docker.Container{outside},
			want:       []Problem{{ProblemStacksDirUnavailable, ""}}, management: ManagementUnknown,
		},
		{
			name: "unreadable stack directory, with containers",
			dir: func(t *testing.T) string {
				dir := stacksDir(t, "shop")
				lock(t, filepath.Join(dir, "shop"))
				return dir
			},
			containers: []docker.Container{outside},
			want:       []Problem{{ProblemStackUnreadable, "shop"}}, management: ManagementUnknown,
		},
		{
			name: "unreadable stack directory, without containers",
			dir: func(t *testing.T) string {
				dir := stacksDir(t, "shop")
				lock(t, filepath.Join(dir, "shop"))
				return dir
			},
			want: []Problem{{ProblemStackUnreadable, "shop"}},
		},
		{
			name:       "invalid project names count once",
			dir:        func(t *testing.T) string { return stacksDir(t) },
			containers: []docker.Container{badName, alsoBad},
			want:       []Problem{{ProblemInvalidProjectName, ""}},
		},
		{
			name:       "container without a service",
			dir:        func(t *testing.T) string { return stacksDir(t) },
			containers: []docker.Container{outside, noService},
			want:       []Problem{{ProblemContainerWithoutService, "shop"}}, management: External,
		},
		{
			name: "directories that aren't stacks are no problem",
			dir: func(t *testing.T) string {
				dir := stacksDir(t)
				writeFile(t, filepath.Join(dir, "notes", "readme.txt"), "")
				writeFile(t, filepath.Join(dir, "Not.Valid", "compose.yaml"), "")
				return dir
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			inv := newManager(t, tt.dir(t), fakeDocker{containers: tt.containers}, tt.compose).Inventory(context.Background())
			if !slices.Equal(inv.Problems, tt.want) {
				t.Errorf("problems = %v, want %v", inv.Problems, tt.want)
			}
			var management Management
			for _, s := range inv.Stacks {
				if s.Name == "shop" {
					management = s.Management
				}
			}
			if management != tt.management {
				t.Errorf("management of shop = %q, want %q", management, tt.management)
			}
		})
	}
}

// lock makes a directory inaccessible; as root, that has no effect.
func lock(t *testing.T, dir string) {
	t.Helper()
	if err := os.Chmod(dir, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(dir, 0o755) })
	if _, err := os.ReadDir(dir); !errors.Is(err, fs.ErrPermission) {
		t.Skip("permissions don't apply to this user")
	}
}

// A recreated container has a new ID, and its service stays the same.
func TestInventoryRecreatedContainer(t *testing.T) {
	dir := stacksDir(t, "shop")
	c := fakeCompose{services: map[string][]string{"shop": {"web"}}}
	scan := func(id string) Service {
		web := ctr("shop", "web", "running", filepath.Join(dir, "shop"))
		web.ID = id
		inv := newManager(t, dir, fakeDocker{containers: []docker.Container{web}}, c).Inventory(context.Background())
		if len(inv.Problems) != 0 {
			t.Fatalf("problems = %v", inv.Problems)
		}
		shop := inventoryStack(t, inv, "shop")
		if len(shop.Services) != 1 || len(shop.Services[0].Containers) != 1 {
			t.Fatalf("shop = %+v", shop)
		}
		return shop.Services[0]
	}
	before, after := scan("old-id"), scan("new-id")
	if before.Name != "web" || after.Name != before.Name {
		t.Errorf("service = %q, then %q, want web both times", before.Name, after.Name)
	}
	if before.Containers[0].ID != "old-id" || after.Containers[0].ID != "new-id" {
		t.Errorf("containers = %v, then %v", before.Containers, after.Containers)
	}
}
