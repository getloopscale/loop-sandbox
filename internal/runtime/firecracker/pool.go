package firecracker

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"time"
)

// apiClient is a minimal HTTP client over a firecracker API unix socket.
type apiClient struct {
	hc *http.Client
}

func newAPIClient(sock string) *apiClient {
	return &apiClient{hc: &http.Client{Transport: &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "unix", sock)
		},
	}}}
}

func (a *apiClient) do(method, path string, body any) error {
	var r io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		r = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, "http://unix"+path, r)
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := a.hc.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode >= 300 {
		b, _ := io.ReadAll(resp.Body)
		return fmt.Errorf("fc api %s %s: %d %s", method, path, resp.StatusCode, b)
	}
	return nil
}

// startAPIProcess launches the VM's firecracker in API mode and waits for the API
// socket to appear. On return v.cmd is the process.
func (d *Driver) startAPIProcess(v *vm) (*apiClient, error) {
	apiSock := filepath.Join(v.dir, apiSockName)
	_ = os.Remove(apiSock)
	cmd, err := d.startFirecracker(v, "fc.log", "--api-sock", apiSockName)
	if err != nil {
		return nil, err
	}
	v.cmd = cmd
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if _, statErr := os.Stat(apiSock); statErr == nil {
			return newAPIClient(apiSock), nil
		}
		time.Sleep(10 * time.Millisecond)
	}
	return nil, fmt.Errorf("firecracker api socket did not appear")
}

// stopProc kills a process and reaps it (Kill without Wait leaks a zombie).
func stopProc(cmd *exec.Cmd) {
	if cmd != nil && cmd.Process != nil {
		_ = cmd.Process.Kill()
		_, _ = cmd.Process.Wait()
	}
}

// snapshot holds the host paths of a snapshot (VM state + guest memory) and of the
// rootfs its VM booted from.
type snapshot struct {
	statePath string
	memPath   string
	rootfs    string
}

// createSnapshot boots a base microVM via the API, waits for the agent, pauses it,
// and writes a full snapshot into dir. The base VM is then killed; restores load
// the files.
func (d *Driver) createSnapshot(ctx context.Context, dir string) (snap *snapshot, err error) {
	if mkErr := os.MkdirAll(dir, 0o700); mkErr != nil {
		return nil, mkErr
	}
	// On any failure, don't leave a half-written snapshot dir behind (H3).
	defer func() {
		if err != nil {
			_ = os.RemoveAll(dir)
		}
	}()
	v, err := d.newVM("base")
	if err != nil {
		return nil, err
	}
	// The base VM is only needed until the snapshot is written; reap it either way.
	defer d.stopVM(v)
	if err := d.placeFile(v, d.kernelPath, kernelName, false); err != nil {
		return nil, err
	}
	if err := d.placeFile(v, d.rootfsPath, rootfsName, false); err != nil {
		return nil, err
	}
	api, err := d.startAPIProcess(v)
	if err != nil {
		return nil, err
	}

	args := bootArgs
	if v.net != nil {
		args += guestNetArgs
		if err := api.do("PUT", "/network-interfaces/"+guestIface, map[string]any{"iface_id": guestIface, "host_dev_name": tapName, "guest_mac": guestMAC}); err != nil {
			return nil, err
		}
	}
	if err := api.do("PUT", "/boot-source", map[string]any{"kernel_image_path": kernelName, "boot_args": args}); err != nil {
		return nil, err
	}
	if err := api.do("PUT", "/drives/rootfs", map[string]any{"drive_id": "rootfs", "path_on_host": rootfsName, "is_root_device": true, "is_read_only": true}); err != nil {
		return nil, err
	}
	// The base VM never runs tenant code, so its volume slot is the snapshot slot;
	// every VM restored from it is pointed at a slot of its own (see restore).
	if err := api.do("PUT", "/drives/"+slotDriveID, map[string]any{"drive_id": slotDriveID, "path_on_host": snapSlotName, "is_root_device": false, "is_read_only": false}); err != nil {
		return nil, err
	}
	if err := api.do("PUT", "/vsock", map[string]any{"guest_cid": guestCID, "uds_path": udsName}); err != nil {
		return nil, err
	}
	if err := api.do("PUT", "/machine-config", map[string]any{"vcpu_count": d.cfg.VCPUs, "mem_size_mib": d.cfg.MemMiB}); err != nil {
		return nil, err
	}
	if err := api.do("PUT", "/actions", map[string]any{"action_type": "InstanceStart"}); err != nil {
		return nil, err
	}
	// Wait for the agent to be ready before snapshotting so the restored VM is
	// immediately usable (the whole point of a warm snapshot).
	if err := d.waitReady(ctx, v); err != nil {
		return nil, fmt.Errorf("base VM not ready: %w", err)
	}
	if err := api.do("PATCH", "/vm", map[string]any{"state": "Paused"}); err != nil {
		return nil, err
	}
	if cErr := api.do("PUT", "/snapshot/create", map[string]any{
		"snapshot_path": snapOutStateName, "mem_file_path": snapOutMemName, "snapshot_type": "Full",
	}); cErr != nil {
		return nil, cErr
	}
	snap = &snapshot{statePath: filepath.Join(dir, "snapshot_file"), memPath: filepath.Join(dir, "mem_file"), rootfs: d.rootfsPath}
	if err := d.keepSnapshotOutput(v, snap.statePath, snap.memPath); err != nil {
		return nil, err
	}
	return snap, nil
}

