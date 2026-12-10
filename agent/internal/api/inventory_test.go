package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/getkin/kin-openapi/openapi3"

	"github.com/pixl-media/gantry/agent/internal/compose"
	"github.com/pixl-media/gantry/agent/internal/docker"
	"github.com/pixl-media/gantry/agent/internal/inventory"
	"github.com/pixl-media/gantry/agent/internal/session"
	"github.com/pixl-media/gantry/agent/internal/stacks"
)

const (
	testAPIToken       = "the-api-token"
	testInventoryToken = "the-inventory-token"
	inventoryPath      = "/api/v1/inventory"
)

type fakeInventory struct {
	inv inventory.Inventory
	err error
}

func (f fakeInventory) Get(context.Context) (inventory.Inventory, error) { return f.inv, f.err }

// newInventoryServer returns a handler with all three tokens set.
func newInventoryServer() http.Handler {
	return New(Config{
		Token: testAPIToken, UIToken: testUIToken, InventoryToken: testInventoryToken,
		Version:   "0.3.0",
		Stacks:    fakeStacks{},
		Inventory: fakeInventory{inv: inventory.Inventory{DockerAvailable: true, HostID: "engine"}},
	})
}

// loadSpec returns the API's spec. Validating it also checks the examples
// in it against their schemas.
func loadSpec(t *testing.T) *openapi3.T {
	t.Helper()
	doc, err := openapi3.NewLoader().LoadFromFile("../../../api/openapi.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if err := doc.Validate(context.Background()); err != nil {
		t.Fatalf("api/openapi.yaml: %v", err)
	}
	return doc
}

// --- access ------------------------------------------------------------------

// The inventory token opens the inventory and no other route in the spec,
// including ones added later.
func TestInventoryTokenOpensOnlyTheInventory(t *testing.T) {
	params := strings.NewReplacer("{name}", "app", "{service}", "db", "{action}", "start", "{id}", "op_3f9c2a71b0de")
	var opened, closed []string
	for path, item := range loadSpec(t).Paths.Map() {
		for method, op := range item.Operations() {
			target := params.Replace(path)
			if strings.Contains(target, "{") {
				t.Fatalf("%s: unknown path parameter; add it to this test", path)
			}
			route := method + " " + target
			send := func(token string) int {
				req := newRequest(method, target, strings.NewReader("{}"))
				req.Header.Set("Content-Type", "application/json")
				if token != "" {
					req.Header.Set("Authorization", "Bearer "+token)
				}
				// A handler per request: failed attempts are limited.
				return serve(newInventoryServer(), req).Code
			}
			got := send(testInventoryToken)
			switch {
			case publicRoutes[route]:
				// Open to everyone; the token must make no difference.
				if without := send(""); got != without {
					t.Errorf("%s = %d with the inventory token, %d without", route, got, without)
				}
			case op.OperationID == "getInventory":
				opened = append(opened, route)
				if got != http.StatusOK {
					t.Errorf("%s = %d, want 200", route, got)
				}
			default:
				closed = append(closed, route)
				if got != http.StatusUnauthorized {
					t.Errorf("%s = %d, want 401", route, got)
				}
			}
		}
	}
	if !slices.Equal(opened, []string{"GET " + inventoryPath}) {
		t.Errorf("opened %v", opened)
	}
	// The ones that matter most are among those tried.
	for _, route := range []string{
		"GET /api/v1/stacks", "POST /api/v1/stacks", "GET /api/v1/stacks/app", "DELETE /api/v1/stacks/app",
		"PUT /api/v1/stacks/app/compose", "GET /api/v1/stacks/app/env", "PATCH /api/v1/stacks/app/env",
		"POST /api/v1/stacks/app/env/reveal", "GET /api/v1/stacks/app/logs", "GET /api/v1/events",
		"POST /api/v1/stacks/app/actions/start", "POST /api/v1/stacks/app/services/db/actions/start",
		"GET /api/v1/operations", "GET /api/v1/operations/op_3f9c2a71b0de/events", "GET /api/v1/session",
	} {
		if !slices.Contains(closed, route) {
			t.Errorf("%s wasn't tried", route)
		}
	}
}

