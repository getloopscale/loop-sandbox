// Package firecracker is a runtime.Driver that runs each sandbox as a Firecracker
// microVM (hardware-virtualised, separate guest kernel — the strongest isolation
// floor). Commands and file operations are served by an in-guest agent
// (cmd/lsb-agent) over vsock; fast provisioning uses snapshot/restore + warm pools.
package firecracker

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/getloopscale/loop-sandbox/internal/agentproto"
	"github.com/getloopscale/loop-sandbox/internal/egress"
	"github.com/getloopscale/loop-sandbox/internal/runtime"
	"github.com/getloopscale/loop-sandbox/internal/sealedfile"
	"github.com/getloopscale/loop-sandbox/internal/secretbox"
)

// maxExecOutput caps captured output host-side (the agent also caps in-guest).
const maxExecOutput = 8 << 20

// Config parameterises the driver. Paths must exist; New validates them.
type Config struct {
	FirecrackerBin   string        // path to the firecracker binary
	KernelPath       string        // uncompressed guest kernel (vmlinux)
	RootfsPath       string        // ext4 rootfs with lsb-agent injected (read-only)
	StateDir         string        // per-VM working dirs live here
	VCPUs            int           // guest vCPUs (default 1)
	MemMiB           int           // guest memory MiB (default 256)
	BootReadyTimeout time.Duration // max wait for the agent to answer (default 10s)
	MaxExecTimeout   time.Duration // hard ceiling for an exec round-trip (default 5m)
	FileOpTimeout    time.Duration // deadline for a file op round-trip (default 60s)
	// SnapshotKey seals the guest memory of paused sandboxes and named snapshots at
	// rest. Nil means a random key for this process: what it seals cannot be opened
	// after a restart.
	SnapshotKey sealedfile.KeyWrapper
	// RemoteStore, when set, also keeps the sealed files of paused sandboxes and
	// named snapshots off the node. A paused sandbox then holds no files on the
	// node, and a snapshot the node lost is fetched back on restore.
	RemoteStore RemoteStore
	// JailerBin, when set, runs every VM under the Firecracker jailer: chrooted to
	// its own home, as a uid of its own from [JailerUIDBase, JailerUIDBase +
	// JailerUIDCount). The jailer needs this process to run as root.
	JailerBin      string
	JailerUIDBase  int // first uid of the range (default 900000)
	JailerUIDCount int // size of the range, the most VMs at once (default 10000)
	// NetworkDNS, when not empty, gives every VM a network whose outbound traffic
	// obeys the sandbox's rules (see network.go), and names the resolvers the
	// guest's DNS queries are relayed to. It needs the jailer.
	NetworkDNS []string
}

func (c *Config) applyDefaults() {
	if c.VCPUs <= 0 {
		c.VCPUs = 1
	}
	if c.MemMiB <= 0 {
		c.MemMiB = 256
	}
	if c.BootReadyTimeout <= 0 {
		c.BootReadyTimeout = 10 * time.Second
	}
	if c.MaxExecTimeout <= 0 {
		c.MaxExecTimeout = 5 * time.Minute
	}
	if c.FileOpTimeout <= 0 {
		c.FileOpTimeout = 60 * time.Second
	}
	if c.StateDir == "" {
		c.StateDir = filepath.Join(os.TempDir(), "loopsandbox-fc")
	}
	if c.JailerUIDBase == 0 {
		c.JailerUIDBase = defaultJailerUIDBase
	}
	if c.JailerUIDCount == 0 {
		c.JailerUIDCount = defaultJailerUIDCount
	}
}

// compile-time proof the driver satisfies the port.
var _ runtime.Driver = (*Driver)(nil)

