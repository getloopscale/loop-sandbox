package firecracker

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
)

// Every file a firecracker process opens has a fixed name relative to its VM's
// home directory. Without the jailer the process runs with that directory as its
// working directory; under the jailer the directory is its chroot. Either way the
// names below are what the VM config, the API calls and the snapshots record, so
// a snapshot taken in one home restores in any other home that has the same names.
const (
	kernelName      = "vmlinux"
	rootfsName      = "rootfs.ext4"
	volumeName      = "volume.ext4"
	snapSlotName    = "snapshot-" + slotFileName
	apiSockName     = "api.sock"
	vmConfigName    = "vm.json"
	snapInStateName = "snapshot.in"
	snapInMemName   = "mem.in"
	// snapTmpDir holds, under the jailer, the snapshots a VM writes and the ones it
	// is restored from that carry tenant memory. It is a tmpfs, so they never
	// reach a disk (see sealed.go).
	snapTmpDir = "snap"
	// snapTmpSlackMiB is room in that tmpfs beyond the guest memory, for the state file.
	snapTmpSlackMiB = 64
	// A VM restored from a snapshot keeps mem.in mapped for its whole life, so a
	// snapshot of that VM is written under other names: writing it to mem.in would
	// truncate the file the VM's memory comes from.
	snapOutStateName = "snapshot.out"
	snapOutMemName   = "mem.out"
)

// Defaults of the uid range the jailer runs VMs under. The range sits far above
// the uids a distribution hands out, and every VM takes one uid of its own.
const (
	defaultJailerUIDBase  = 900000
	defaultJailerUIDCount = 10000
)

// jailIDLen is the length of a jail id: "vm-" and 16 hex digits.
const jailIDLen = 19

// jailed reports whether VMs run under the jailer.
func (d *Driver) jailed() bool { return d.cfg.JailerBin != "" }

// jailBase is the jailer's --chroot-base-dir. The jailer puts each VM's chroot at
// <jailBase>/<firecracker binary name>/<jail id>/root.
func (d *Driver) jailBase() string { return filepath.Join(d.cfg.StateDir, "jail") }

// prepareJailer checks what the jailer needs and stages the kernel and the rootfs
// inside StateDir, so that every chroot can hard-link them instead of copying them.
func (d *Driver) prepareJailer() error {
	if _, err := os.Stat(d.cfg.JailerBin); err != nil {
		return fmt.Errorf("firecracker: jailer not found at %q: %w", d.cfg.JailerBin, err)
	}
	if os.Geteuid() != 0 {
		return fmt.Errorf("firecracker: the jailer needs root to chroot and drop each VM to its own uid, and this process runs as uid %d", os.Geteuid())
	}
	if d.cfg.JailerUIDBase <= 0 || d.cfg.JailerUIDCount <= 0 {
		return fmt.Errorf("firecracker: jailer uid range must be positive, got base %d count %d", d.cfg.JailerUIDBase, d.cfg.JailerUIDCount)
	}
	assets := filepath.Join(d.cfg.StateDir, "assets")
	if err := os.MkdirAll(assets, 0o700); err != nil {
		return err
	}
	for _, a := range []struct {
		src  string
		dst  *string
		name string
	}{{d.cfg.KernelPath, &d.kernelPath, kernelName}, {d.cfg.RootfsPath, &d.rootfsPath, rootfsName}} {
		staged := filepath.Join(assets, a.name)
		_ = os.Remove(staged)
		if err := linkOrCopy(a.src, staged); err != nil {
			return fmt.Errorf("firecracker: stage %s for the jailer: %w", a.src, err)
		}
		if err := shareReadOnly(staged); err != nil {
			return err
		}
		*a.dst = staged
	}
	return nil
}

// allocUID hands out the lowest free uid of the jailer range.
func (d *Driver) allocUID() (int, error) {
	d.uidMu.Lock()
	defer d.uidMu.Unlock()
	for uid := d.cfg.JailerUIDBase; uid < d.cfg.JailerUIDBase+d.cfg.JailerUIDCount; uid++ {
		if !d.uidInUse[uid] {
			d.uidInUse[uid] = true
			return uid, nil
		}
	}
	return 0, fmt.Errorf("firecracker: all %d jailer uids from %d are in use", d.cfg.JailerUIDCount, d.cfg.JailerUIDBase)
}

func (d *Driver) releaseUID(uid int) {
	d.uidMu.Lock()
	delete(d.uidInUse, uid)
	d.uidMu.Unlock()
}

