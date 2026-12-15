package firecracker

import (
	"context"
	"fmt"
	"os"
	"path/filepath"

	"github.com/getloopscale/loop-sandbox/internal/runtime"
)

// ForkDriver support (M13): fork a RUNNING microVM by snapshotting its live state and
// restoring it into a new, isolated VM. The parent is paused only for the snapshot, then
// resumed. The fork has its own memory + writable overlay, so writes diverge.
var _ runtime.ForkDriver = (*Driver)(nil)

// Fork clones a running sandbox into a new one. The fork inherits the parent's state AS OF
// the fork instant; subsequent writes on either side are isolated.
func (d *Driver) Fork(ctx context.Context, parentID, forkID runtime.SandboxID) (*runtime.Sandbox, error) {
	parent, err := d.lookup(parentID)
	if err != nil {
		return nil, err
	}
	// Serialize forks of THE SAME parent: pause→snapshot→resume must not interleave with a
	// concurrent fork (which could resume the parent mid-snapshot or snapshot a running VM).
	parent.forkMu.Lock()
	defer parent.forkMu.Unlock()
	if parent.vol != nil {
		// The fork would mount the same image as the parent, and two guests writing
		// one ext4 image corrupt it.
		return nil, fmt.Errorf("%w: sandbox %s has volume %s attached; detach it before forking",
			runtime.ErrVolumeConflict, parentID, parent.vol.id)
	}

	// The parent's memory goes to the fork through memory, never through the disk, so
	// the secrets a parent process holds are not written to the host.
	mem, err := d.snapshotAndResume(parent)
	if err != nil {
		return nil, fmt.Errorf("fork: snapshot parent: %w", err)
	}
	// Firecracker maps the memory privately during the load, so the copy here can go.
	defer mem.Close()
	snap := mem.paths()
	snap.rootfs = d.rootfsHost(parent)
	forkVM, err := d.restore(ctx, snap, nil)
	if err != nil {
		return nil, fmt.Errorf("fork: restore into new VM: %w", err)
	}
	if forkVM.net != nil && parent.net != nil {
		// The fork starts with its parent's rules, as it starts with its memory.
		_ = forkVM.net.setPolicy(parent.net.currentPolicy())
	}
	return d.adopt(forkID, forkVM), nil
}

// snapshotPaused writes a full snapshot of v, which the caller has already paused,
// into memory and returns it. The snapshot records the snapshot slot as the volume
// slot, never a file another VM could write. On return the slot points at v's own
// backing again, whether or not the snapshot succeeded.
//
// Without the jailer, Firecracker writes into in-memory files of this process.
// Under the jailer it cannot reach them from its chroot, so it writes into the
// tmpfs of its home, which is RAM as well, and the driver takes the files from
// there.
func (d *Driver) snapshotPaused(v *vm) (*memSnapshot, error) {
	var mem *memSnapshot
	statePath, memPath := filepath.Join(snapTmpDir, snapOutStateName), filepath.Join(snapTmpDir, snapOutMemName)
	if !d.jailed() {
		var err error
		if mem, err = newMemSnapshot(); err != nil {
			return nil, err
		}
		statePath, memPath = mem.paths().statePath, mem.paths().memPath
	}
	api := v.api()
	if err := setSlotBacking(api, snapSlotName); err != nil {
		if mem != nil {
			mem.Close()
		}
		return nil, fmt.Errorf("point the volume slot at the snapshot slot: %w", err)
	}
	snapErr := api.do("PUT", "/snapshot/create", map[string]any{
		"snapshot_path": statePath, "mem_file_path": memPath, "snapshot_type": "Full",
	})
	if err := setSlotBacking(api, v.slotBacking()); err != nil && snapErr == nil {
		snapErr = fmt.Errorf("point the volume slot back at %s: %w", v.slotBacking(), err)
	}
	if snapErr == nil && mem == nil {
		mem, snapErr = takeSnapshotFiles(filepath.Join(v.dir, statePath), filepath.Join(v.dir, memPath))
	}
	if snapErr != nil {
		if mem != nil {
			mem.Close()
		}
		if d.jailed() {
			_ = os.Remove(filepath.Join(v.dir, statePath))
			_ = os.Remove(filepath.Join(v.dir, memPath))
		}
		return nil, snapErr
	}
	return mem, nil
}

// snapshotAndResume pauses v, snapshots it into memory and resumes it. v is
// resumed even when the snapshot fails, so a failed fork never leaves the parent
// frozen.
func (d *Driver) snapshotAndResume(v *vm) (*memSnapshot, error) {
	api := v.api()
	if err := api.do("PATCH", "/vm", map[string]any{"state": "Paused"}); err != nil {
		return nil, fmt.Errorf("pause VM: %w", err)
	}
	mem, snapErr := d.snapshotPaused(v)
	if err := api.do("PATCH", "/vm", map[string]any{"state": "Resumed"}); err != nil && snapErr == nil {
		mem.Close()
		mem, snapErr = nil, fmt.Errorf("resume VM: %w", err)
	}
	return mem, snapErr
}
