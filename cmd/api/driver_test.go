//go:build !fakedriver && fakedriver

package main

import (
	"os/exec"
	"strings"
	"testing"
)

// A production build has no fake driver: asking for it, or for nothing, must stop
// the process with an error that names the drivers this binary does have.
func TestSelectDriverRejectsFakeAndEmptyInProductionBuild(t *testing.T) {
	for _, name := range []string{"fake", "", "dockerr"} {
		driver, err := selectDriver(name)
		if err == nil {
			t.Fatalf("selectDriver(%q) = %T, want an error", name, driver)
		}
		for _, valid := range []string{"container", "firecracker"} {
			if !strings.Contains(err.Error(), valid) {
				t.Errorf("selectDriver(%q) error %q does not name the valid driver %q", name, err, valid)
			}
		}
		if strings.Contains(err.Error(), "|fake") || strings.Contains(err.Error(), "fake|") {
			t.Errorf("selectDriver(%q) error %q lists fake as a valid driver", name, err)
		}
	}
}

// The fake driver runs tenant commands on the host when sessions are allowed, so it
// must not be linked into the server binaries at all, not just be unselected.
func TestProductionBinariesDoNotLinkTheFakeDriver(t *testing.T) {
	if _, err := exec.LookPath("go"); err != nil {
		t.Skip("go toolchain not on PATH")
	}
	const fakePkg = "github.com/getloopscale/loop-sandbox/internal/runtime/fake"
	for _, cmd := range []string{"../api", "../worker"} {
		out, err := exec.Command("go", "list", "-deps", cmd).CombinedOutput()
		if err != nil {
			t.Fatalf("go list -deps %s: %v\n%s", cmd, err, out)
		}
		for _, pkg := range strings.Split(string(out), "\n") {
			if strings.TrimSpace(pkg) == fakePkg {
				t.Errorf("%s links %s in a build without the fakedriver tag", cmd, fakePkg)
			}
		}
	}
}