// Driver implements runtime.Driver over Firecracker microVMs.
type Driver struct {
	cfg  Config
	mu   sync.Mutex
	vms  map[runtime.SandboxID]*vm
	pool *warmPool
	// paused maps a paused sandbox id to the DURABLE dir holding its snapshot (M16). While
	// paused the sandbox has NO live VM (compute released); Resume restores from this dir.
	paused map[runtime.SandboxID]string
	// pausedVol holds the volume a sandbox had attached when it was paused, so Resume
	// puts it back.
	pausedVol map[runtime.SandboxID]*attachedVolume
	// snapshotKey seals snapshot and pause files (see sealed.go).
	snapshotKey sealedfile.KeyWrapper
	// kernelPath and rootfsPath are the files VMs boot from: the configured ones, or
	// under the jailer their copies staged inside StateDir.
	kernelPath string
	rootfsPath string
	// uidInUse holds the jailer uids of the VMs alive now.
	uidMu    sync.Mutex
	uidInUse map[int]bool
	// platform holds the ranges no sandbox reaches, whatever its rules.
	platform *egress.Policy
	// pausedPolicy holds the network rules of a paused sandbox, so Resume puts
	// them back.
	pausedPolicy map[runtime.SandboxID]runtime.NetworkPolicy
}

// maxUnixSocketPath is the longest path a unix socket address can hold on Linux
// (sizeof(sockaddr_un.sun_path) minus the terminating NUL).
const maxUnixSocketPath = 107

// maxVMDirName bounds the per-VM directory name under StateDir. Without the
// jailer a VM's home is a temporary directory named after a short prefix.
const maxVMDirName = 48

// New validates the config and returns a driver. Without JailerBin it does not
// need root, and the VMs run as this process's uid; with it, it needs root, and
// every VM runs chrooted as a uid of its own. Running VMs as root without the
// jailer is refused: an escape from the VMM would then be root on the node.
func New(cfg Config) (*Driver, error) {
	cfg.applyDefaults()
	for _, p := range []struct{ name, path string }{
		{"firecracker binary", cfg.FirecrackerBin},
		{"kernel", cfg.KernelPath},
		{"rootfs", cfg.RootfsPath},
	} {
		if p.path == "" {
			return nil, fmt.Errorf("firecracker: %s path is empty", p.name)
		}
		if _, err := os.Stat(p.path); err != nil {
			return nil, fmt.Errorf("firecracker: %s not found at %q: %w", p.name, p.path, err)
		}
	}
	if err := os.MkdirAll(cfg.StateDir, 0o700); err != nil {
		return nil, err
	}
	snapshotKey := cfg.SnapshotKey
	if snapshotKey == nil {
		key := make([]byte, secretbox.KeySize)
		if _, err := rand.Read(key); err != nil {
			return nil, fmt.Errorf("firecracker: read a snapshot key: %w", err)
		}
		box, err := secretbox.New(key)
		if err != nil {
			return nil, fmt.Errorf("firecracker: %w", err)
		}
		snapshotKey = box
	}
	d := &Driver{
		cfg: cfg, vms: make(map[runtime.SandboxID]*vm),
		paused: make(map[runtime.SandboxID]string), pausedVol: make(map[runtime.SandboxID]*attachedVolume),
		snapshotKey: snapshotKey,
		kernelPath:  cfg.KernelPath, rootfsPath: cfg.RootfsPath, uidInUse: make(map[int]bool),
		pausedPolicy: make(map[runtime.SandboxID]runtime.NetworkPolicy),
	}
	platform, err := egress.New()
	if err != nil {
		return nil, err
	}
	d.platform = platform
	// Every VM has a vsock socket in its home, and a unix socket path is limited to
	// 107 bytes. Past that limit no VM would ever become ready, so refuse the
	// configuration here.
	longest := filepath.Join(cfg.StateDir, strings.Repeat("x", maxVMDirName), udsName)
	if d.jailed() {
		longest = filepath.Join(d.jailBase(), filepath.Base(cfg.FirecrackerBin), strings.Repeat("x", jailIDLen), "root", udsName)
	}
	if len(longest) > maxUnixSocketPath {
		return nil, fmt.Errorf("firecracker: state dir %q is too long: a VM socket path would be %d bytes, over the %d byte limit of a unix socket",
			cfg.StateDir, len(longest), maxUnixSocketPath)
	}
	if d.networkEnabled() {
		if err := d.prepareNetwork(); err != nil {
			return nil, err
		}
	}
	if d.jailed() {
		if err := d.prepareJailer(); err != nil {
			return nil, err
		}
		return d, nil
	}
	if os.Geteuid() == 0 {
		return nil, errors.New("firecracker: refusing to run VMs as root without the jailer; set LOOPSANDBOX_FC_JAILER, or run as an unprivileged user with access to /dev/kvm")
	}
	// Snapshots taken before VM homes existed recorded this shared slot by its
	// absolute path, and restoring one opens it.
	if err := createSlotFile(filepath.Join(cfg.StateDir, snapSlotName)); err != nil {
		return nil, err
	}
	return d, nil
}

