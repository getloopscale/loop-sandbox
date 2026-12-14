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

// stoppedDriver answers every exec the way the container driver does when the sandbox's
// container has exited.
type stoppedDriver struct{ *fake.Driver }

func (stoppedDriver) Exec(context.Context, runtime.SandboxID, runtime.ExecRequest) (*runtime.ExecResult, error) {
	return nil, runtime.ErrSandboxNotRunning
}

// #22: an exec on a sandbox whose container exited answered 500 internal_error. It is a
// state conflict, which the API answers with 409.
func TestExec_on_a_sandbox_whose_container_exited_is_a_state_conflict(t *testing.T) {
	ctx := context.Background()
	svc := app.NewService(memory.New(), stoppedDriver{fake.New()}, clock.Fixed{T: time.Unix(0, 0).UTC()}, &seqIDs{}, &fakeAudit{}, nil, nil)
	sb, err := svc.CreateSandbox(ctx, actorA, "", time.Hour)
	if err != nil {
		t.Fatalf("CreateSandbox: %v", err)
	}

	_, err = svc.Exec(ctx, actorA, sb.ID, runtime.ExecRequest{Cmd: []string{"true"}})

	if !errors.Is(err, domain.ErrInvalidTransition) {
		t.Fatalf("Exec = %v, want a wrapped domain.ErrInvalidTransition", err)
	}
}
