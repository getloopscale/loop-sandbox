//go:build fakedriver

package reconcile_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/getloopscale/loop-sandbox/internal/clock"
	"github.com/getloopscale/loop-sandbox/internal/domain"
	"github.com/getloopscale/loop-sandbox/internal/persistence/memory"
	"github.com/getloopscale/loop-sandbox/internal/reconcile"
	"github.com/getloopscale/loop-sandbox/internal/runtime/fake"
)

// A destroy saves the sandbox as destroyed before the driver teardown (#59, #61). When the
// process dies between the two, the record stays destroyed while the container still runs.
// The TTL loop must still find it and finish the teardown, or the container is never
// reaped (#65).
func TestHandleJob_finishes_a_destroy_whose_process_died_before_the_teardown(t *testing.T) {
	ctx := context.Background()
	t0 := time.Unix(1000, 0).UTC()
	repo := memory.New()
	saveRunning(t, repo, "sb-stranded", "tenant-a", t0) // TTL of one hour
	sb, err := repo.Get(ctx, "tenant-a", "sb-stranded")
	if err != nil {
		t.Fatal(err)
	}
	if err := sb.TransitionTo(domain.StateDestroyed, t0); err != nil {
		t.Fatal(err)
	}
	if err := repo.Save(ctx, sb); err != nil { // the destroy stopped here
		t.Fatal(err)
	}
	drv := &orphanDriver{Driver: fake.New()}
	rec := reconcile.New(repo, drv, &fakeAudit{}, clock.Fixed{T: t0.Add(2 * time.Hour)}, quiet())
	q := newFakeQueue()

	n, err := rec.EnqueueExpired(ctx, q)
	if err != nil || n != 1 {
		t.Fatalf("EnqueueExpired = %d, %v; want 1 job for the stranded sandbox", n, err)
	}
	if err := rec.HandleJob(ctx, q.jobs[0]); err != nil {
		t.Fatalf("HandleJob: %v", err)
	}

	if len(drv.destroyed) != 1 || drv.destroyed[0] != "sb-stranded" {
		t.Errorf("driver teardown calls = %v, want [sb-stranded]", drv.destroyed)
	}
	if _, err := repo.Get(ctx, "tenant-a", "sb-stranded"); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("the stranded record is still stored: %v", err)
	}
}