// NewFromEnv builds a driver from LOOPSANDBOX_FC_* environment variables.
// LOOPSANDBOX_FC_SNAPSHOT_KEY, 64 hexadecimal characters, is the key that seals
// snapshots and paused sandboxes at rest. Without it the driver uses a random key,
// and named snapshots cannot be restored after the process restarts.
func NewFromEnv() (*Driver, error) {
	cfg := Config{
		FirecrackerBin: os.Getenv("LOOPSANDBOX_FC_BIN"),
		KernelPath:     os.Getenv("LOOPSANDBOX_FC_KERNEL"),
		RootfsPath:     os.Getenv("LOOPSANDBOX_FC_ROOTFS"),
		StateDir:       os.Getenv("LOOPSANDBOX_FC_STATEDIR"),
		JailerBin:      os.Getenv("LOOPSANDBOX_FC_JAILER"),
	}
	// "on" gives VMs a network with the default resolver; a list names the resolvers.
	switch n := strings.TrimSpace(os.Getenv("LOOPSANDBOX_FC_NETWORK")); n {
	case "", "off":
	case "on":
		cfg.NetworkDNS = []string{defaultNetworkDNS}
	default:
		for _, s := range strings.Split(n, ",") {
			if s = strings.TrimSpace(s); s != "" {
				cfg.NetworkDNS = append(cfg.NetworkDNS, s)
			}
		}
	}
	for _, e := range []struct {
		name string
		dst  *int
	}{{"LOOPSANDBOX_FC_JAILER_UID_BASE", &cfg.JailerUIDBase}, {"LOOPSANDBOX_FC_JAILER_UID_COUNT", &cfg.JailerUIDCount}} {
		raw := os.Getenv(e.name)
		if raw == "" {
			continue
		}
		n, err := strconv.Atoi(raw)
		if err != nil || n <= 0 {
			return nil, fmt.Errorf("firecracker: %s=%q is not a positive integer", e.name, raw)
		}
		*e.dst = n
	}
	if bucket := os.Getenv("LOOPSANDBOX_FC_SNAPSHOT_BUCKET"); bucket != "" {
		store, err := NewS3Store(context.Background(), bucket,
			os.Getenv("LOOPSANDBOX_FC_SNAPSHOT_PREFIX"), os.Getenv("LOOPSANDBOX_FC_SNAPSHOT_ENDPOINT"))
		if err != nil {
			return nil, err
		}
		cfg.RemoteStore = store
	}
	if raw := os.Getenv("LOOPSANDBOX_FC_SNAPSHOT_KEY"); raw != "" {
		key, err := hex.DecodeString(raw)
		if err != nil || len(key) != secretbox.KeySize {
			return nil, errors.New("LOOPSANDBOX_FC_SNAPSHOT_KEY: want 64 hexadecimal characters, such as the output of `openssl rand -hex 32`")
		}
		box, err := secretbox.New(key)
		if err != nil {
			return nil, fmt.Errorf("LOOPSANDBOX_FC_SNAPSHOT_KEY: %w", err)
		}
		cfg.SnapshotKey = box
	} else {
		slog.Warn("LOOPSANDBOX_FC_SNAPSHOT_KEY is not set: snapshots are sealed with a random key, and a named snapshot cannot be restored after this process restarts")
	}
	return New(cfg)
}

// Name implements runtime.Driver.
func (d *Driver) Name() string { return "firecracker" }

