//go:build integration

package api_test

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/pixl-media/gantry/agent/internal/api"
	"github.com/pixl-media/gantry/agent/internal/compose"
	"github.com/pixl-media/gantry/agent/internal/docker"
	"github.com/pixl-media/gantry/agent/internal/inventory"
	"github.com/pixl-media/gantry/agent/internal/stacks"
)

// secretStack carries made-up secrets wherever a Compose file can: as
// values, variable names, labels, paths, and from .env.
const secretStack = `services:
  web:
    image: alpine:3.24
    command: ["sleep", "infinity"]
    init: true
    stop_grace_period: 1s
    environment:
      SYNTHETIC_INLINE: synthetic-inline-value
      SYNTHETIC_FROM_ENV: ${SYNTHETIC_ENV_NAME}
    labels:
      com.example.synthetic: synthetic-label
    healthcheck:
      test: ["CMD", "true", "synthetic-healthcheck"]
      interval: 1s
`

// The inventory against a real Docker: what is listed, that secrets stay
// out, and what changes when containers are recreated or removed.
func TestInventoryAgainstDocker(t *testing.T) {
	b := make([]byte, 4)
	rand.Read(b)
	prefix := "gantry-test-" + hex.EncodeToString(b)
	var (
		managed  = prefix + "-managed"
		stopped  = prefix + "-stopped"
		external = prefix + "-external"
	)
	stacksDir, externalDir := tempDir(t), tempDir(t)
	writeStack(t, filepath.Join(stacksDir, stopped), "app") // never started
	managedFile := writeStack(t, filepath.Join(stacksDir, managed), "web")
	for path, content := range map[string]string{
		managedFile: secretStack,
		filepath.Join(stacksDir, managed, ".env"): "SYNTHETIC_ENV_NAME=synthetic-env-value\n",
	} {
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	externalFile := writeStack(t, externalDir, "x")
	up(t, managed, managedFile)
	up(t, external, externalFile)

	dc, err := docker.New(os.Getenv("DOCKER_HOST"))
	if err != nil {
		t.Fatal(err)
	}
	manager, err := stacks.New(stacksDir, dc, compose.CLI{})
	if err != nil {
		t.Fatal(err)
	}
	const inventoryToken = "integration-inventory"
	h := api.New(api.Config{
		Token: token, InventoryToken: inventoryToken, Version: "it",
		Stacks: manager, Inventory: inventory.New(manager, dc),
	})
	read := func() (api.Inventory, map[string]api.InventoryStack, string) {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, "/api/v1/inventory", nil)
		req.RemoteAddr = "127.0.0.1:1234"
		req.Header.Set("Authorization", "Bearer "+inventoryToken)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d: %s", rec.Code, rec.Body)
		}
		body := rec.Body.String()
		var inv api.Inventory
		if err := json.Unmarshal([]byte(body), &inv); err != nil {
			t.Fatal(err)
		}
		byName := map[string]api.InventoryStack{}
		for _, s := range inv.Stacks {
			byName[s.Name] = s
		}
		return inv, byName, body
	}

	inv, byName, body := read()
	if !inv.DockerAvailable || inv.Scan.Status == api.InventoryScanStatusDockerUnavailable {
		t.Errorf("scan = %+v", inv.Scan)
	}
	// Other stacks on this host may have problems; these may not.
	for _, p := range inv.Scan.Problems {
		if p.Stack != nil && strings.HasPrefix(*p.Stack, prefix) || p.Code == api.InventoryProblemCodeHostIdUnknown {
			t.Errorf("problem %+v", p)
		}
	}
	if inv.Host.Id == nil || *inv.Host.Id == "" || inv.Host.Name == nil {
		t.Errorf("host = %+v", inv.Host)
	}
	for name, want := range map[string]struct {
		management api.InventoryManagement
		status     api.StackStatus
		service    string
		containers int
	}{
		managed:  {api.InventoryManagementManaged, api.StackStatusRunning, "web", 1},
		stopped:  {api.InventoryManagementManaged, api.StackStatusStopped, "app", 0},
		external: {api.InventoryManagementExternal, api.StackStatusRunning, "x", 1},
	} {
		s, ok := byName[name]
		if !ok {
			t.Errorf("%s isn't listed", name)
			continue
		}
		if s.Management != want.management || s.Status != want.status || len(s.Services) != 1 ||
			s.Services[0].Name != want.service || len(s.Services[0].Containers) != want.containers {
			t.Errorf("%s = %+v, want %+v", name, s, want)
		}
	}
	for _, secret := range []string{"synthetic", "SYNTHETIC", stacksDir, externalDir, "compose.yaml", "com.docker.compose"} {
		if strings.Contains(body, secret) {
			t.Errorf("the response contains %q", secret)
		}
	}

	before := byName[managed].Services[0].Containers[0]
	if !regexp.MustCompile(`^[0-9a-f]{64}$`).MatchString(before.Id) || before.Image != "alpine:3.24" ||
		before.Name != managed+"-web-1" || before.State != api.InventoryContainerStateRunning {
		t.Errorf("container = %+v", before)
	}

	// Recreated: another container, the same service.
	dockerCompose(t, managed, managedFile, "up", "-d", "--force-recreate")
	_, byName, _ = read()
	again := byName[managed]
	if len(again.Services) != 1 || again.Services[0].Name != "web" || len(again.Services[0].Containers) != 1 {
		t.Fatalf("after recreating: %+v", again)
	}
	if after := again.Services[0].Containers[0]; after.Id == before.Id || after.Name != before.Name {
		t.Errorf("container = %+v, then %+v", before, after)
	}

	// Removed: a managed stack stays, without containers; an external one
	// is gone.
	dockerCompose(t, managed, managedFile, "down", "-t", "1")
	dockerCompose(t, external, externalFile, "down", "-t", "1")
	_, byName, _ = read()
	if s := byName[managed]; s.Status != api.StackStatusStopped || len(s.Services) != 1 || len(s.Services[0].Containers) != 0 {
		t.Errorf("after down: %+v", s)
	}
	if s, ok := byName[external]; ok {
		t.Errorf("external stack after down: %+v", s)
	}
}
