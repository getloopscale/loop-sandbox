//go:build fakedriver

package app_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/getloopscale/loop-sandbox/internal/app"
	"github.com/getloopscale/loop-sandbox/internal/clock"
	"github.com/getloopscale/loop-sandbox/internal/domain"
	"github.com/getloopscale/loop-sandbox/internal/persistence/memory"
	"github.com/getloopscale/loop-sandbox/internal/runtime"
	"github.com/getloopscale/loop-sandbox/internal/runtime/fake"
)

// agentLogsDriver answers a logs read the way the container driver does while the
// sandbox is torn down: onLogs runs first (the delete lands mid-call), then the
// agent's error comes back as a plain string.
type agentLogsDriver struct {
	*fake.Driver
	onLogs func()
}

func (d *agentLogsDriver) SandboxLogs(context.Context, runtime.SandboxID, int64, time.Duration) (*runtime.SandboxLogs, error) {
	if d.onLogs != nil {
		d.onLogs()
	}
	return nil, errors.New("agent logs: EOF ()")
}

// #52: a logs read that raced the destroy of its sandbox answered 500
// internal_error. The sandbox is gone, so it is a not-found, like any other read.
func TestSandboxLogs_racing_a_destroy_is_not_found(t *testing.T) {
	ctx := context.Background()
	drv := &agentLogsDriver{Driver: fake.New()}
	svc := app.NewService(memory.New(), drv, clock.Fixed{T: time.Unix(0, 0).UTC()}, &seqIDs{}, &fakeAudit{}, nil, nil)
	sb, err := svc.CreateSandbox(ctx, actorA, "", time.Hour)
	if err != nil {
		t.Fatalf("CreateSandbox: %v", err)
	}
	drv.onLogs = func() {
		if err := svc.DestroySandbox(ctx, actorA, sb.ID); err != nil {
			t.Errorf("DestroySandbox: %v", err)
		}
	}

	_, err = svc.SandboxLogs(ctx, actorA, sb.ID, 0, 0)

	if !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("SandboxLogs = %v, want a wrapped domain.ErrNotFound", err)
	}
}

// The re-check must not hide a real agent failure: the sandbox still exists here.
func TestSandboxLogs_agent_error_on_a_live_sandbox_stays_an_error(t *testing.T) {
	ctx := context.Background()
	svc := app.NewService(memory.New(), &agentLogsDriver{Driver: fake.New()}, clock.Fixed{T: time.Unix(0, 0).UTC()}, &seqIDs{}, &fakeAudit{}, nil, nil)
	sb, err := svc.CreateSandbox(ctx, actorA, "", time.Hour)
	if err != nil {
		t.Fatalf("CreateSandbox: %v", err)
	}

	_, err = svc.SandboxLogs(ctx, actorA, sb.ID, 0, 0)

	if err == nil || errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("SandboxLogs = %v, want the agent error, not a not-found", err)
	}
}

// destroyWindowDriver tears a sandbox down the way the container driver does: the
// teardown begins, the agent drops the connection, and only later does Destroy
// return, while the sandbox record is still stored.
type destroyWindowDriver struct {
	*fake.Driver
	began   chan struct{}
	release chan struct{}
}

func (d *destroyWindowDriver) Destroy(ctx context.Context, id runtime.SandboxID) error {
	close(d.began)
	<-d.release
	return d.Driver.Destroy(ctx, id)
}

func (d *destroyWindowDriver) SandboxLogs(context.Context, runtime.SandboxID, int64, time.Duration) (*runtime.SandboxLogs, error) {
	<-d.began // the destroy holds the sandbox and its record is still stored
	time.AfterFunc(50*time.Millisecond, func() { close(d.release) })
	return nil, errors.New("agent logs: EOF ()")
}

// #52: the destroy removes the container before the record, so a logs read can fail
// while the record is still stored. It must still answer not-found.
func TestSandboxLogs_failing_while_the_destroy_is_in_progress_is_not_found(t *testing.T) {
	ctx := context.Background()
	drv := &destroyWindowDriver{Driver: fake.New(), began: make(chan struct{}), release: make(chan struct{})}
	svc := app.NewService(memory.New(), drv, clock.Fixed{T: time.Unix(0, 0).UTC()}, &seqIDs{}, &fakeAudit{}, nil, nil)
	sb, err := svc.CreateSandbox(ctx, actorA, "", time.Hour)
	if err != nil {
		t.Fatalf("CreateSandbox: %v", err)
	}
	destroyed := make(chan error, 1)
	go func() { destroyed <- svc.DestroySandbox(ctx, actorA, sb.ID) }()

	_, err = svc.SandboxLogs(ctx, actorA, sb.ID, 0, 0)

	if !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("SandboxLogs = %v, want a wrapped domain.ErrNotFound", err)
	}
	if err := <-destroyed; err != nil {
		t.Fatalf("DestroySandbox: %v", err)
	}
}

// agentMetricsDriver answers a metrics read the way the container driver does while
// the sandbox is torn down: onMetrics runs first, then the agent's error comes back.
type agentMetricsDriver struct {
	*fake.Driver
	onMetrics func()
}

