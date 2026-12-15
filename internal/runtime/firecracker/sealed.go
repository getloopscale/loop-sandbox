package firecracker

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/getloopscale/loop-sandbox/internal/sealedfile"
)

// A paused sandbox and a named snapshot hold the whole guest memory, and with it
// every secret a process in the guest holds in its environment. Firecracker writes
// the snapshot into in-memory files, and the driver stores them on disk only
// sealed (see internal/sealedfile). A restore opens them back into in-memory files.
// No clear text copy of the guest memory is ever written to StateDir.
const (
	sealedStateFile = "snapshot_file.sealed"
	sealedMemFile   = "mem_file.sealed"
)

// memSnapshot is a snapshot held in two in-memory files.
type memSnapshot struct{ state, mem *memFile }

func newMemSnapshot() (*memSnapshot, error) {
	state, err := newMemFile("lsb-snapshot-state")
	if err != nil {
		return nil, err
	}
	mem, err := newMemFile("lsb-snapshot-mem")
	if err != nil {
		_ = state.Close()
		return nil, err
	}
	return &memSnapshot{state: state, mem: mem}, nil
}

// paths is what Firecracker reads and writes.
func (s *memSnapshot) paths() *snapshot {
	return &snapshot{statePath: s.state.path(), memPath: s.mem.path()}
}

func (s *memSnapshot) Close() {
	_ = s.state.Close()
	_ = s.mem.Close()
}

// The binding ties a sealed file to what it is: a paused sandbox's files cannot be
// opened as a named snapshot, or as another sandbox's.
func pauseBinding(id string) string           { return "firecracker pause\x00" + id }
func snapshotBinding(id string) string        { return "firecracker snapshot\x00" + id }
func fileBinding(binding, name string) []byte { return []byte(binding + "\x00" + name) }

// sealInto writes s, sealed, into dir.
func (d *Driver) sealInto(s *memSnapshot, dir, binding string) error {
	for _, f := range []struct {
		src  *memFile
		name string
	}{{s.state, sealedStateFile}, {s.mem, sealedMemFile}} {
		if err := sealFile(f.src, filepath.Join(dir, f.name), d.snapshotKey, fileBinding(binding, f.name)); err != nil {
			return err
		}
	}
	return nil
}

func sealFile(src *memFile, path string, key sealedfile.KeyWrapper, binding []byte) error {
	if _, err := src.f.Seek(0, io.SeekStart); err != nil {
		return fmt.Errorf("rewind %s: %w", filepath.Base(path), err)
	}
	out, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	if err := sealedfile.Seal(out, src.f, key, binding); err != nil {
		_ = out.Close()
		return fmt.Errorf("seal %s: %w", filepath.Base(path), err)
	}
	if err := out.Close(); err != nil {
		return fmt.Errorf("write %s: %w", filepath.Base(path), err)
	}
	return nil
}

// errUnsealedSnapshot is returned for a snapshot written before snapshots were
// sealed: the driver no longer loads clear text guest memory.
var errUnsealedSnapshot = errors.New("written before snapshots were sealed at rest; take it again")

// openFrom opens the sealed files in dir into memory. The error wraps
// fs.ErrNotExist when dir holds no snapshot.
func (d *Driver) openFrom(dir, binding string) (*memSnapshot, error) {
	if _, err := os.Stat(filepath.Join(dir, sealedStateFile)); err != nil {
		if _, oldErr := os.Stat(filepath.Join(dir, snapshotStateFile)); oldErr == nil {
			return nil, errUnsealedSnapshot
		}
		return nil, err
	}
	s, err := newMemSnapshot()
	if err != nil {
		return nil, err
	}
	for _, f := range []struct {
		dst  *memFile
		name string
	}{{s.state, sealedStateFile}, {s.mem, sealedMemFile}} {
		if err := openFile(filepath.Join(dir, f.name), f.dst, d.snapshotKey, fileBinding(binding, f.name)); err != nil {
			s.Close()
			return nil, err
		}
	}
	return s, nil
}

func openFile(path string, dst *memFile, key sealedfile.KeyWrapper, binding []byte) error {
	in, err := os.Open(path)
	if err != nil {
		return err
	}
	defer func() { _ = in.Close() }()
	if err := sealedfile.Open(dst.f, in, key, binding); err != nil {
		return fmt.Errorf("open %s: %w", filepath.Base(path), err)
	}
	return nil
}

// sealedSize is the size on disk of the sealed snapshot in dir.
func sealedSize(dir string) (int64, error) {
	var size int64
	for _, name := range []string{sealedStateFile, sealedMemFile} {
		info, err := os.Stat(filepath.Join(dir, name))
		if err != nil {
			return 0, err
		}
		size += info.Size()
	}
	return size, nil
}
