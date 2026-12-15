//go:build !linux

package firecracker

import "errors"

func (d *Driver) setupNetwork(*vm) error {
	return errors.New("firecracker: sandbox networks need Linux")
}

func unpinNetns(string) {}