// Images implements runtime.ImageDriver: a microVM boots the configured root
// filesystem, or the one of a template built for this driver, and runs no image.
func (d *Driver) Images() runtime.ImagePolicy { return runtime.ImagePolicy{Supported: false} }

// Create provisions a microVM. If a warm pool is enabled and non-empty it pops a
// pre-restored VM (fast path); otherwise it cold-boots one.
func (d *Driver) Create(ctx context.Context, req runtime.CreateRequest) (*runtime.Sandbox, error) {
	// A microVM boots a root filesystem, never an OCI image. Booting the default
	// one for a request that named an image would hand the caller a sandbox
	// without the image's programs.
	if req.Image != "" && req.RootfsImage == "" {
		return nil, fmt.Errorf("%w: %q: a microVM boots its own root filesystem and runs no image", runtime.ErrImageNotAllowed, req.Image)
	}
	// A boot-time volume OR a template rootfs forces a cold boot (a warm-pool VM has neither).
	if len(req.Volumes) > 1 {
		return nil, fmt.Errorf("%w: a microVM has one volume slot, %d volumes requested", runtime.ErrInvalidRequest, len(req.Volumes))
	}
	v, err := d.provision(ctx, req)
	if err != nil {
		return nil, err
	}
	if v.net != nil {
		if err := v.net.setPolicy(runtime.NetworkPolicy{AllowOut: req.AllowOut, DenyOut: req.DenyOut}); err != nil {
			_ = d.killVM(v)
			return nil, err
		}
	}
	sb := d.adopt(req.SandboxID, v)
	for _, vol := range req.Volumes {
		if err := d.mountExistingVolume(ctx, req.SandboxID, vol.ID, vol.Name); err != nil {
			_ = d.Destroy(ctx, req.SandboxID)
			return nil, fmt.Errorf("attach volume %s at create: %w", vol.ID, err)
		}
	}
	return sb, nil
}

// provision returns a ready VM: a warm one when the pool has it and the request
// does not need its own rootfs, otherwise a cold boot.
func (d *Driver) provision(ctx context.Context, req runtime.CreateRequest) (*vm, error) {
	size, err := d.sizeOf(req)
	if err != nil {
		return nil, err
	}
	// The warm pool holds VMs of the configured size only.
	if req.RootfsImage == "" && d.pool != nil && size == d.defaultSize() {
		if v, ok := d.pool.get(); ok {
			return v, nil
		}
	}
	return d.coldBoot(ctx, req.SandboxID, req.RootfsImage, size)
}

// vmSize is the vCPUs and memory of a VM.
type vmSize struct{ vcpus, memMiB int }

// Bounds of a VM's size. Firecracker runs at most 32 vCPUs, and a guest below
// 128 MiB does not leave room for the agent and a workload.
const (
	maxVCPUs  = 32
	minMemMiB = 128
)

func (d *Driver) defaultSize() vmSize { return vmSize{d.cfg.VCPUs, d.cfg.MemMiB} }

// sizeOf is the VM size req asks for: whole vCPUs and whole MiB, the configured
// size where req leaves one unset.
func (d *Driver) sizeOf(req runtime.CreateRequest) (vmSize, error) {
	size := d.defaultSize()
	if req.CPUNanos != 0 {
		if req.CPUNanos < 0 || req.CPUNanos%1_000_000_000 != 0 || req.CPUNanos/1_000_000_000 > maxVCPUs {
			return vmSize{}, fmt.Errorf("%w: a microVM has a whole number of vCPUs from 1 to %d", runtime.ErrInvalidRequest, maxVCPUs)
		}
		size.vcpus = int(req.CPUNanos / 1_000_000_000)
	}
	if req.MemoryBytes != 0 {
		if req.MemoryBytes%(1<<20) != 0 || req.MemoryBytes < minMemMiB<<20 {
			return vmSize{}, fmt.Errorf("%w: a microVM has a whole number of MiB of memory, %d or more", runtime.ErrInvalidRequest, minMemMiB)
		}
		size.memMiB = int(req.MemoryBytes >> 20)
	}
	return size, nil
}

