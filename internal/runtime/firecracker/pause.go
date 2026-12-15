package firecracker

import (
	"context"
	"fmt"
	"os"
	"path/filepath"

	"github.com/getloopscale/loop-sandbox/internal/runtime"
)

// PauseDriver support (M16): pause a running microVM by snapshotting its live state to
// DURABLE storage and killing the VM process (releasing all compute), then resume it later
// by restoring from that snapshot. Unlike a fork, pause/resume is the SAME sandbox — its
// in-memory state (open files, variables, running processes) survives the hibernation.
var _ runtime.PauseDriver = (*Driver)(nil)

// Pause snapshots the running sandbox to durable per-sandbox storage and stops its compute.
func (d *Driver) Pause(ctx context.Context, id runtime.SandboxID) error {
	v, err := d.lookup(id)
	if err != nil {
		return err
	}
	// Serialize against forks/other pauses of THIS VM (shared live-snapshot machinery).
	v.forkMu.Lock()
	defer v.forkMu.Unlock()

	// Snapshot into a DURABLE dir (survives the VM process being killed). Keyed stably per
	// sandbox so it is easy to reason about and reap.
	pausedDir := filepath.Join(d.cfg.StateDir, "paused-"+sanitize(string(id)))
	if err := os.RemoveAll(pausedDir); err != nil { // clear any stale snapshot
		return err
	}
	if err := os.MkdirAll(pausedDir, 0o700); err != nil {
		return err
	}
	api := v.api()
	if err := api.do("PATCH", "/vm", map[string]any{"state": "Paused"}); err != nil {
		_ = os.RemoveAll(pausedDir)
		return fmt.Errorf("pause: freeze VM: %w", err)
	}
	// Firecracker writes the snapshot into memory; only its sealed form reaches the disk.
	mem, snapErr := d.snapshotPaused(v)
	if snapErr == nil {
		snapErr = d.sealInto(mem, pausedDir, pauseBinding(string(id)))
		mem.Close()
	}
	if snapErr == nil {
		snapErr = writeSnapshotRootfs(pausedDir, d.rootfsHost(v))
	}
	if snapErr == nil {
		snapErr = d.pushSnapshot(ctx, pausedDir, pauseRemotePrefix(string(id)))
	}
	if snapErr != nil {
		// Snapshot failed — resume the VM so the sandbox is not left frozen, then report.
		_ = api.do("PATCH", "/vm", map[string]any{"state": "Resumed"})
		_ = os.RemoveAll(pausedDir)
		return fmt.Errorf("pause: snapshot: %w", snapErr)
	}

	// With a remote store the snapshot lives there, and the node keeps no copy.
	if d.cfg.RemoteStore != nil {
		_ = os.RemoveAll(pausedDir)
	}
	// The memory is now sealed on disk, so the VM process can go and release its CPU and RAM.
	d.mu.Lock()
	delete(d.vms, id)
	d.paused[id] = pausedDir
	if v.net != nil {
		d.pausedPolicy[id] = v.net.currentPolicy()
	}
	if v.vol != nil {
		// The guest keeps the volume mounted inside the snapshot; Resume points the
		// slot back at the image. Nothing else writes the image meanwhile: the
		// volume stays bound to this sandbox.
		d.pausedVol[id] = v.vol
	}
	d.mu.Unlock()
	d.stopVM(v)
	return nil
}

// Resume restores a paused sandbox from its durable snapshot into a fresh VM process and
// resumes execution. The sandbox reappears in the running set with its state intact.
func (d *Driver) Resume(ctx context.Context, id runtime.SandboxID) error {
	d.mu.Lock()
	pausedDir, ok := d.paused[id]
	vol := d.pausedVol[id]
	d.mu.Unlock()
	if !ok {
		return runtime.ErrSandboxNotFound
	}
	if err := d.pullSnapshot(ctx, pausedDir, pauseRemotePrefix(string(id))); err != nil {
		return fmt.Errorf("resume: %w", err)
	}
	mem, err := d.openFrom(pausedDir, pauseBinding(string(id)))
	if err != nil {
		return fmt.Errorf("resume: %w", err)
	}
	snap := mem.paths()
	snap.rootfs = readSnapshotRootfs(pausedDir, d.rootfsPath)
	v, err := d.restore(ctx, snap, vol)
	// Firecracker maps the memory privately during the load, so neither the copy in
	// memory nor the sealed files are needed once it is done.
	mem.Close()
	if err != nil {
		return fmt.Errorf("resume: restore VM: %w", err)
	}
	_ = os.RemoveAll(pausedDir)
	// The sandbox runs again, so its pause snapshot is of no further use.
	_ = d.dropRemoteSnapshot(ctx, pauseRemotePrefix(string(id)))

	d.mu.Lock()
	policy, hadPolicy := d.pausedPolicy[id]
	delete(d.paused, id)
	delete(d.pausedVol, id)
	delete(d.pausedPolicy, id)
	d.mu.Unlock()
	if v.net != nil && hadPolicy {
		// Rules were valid when set, so they parse again.
		_ = v.net.setPolicy(policy)
	}
	d.adopt(id, v)
	return nil
}
