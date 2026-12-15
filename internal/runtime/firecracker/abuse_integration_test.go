//go:build firecracker

package firecracker

import (
	"context"
	"fmt"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/getloopscale/loop-sandbox/internal/runtime"
)

// rssMiB is the resident memory of a host process, from /proc/<pid>/status.
func rssMiB(t *testing.T, pid int) int {
	t.Helper()
	status, err := os.ReadFile(fmt.Sprintf("/proc/%d/status", pid))
	if err != nil {
		t.Fatalf("read the status of pid %d: %v", pid, err)
	}
	for _, line := range strings.Split(string(status), "\n") {
		if f := strings.Fields(line); len(f) >= 2 && f[0] == "VmRSS:" {
			kib, err := strconv.Atoi(f[1])
			if err != nil {
				t.Fatalf("pid %d: VmRSS %q: %v", pid, f[1], err)
			}
			return kib / 1024
		}
	}
	t.Fatalf("pid %d: no VmRSS line in its status", pid)
	return 0
}

// vmmOverheadMiB is what a firecracker process holds beyond the guest memory: its
// own code, its heap and the device emulation.
const vmmOverheadMiB = 64

// A sandbox that runs a memory hog and a fork bomb harms only itself: its VMM
// never holds more than the sandbox's memory, a neighbour keeps answering within
// 2 seconds, and the host can still start and destroy sandboxes.
func TestFirecracker_memory_hog_and_fork_bomb_stay_inside_their_sandbox(t *testing.T) {
	d := testDriver(t)
	ctx := context.Background()
	for _, id := range []runtime.SandboxID{"abuser", "neighbour"} {
		if _, err := d.Create(ctx, runtime.CreateRequest{SandboxID: id, TenantID: "t"}); err != nil {
			t.Fatalf("Create %s: %v", id, err)
		}
	}
	abuser, err := d.lookup("abuser")
	if err != nil {
		t.Fatalf("lookup abuser: %v", err)
	}
	abuserPID, abuserMem := abuser.cmd.Process.Pid, abuser.memMiB

	// Both run detached, so the exec that starts them returns at once. The hog
	// doubles a string until the guest runs out of memory; the bomb forks without end.
	start := `setsid sh -c 'x=a; while :; do x=$x$x; done' >/dev/null 2>&1 &
setsid sh -c 'b() { b | b & }; b' >/dev/null 2>&1 &
echo started`
	res, err := d.Exec(ctx, "abuser", runtime.ExecRequest{Cmd: []string{"sh", "-c", start}, Timeout: 10 * time.Second})
	if err != nil || !strings.Contains(string(res.Stdout), "started") {
		t.Fatalf("start the abuse: err=%v result=%+v", err, res)
	}

	var slowest time.Duration
	maxRSS := 0
	for deadline := time.Now().Add(30 * time.Second); time.Now().Before(deadline); time.Sleep(500 * time.Millisecond) {
		began := time.Now()
		res, err := d.Exec(ctx, "neighbour", runtime.ExecRequest{Cmd: []string{"echo", "ok"}, Timeout: 5 * time.Second})
		took := time.Since(began)
		if err != nil || strings.TrimSpace(string(res.Stdout)) != "ok" {
			t.Fatalf("the neighbour stopped answering: err=%v result=%+v", err, res)
		}
		slowest = max(slowest, took)
		maxRSS = max(maxRSS, rssMiB(t, abuserPID))
	}
	t.Logf("the slowest answer of the neighbour took %v; the abuser's VMM held at most %d MiB for a %d MiB guest", slowest, maxRSS, abuserMem)
	if slowest > 2*time.Second {
		t.Errorf("the neighbour took %v to answer, want at most 2s", slowest)
	}
	// The hog must really have filled the guest, or the bound below proves nothing.
	if maxRSS < abuserMem*9/10 {
		t.Errorf("the abuser's VMM held at most %d MiB: the memory hog never filled its %d MiB guest", maxRSS, abuserMem)
	}
	if maxRSS > abuserMem+vmmOverheadMiB {
		t.Errorf("the abuser's VMM held %d MiB, more than its %d MiB guest and %d MiB of overhead", maxRSS, abuserMem, vmmOverheadMiB)
	}

	// The host is fine: the abuser goes at once, and a new sandbox starts and runs.
	began := time.Now()
	if err := d.Destroy(ctx, "abuser"); err != nil {
		t.Errorf("Destroy the abuser: %v", err)
	}
	if took := time.Since(began); took > 5*time.Second {
		t.Errorf("destroying the abuser took %v, want at most 5s", took)
	}
	if _, err := d.Create(ctx, runtime.CreateRequest{SandboxID: "after", TenantID: "t"}); err != nil {
		t.Fatalf("Create after the abuse: %v", err)
	}
	if res, err := d.Exec(ctx, "after", runtime.ExecRequest{Cmd: []string{"echo", "ok"}}); err != nil || res.ExitCode != 0 {
		t.Errorf("exec in a sandbox created after the abuse: err=%v result=%+v", err, res)
	}
	for _, id := range []runtime.SandboxID{"neighbour", "after"} {
		if err := d.Destroy(ctx, id); err != nil {
			t.Errorf("Destroy %s: %v", id, err)
		}
	}
}