// coldBoot boots a fresh microVM of the given size and waits for the agent to
// become ready.
func (d *Driver) coldBoot(ctx context.Context, id runtime.SandboxID, rootfsImage string, size vmSize) (*vm, error) {
	v, err := d.newVM("vm")
	if err != nil {
		return nil, err
	}
	v.id = id
	v.vcpus = size.vcpus
	if err := d.setMemory(v, size.memMiB); err != nil {
		_ = d.killVM(v)
		return nil, err
	}
	// M17: boot from a template's built rootfs (read-only, like the default) when provided.
	if rootfsImage != "" {
		v.rootfsOverride = rootfsImage
	}
	if err := d.boot(ctx, v); err != nil {
		_ = d.killVM(v)
		return nil, err
	}
	if err := d.waitReady(ctx, v); err != nil {
		_ = d.killVM(v)
		return nil, err
	}
	return v, nil
}

// adopt registers a VM under the sandbox id and returns the runtime view.
func (d *Driver) adopt(id runtime.SandboxID, v *vm) *runtime.Sandbox {
	v.id = id
	d.mu.Lock()
	d.vms[id] = v
	d.mu.Unlock()
	return &runtime.Sandbox{ID: id, State: runtime.StateRunning}
}

// Inspect returns the runtime view of a sandbox.
func (d *Driver) Inspect(_ context.Context, id runtime.SandboxID) (*runtime.Sandbox, error) {
	d.mu.Lock()
	_, ok := d.vms[id]
	d.mu.Unlock()
	if !ok {
		return &runtime.Sandbox{ID: id, State: runtime.StateDestroyed}, nil
	}
	return &runtime.Sandbox{ID: id, State: runtime.StateRunning}, nil
}

// Destroy tears the microVM down. Idempotent.
func (d *Driver) Destroy(ctx context.Context, id runtime.SandboxID) error {
	d.mu.Lock()
	v, ok := d.vms[id]
	delete(d.vms, id)
	pausedDir, paused := d.paused[id]
	delete(d.paused, id)
	delete(d.pausedVol, id)
	delete(d.pausedPolicy, id)
	d.mu.Unlock()
	if paused { // a paused sandbox has no live VM — just reap its durable snapshot (M16)
		_ = os.RemoveAll(pausedDir)
		if err := d.dropRemoteSnapshot(ctx, pauseRemotePrefix(string(id))); err != nil {
			return fmt.Errorf("destroy paused sandbox %s: %w", id, err)
		}
	}
	if !ok {
		return nil
	}
	return d.killVM(v)
}

// lookup returns the VM for id or ErrSandboxNotFound.
func (d *Driver) lookup(id runtime.SandboxID) (*vm, error) {
	d.mu.Lock()
	v, ok := d.vms[id]
	d.mu.Unlock()
	if !ok {
		return nil, runtime.ErrSandboxNotFound
	}
	return v, nil
}

// Exec runs a command in the microVM via the in-guest agent.
func (d *Driver) Exec(_ context.Context, id runtime.SandboxID, req runtime.ExecRequest) (*runtime.ExecResult, error) {
	v, err := d.lookup(id)
	if err != nil {
		return nil, err
	}
	areq := &agentproto.Request{
		Op:      agentproto.OpExec,
		Cmd:     req.Cmd,
		Env:     req.Env,
		WorkDir: req.WorkingDir,
	}
	if req.Stdin != nil {
		b, rerr := io.ReadAll(io.LimitReader(req.Stdin, maxExecOutput))
		if rerr != nil {
			return nil, rerr
		}
		areq.StdinB64 = b
	}
	// A hostile/wedged guest must never hang the control-plane thread forever: cap
	// the round-trip at MaxExecTimeout even when the caller passes no timeout (B1).
	timeout := req.Timeout
	if timeout <= 0 || timeout > d.cfg.MaxExecTimeout {
		timeout = d.cfg.MaxExecTimeout
	}
	resp, err := d.roundTrip(v, areq, timeout)
	if err != nil {
		return nil, err
	}
	if resp.Err != "" {
		return nil, fmt.Errorf("%w: %s", runtime.ErrInvalidRequest, resp.Err)
	}
	return &runtime.ExecResult{ExitCode: resp.ExitCode, Stdout: resp.Stdout, Stderr: resp.Stderr, Truncated: resp.Truncated}, nil
}

