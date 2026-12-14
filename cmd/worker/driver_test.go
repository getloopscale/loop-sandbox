//go:build !fakedriver

package main

import (
	"strings"
	"testing"
)

// A production build has no fake driver: asking for it, or for nothing, must stop
// the worker with an error that names the drivers it does accept.
func TestSelectDriverRejectsFakeAndEmptyInProductionBuild(t *testing.T) {
	for _, name := range []string{"fake", "", "dockerr"} {
		driver, err := selectDriver(name)
		if err == nil {
			t.Fatalf("selectDriver(%q) = %T, want an error", name, driver)
		}
		if !strings.Contains(err.Error(), "container") {
			t.Errorf("selectDriver(%q) error %q does not name the valid driver container", name, err)
		}
		if strings.Contains(err.Error(), "|fake") || strings.Contains(err.Error(), "fake|") {
			t.Errorf("selectDriver(%q) error %q lists fake as a valid driver", name, err)
		}
	}
}