// newVM creates the home of a new VM: its own directory with empty volume slots,
// and under the jailer its own uid and chroot.
func (d *Driver) newVM(prefix string) (*vm, error) {
	v := &vm{uid: -1}
	if d.jailed() {
		uid, err := d.allocUID()
		if err != nil {
			return nil, err
		}
		v.uid = uid
		var b [8]byte
		if _, err := rand.Read(b[:]); err != nil {
			d.releaseUID(uid)
			return nil, err
		}
		v.jailID = "vm-" + hex.EncodeToString(b[:])
		v.home = filepath.Join(d.jailBase(), filepath.Base(d.cfg.FirecrackerBin), v.jailID)
		v.dir = filepath.Join(v.home, "root")
		if err := os.MkdirAll(v.dir, 0o700); err != nil {
			d.releaseUID(uid)
			return nil, err
		}
	} else {
		dir, err := os.MkdirTemp(d.cfg.StateDir, prefix+"-")
		if err != nil {
			return nil, err
		}
		v.home, v.dir = dir, dir
	}
	v.udsPath = filepath.Join(v.dir, udsName)
	v.slotPath = filepath.Join(v.dir, slotFileName)
	v.vcpus, v.memMiB = d.cfg.VCPUs, d.cfg.MemMiB
	fail := func(err error) (*vm, error) {
		d.stopVM(v)
		return nil, err
	}
	if err := v.own(v.dir); err != nil {
		return fail(err)
	}
	if d.jailed() {
		snapDir := filepath.Join(v.dir, snapTmpDir)
		if err := os.Mkdir(snapDir, 0o700); err != nil {
			return fail(err)
		}
		if err := mountSnapTmpfs(snapDir, v.uid, snapTmpfsMiB(v.memMiB)); err != nil {
			return fail(err)
		}
		v.snapMounted = true
	}
	for _, slot := range []string{slotFileName, snapSlotName} {
		p := filepath.Join(v.dir, slot)
		if err := createSlotFile(p); err != nil {
			return fail(err)
		}
		if err := v.own(p); err != nil {
			return fail(err)
		}
	}
	if d.networkEnabled() {
		if err := d.setupNetwork(v); err != nil {
			return fail(err)
		}
	}
	return v, nil
}

// own hands path to the VM's uid. Without the jailer the VM runs as this process
// and owns its files already.
func (v *vm) own(path string) error {
	if v.uid < 0 {
		return nil
	}
	if err := os.Lchown(path, v.uid, v.uid); err != nil {
		return fmt.Errorf("give %s to the VM's uid %d: %w", path, v.uid, err)
	}
	return nil
}

// placeFile makes the host file src visible to the VM under name. A writable file
// becomes the VM's own; a read-only one is kept by root and readable by all, so a
// VM that escapes its VMM still cannot change a file another VM reads.
func (d *Driver) placeFile(v *vm, src, name string, writable bool) error {
	dst := filepath.Join(v.dir, name)
	_ = os.Remove(dst)
	if !d.jailed() {
		abs, err := filepath.Abs(src)
		if err != nil {
			return err
		}
		return os.Symlink(abs, dst)
	}
	// A chroot cannot follow a symlink out of itself: link the file in.
	err := os.Link(src, dst)
	if errors.Is(err, syscall.EXDEV) {
		if writable {
			return fmt.Errorf("firecracker: %s is on another filesystem than the state dir %s, and a file the VM writes cannot be copied into its chroot", src, d.cfg.StateDir)
		}
		err = copyFile(src, dst)
	}
	if err != nil {
		return fmt.Errorf("place %s in the VM's home: %w", src, err)
	}
	if writable {
		return v.own(dst)
	}
	return shareReadOnly(dst)
}

// shareReadOnly gives path to root and makes it readable by every VM uid.
func shareReadOnly(path string) error {
	if err := os.Lchown(path, 0, 0); err != nil {
		return err
	}
	return os.Chmod(path, 0o644)
}

// startFirecracker starts the VM's firecracker process with args, logging to
// logName in the VM's home. Under the jailer the process is chrooted to the home
// and runs as the VM's uid; the jailer execs firecracker in place, so the returned
// process is the VMM itself.
func (d *Driver) startFirecracker(v *vm, logName string, args ...string) (*exec.Cmd, error) {
	logf, err := os.Create(filepath.Join(v.dir, logName))
	if err != nil {
		return nil, err
	}
	var cmd *exec.Cmd
	if d.jailed() {
		uid := strconv.Itoa(v.uid)
		jargs := []string{
			"--id", v.jailID, "--exec-file", d.cfg.FirecrackerBin,
			"--uid", uid, "--gid", uid, "--chroot-base-dir", d.jailBase(),
		}
		if v.net != nil {
			jargs = append(jargs, "--netns", v.net.nsPath)
		}
		jargs = append(jargs, "--")
		cmd = exec.Command(d.cfg.JailerBin, append(jargs, args...)...) //nolint:gosec // configured binary, driver-built args
	} else {
		cmd = exec.Command(d.cfg.FirecrackerBin, args...) //nolint:gosec // configured binary, driver-built args
		cmd.Dir = v.dir
	}
	cmd.Stdout, cmd.Stderr = logf, logf
	err = cmd.Start()
	// The process holds its own copy of the log fd; never keep ours for the VM's life.
	_ = logf.Close()
	if err != nil {
		return nil, fmt.Errorf("start firecracker: %w", err)
	}
	return cmd, nil
}

