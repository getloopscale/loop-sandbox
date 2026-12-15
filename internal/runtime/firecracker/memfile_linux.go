package firecracker

import (
	"fmt"
	"os"

	"golang.org/x/sys/unix"
)

// memFile is an anonymous file in RAM (memfd). The Firecracker process opens it
// through /proc/<pid>/fd/<n> of this process, so snapshot bytes go to and come
// from memory and never reach a disk in clear text. A VM loaded from it maps it
// privately, so closing it here after the load is safe.
type memFile struct{ f *os.File }

func newMemFile(name string) (*memFile, error) {
	fd, err := unix.MemfdCreate(name, unix.MFD_CLOEXEC)
	if err != nil {
		return nil, fmt.Errorf("create an in-memory file for %s: %w", name, err)
	}
	return &memFile{f: os.NewFile(uintptr(fd), name)}, nil
}

// path is where another process of the same user opens this file.
func (m *memFile) path() string {
	return fmt.Sprintf("/proc/%d/fd/%d", os.Getpid(), m.f.Fd())
}

func (m *memFile) Close() error { return m.f.Close() }

// mountSnapTmpfs mounts a tmpfs of sizeMiB at dir, owned by uid: under the jailer
// a VM writes its snapshots there, so they stay in RAM.
func mountSnapTmpfs(dir string, uid, sizeMiB int) error {
	opts := fmt.Sprintf("mode=0700,uid=%d,gid=%d,size=%dm", uid, uid, sizeMiB)
	if err := unix.Mount("tmpfs", dir, "tmpfs", unix.MS_NOSUID|unix.MS_NODEV|unix.MS_NOEXEC, opts); err != nil {
		return fmt.Errorf("mount the snapshot tmpfs at %s: %w", dir, err)
	}
	return nil
}

// resizeSnapTmpfs changes the size of the snapshot tmpfs at dir.
func resizeSnapTmpfs(dir string, uid, sizeMiB int) error {
	opts := fmt.Sprintf("mode=0700,uid=%d,gid=%d,size=%dm", uid, uid, sizeMiB)
	if err := unix.Mount("tmpfs", dir, "tmpfs", unix.MS_REMOUNT|unix.MS_NOSUID|unix.MS_NODEV|unix.MS_NOEXEC, opts); err != nil {
		return fmt.Errorf("resize the snapshot tmpfs at %s: %w", dir, err)
	}
	return nil
}

func unmountSnapTmpfs(dir string) { _ = unix.Unmount(dir, unix.MNT_DETACH) }
