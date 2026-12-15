//go:build fakedriver

package app_test

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/getloopscale/loop-sandbox/internal/app"
	"github.com/getloopscale/loop-sandbox/internal/clock"
	"github.com/getloopscale/loop-sandbox/internal/domain"
	"github.com/getloopscale/loop-sandbox/internal/persistence/memory"
	"github.com/getloopscale/loop-sandbox/internal/runtime"
	"github.com/getloopscale/loop-sandbox/internal/runtime/fake"
)

// execRecorder is a driver that remembers the last exec request it was given.
type execRecorder struct {
	*fake.Driver
	last runtime.ExecRequest
}

func (d *execRecorder) Exec(ctx context.Context, id runtime.SandboxID, req runtime.ExecRequest) (*runtime.ExecResult, error) {
	d.last = req
	return d.Driver.Exec(ctx, id, req)
}

func newRecordingService() (*app.Service, *execRecorder) {
	driver := &execRecorder{Driver: fake.New()}
	svc := app.NewService(memory.New(), driver, clock.Fixed{T: time.Unix(0, 0).UTC()}, &seqIDs{}, &fakeAudit{}, nil, nil)
	return svc, driver
}

func TestExecReceivesTheSandboxEnv(t *testing.T) {
	svc, driver := newRecordingService()
	ctx := context.Background()
	sb, err := svc.CreateSandboxFromSpec(ctx, actorA, app.SandboxSpec{Env: map[string]string{"MODE": "test", "REGION": "eu"}})
	if err != nil {
		t.Fatalf("create: %v", err)
	}

	if _, err := svc.Exec(ctx, actorA, sb.ID, runtime.ExecRequest{Cmd: []string{"true"}}); err != nil {
		t.Fatalf("exec: %v", err)
	}

	if want := map[string]string{"MODE": "test", "REGION": "eu"}; !reflect.DeepEqual(driver.last.Env, want) {
		t.Errorf("driver saw env %v, want %v", driver.last.Env, want)
	}
}

func TestExecEnvWinsOverTheSandboxEnv(t *testing.T) {
	svc, driver := newRecordingService()
	ctx := context.Background()
	sb, err := svc.CreateSandboxFromSpec(ctx, actorA, app.SandboxSpec{Env: map[string]string{"MODE": "test", "REGION": "eu"}})
	if err != nil {
		t.Fatalf("create: %v", err)
	}

	_, err = svc.Exec(ctx, actorA, sb.ID, runtime.ExecRequest{Cmd: []string{"true"}, Env: map[string]string{"MODE": "override", "EXTRA": "1"}})
	if err != nil {
		t.Fatalf("exec: %v", err)
	}

	want := map[string]string{"MODE": "override", "REGION": "eu", "EXTRA": "1"}
	if !reflect.DeepEqual(driver.last.Env, want) {
		t.Errorf("driver saw env %v, want %v", driver.last.Env, want)
	}
}

func TestExecWithAnInvalidEnvNameNeverReachesTheDriver(t *testing.T) {
	svc, driver := newRecordingService()
	ctx := context.Background()
	sb, err := svc.CreateSandbox(ctx, actorA, "", time.Minute)
	if err != nil {
		t.Fatalf("create: %v", err)
	}

	_, err = svc.Exec(ctx, actorA, sb.ID, runtime.ExecRequest{Cmd: []string{"true"}, Env: map[string]string{"A=B": "x"}})

	if !errors.Is(err, domain.ErrInvalidArgument) {
		t.Errorf("exec err = %v, want ErrInvalidArgument", err)
	}
	if driver.last.Cmd != nil {
		t.Errorf("driver ran %v for a rejected request", driver.last.Cmd)
	}
}

func TestCreateFromSpecRejectsTemplateWithGPU(t *testing.T) {
	svc, _ := newRecordingService()

	_, err := svc.CreateSandboxFromSpec(context.Background(), actorA, app.SandboxSpec{Template: "tpl_1", GPU: "a10"})

	var verr *domain.ValidationError
	if !errors.As(err, &verr) || verr.Field != "template" {
		t.Errorf("err = %v, want a ValidationError on field template", err)
	}
}

func TestSetSandboxTTLRecordsAnAuditEvent(t *testing.T) {
	svc, _, aud := newService()
	ctx := context.Background()
	sb, err := svc.CreateSandbox(ctx, actorA, "", time.Minute)
	if err != nil {
		t.Fatalf("create: %v", err)
	}

	if _, err := svc.SetSandboxTTL(ctx, actorA, sb.ID, 10*time.Minute); err != nil {
		t.Fatalf("SetSandboxTTL: %v", err)
	}

	if got := aud.last(); got.action != "sandbox.set_ttl" || got.resourceID != sb.ID || got.tenantID != actorA.TenantID {
		t.Errorf("last audit event = %+v, want sandbox.set_ttl on %s", got, sb.ID)
	}
}

// newNetworkService returns a service over a runtime that enforces outbound rules.
func newNetworkService() *app.Service {
	return app.NewService(memory.New(), fake.New().EnableNetwork(), clock.Fixed{T: time.Unix(0, 0).UTC()}, &seqIDs{}, &fakeAudit{}, nil, nil)
}

