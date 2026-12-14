//go:build fakedriver

package reconcile_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/getloopscale/loop-sandbox/internal/app"
	"github.com/getloopscale/loop-sandbox/internal/clock"
	"github.com/getloopscale/loop-sandbox/internal/domain"
	"github.com/getloopscale/loop-sandbox/internal/persistence/memory"
	"github.com/getloopscale/loop-sandbox/internal/reconcile"
	"github.com/getloopscale/loop-sandbox/internal/runtime"
	"github.com/getloopscale/loop-sandbox/internal/runtime/fake"
)

type oneID struct{ id string }

func (o oneID) New() string { return o.id }

// teardownDriver holds a teardown open until the test releases it, and fails a logs read
// with the agent's EOF once the teardown began, the way the container driver does.
type teardownDriver struct {
	*fake.Driver
	began   chan struct{}
	release chan struct{}
}

func (d *teardownDriver) Destroy(ctx context.Context, id runtime.SandboxID) error {
	close(d.began)
	<-d.release
	return d.Driver.Destroy(ctx, id)
}

func (d *teardownDriver) SandboxLogs(context.Context, runtime.SandboxID, int64, time.Duration) (*runtime.SandboxLogs, error) {
	<-d.began
	return nil, errors.New("agent logs: EOF ()")
}

// A logs read on the API that races the reconciler's teardown of an expired sandbox must
// answer not-found, as it does when the API runs the destroy (#57). The reconciler takes
// no API lock, so only the stored state can tell the read the sandbox is going away.
func TestHandleJob_logs_read_racing_a_ttl_expiry_is_not_found(t *testing.T) {
	ctx := context.Background()
	t0 := time.Unix(1000, 0).UTC()
	store := memory.New()
	drv := &teardownDriver{Driver: fake.New(), began: make(chan struct{}), release: make(chan struct{})}
	actor := app.Actor{TenantID: "tenant-a", KeyID: "key-a"}
	api := app.NewService(store, drv, clock.Fixed{T: t0}, oneID{"sb-ttl"}, &fakeAudit{}, nil, nil)
	sb, err := api.CreateSandbox(ctx, actor, "", time.Minute)
	if err != nil {
		t.Fatalf("CreateSandbox: %v", err)
	}
	rec := reconcile.New(store, drv, &fakeAudit{}, clock.Fixed{T: t0.Add(2 * time.Minute)}, quiet())
	q := newFakeQueue()
	if n, err := rec.EnqueueExpired(ctx, q); err != nil || n != 1 {
		t.Fatalf("EnqueueExpired = %d, %v; want 1 job", n, err)
	}
	handled := make(chan error, 1)
	go func() { handled <- rec.HandleJob(ctx, q.jobs[0]) }()

	_, err = api.SandboxLogs(ctx, actor, sb.ID, 0, 0)
	close(drv.release) // the teardown ends only after the read answered

	if !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("SandboxLogs = %v, want a wrapped domain.ErrNotFound", err)
	}
	if err := <-handled; err != nil {
		t.Fatalf("HandleJob: %v", err)
	}
}

// failingTeardownDriver cannot tear a sandbox down.
type failingTeardownDriver struct{ *fake.Driver }

func (failingTeardownDriver) Destroy(context.Context, runtime.SandboxID) error {
	return errors.New("runtime unavailable")
}

// The reconciler saves the destroyed state before the teardown (#60). When the teardown
// fails the sandbox may still run, so it keeps its state and the job is retried.
func TestHandleJob_failed_teardown_keeps_the_previous_state(t *testing.T) {
	ctx := context.Background()
	t0 := time.Unix(1000, 0).UTC()
	repo := memory.New()
	makeExpired(repo, "sb-exp", "tenant-a", t0)
	rec := reconcile.New(repo, failingTeardownDriver{Driver: fake.New()}, &fakeAudit{}, clock.Fixed{T: t0.Add(2 * time.Minute)}, quiet())
	q := newFakeQueue()
	if _, err := rec.EnqueueExpired(ctx, q); err != nil || len(q.jobs) != 1 {
		t.Fatalf("EnqueueExpired: %v, jobs %d", err, len(q.jobs))
	}

	if err := rec.HandleJob(ctx, q.jobs[0]); err == nil {
		t.Fatal("HandleJob = nil, want the driver error so the job is retried")
	}

	got, err := repo.Get(ctx, "tenant-a", "sb-exp")
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if got.State != domain.StateRunning {
		t.Fatalf("state after a failed teardown = %q, want %q", got.State, domain.StateRunning)
	}
}