func (d *agentMetricsDriver) SandboxMetrics(context.Context, runtime.SandboxID) (*runtime.SandboxMetrics, error) {
	if d.onMetrics != nil {
		d.onMetrics()
	}
	return nil, errors.New("agent metrics: EOF ()")
}

// #52: a metrics read that raced the destroy of its sandbox answered 500, like logs.
func TestSandboxMetrics_racing_a_destroy_is_not_found(t *testing.T) {
	ctx := context.Background()
	drv := &agentMetricsDriver{Driver: fake.New()}
	svc := app.NewService(memory.New(), drv, clock.Fixed{T: time.Unix(0, 0).UTC()}, &seqIDs{}, &fakeAudit{}, nil, nil)
	sb, err := svc.CreateSandbox(ctx, actorA, "", time.Hour)
	if err != nil {
		t.Fatalf("CreateSandbox: %v", err)
	}
	drv.onMetrics = func() {
		if err := svc.DestroySandbox(ctx, actorA, sb.ID); err != nil {
			t.Errorf("DestroySandbox: %v", err)
		}
	}

	_, err = svc.SandboxMetrics(ctx, actorA, sb.ID)

	if !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("SandboxMetrics = %v, want a wrapped domain.ErrNotFound", err)
	}
}

// replicaDestroyDriver stands for the one runtime that every API replica drives. Its
// Destroy holds the teardown open until the test releases it, and its logs read fails
// with the agent's EOF once the teardown began, the way the container driver does.
type replicaDestroyDriver struct {
	*fake.Driver
	began   chan struct{}
	release chan struct{}
}

func (d *replicaDestroyDriver) Destroy(ctx context.Context, id runtime.SandboxID) error {
	close(d.began)
	<-d.release
	return d.Driver.Destroy(ctx, id)
}

func (d *replicaDestroyDriver) SandboxLogs(context.Context, runtime.SandboxID, int64, time.Duration) (*runtime.SandboxLogs, error) {
	<-d.began
	return nil, errors.New("agent logs: EOF ()")
}

// #57: with two API replicas, the destroy runs on one and the logs read on the other,
// so a lock inside one process orders nothing. The read fails while the record is
// still stored and must answer not-found all the same.
func TestSandboxLogs_racing_a_destroy_on_another_replica_is_not_found(t *testing.T) {
	ctx := context.Background()
	store := memory.New()
	drv := &replicaDestroyDriver{Driver: fake.New(), began: make(chan struct{}), release: make(chan struct{})}
	replicaA := app.NewService(store, drv, clock.Fixed{T: time.Unix(0, 0).UTC()}, &seqIDs{}, &fakeAudit{}, nil, nil)
	replicaB := app.NewService(store, drv, clock.Fixed{T: time.Unix(0, 0).UTC()}, &seqIDs{}, &fakeAudit{}, nil, nil)
	sb, err := replicaA.CreateSandbox(ctx, actorA, "", time.Hour)
	if err != nil {
		t.Fatalf("CreateSandbox: %v", err)
	}
	destroyed := make(chan error, 1)
	go func() { destroyed <- replicaB.DestroySandbox(ctx, actorA, sb.ID) }()

	_, err = replicaA.SandboxLogs(ctx, actorA, sb.ID, 0, 0)
	close(drv.release) // the teardown on replica B ends only after the read answered

	if !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("SandboxLogs on replica A = %v, want a wrapped domain.ErrNotFound", err)
	}
	if err := <-destroyed; err != nil {
		t.Fatalf("DestroySandbox on replica B: %v", err)
	}
}

// failingDestroyDriver cannot tear a sandbox down.
type failingDestroyDriver struct{ *fake.Driver }

func (failingDestroyDriver) Destroy(context.Context, runtime.SandboxID) error {
	return errors.New("runtime unavailable")
}

// The destroy stores the destroyed state before the teardown (#57). When the teardown
// fails the sandbox may still run, so it must keep the state it had.
func TestDestroySandbox_failed_teardown_keeps_the_previous_state(t *testing.T) {
	ctx := context.Background()
	svc := app.NewService(memory.New(), failingDestroyDriver{Driver: fake.New()}, clock.Fixed{T: time.Unix(0, 0).UTC()}, &seqIDs{}, &fakeAudit{}, nil, nil)
	sb, err := svc.CreateSandbox(ctx, actorA, "", time.Hour)
	if err != nil {
		t.Fatalf("CreateSandbox: %v", err)
	}

	if err := svc.DestroySandbox(ctx, actorA, sb.ID); err == nil {
		t.Fatal("DestroySandbox = nil, want the driver error")
	}

	got, err := svc.GetSandbox(ctx, actorA, sb.ID)
	if err != nil {
		t.Fatalf("GetSandbox: %v", err)
	}
	if got.State != domain.StateRunning {
		t.Fatalf("state after a failed destroy = %q, want %q", got.State, domain.StateRunning)
	}
}