// The spec names the inventory token for the same route as the code.
func TestInventoryTokenInTheSpec(t *testing.T) {
	for path, item := range loadSpec(t).Paths.Map() {
		for method, op := range item.Operations() {
			inSpec := false
			if op.Security != nil {
				for _, requirement := range *op.Security {
					if _, ok := requirement["inventoryAuth"]; ok {
						inSpec = true
					}
				}
			}
			if route := method + " " + path; inSpec != inventoryRoutes[route] {
				t.Errorf("%s: inventoryAuth in the spec = %v, in inventoryRoutes = %v", route, inSpec, !inSpec)
			}
		}
	}
}

func TestInventoryAccess(t *testing.T) {
	const bearer = "Bearer "
	tests := []struct {
		name, method, path, auth string
		want                     int
	}{
		{"inventory token", http.MethodGet, inventoryPath, bearer + testInventoryToken, http.StatusOK},
		{"HEAD", http.MethodHead, inventoryPath, bearer + testInventoryToken, http.StatusOK},
		{"API token keeps its rights", http.MethodGet, inventoryPath, bearer + testAPIToken, http.StatusOK},
		{"web login token", http.MethodGet, inventoryPath, bearer + testUIToken, http.StatusUnauthorized},
		{"wrong token", http.MethodGet, inventoryPath, bearer + "wrong", http.StatusUnauthorized},
		{"empty token", http.MethodGet, inventoryPath, bearer, http.StatusUnauthorized},
		{"no token", http.MethodGet, inventoryPath, "", http.StatusUnauthorized},
		{"other scheme", http.MethodGet, inventoryPath, "Basic " + testInventoryToken, http.StatusUnauthorized},
		// Only these exact routes.
		{"POST", http.MethodPost, inventoryPath, bearer + testInventoryToken, http.StatusUnauthorized},
		{"PUT", http.MethodPut, inventoryPath, bearer + testInventoryToken, http.StatusUnauthorized},
		{"DELETE", http.MethodDelete, inventoryPath, bearer + testInventoryToken, http.StatusUnauthorized},
		{"OPTIONS", http.MethodOptions, inventoryPath, bearer + testInventoryToken, http.StatusUnauthorized},
		{"trailing slash", http.MethodGet, inventoryPath + "/", bearer + testInventoryToken, http.StatusUnauthorized},
		{"below it", http.MethodGet, inventoryPath + "/stacks", bearer + testInventoryToken, http.StatusUnauthorized},
		{"double slash", http.MethodGet, "/api/v1//inventory", bearer + testInventoryToken, http.StatusUnauthorized},
		{"out of it", http.MethodGet, inventoryPath + "/../stacks", bearer + testInventoryToken, http.StatusUnauthorized},
		{"out of it, encoded", http.MethodGet, inventoryPath + "/%2e%2e/stacks", bearer + testInventoryToken, http.StatusUnauthorized},
		{"into it", http.MethodGet, "/api/v1/stacks/../inventory", bearer + testInventoryToken, http.StatusUnauthorized},
		{"upper case", http.MethodGet, "/api/v1/Inventory", bearer + testInventoryToken, http.StatusUnauthorized},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := newRequest(tt.method, tt.path, nil)
			if tt.auth != "" {
				req.Header.Set("Authorization", tt.auth)
			}
			rec := serve(newInventoryServer(), req)
			if rec.Code != tt.want {
				t.Errorf("status = %d, want %d: %s", rec.Code, tt.want, rec.Body)
			}
			if rec.Header().Get("Cache-Control") != "no-store" {
				t.Error("the response may be cached")
			}
		})
	}
}