// WriteFile writes r to path inside the microVM.
func (d *Driver) WriteFile(_ context.Context, id runtime.SandboxID, path string, r io.Reader) error {
	v, err := d.lookup(id)
	if err != nil {
		return err
	}
	data, err := io.ReadAll(io.LimitReader(r, 32<<20))
	if err != nil {
		return err
	}
	resp, err := d.roundTrip(v, &agentproto.Request{Op: agentproto.OpWrite, Path: path, Data: data}, d.cfg.FileOpTimeout)
	if err != nil {
		return err
	}
	if resp.Err != "" {
		return fmt.Errorf("%w: %s", runtime.ErrInvalidRequest, resp.Err)
	}
	return nil
}

// ReadFile returns the content of path inside the microVM.
func (d *Driver) ReadFile(_ context.Context, id runtime.SandboxID, path string) (io.ReadCloser, error) {
	v, err := d.lookup(id)
	if err != nil {
		return nil, err
	}
	resp, err := d.roundTrip(v, &agentproto.Request{Op: agentproto.OpRead, Path: path}, d.cfg.FileOpTimeout)
	if err != nil {
		return nil, err
	}
	if resp.Err == "not_found" {
		return nil, runtime.ErrFileNotFound
	}
	if resp.Err != "" {
		return nil, fmt.Errorf("%w: %s", runtime.ErrInvalidRequest, resp.Err)
	}
	return io.NopCloser(bytes.NewReader(resp.Data)), nil
}

// DeleteFile removes path inside the microVM.
func (d *Driver) DeleteFile(_ context.Context, id runtime.SandboxID, path string) error {
	v, err := d.lookup(id)
	if err != nil {
		return err
	}
	resp, err := d.roundTrip(v, &agentproto.Request{Op: agentproto.OpDelete, Path: path}, d.cfg.FileOpTimeout)
	if err != nil {
		return err
	}
	if resp.Err != "" {
		return fmt.Errorf("%w: %s", runtime.ErrInvalidRequest, resp.Err)
	}
	return nil
}

// ListFiles lists a directory inside the microVM.
func (d *Driver) ListFiles(_ context.Context, id runtime.SandboxID, path string) ([]runtime.FileEntry, error) {
	v, err := d.lookup(id)
	if err != nil {
		return nil, err
	}
	resp, err := d.roundTrip(v, &agentproto.Request{Op: agentproto.OpList, Path: path}, d.cfg.FileOpTimeout)
	if err != nil {
		return nil, err
	}
	if resp.Err == "not_found" {
		return nil, runtime.ErrFileNotFound
	}
	if resp.Err != "" {
		return nil, fmt.Errorf("%w: %s", runtime.ErrInvalidRequest, resp.Err)
	}
	out := make([]runtime.FileEntry, 0, len(resp.Entries))
	for _, e := range resp.Entries {
		out = append(out, runtime.FileEntry{Name: e.Name, Size: e.Size, IsDir: e.IsDir})
	}
	return out, nil
}

// Close tears down all VMs (including the warm pool). For graceful shutdown.
func (d *Driver) Close() error {
	if d.pool != nil {
		d.pool.drain()
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	for id, v := range d.vms {
		_ = d.killVM(v)
		delete(d.vms, id)
	}
	return nil
}

// killVM stops the firecracker process, removes the VM's home and gives its uid
// back.
func (d *Driver) killVM(v *vm) error {
	d.stopVM(v)
	return nil
}

// sanitize keeps a sandbox id safe as a directory name.
func sanitize(s string) string {
	out := make([]rune, 0, len(s))
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' {
			out = append(out, r)
		} else {
			out = append(out, '_')
		}
	}
	return string(out)
}

// ProcessLocal reports that the microVM handles live in this process: another
// process holding a second Driver cannot see or destroy these VMs.
func (d *Driver) ProcessLocal() bool { return true }

var _ runtime.ProcessLocal = (*Driver)(nil)
