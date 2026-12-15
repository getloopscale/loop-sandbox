package firecracker

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/getloopscale/loop-sandbox/internal/runtime"
)

var _ runtime.SnapshotDriver = (*Driver)(nil)

// Named snapshots live in StateDir/snapshots/<id>/ as the two files Firecracker
// writes, the VM state and the guest memory, each sealed (see sealed.go). A
// restore opens them into memory, so any number of sandboxes can start from one
// snapshot, and the files can be removed while those sandboxes run.
//
// snapshotStateFile is the clear text state file of a snapshot taken before
// snapshots were sealed; such a snapshot is refused.
const snapshotStateFile = "snapshot_file"

func (d *Driver) namedSnapshotDir(snapshotID string) string {
	return filepath.Join(d.cfg.StateDir, "snapshots", sanitize(snapshotID))
}

// CreateSnapshot pauses the sandbox for as long as the snapshot takes to write,
// then resumes it.
func (d *Driver) CreateSnapshot(ctx context.Context, id runtime.SandboxID, snapshotID string) (int64, error) {
	v, err := d.lookup(id)
	if err != nil {
		return 0, err
	}
	// The same machinery as fork and pause: one at a time per VM.
	v.forkMu.Lock()
	defer v.forkMu.Unlock()
	if v.vol != nil {
		// A sandbox restored from the snapshot would mount the same image as this
		// one, and two guests writing one ext4 image corrupt it.
		return 0, fmt.Errorf("%w: sandbox %s has volume %s attached; detach it before taking a snapshot",
			runtime.ErrVolumeConflict, id, v.vol.id)
	}
	dir := d.namedSnapshotDir(snapshotID)
	if _, err := os.Stat(dir); err == nil {
		return 0, fmt.Errorf("snapshot %s already exists", snapshotID)
	}
	// Write into a temporary directory and rename it, so a snapshot directory
	// that exists is always complete.
	if err := os.MkdirAll(filepath.Dir(dir), 0o700); err != nil {
		return 0, fmt.Errorf("create the snapshots directory: %w", err)
	}
	tmp, err := os.MkdirTemp(filepath.Dir(dir), "incoming-")
	if err != nil {
		return 0, fmt.Errorf("create a directory for snapshot %s: %w", snapshotID, err)
	}
	mem, err := d.snapshotAndResume(v)
	if err != nil {
		_ = os.RemoveAll(tmp)
		return 0, fmt.Errorf("snapshot sandbox %s: %w", id, err)
	}
	defer mem.Close()
	// The sandbox runs again; sealing the copy in memory does not hold it up.
	if err := d.sealInto(mem, tmp, snapshotBinding(snapshotID)); err != nil {
		_ = os.RemoveAll(tmp)
		return 0, fmt.Errorf("snapshot %s: %w", snapshotID, err)
	}
	if err := writeSnapshotRootfs(tmp, d.rootfsHost(v)); err != nil {
		_ = os.RemoveAll(tmp)
		return 0, fmt.Errorf("snapshot %s: %w", snapshotID, err)
	}
	size, err := sealedSize(tmp)
	if err != nil {
		_ = os.RemoveAll(tmp)
		return 0, fmt.Errorf("snapshot %s: %w", snapshotID, err)
	}
	if err := d.pushSnapshot(ctx, tmp, snapshotRemotePrefix(snapshotID)); err != nil {
		_ = os.RemoveAll(tmp)
		_ = d.dropRemoteSnapshot(ctx, snapshotRemotePrefix(snapshotID))
		return 0, fmt.Errorf("store snapshot %s: %w", snapshotID, err)
	}
	if err := os.Rename(tmp, dir); err != nil {
		_ = os.RemoveAll(tmp)
		return 0, fmt.Errorf("store snapshot %s: %w", snapshotID, err)
	}
	return size, nil
}

// RestoreSnapshot starts a new VM from the snapshot.
func (d *Driver) RestoreSnapshot(ctx context.Context, snapshotID string, newID runtime.SandboxID) (*runtime.Sandbox, error) {
	dir := d.namedSnapshotDir(snapshotID)
	// The node keeps a copy, but a new node, or one that lost its disk, fetches it.
	if err := d.pullSnapshot(ctx, dir, snapshotRemotePrefix(snapshotID)); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, fmt.Errorf("%w: %s", runtime.ErrSnapshotNotFound, snapshotID)
		}
		return nil, fmt.Errorf("restore snapshot %s: %w", snapshotID, err)
	}
	mem, err := d.openFrom(dir, snapshotBinding(snapshotID))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("%w: %s", runtime.ErrSnapshotNotFound, snapshotID)
	}
	if err != nil {
		return nil, fmt.Errorf("restore snapshot %s: %w", snapshotID, err)
	}
	// Firecracker maps the memory privately during the load, so the copy here can go.
	defer mem.Close()
	snap := mem.paths()
	snap.rootfs = readSnapshotRootfs(dir, d.rootfsPath)
	v, err := d.restore(ctx, snap, nil)
	if err != nil {
		return nil, fmt.Errorf("restore snapshot %s: %w", snapshotID, err)
	}
	return d.adopt(newID, v), nil
}

// DeleteSnapshot removes the files of the snapshot.
func (d *Driver) DeleteSnapshot(ctx context.Context, snapshotID string) error {
	if err := os.RemoveAll(d.namedSnapshotDir(snapshotID)); err != nil {
		return fmt.Errorf("delete snapshot %s: %w", snapshotID, err)
	}
	if err := d.dropRemoteSnapshot(ctx, snapshotRemotePrefix(snapshotID)); err != nil {
		return fmt.Errorf("delete snapshot %s: %w", snapshotID, err)
	}
	return nil
}