func TestInventoryWithSession(t *testing.T) {
	h := newInventoryServer()
	c := sessionCookieFrom(t, h)
	if rec := serve(h, withCookie(http.MethodGet, inventoryPath, c, "")); rec.Code != http.StatusOK {
		t.Errorf("with a session = %d, want 200", rec.Code)
	}
}

// The inventory token is no way into the web UI, neither at the login nor
// as the session cookie.
func TestInventoryTokenIsNoLogin(t *testing.T) {
	h := newInventoryServer()
	rec := login(t, h, testInventoryToken, map[string]string{"Origin": sameOriginHeader})
	if rec.Code != http.StatusUnauthorized || rec.Header().Get("Set-Cookie") != "" {
		t.Errorf("login = %d, cookie %q", rec.Code, rec.Header().Get("Set-Cookie"))
	}
	c := &http.Cookie{Name: session.CookieName, Value: testInventoryToken}
	if rec := serve(h, withCookie(http.MethodGet, inventoryPath, c, "")); rec.Code != http.StatusUnauthorized {
		t.Errorf("as a cookie = %d", rec.Code)
	}
}

// Without an inventory token that way in is closed, and the others work.
func TestInventoryTokenNotSet(t *testing.T) {
	newServer := func() http.Handler {
		return New(Config{Token: testAPIToken, UIToken: testUIToken,
			Inventory: fakeInventory{inv: inventory.Inventory{DockerAvailable: true}}})
	}
	for _, auth := range []string{"", "Bearer", "Bearer ", "Bearer " + testInventoryToken} {
		req := newRequest(http.MethodGet, inventoryPath, nil)
		req.Header.Set("Authorization", auth)
		if rec := serve(newServer(), req); rec.Code != http.StatusUnauthorized {
			t.Errorf("Authorization %q = %d, want 401", auth, rec.Code)
		}
	}
	if rec := do(t, newServer(), inventoryPath, testAPIToken); rec.Code != http.StatusOK {
		t.Errorf("API token = %d, want 200", rec.Code)
	}
}

func TestInventoryTokenOverPlainHTTPFromTheInternet(t *testing.T) {
	req := newRequest(http.MethodGet, inventoryPath, nil)
	req.RemoteAddr = "192.0.2.1:1234"
	req.Header.Set("Authorization", "Bearer "+testInventoryToken)
	rec := serve(newInventoryServer(), req)
	if e := decode[Error](t, rec); rec.Code != http.StatusForbidden || e.Code == nil || *e.Code != ErrorCodeHttpsRequired {
		t.Errorf("= %d %s, want 403 https_required", rec.Code, rec.Body)
	}
}

// Whoever has the inventory token must not be able to guess the API token
// without a limit by reading the inventory in between.
func TestInventoryTokenDoesNotClearFailedAttempts(t *testing.T) {
	h := newInventoryServer()
	for i := range maxFailedAttempts {
		if rec := do(t, h, "/api/v1/stacks", "guess"); rec.Code != http.StatusUnauthorized {
			t.Fatalf("guess %d = %d, want 401", i+1, rec.Code)
		}
		if i == maxFailedAttempts-1 {
			break
		}
		if rec := do(t, h, inventoryPath, testInventoryToken); rec.Code != http.StatusOK {
			t.Fatalf("inventory after %d guesses = %d, want 200", i+1, rec.Code)
		}
	}
	for path, token := range map[string]string{"/api/v1/stacks": "guess", inventoryPath: testInventoryToken} {
		rec := do(t, h, path, token)
		if rec.Code != http.StatusTooManyRequests || rec.Header().Get("Retry-After") == "" {
			t.Errorf("%s after too many guesses = %d, want 429 with Retry-After", path, rec.Code)
		}
	}
}

// Using the token elsewhere is a failed attempt like any wrong token.
func TestInventoryTokenElsewhereCounts(t *testing.T) {
	h := newInventoryServer()
	for range maxFailedAttempts {
		do(t, h, "/api/v1/stacks", testInventoryToken)
	}
	if rec := do(t, h, "/api/v1/stacks", testInventoryToken); rec.Code != http.StatusTooManyRequests {
		t.Errorf("= %d, want 429", rec.Code)
	}
}

