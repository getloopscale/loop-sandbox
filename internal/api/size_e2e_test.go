//go:build fakedriver

package api_test

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/getloopscale/loop-sandbox/internal/api"
	"github.com/getloopscale/loop-sandbox/internal/app"
	"github.com/getloopscale/loop-sandbox/internal/auth"
	"github.com/getloopscale/loop-sandbox/internal/clock"
	"github.com/getloopscale/loop-sandbox/internal/persistence/memory"
	"github.com/getloopscale/loop-sandbox/internal/runtime"
	"github.com/getloopscale/loop-sandbox/internal/runtime/fake"
)

// createRecorder is a driver that remembers the create requests it was given.
type createRecorder struct {
	*fake.Driver
	creates map[runtime.SandboxID]runtime.CreateRequest
}

func (d *createRecorder) Create(ctx context.Context, req runtime.CreateRequest) (*runtime.Sandbox, error) {
	d.creates[req.SandboxID] = req
	return d.Driver.Create(ctx, req)
}

func newSizeServer() (http.Handler, *createRecorder) {
	driver := &createRecorder{Driver: fake.New(), creates: map[runtime.SandboxID]runtime.CreateRequest{}}
	svc := app.NewService(memory.New(), driver, clock.Fixed{T: time.Unix(0, 0).UTC()},
		api.PrefixedIDGen{Prefix: "sbx_"}, noAudit{}, nil, nil)
	svc.SetSandboxSizeLimits(4, 4096)
	return api.NewRouter(api.NewHandler(svc, memory.NewIdempotency()), auth.Middleware(stubAuth{}), nil), driver
}

type sizedSandboxJSON struct {
	ID       string `json:"id"`
	CPUCount int    `json:"cpu_count"`
	MemoryMB int    `json:"memory_mb"`
}

func TestCreateWithASizePassesItToTheDriverAndReturnsIt(t *testing.T) {
	srv, driver := newSizeServer()

	created := decode[sizedSandboxJSON](t, post(srv, "key-a", `{"image":"busybox:latest","cpu_count":2,"memory_mb":1024}`), http.StatusCreated)

	if created.CPUCount != 2 || created.MemoryMB != 1024 {
		t.Errorf("create response = %+v, want cpu_count 2 and memory_mb 1024", created)
	}
	req := driver.creates[runtime.SandboxID(created.ID)]
	if req.CPUNanos != 2_000_000_000 || req.MemoryBytes != 1<<30 {
		t.Errorf("the driver received CPUNanos=%d MemoryBytes=%d, want 2e9 and 1 GiB", req.CPUNanos, req.MemoryBytes)
	}
	fetched := decode[sizedSandboxJSON](t, doGet(srv, created.ID, "key-a"), http.StatusOK)
	if fetched.CPUCount != 2 || fetched.MemoryMB != 1024 {
		t.Errorf("GET = %+v, want cpu_count 2 and memory_mb 1024", fetched)
	}
}

func TestCreateWithoutASizeLeavesItToTheDriver(t *testing.T) {
	srv, driver := newSizeServer()

	created := decode[sizedSandboxJSON](t, post(srv, "key-a", `{"image":"busybox:latest"}`), http.StatusCreated)

	if req := driver.creates[runtime.SandboxID(created.ID)]; req.CPUNanos != 0 || req.MemoryBytes != 0 {
		t.Errorf("the driver received CPUNanos=%d MemoryBytes=%d, want both unset", req.CPUNanos, req.MemoryBytes)
	}
}

func TestCreateWithASizeOutsideTheLimitsIs400AndCreatesNothing(t *testing.T) {
	srv, driver := newSizeServer()

	for name, body := range map[string]string{
		"more vCPUs than the limit":  `{"image":"busybox:latest","cpu_count":5}`,
		"negative vCPUs":             `{"image":"busybox:latest","cpu_count":-1}`,
		"more memory than the limit": `{"image":"busybox:latest","memory_mb":4097}`,
		"less memory than the floor": `{"image":"busybox:latest","memory_mb":64}`,
		"a size with a snapshot":     `{"snapshot":"snap_1","cpu_count":2}`,
	} {
		rec := post(srv, "key-a", body)
		if rec.Code != http.StatusBadRequest {
			t.Errorf("%s: status %d, want 400: %s", name, rec.Code, rec.Body.String())
		}
	}
	if len(driver.creates) != 0 {
		t.Errorf("the driver was asked to create %d sandboxes, want none", len(driver.creates))
	}
}
