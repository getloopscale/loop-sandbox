//go:build !linux

package firecracker

import (
	"errors"
	"os"
)

// memFile needs memfd_create, which only Linux has. Firecracker runs only on
// Linux, so on other systems the driver builds but cannot snapshot.
type memFile struct{ f *os.File }

func newMemFile(string) (*memFile, error) {
	return nil, errors.New("in-memory snapshot files need Linux")
}

func (m *memFile) path() string { return "" }

func (m *memFile) Close() error { return nil }