// --- contract ----------------------------------------------------------------

// shopInventory is an inventory with every field set.
func shopInventory() inventory.Inventory {
	return inventory.Inventory{
		StartedAt:       time.Date(2026, 1, 15, 8, 30, 0, 0, time.UTC),
		DockerAvailable: true,
		HostID:          "engine",
		HostName:        "docker-host-1",
		Problems:        []stacks.Problem{{Code: stacks.ProblemServicesUnknown, Stack: "shop"}},
		Stacks: []stacks.InventoryStack{{
			Name: "shop", Management: stacks.Managed, Status: stacks.StatusRunning,
			Services: []stacks.Service{{Name: "web", Containers: []docker.Container{{
				ID: strings.Repeat("a1", 32), Name: "shop-web-1", Image: "nginx:1.29",
				State: "running", Status: "Up 2 hours (healthy)", Health: "healthy",
				Labels: map[string]string{"com.example.note": "synthetic-label"},
				Ports:  []docker.Port{{IP: "127.0.0.1", PrivatePort: 80, PublicPort: 8080, Type: "tcp"}},
			}}}},
		}},
	}
}

func getInventory(t *testing.T, r InventoryReader) (Inventory, []byte) {
	t.Helper()
	h := New(Config{Token: testAPIToken, InventoryToken: testInventoryToken, Version: "0.3.0", Inventory: r})
	rec := do(t, h, inventoryPath, testInventoryToken)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", rec.Code, rec.Body)
	}
	body := bytes.Clone(rec.Body.Bytes())
	return decode[Inventory](t, rec), body
}

// fieldsOf returns the paths of all fields in a JSON document, sorted.
func fieldsOf(t *testing.T, body []byte) []string {
	t.Helper()
	var doc any
	if err := json.Unmarshal(body, &doc); err != nil {
		t.Fatal(err)
	}
	found := map[string]bool{}
	var walk func(prefix string, v any)
	walk = func(prefix string, v any) {
		switch v := v.(type) {
		case map[string]any:
			for k, child := range v {
				path := strings.TrimPrefix(prefix+"."+k, ".")
				found[path] = true
				walk(path, child)
			}
		case []any:
			for _, child := range v {
				walk(prefix+"[]", child)
			}
		}
	}
	walk("", doc)
	var out []string
	for path := range found {
		out = append(out, path)
	}
	slices.Sort(out)
	return out
}

// The response has exactly these fields. A new one is a deliberate change
// of the contract: it must not reveal what the contract rules out (Compose
// files, variables, labels, inspect data, paths).
func TestInventoryFields(t *testing.T) {
	_, body := getInventory(t, fakeInventory{inv: shopInventory()})
	want := []string{
		"agentVersion",
		"dockerAvailable",
		"host",
		"host.id",
		"host.name",
		"scan",
		"scan.problems",
		"scan.problems[].code",
		"scan.problems[].stack",
		"scan.startedAt",
		"scan.status",
		"schemaVersion",
		"stacks",
		"stacks[].management",
		"stacks[].name",
		"stacks[].services",
		"stacks[].services[].containers",
		"stacks[].services[].containers[].health",
		"stacks[].services[].containers[].id",
		"stacks[].services[].containers[].image",
		"stacks[].services[].containers[].name",
		"stacks[].services[].containers[].state",
		"stacks[].services[].name",
		"stacks[].status",
	}
	if got := fieldsOf(t, body); !slices.Equal(got, want) {
		t.Errorf("fields:\n got  %q\n want %q", got, want)
	}
}

