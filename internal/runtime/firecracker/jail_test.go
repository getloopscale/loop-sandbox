package firecracker

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// fakeAssets writes empty files where New expects the firecracker binary, the
// kernel and the rootfs. New only checks that they exist.
func fakeAssets(t *testing.T) Config {
	t.Helper()
	// Short: a jailed VM's socket path must fit a unix socket, and t.TempDir is long.
	dir, err := os.MkdirTemp("", "lsbj-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	cfg := Config{StateDir: filepath.Join(dir, "state")}
	for name, dst := range map[string]*string{"firecracker": &cfg.FirecrackerBin, "vmlinux": &cfg.KernelPath, "rootfs.ext4": &cfg.RootfsPath, "jailer": &cfg.JailerBin} {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, nil, 0o755); err != nil {
			t.Fatal(err)
		}
		*dst = p
	}
	return cfg
}

func TestNewWithTheJailerRefusesToRunWithoutRoot(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("runs as root: the check under test only fires for another uid")
	}
	_, err := New(fakeAssets(t))
	if err == nil || !strings.Contains(err.Error(), "needs root") {
		t.Errorf("New with a jailer as uid %d = %v, want an error that the jailer needs root", os.Geteuid(), err)
	}
}

func TestNewFromEnvRejectsAJailerUIDRangeThatIsNotAPositiveNumber(t *testing.T) {
	cfg := fakeAssets(t)
	t.Setenv("LOOPSANDBOX_FC_BIN", cfg.FirecrackerBin)
	t.Setenv("LOOPSANDBOX_FC_KERNEL", cfg.KernelPath)
	t.Setenv("LOOPSANDBOX_FC_ROOTFS", cfg.RootfsPath)
	t.Setenv("LOOPSANDBOX_FC_STATEDIR", cfg.StateDir)
	t.Setenv("LOOPSANDBOX_FC_JAILER", cfg.JailerBin)
	for _, bad := range []string{"0", "-5", "many"} {
		t.Setenv("LOOPSANDBOX_FC_JAILER_UID_BASE", bad)
		if _, err := NewFromEnv(); err == nil || !strings.Contains(err.Error(), "LOOPSANDBOX_FC_JAILER_UID_BASE") {
			t.Errorf("LOOPSANDBOX_FC_JAILER_UID_BASE=%q: NewFromEnv = %v, want an error naming the variable", bad, err)
		}
	}
}

func TestJailerUIDsAreDistinctUntilReleasedAndRunOut(t *testing.T) {
	d := &Driver{cfg: Config{JailerUIDBase: 5000, JailerUIDCount: 2}, uidInUse: map[int]bool{}}
	a, err := d.allocUID()
	if err != nil {
		t.Fatal(err)
	}
	b, err := d.allocUID()
	if err != nil {
		t.Fatal(err)
	}
	if a == b || a < 5000 || b < 5000 || a > 5001 || b > 5001 {
		t.Fatalf("allocated %d and %d, want 5000 and 5001", a, b)
	}
	if _, err := d.allocUID(); err == nil {
		t.Fatal("a third uid from a range of 2 was handed out")
	}
	d.releaseUID(a)
	if c, err := d.allocUID(); err != nil || c != a {
		t.Fatalf("after releasing %d, allocUID = %d, %v; want %d", a, c, err, a)
	}
}
