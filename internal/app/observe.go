package app

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/getloopscale/loop-sandbox/internal/domain"
	"github.com/getloopscale/loop-sandbox/internal/runtime"
)

// Errors of the sandbox log and metrics use cases. The API maps them to 501.
var (
	ErrLogsUnsupported    = errors.New("sandbox logs not supported by this runtime")
	ErrMetricsUnsupported = errors.New("sandbox metrics not supported by this runtime")
)

// MaxLogsWait is the longest a read of sandbox logs may wait.
const MaxLogsWait = 30 * time.Second

// SandboxLogs returns what the background processes of the actor's sandbox wrote
// after the cursor, waiting up to wait for some when there is none yet.
func (s *Service) SandboxLogs(ctx context.Context, actor Actor, sandboxID string, after int64, wait time.Duration) (*runtime.SandboxLogs, error) {
	if _, err := s.ownedSandbox(ctx, actor, sandboxID); err != nil {
		return nil, err
	}
	ld, ok := s.driver.(runtime.LogsDriver)
	if !ok || !s.supports(runtime.CapLogs) {
		return nil, ErrLogsUnsupported
	}
	if after < 0 {
		return nil, &domain.ValidationError{Field: "after", Reason: "must not be negative"}
	}
	if wait < 0 || wait > MaxLogsWait {
		return nil, &domain.ValidationError{Field: "wait_ms", Reason: "must be between 0 and 30000"}
	}
	logs, err := ld.SandboxLogs(ctx, runtime.SandboxID(sandboxID), after, wait)
	if err != nil {
		return nil, s.runtimeErrUnlessGone(ctx, actor, sandboxID, err)
	}
	return logs, nil
}

// SandboxMetrics returns the CPU and memory use of the actor's sandbox.
func (s *Service) SandboxMetrics(ctx context.Context, actor Actor, sandboxID string) (*runtime.SandboxMetrics, error) {
	if _, err := s.ownedSandbox(ctx, actor, sandboxID); err != nil {
		return nil, err
	}
	md, ok := s.driver.(runtime.MetricsDriver)
	if !ok || !s.supports(runtime.CapMetrics) {
		return nil, ErrMetricsUnsupported
	}
	m, err := md.SandboxMetrics(ctx, runtime.SandboxID(sandboxID))
	if err != nil {
		return nil, s.runtimeErrUnlessGone(ctx, actor, sandboxID, err)
	}
	return m, nil
}

// runtimeErrUnlessGone maps a driver error for a read of a sandbox's output. When
// the driver failed because the sandbox was destroyed during the call, the agent's
// error is a side effect of the teardown, so the answer is the one for any sandbox
// that is gone. The destroy stores the destroyed state before the teardown starts,
// on whichever API replica runs it, so a read that failed because of the teardown
// finds the record either marked destroyed or deleted (#52, #57).
func (s *Service) runtimeErrUnlessGone(ctx context.Context, actor Actor, sandboxID string, err error) error {
	mapped := s.mapRuntimeErr(err)
	if ctx.Err() != nil {
		return mapped // the caller left; a re-check on a dead context proves nothing
	}
	sb, getErr := s.ownedSandbox(ctx, actor, sandboxID)
	if errors.Is(getErr, domain.ErrNotFound) || (getErr == nil && sb.State == domain.StateDestroyed) {
		return fmt.Errorf("sandbox %s is gone: %w", sandboxID, domain.ErrNotFound)
	}
	return mapped
}