func TestInventoryContent(t *testing.T) {
	inv, body := getInventory(t, fakeInventory{inv: shopInventory()})
	if inv.SchemaVersion != 1 || inv.AgentVersion != "0.3.0" || !inv.DockerAvailable ||
		*inv.Host.Id != "engine" || *inv.Host.Name != "docker-host-1" {
		t.Errorf("inventory = %+v", inv)
	}
	if inv.Scan.Status != InventoryScanStatusIncomplete || len(inv.Scan.Problems) != 1 ||
		inv.Scan.Problems[0].Code != InventoryProblemCodeServicesUnknown || *inv.Scan.Problems[0].Stack != "shop" {
		t.Errorf("scan = %+v", inv.Scan)
	}
	shop := inv.Stacks[0]
	if shop.Name != "shop" || shop.Management != InventoryManagementManaged || shop.Status != StackStatusRunning {
		t.Errorf("stack = %+v", shop)
	}
	want := InventoryContainer{
		Id: strings.Repeat("a1", 32), Name: "shop-web-1", Image: "nginx:1.29",
		State: InventoryContainerStateRunning, Health: InventoryContainerHealthHealthy,
	}
	if svc := shop.Services[0]; svc.Name != "web" || len(svc.Containers) != 1 || svc.Containers[0] != want {
		t.Errorf("service = %+v", svc)
	}
	checkSchema(t, body)
}

// checkSchema checks a response against the spec.
func checkSchema(t *testing.T, body []byte) {
	t.Helper()
	var doc any
	if err := json.Unmarshal(body, &doc); err != nil {
		t.Fatal(err)
	}
	if err := loadSpec(t).Components.Schemas["Inventory"].Value.VisitJSON(doc); err != nil {
		t.Errorf("the response doesn't match the spec: %v\n%s", err, body)
	}
}

// Values Docker may add don't get through as they are.
func TestInventoryUnknownValues(t *testing.T) {
	inv := shopInventory()
	c := &inv.Stacks[0].Services[0].Containers[0]
	c.State, c.Health = "hibernating", ""
	got, body := getInventory(t, fakeInventory{inv: inv})
	container := got.Stacks[0].Services[0].Containers[0]
	if container.State != InventoryContainerStateUnknown || container.Health != InventoryContainerHealthNone {
		t.Errorf("container = %+v", container)
	}
	checkSchema(t, body)
}

// An empty inventory, a Docker outage and an incomplete scan are told apart.
func TestInventoryScanStatus(t *testing.T) {
	tests := []struct {
		name            string
		lister          fakeLister
		hostErr         error
		composeErr      error
		dirs            []string
		want            InventoryScanStatus
		dockerAvailable bool
		stacks          int
	}{
		{"empty", fakeLister{}, nil, nil, nil, InventoryScanStatusComplete, true, 0},
		{"complete", fakeLister{}, nil, nil, []string{"shop"}, InventoryScanStatusComplete, true, 1},
		{"Docker unavailable", fakeLister{err: errors.New("connection refused")}, errors.New("connection refused"), nil, []string{"shop"},
			InventoryScanStatusDockerUnavailable, false, 1},
		{"Docker unavailable, no stacks", fakeLister{err: errors.New("connection refused")}, errors.New("connection refused"), nil, nil,
			InventoryScanStatusDockerUnavailable, false, 0},
		{"containers not listed", fakeLister{err: errors.New("timeout")}, nil, nil, nil, InventoryScanStatusIncomplete, true, 0},
		{"stack not read", fakeLister{}, nil, errors.New("invalid"), []string{"shop"}, InventoryScanStatusIncomplete, true, 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			for _, name := range tt.dirs {
				writeTestFile(t, filepath.Join(dir, name, "compose.yaml"), "services: {}\n")
			}
			inv, body := getInventory(t, inventory.New(
				newTestManager(t, dir, tt.lister, fakeServices{names: []string{"web"}, err: tt.composeErr}),
				fakeHost{info: docker.Info{ID: "engine", Name: "docker-host-1"}, infoErr: tt.hostErr}))
			if inv.Scan.Status != tt.want || inv.DockerAvailable != tt.dockerAvailable || len(inv.Stacks) != tt.stacks {
				t.Errorf("inventory = %+v", inv)
			}
			if complete := inv.Scan.Status == InventoryScanStatusComplete; complete != (len(inv.Scan.Problems) == 0) {
				t.Errorf("status %s with problems %v", inv.Scan.Status, inv.Scan.Problems)
			}
			for _, field := range []string{`"stacks":[`, `"problems":[`} {
				if !bytes.Contains(body, []byte(field)) {
					t.Errorf("%s isn't a list: %s", field, body)
				}
			}
			checkSchema(t, body)
		})
	}
}

