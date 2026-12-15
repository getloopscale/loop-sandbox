//go:build firecracker

package firecracker

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"testing"

	"github.com/getloopscale/loop-sandbox/internal/runtime"
)

// guestSize returns the vCPUs and the MemTotal in MiB the guest of id sees.
func guestSize(t *testing.T, d *Driver, id runtime.SandboxID) (vcpus, memMiB int) {
	t.Helper()
	res, err := d.Exec(context.Background(), id, runtime.ExecRequest{Cmd: []string{"sh", "-c",
		`grep -c ^processor /proc/cpuinfo; awk '/^MemTotal:/ {print int($2/1024)}' /proc/meminfo`}})
	if err != nil || res.ExitCode != 0 {
		t.Fatalf("read the size of %s: err=%v result=%+v", id, err, res)
	}
	f := strings.Fields(string(res.Stdout))
	if len(f) != 2 {
		t.Fatalf("read the size of %s: unexpected output %q", id, res.Stdout)
	}
	vcpus, err1 := strconv.Atoi(f[0])
	memMiB, err2 := strconv.Atoi(f[1])
	if err1 != nil || err2 != nil {
		t.Fatalf("read the size of %s: unexpected output %q", id, res.Stdout)
	}
	return vcpus, memMiB
}

// requireGuestSize fails unless the guest of id has vcpus and close to memMiB of
// memory: the kernel keeps part of it for itself, so MemTotal is a little lower.
func requireGuestSize(t *testing.T, d *Driver, id runtime.SandboxID, vcpus, memMiB int, when string) {
	t.Helper()
	gotCPU, gotMem := guestSize(t, d, id)
	if gotCPU != vcpus || gotMem > memMiB || gotMem < memMiB*85/100 {
		t.Errorf("%s: %s sees %d vCPUs and %d MiB, want %d vCPUs and about %d MiB", when, id, gotCPU, gotMem, vcpus, memMiB)
	}
}

// A sandbox gets the size it asks for, keeps it across a pause and passes it to
// its forks, and a sandbox that asks for nothing gets the configured size.
func TestFirecracker_sandbox_gets_the_cpu_and_memory_it_asks_for(t *testing.T) {
	d := testDriver(t)
	ctx := context.Background()
	if _, err := d.Create(ctx, runtime.CreateRequest{SandboxID: "size-big", TenantID: "t",
		CPUNanos: 2_000_000_000, MemoryBytes: 1 << 30}); err != nil {
		t.Fatalf("Create with 2 vCPUs and 1 GiB: %v", err)
	}
	if _, err := d.Create(ctx, runtime.CreateRequest{SandboxID: "size-default", TenantID: "t"}); err != nil {
		t.Fatalf("Create with the default size: %v", err)
	}
	requireGuestSize(t, d, "size-big", 2, 1024, "after create")
	requireGuestSize(t, d, "size-default", d.cfg.VCPUs, d.cfg.MemMiB, "after create")

	if err := d.Pause(ctx, "size-big"); err != nil {
		t.Fatalf("Pause: %v", err)
	}
	if err := d.Resume(ctx, "size-big"); err != nil {
		t.Fatalf("Resume: %v", err)
	}
	requireGuestSize(t, d, "size-big", 2, 1024, "after a pause and a resume")
	if _, err := d.Fork(ctx, "size-big", "size-fork"); err != nil {
		t.Fatalf("Fork: %v", err)
	}
	requireGuestSize(t, d, "size-fork", 2, 1024, "in a fork")

	for _, id := range []runtime.SandboxID{"size-big", "size-default", "size-fork"} {
		if err := d.Destroy(ctx, id); err != nil {
			t.Errorf("Destroy %s: %v", id, err)
		}
	}
}

func TestFirecracker_sandbox_size_out_of_bounds_is_refused(t *testing.T) {
	d := testDriver(t)
	for name, req := range map[string]runtime.CreateRequest{
		"a fraction of a vCPU":             {CPUNanos: 1_500_000_000},
		"more vCPUs than firecracker runs": {CPUNanos: 33_000_000_000},
		"memory below the floor":           {MemoryBytes: 64 << 20},
		"memory not in whole MiB":          {MemoryBytes: 1<<30 + 1},
	} {
		req.SandboxID, req.TenantID = "size-bad", "t"
		if _, err := d.Create(context.Background(), req); !errors.Is(err, runtime.ErrInvalidRequest) {
			t.Errorf("%s: Create err = %v, want ErrInvalidRequest", name, err)
			_ = d.Destroy(context.Background(), "size-bad")
		}
	}
}
