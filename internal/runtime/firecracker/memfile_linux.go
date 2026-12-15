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
