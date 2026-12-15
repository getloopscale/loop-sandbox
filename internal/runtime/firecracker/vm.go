package firecracker

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/getloopscale/loop-sandbox/internal/agentproto"
	"github.com/getloopscale/loop-sandbox/internal/runtime"
)

// agentPort is the in-guest vsock port the lsb-agent listens on (see cmd/lsb-agent).
const agentPort = 1024

// guestCID is the vsock context id assigned to every guest. Because each VM has its
// OWN firecracker process + uds multiplexer, the CID need not be host-unique.
const guestCID = 3

// vm is a running (or restored) microVM and its host-side handles.
type vm struct {
	id runtime.SandboxID
	// dir is the VM's home: every file its firecracker process opens is here, under
	// the names in jail.go. Under the jailer it is the process's chroot.
	dir string
	// home is what to remove when the VM goes: dir itself, or under the jailer the
	// jail directory that holds dir.
	home string
	// uid is the jailer uid the VM runs as, -1 without the jailer.
	uid    int
	jailID string
	// snapMounted is set while the snapshot tmpfs of a jailed VM is mounted.
	snapMounted bool
	// vcpus and memMiB are the VM's size. A VM restored from a snapshot has the
	// size of the VM the snapshot was taken from.
	vcpus   int
	memMiB  int
	udsPath string
	cmd     *exec.Cmd
	// forkMu serializes fork operations against THIS vm (a fork pauses/snapshots/resumes
	// the live VM — concurrent forks of the same parent must not interleave). M13.
	forkMu sync.Mutex
	// slotPath is this VM's own empty backing file for the volume slot drive (see
	// volume.go), the host path of slotFileName in dir. vol is the volume attached
	// to the slot, nil when it is empty. vol is guarded by forkMu.
	slotPath string
	vol      *attachedVolume
	// rootfsOverride/rootfsWritable (M17 template builder): boot from a specific rootfs image
	// instead of d.cfg.RootfsPath, optionally writable so a build's RUN steps persist into it.
	rootfsOverride string
	rootfsWritable bool
	// net is the VM's network, nil when the driver gives VMs none.
	net *vmNet
}

// udsName is the vsock socket filename in the VM's home. A RELATIVE uds path lets
// every VM, including warm-pool restores from one shared snapshot, own a distinct
// socket, because each process resolves it against its own home.
const udsName = "vsock.sock"

// rootfsHost is the host path of the rootfs the VM boots from.
func (d *Driver) rootfsHost(v *vm) string {
	if v.rootfsOverride != "" { // M17 template builder: boot from a specific rootfs
		return v.rootfsOverride
	}
	return d.rootfsPath
}

// bootConfig renders the firecracker config file for a cold boot. Every VM gets a
// second writable virtio-blk drive, the volume slot, backed by an empty file of its
// own; attaching a volume swaps the backing file of that drive (see volume.go).
func (d *Driver) bootConfig(v *vm) string {
	rootRO := true
	args := bootArgs
	if v.rootfsWritable { // build steps must persist into the rootfs image
		rootRO = false
		args += " lsb.rw"
	}
	drives := fmt.Sprintf(`{"drive_id":"rootfs","path_on_host":%q,"is_root_device":true,"is_read_only":%t}`, rootfsName, rootRO)
	drives += fmt.Sprintf(`,{"drive_id":%q,"path_on_host":%q,"is_root_device":false,"is_read_only":false}`, slotDriveID, slotFileName)
	nets := ""
	if v.net != nil {
		args += guestNetArgs
		nets = fmt.Sprintf(`,
"network-interfaces":[{"iface_id":%q,"host_dev_name":%q,"guest_mac":%q}]`, guestIface, tapName, guestMAC)
	}
	return fmt.Sprintf(`{
"boot-source":{"kernel_image_path":%q,"boot_args":%q},
"drives":[%s],
"vsock":{"guest_cid":%d,"uds_path":%q},
"machine-config":{"vcpu_count":%d,"mem_size_mib":%d}%s
}`, kernelName, args, drives, guestCID, udsName, v.vcpus, v.memMiB, nets)
}

// bootArgs is the kernel command line. The lsb-agent is PID 1 (init); the console
// is kept for debuggability. pci=off + i8042 quirks speed the boot.
const bootArgs = "console=ttyS0 reboot=k panic=1 pci=off i8042.noaux i8042.nomux i8042.nopnp i8042.dumbkbd init=/usr/bin/lsb-agent"