// The examples in the spec are what the agent could answer.
func TestInventoryExamples(t *testing.T) {
	op := loadSpec(t).Paths.Find(inventoryPath).Get
	examples := op.Responses.Status(http.StatusOK).Value.Content["application/json"].Examples
	want := map[string]InventoryScanStatus{
		"complete":          InventoryScanStatusComplete,
		"empty":             InventoryScanStatusComplete,
		"incomplete":        InventoryScanStatusIncomplete,
		"dockerUnavailable": InventoryScanStatusDockerUnavailable,
	}
	if len(examples) != len(want) {
		t.Errorf("%d examples, want %d", len(examples), len(want))
	}
	for name, status := range want {
		ex, ok := examples[name]
		if !ok {
			t.Errorf("no example %q", name)
			continue
		}
		body, err := json.Marshal(ex.Value.Value)
		if err != nil {
			t.Fatal(err)
		}
		dec := json.NewDecoder(bytes.NewReader(body))
		dec.DisallowUnknownFields()
		var inv Inventory
		if err := dec.Decode(&inv); err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		if inv.Scan.Status != status || inv.SchemaVersion != inventorySchemaVersion ||
			inv.DockerAvailable != (status != InventoryScanStatusDockerUnavailable) ||
			(len(inv.Scan.Problems) == 0) != (status == InventoryScanStatusComplete) {
			t.Errorf("%s: %s", name, body)
		}
		checkSchema(t, body)
	}
}

// --- secrets -----------------------------------------------------------------

// fakeLister lists containers as Docker would.
type fakeLister struct {
	containers []docker.Container
	err        error
}

func (f fakeLister) ListComposeContainers(context.Context) ([]docker.Container, error) {
	return f.containers, f.err
}

// fakeServices reads services as Compose would.
type fakeServices struct {
	names []string
	err   error
}

func (f fakeServices) Services(context.Context, compose.Project) ([]string, error) {
	return f.names, f.err
}