// restore loads a microVM from a snapshot into a fresh per-VM dir and resumes it.
// Returns a ready-to-exec vm, with no kernel boot.
//
// A snapshot records its volume slot as the shared snapshot slot. The VM is loaded
// paused and its slot is pointed at a backing file before any guest code runs:
// vol's image when the snapshot was taken with a volume attached, otherwise a new
// empty file of the VM's own. Two VMs therefore never share a writable slot.
func (d *Driver) restore(ctx context.Context, snap *snapshot, vol *attachedVolume) (*vm, error) {
	v, err := d.newVM("warm")
	if err != nil {
		return nil, err
	}
	fail := func(err error) (*vm, error) {
		d.stopVM(v)
		return nil, err
	}
	// The snapshot recorded its rootfs and slots by their names in the home, so
	// this home gets the same names before the load opens them.
	rootfs := snap.rootfs
	if rootfs == "" {
		rootfs = d.rootfsPath
	}
	if rootfs != d.rootfsPath {
		v.rootfsOverride = rootfs
	}
	if err := d.placeFile(v, rootfs, rootfsName, false); err != nil {
		return fail(err)
	}
	// The memory file is as large as the guest memory of the VM it was taken from.
	memInfo, err := os.Stat(snap.memPath)
	if err != nil {
		return fail(fmt.Errorf("read the snapshot's memory size: %w", err))
	}
	if err := d.setMemory(v, int((memInfo.Size()+(1<<20)-1)>>20)); err != nil {
		return fail(err)
	}
	stateName, err := d.placeSnapshotInput(v, snap.statePath, snapInStateName)
	if err != nil {
		return fail(err)
	}
	memName, err := d.placeSnapshotInput(v, snap.memPath, snapInMemName)
	if err != nil {
		return fail(err)
	}
	api, err := d.startAPIProcess(v)
	if err != nil {
		return fail(err)
	}
	if err := api.do("PUT", "/snapshot/load", map[string]any{
		"snapshot_path": stateName,
		"mem_backend":   map[string]any{"backend_type": "File", "backend_path": memName},
		"resume_vm":     false,
	}); err != nil {
		return fail(err)
	}
	// The state file is read by the load only; the memory file stays mapped.
	if !filepath.IsAbs(stateName) {
		_ = os.Remove(filepath.Join(v.dir, stateName))
	}
	if vol != nil {
		if err := d.placeFile(v, vol.image, volumeName, true); err != nil {
			return fail(err)
		}
		v.vol = vol
	}
	if err := setSlotBacking(api, v.slotBacking()); err != nil {
		return fail(fmt.Errorf("point the volume slot of the restored VM: %w", err))
	}
	if err := api.do("PATCH", "/vm", map[string]any{"state": "Resumed"}); err != nil {
		return fail(fmt.Errorf("resume the restored VM: %w", err))
	}
	if err := d.waitReady(ctx, v); err != nil {
		return fail(err)
	}
	return v, nil
}

// warmPool keeps a set of pre-restored, ready-to-exec microVMs so Create is a pop
// (near-instant) instead of a cold boot.
type warmPool struct {
	d    *Driver
	snap *snapshot
	ch   chan *vm
	quit chan struct{}
	done chan struct{} // closed when the filler goroutine has exited
}

// get pops a warm VM if one is available.
func (p *warmPool) get() (*vm, bool) {
	select {
	case v := <-p.ch:
		return v, true
	default:
		return nil, false
	}
}

// fill runs in the background, keeping the pool topped up.
func (p *warmPool) fill() {
	defer close(p.done)
	for {
		select {
		case <-p.quit:
			return
		default:
		}
		v, err := p.d.restore(context.Background(), p.snap, nil)
		if err != nil {
			select {
			case <-p.quit:
				return
			case <-time.After(200 * time.Millisecond):
			}
			continue
		}
		select {
		case p.ch <- v:
		case <-p.quit:
			_ = p.d.killVM(v)
			return
		}
	}
}

// drain stops the filler, WAITS for it to exit (so no VM can be pushed after the
// final sweep — closes the L1 race), then kills every pooled VM.
func (p *warmPool) drain() {
	close(p.quit)
	<-p.done
	for {
		select {
		case v := <-p.ch:
			_ = p.d.killVM(v)
		default:
			return
		}
	}
}

// EnableWarmPool creates the base snapshot and starts a background filler keeping
// up to size warm VMs ready. Call once after New. Returns an error if the snapshot
// cannot be created (e.g. firecracker lacks snapshot support).
func (d *Driver) EnableWarmPool(ctx context.Context, size int) error {
	if size <= 0 {
		size = 1
	}
	snap, err := d.createSnapshot(ctx, filepath.Join(d.cfg.StateDir, "base-snapshot"))
	if err != nil {
		return err
	}
	p := &warmPool{d: d, snap: snap, ch: make(chan *vm, size), quit: make(chan struct{}), done: make(chan struct{})}
	d.pool = p
	go p.fill()
	return nil
}