// boot starts the firecracker process for a cold-boot VM in the home newVM made.
func (d *Driver) boot(_ context.Context, v *vm) error {
	if err := d.placeFile(v, d.kernelPath, kernelName, false); err != nil {
		return err
	}
	if err := d.placeFile(v, d.rootfsHost(v), rootfsName, v.rootfsWritable); err != nil {
		return err
	}
	cfgPath := filepath.Join(v.dir, vmConfigName)
	if err := os.WriteFile(cfgPath, []byte(d.bootConfig(v)), 0o600); err != nil {
		return err
	}
	if err := v.own(cfgPath); err != nil {
		return err
	}
	// The firecracker process outlives this call; it is killed in Destroy. We keep
	// the API socket (not --no-api) so the running VM can be snapshotted LIVE, which a
	// FORK needs (M13). Boot still comes from the config file.
	cmd, err := d.startFirecracker(v, "boot.log", "--api-sock", apiSockName, "--config-file", vmConfigName)
	if err != nil {
		return err
	}
	v.cmd = cmd
	return nil
}

// waitReady blocks until the in-guest agent answers a vsock ping or the deadline
// elapses. This is the "ready-to-exec" gate the provisioning benchmark measures.
func (d *Driver) waitReady(ctx context.Context, v *vm) error {
	deadline := time.Now().Add(d.cfg.BootReadyTimeout)
	for time.Now().Before(deadline) {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		conn, err := dialAgent(ctx, v.udsPath)
		if err == nil {
			perr := pingAgent(conn)
			_ = conn.Close()
			if perr == nil {
				return nil
			}
		}
		// Cancellable backoff — honour ctx instead of a blind sleep (M2).
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(15 * time.Millisecond):
		}
	}
	return fmt.Errorf("agent not ready within %s", d.cfg.BootReadyTimeout)
}

// dialAgent opens a stream to the guest agent via the firecracker uds multiplexer:
// connect to the uds, request the guest port, and confirm the "OK" handshake.
func dialAgent(ctx context.Context, udsPath string) (net.Conn, error) {
	conn, err := (&net.Dialer{}).DialContext(ctx, "unix", udsPath)
	if err != nil {
		return nil, err
	}
	if _, err := fmt.Fprintf(conn, "CONNECT %d\n", agentPort); err != nil {
		_ = conn.Close()
		return nil, err
	}
	line, err := bufio.NewReader(conn).ReadString('\n')
	if err != nil {
		_ = conn.Close()
		return nil, err
	}
	if !strings.HasPrefix(line, "OK") {
		_ = conn.Close()
		return nil, fmt.Errorf("vsock handshake: %q", strings.TrimSpace(line))
	}
	return conn, nil
}

func pingAgent(conn net.Conn) error {
	if err := agentproto.WriteFrame(conn, &agentproto.Request{Op: agentproto.OpPing}); err != nil {
		return err
	}
	_, err := agentproto.ReadResponse(conn)
	return err
}

// roundTrip sends one request to the guest agent and returns its response. If
// timeout > 0 it bounds the whole exchange; an i/o deadline maps to ErrTimeout.
func (d *Driver) roundTrip(v *vm, req *agentproto.Request, timeout time.Duration) (*agentproto.Response, error) {
	// Bound the whole exchange, including the dial, so a wedged guest can never hang
	// the caller indefinitely (B1). timeout is always > 0 by the callers' contract.
	dialCtx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	conn, err := dialAgent(dialCtx, v.udsPath)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", runtime.ErrSandboxNotFound, err)
	}
	defer func() { _ = conn.Close() }()
	_ = conn.SetDeadline(time.Now().Add(timeout))
	if err := agentproto.WriteFrame(conn, req); err != nil {
		if isTimeout(err) {
			return nil, runtime.ErrTimeout
		}
		return nil, err
	}
	resp, err := agentproto.ReadResponse(conn)
	if err != nil {
		if isTimeout(err) {
			return nil, runtime.ErrTimeout
		}
		return nil, err
	}
	return resp, nil
}

func isTimeout(err error) bool {
	var ne net.Error
	if errors.As(err, &ne) {
		return ne.Timeout()
	}
	return false
}