func newTestManager(t *testing.T, dir string, l stacks.ContainerLister, s stacks.ServiceLister) *stacks.Manager {
	t.Helper()
	m, err := stacks.New(dir, l, s)
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func writeTestFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

// Whatever a stack, Docker or Compose holds besides the contract's fields
// stays out of the response and the log, also when things fail.
func TestInventoryLeaksNothing(t *testing.T) {
	const composeFile = `services:
  web:
    image: nginx:1.29
    environment:
      SYNTHETIC_NAME: synthetic-compose-value
    labels:
      com.example.synthetic: synthetic-compose-label
    volumes:
      - /srv/synthetic-bind:/data
`
	for _, failing := range []bool{false, true} {
		dir := t.TempDir()
		writeTestFile(t, filepath.Join(dir, "shop", "compose.yaml"), composeFile)
		writeTestFile(t, filepath.Join(dir, "shop", ".env"), "SYNTHETIC_NAME=synthetic-env-value\n")
		lister := fakeLister{containers: []docker.Container{
			{
				ID: strings.Repeat("a1", 32), Name: "shop-web-1", Image: "nginx:1.29", State: "running", Status: "Up (synthetic-status)",
				Labels: map[string]string{
					docker.LabelProject: "shop", docker.LabelService: "web",
					docker.LabelWorkingDir: "/srv/synthetic-dir", docker.LabelConfigFiles: "/srv/synthetic-dir/compose.yaml",
					"com.example.synthetic": "synthetic-label",
				},
				Ports: []docker.Port{{IP: "10.9.8.7", PrivatePort: 80, Type: "tcp"}},
			},
			// A project name that is none can hold anything.
			{ID: "b2", Labels: map[string]string{docker.LabelProject: "Synthetic Project", docker.LabelService: "x"}},
		}}
		services := fakeServices{names: []string{"web"}}
		host := fakeHost{info: docker.Info{ID: "engine", Name: "docker-host-1", KernelVersion: "synthetic-kernel"}}
		if failing {
			lister = fakeLister{err: errors.New("dial unix /run/synthetic.sock: synthetic-docker-error")}
			services = fakeServices{err: errors.New(`line 3: "SYNTHETIC_NAME=synthetic-env-value"`)}
			host = fakeHost{infoErr: errors.New("synthetic-docker-error")}
		}

		var log bytes.Buffer
		h := New(Config{
			Token: testAPIToken, UIToken: testUIToken, InventoryToken: testInventoryToken,
			Version: "0.3.0", Logger: slog.New(slog.NewTextHandler(&log, &slog.HandlerOptions{Level: slog.LevelDebug})),
			Inventory: inventory.New(newTestManager(t, dir, lister, services), host),
		})
		var out strings.Builder
		rec := do(t, h, inventoryPath, testInventoryToken)
		if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"shop"`) {
			t.Fatalf("inventory = %d %s", rec.Code, rec.Body)
		}
		out.WriteString(rec.Body.String())
		// Refused requests, with a wrong token and with the right one in
		// the wrong place.
		for path, token := range map[string]string{inventoryPath: "synthetic-wrong-token", "/api/v1/stacks": testInventoryToken} {
			rec := do(t, h, path, token)
			if rec.Code != http.StatusUnauthorized {
				t.Fatalf("%s = %d", path, rec.Code)
			}
			out.WriteString(rec.Body.String())
		}
		out.WriteString(log.String())

		for _, secret := range []string{
			"synthetic", "SYNTHETIC", "Synthetic", "10.9.8.7", "/srv", dir, "compose.yaml", ".env",
			"environment", "labels", testAPIToken, testUIToken, testInventoryToken,
		} {
			if strings.Contains(out.String(), secret) {
				t.Errorf("failing = %v: %q got out:\n%s", failing, secret, out.String())
			}
		}
	}
}

// If the inventory can't be read at all, the client learns only that.
func TestInventoryInternalError(t *testing.T) {
	h := New(Config{InventoryToken: testInventoryToken, Inventory: fakeInventory{err: errors.New("synthetic /srv/secret")}})
	rec := do(t, h, inventoryPath, testInventoryToken)
	if rec.Code != http.StatusInternalServerError || strings.Contains(rec.Body.String(), "synthetic") {
		t.Errorf("= %d %s", rec.Code, rec.Body)
	}
}

// --- stable keys -------------------------------------------------------------

// An update recreates containers: the ID changes, the service doesn't.
func TestInventoryRecreatedContainer(t *testing.T) {
	inv := shopInventory()
	before, _ := getInventory(t, fakeInventory{inv: inv})
	newID := strings.Repeat("c3", 32)
	inv.Stacks[0].Services[0].Containers[0].ID = newID
	after, _ := getInventory(t, fakeInventory{inv: inv})

	if before.Stacks[0].Name != after.Stacks[0].Name || before.Stacks[0].Services[0].Name != after.Stacks[0].Services[0].Name {
		t.Errorf("stack and service changed: %+v, then %+v", before.Stacks, after.Stacks)
	}
	was, is := before.Stacks[0].Services[0].Containers[0], after.Stacks[0].Services[0].Containers[0]
	if was.Id == is.Id || is.Id != newID {
		t.Errorf("container ID = %s, then %s", was.Id, is.Id)
	}
}