// A template is a name for an image, so the outbound rules of the request apply
// to it like to any other sandbox. Refusing the pair made
// Sandbox.create('python', { allowInternetAccess: false }) fail in the SDK.
func TestCreateFromSpecAcceptsATemplateWithNetworkRules(t *testing.T) {
	svc := newNetworkService()
	policy := runtime.NetworkPolicy{DenyOut: []string{"0.0.0.0/0"}}

	sb, err := svc.CreateSandboxFromSpec(context.Background(), actorA, app.SandboxSpec{Template: "python", Network: &policy})

	if err != nil {
		t.Fatalf("CreateSandboxFromSpec: %v", err)
	}
	if len(sb.NetworkDenyOut) != 1 || sb.NetworkDenyOut[0] != "0.0.0.0/0" {
		t.Errorf("deny rules of the sandbox = %v, want the rules of the request", sb.NetworkDenyOut)
	}
}

func TestCreateFromSpecStillRejectsASnapshotWithNetworkRules(t *testing.T) {
	svc := newNetworkService()
	policy := runtime.NetworkPolicy{DenyOut: []string{"0.0.0.0/0"}}

	_, err := svc.CreateSandboxFromSpec(context.Background(), actorA, app.SandboxSpec{Snapshot: "snap_1", Network: &policy})

	var verr *domain.ValidationError
	if !errors.As(err, &verr) || verr.Field != "network" {
		t.Errorf("err = %v, want a ValidationError on field network", err)
	}
}

func TestDeleteFileRefusesTheWorkspaceRoot(t *testing.T) {
	svc, _ := newRecordingService()
	sb, err := svc.CreateSandboxFromSpec(context.Background(), actorA, app.SandboxSpec{})
	if err != nil {
		t.Fatalf("create: %v", err)
	}

	err = svc.DeleteFile(context.Background(), actorA, sb.ID, "/workspace")

	var verr *domain.ValidationError
	if !errors.As(err, &verr) || verr.Field != "path" {
		t.Errorf("err = %v, want a ValidationError on field path", err)
	}
}

// refusingImages is a runtime that runs no image at all.
type refusingImages struct{ runtime.Driver }

func (refusingImages) Create(context.Context, runtime.CreateRequest) (*runtime.Sandbox, error) {
	return nil, runtime.ErrImageNotAllowed
}

// The API answered "invalid argument" for an image outside the catalog, which is
// what a caller gets for passing a template name in "image".
func TestCreateWithAnImageTheRuntimeRefusesNamesTheImageAndTheWayOut(t *testing.T) {
	svc := app.NewService(memory.New(), refusingImages{Driver: fake.New()}, clock.Fixed{T: time.Unix(0, 0).UTC()}, &seqIDs{}, &fakeAudit{}, nil, nil)

	_, err := svc.CreateSandboxFromSpec(context.Background(), actorA, app.SandboxSpec{Image: "python"})

	var verr *domain.ValidationError
	if !errors.As(err, &verr) || verr.Field != "image" {
		t.Fatalf("err = %v, want a ValidationError on field image", err)
	}
	for _, want := range []string{`"python"`, "template"} {
		if !strings.Contains(verr.Reason, want) {
			t.Errorf("reason = %q, want it to mention %s", verr.Reason, want)
		}
	}
}

// The runtime gives a fork its parent's outbound rules, so the fork's record
// carries them too: the rules a sandbox reports are the ones in force.
func TestAForkReportsTheNetworkRulesOfItsParent(t *testing.T) {
	svc := newNetworkService()
	policy := runtime.NetworkPolicy{AllowOut: []string{"example.com"}, DenyOut: []string{"0.0.0.0/0"}}
	parent, err := svc.CreateSandboxFromSpec(context.Background(), actorA, app.SandboxSpec{Network: &policy})
	if err != nil {
		t.Fatalf("create: %v", err)
	}

	forks, err := svc.ForkSandboxes(context.Background(), actorA, parent.ID, 1)

	if err != nil || len(forks) != 1 {
		t.Fatalf("ForkSandboxes = %v, %v", forks, err)
	}
	if got := forks[0]; len(got.NetworkAllowOut) != 1 || got.NetworkAllowOut[0] != "example.com" || len(got.NetworkDenyOut) != 1 {
		t.Errorf("fork rules = allow %v deny %v, want the parent's", got.NetworkAllowOut, got.NetworkDenyOut)
	}
}

func TestAForkReportsTheSizeOfItsParent(t *testing.T) {
	svc := newNetworkService()
	parent, err := svc.CreateSandboxFromSpec(context.Background(), actorA, app.SandboxSpec{CPUCount: 2, MemoryMB: 1024})
	if err != nil {
		t.Fatalf("create: %v", err)
	}

	forks, err := svc.ForkSandboxes(context.Background(), actorA, parent.ID, 1)

	if err != nil || len(forks) != 1 {
		t.Fatalf("ForkSandboxes = %v, %v", forks, err)
	}
	if got := forks[0]; got.CPUCount != 2 || got.MemoryMB != 1024 {
		t.Errorf("fork size = %d vCPUs and %d MiB, want the parent's 2 and 1024", got.CPUCount, got.MemoryMB)
	}
}