// stopVM kills the VM's process, removes its home and its network, and gives its
// uid back.
func (d *Driver) stopVM(v *vm) {
	stopProc(v.cmd)
	if v.snapMounted {
		unmountSnapTmpfs(filepath.Join(v.dir, snapTmpDir))
		v.snapMounted = false
	}
	if v.net != nil {
		v.net.close()
		v.net = nil
	}
	if v.home != "" {
		_ = os.RemoveAll(v.home)
	}
	if v.uid >= 0 {
		d.releaseUID(v.uid)
		v.uid = -1
	}
}

// keepSnapshotOutput moves a snapshot the VM wrote in its home to statePath and
// memPath. Under the jailer the files leave the VM's uid: they belong to root and
// any VM restored from them can read them.
func (d *Driver) keepSnapshotOutput(v *vm, statePath, memPath string) error {
	for _, f := range []struct{ name, dst string }{{snapOutStateName, statePath}, {snapOutMemName, memPath}} {
		src := filepath.Join(v.dir, f.name)
		if err := os.Rename(src, f.dst); err != nil {
			_ = os.Remove(src)
			return fmt.Errorf("move %s out of the VM's home: %w", f.name, err)
		}
		if d.jailed() {
			if err := shareReadOnly(f.dst); err != nil {
				return err
			}
		}
	}
	return nil
}

// takeSnapshotFiles opens the snapshot a jailed VM wrote into its tmpfs and
// unlinks it there: the open files keep it in RAM, and the VM can no longer change it.
func takeSnapshotFiles(statePath, memPath string) (*memSnapshot, error) {
	var files [2]*os.File
	for i, p := range []string{statePath, memPath} {
		f, err := os.Open(p)
		if err != nil {
			for _, g := range files[:i] {
				_ = g.Close()
			}
			return nil, fmt.Errorf("take the snapshot the VM wrote: %w", err)
		}
		_ = os.Remove(p)
		files[i] = f
	}
	return &memSnapshot{state: &memFile{f: files[0]}, mem: &memFile{f: files[1]}}, nil
}

// snapTmpfsMiB is the size of the snapshot tmpfs of a VM with memMiB of memory.
// A restored VM keeps the memory file it was loaded from mapped for its whole life,
// so a snapshot it takes later needs room for a second copy. The size is a limit:
// the tmpfs uses only the RAM its files fill.
func snapTmpfsMiB(memMiB int) int { return 2*memMiB + snapTmpSlackMiB }

// setMemory sets the guest memory of v, before it boots or loads a snapshot. The
// snapshot tmpfs of a jailed VM grows with it, so a snapshot of the whole memory fits.
func (d *Driver) setMemory(v *vm, memMiB int) error {
	if v.snapMounted && memMiB != v.memMiB {
		if err := resizeSnapTmpfs(filepath.Join(v.dir, snapTmpDir), v.uid, snapTmpfsMiB(memMiB)); err != nil {
			return err
		}
	}
	v.memMiB = memMiB
	return nil
}

// placeSnapshotInput makes a snapshot file the VM loads visible in its home and
// returns the name to load it by. A file of this process's memory (a fork, a
// resume, a restore) holds tenant memory: without the jailer the VM opens it
// where it is, and under the jailer it is copied into the VM's tmpfs. A file on
// disk (the warm pool's base snapshot) is linked in.
func (d *Driver) placeSnapshotInput(v *vm, src, name string) (string, error) {
	if !strings.HasPrefix(src, "/proc/") {
		return name, d.placeFile(v, src, name, false)
	}
	if !d.jailed() {
		return src, nil
	}
	rel := filepath.Join(snapTmpDir, name)
	if err := copyFile(src, filepath.Join(v.dir, rel)); err != nil {
		return "", fmt.Errorf("copy %s into the VM's tmpfs: %w", name, err)
	}
	return rel, v.own(filepath.Join(v.dir, rel))
}

// snapshotRootfsFile records, next to a stored snapshot, the host path of the
// rootfs its VM booted from. A restored VM must find that rootfs under rootfsName.
const snapshotRootfsFile = "rootfs-path"

func writeSnapshotRootfs(dir, rootfs string) error {
	return os.WriteFile(filepath.Join(dir, snapshotRootfsFile), []byte(rootfs), 0o600)
}

// readSnapshotRootfs returns the rootfs recorded with a snapshot, or def for a
// snapshot stored before the record existed.
func readSnapshotRootfs(dir, def string) string {
	b, err := os.ReadFile(filepath.Join(dir, snapshotRootfsFile))
	if err != nil || len(b) == 0 {
		return def
	}
	return string(b)
}

// linkOrCopy hard-links src to dst, or copies it when they sit on two filesystems.
func linkOrCopy(src, dst string) error {
	err := os.Link(src, dst)
	if errors.Is(err, syscall.EXDEV) {
		return copyFile(src, dst)
	}
	return err
}
