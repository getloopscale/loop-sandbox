//go:build firecracker

package firecracker

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/getloopscale/loop-sandbox/internal/runtime"
)

// procIDs returns the real uid and gid of a process, from /proc/<pid>/status.
func procIDs(t *testing.T, pid int) (uid, gid int) {
	t.Helper()
	status, err := os.ReadFile(fmt.Sprintf("/proc/%d/status", pid))
	if err != nil {
		t.Fatalf("read the status of pid %d: %v", pid, err)
	}
	field := func(name string) int {
		for _, line := range strings.Split(string(status), "\n") {
			if f := strings.Fields(line); len(f) >= 2 && f[0] == name+":" {
				n, err := strconv.Atoi(f[1])
				if err != nil {
					t.Fatalf("pid %d: %s %q: %v", pid, name, f[1], err)
				}
				return n
			}
		}
		t.Fatalf("pid %d: no %s line in its status", pid, name)
		return 0
	}
	return field("Uid"), field("Gid")
}

// Every path a sandbox reaches the VMM by (cold boot, fork, resume) must start a
// firecracker process that runs as a uid of its own, never the API's, and sees
// only its own chroot.
func TestFirecracker_jailer_runs_every_vm_as_its_own_uid_in_its_own_chroot(t *testing.T) {
	d := testDriver(t)
	if !d.jailed() {
		t.Skip("LOOPSANDBOX_FC_JAILER is unset: run make fc-test-jailer, which runs the tests as root")
	}
	ctx := context.Background()
	for _, id := range []runtime.SandboxID{"jail-a", "jail-b"} {
		if _, err := d.Create(ctx, runtime.CreateRequest{SandboxID: id, TenantID: "t"}); err != nil {
			t.Fatalf("Create %s: %v", id, err)
		}
	}
	if _, err := d.Fork(ctx, "jail-a", "jail-fork"); err != nil {
		t.Fatalf("Fork: %v", err)
	}
	if err := d.Pause(ctx, "jail-b"); err != nil {
		t.Fatalf("Pause: %v", err)
	}
	if err := d.Resume(ctx, "jail-b"); err != nil {
		t.Fatalf("Resume: %v", err)
	}
	// A restored VM keeps the memory it was loaded from mapped, so it must still
	// have room to snapshot again.
	if err := d.Pause(ctx, "jail-b"); err != nil {
		t.Fatalf("Pause a resumed sandbox: %v", err)
	}
	if err := d.Resume(ctx, "jail-b"); err != nil {
		t.Fatalf("Resume again: %v", err)
	}

	apiUID := os.Geteuid()
	seen := map[int]runtime.SandboxID{}
	for _, id := range []runtime.SandboxID{"jail-a", "jail-b", "jail-fork"} {
		v, err := d.lookup(id)
		if err != nil {
			t.Fatalf("lookup %s: %v", id, err)
		}
		pid := v.cmd.Process.Pid
		uid, gid := procIDs(t, pid)
		if uid == apiUID || gid == os.Getegid() {
			t.Errorf("%s: firecracker pid %d runs as uid %d gid %d, the API's own ids", id, pid, uid, gid)
		}
		if other, dup := seen[uid]; dup {
			t.Errorf("%s and %s run as the same uid %d", id, other, uid)
		}
		seen[uid] = id
		// /proc/<pid>/root is the process's root directory: the chroot holds the
		// VMM's copy of firecracker and none of the host's files.
		root := fmt.Sprintf("/proc/%d/root", pid)
		if _, err := os.Stat(filepath.Join(root, filepath.Base(d.cfg.FirecrackerBin))); err != nil {
			t.Errorf("%s: the VMM's root has no firecracker binary, so it is not the jail: %v", id, err)
		}
		if _, err := os.Stat(filepath.Join(root, "etc", "passwd")); err == nil {
			t.Errorf("%s: the VMM sees /etc/passwd: it is not chrooted", id)
		}
		res, err := d.Exec(ctx, id, runtime.ExecRequest{Cmd: []string{"echo", "-n", "alive"}})
		if err != nil || string(res.Stdout) != "alive" {
			t.Errorf("%s: exec after the jailer start = %v, %v", id, res, err)
		}
	}
	if len(seen) != 3 {
		t.Errorf("3 VMs ran under %d distinct uids, want 3", len(seen))
	}

	// A destroyed VM gives its uid and its jail back.
	v, _ := d.lookup("jail-a")
	home := v.home
	if err := d.Destroy(ctx, "jail-a"); err != nil {
		t.Fatalf("Destroy: %v", err)
	}
	if _, err := os.Stat(home); !os.IsNotExist(err) {
		t.Errorf("the jail %s outlived its VM: %v", home, err)
	}
	d.uidMu.Lock()
	inUse := len(d.uidInUse)
	d.uidMu.Unlock()
	if inUse != 2 {
		t.Errorf("%d jailer uids in use after one of 3 VMs was destroyed, want 2", inUse)
	}
}
