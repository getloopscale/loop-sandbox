//go:build firecracker

package firecracker

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/getloopscale/loop-sandbox/internal/runtime"
)

// A secret reaches a sandbox as an environment variable, so a process that keeps running holds
// the value in guest memory. Neither a pause nor a named snapshot may write that value to the
// host disk, and the process must still hold it after the sandbox comes back.
func TestFirecracker_pause_and_snapshot_store_no_secret_value_on_disk(t *testing.T) {
	d := testDriver(t)
	ctx := context.Background()
	marker := randomMarker(t)

	if _, err := d.Create(ctx, runtime.CreateRequest{SandboxID: "sec1", TenantID: "t"}); err != nil {
		t.Fatalf("create: %v", err)
	}
	// A long running process started with the secret, as a server in the sandbox would be.
	res, err := d.Exec(ctx, "sec1", runtime.ExecRequest{
		Cmd: []string{"sh", "-c", "sleep 600 </dev/null >/dev/null 2>&1 & echo $!"},
		Env: map[string]string{"LSB_TEST_SECRET": marker},
	})
	if err != nil || res.ExitCode != 0 {
		t.Fatalf("start the process that holds the secret: err=%v result=%+v", err, res)
	}
	pid := strings.TrimSpace(string(res.Stdout))
	requireEnvironHolds(t, d, "sec1", pid, marker)

	if _, err := d.CreateSnapshot(ctx, "sec1", "snap-sec1"); err != nil {
		t.Fatalf("CreateSnapshot: %v", err)
	}
	requireNoFileHolds(t, d.cfg.StateDir, marker, "after a named snapshot")

	if err := d.Pause(ctx, "sec1"); err != nil {
		t.Fatalf("Pause: %v", err)
	}
	requireNoFileHolds(t, d.cfg.StateDir, marker, "while the sandbox is paused")

	if err := d.Resume(ctx, "sec1"); err != nil {
		t.Fatalf("Resume: %v", err)
	}
	requireEnvironHolds(t, d, "sec1", pid, marker)
	requireNoFileHolds(t, d.cfg.StateDir, marker, "after the resume")

	if _, err := d.RestoreSnapshot(ctx, "snap-sec1", "sec2"); err != nil {
		t.Fatalf("RestoreSnapshot: %v", err)
	}
	requireEnvironHolds(t, d, "sec2", pid, marker)
	requireNoFileHolds(t, d.cfg.StateDir, marker, "after a restore from the snapshot")

	for _, id := range []runtime.SandboxID{"sec1", "sec2"} {
		if err := d.Destroy(ctx, id); err != nil {
			t.Errorf("destroy %s: %v", id, err)
		}
	}
	if err := d.DeleteSnapshot(ctx, "snap-sec1"); err != nil {
		t.Errorf("delete snapshot: %v", err)
	}
}

func randomMarker(t *testing.T) string {
	t.Helper()
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		t.Fatalf("random marker: %v", err)
	}
	return "lsb-secret-marker-" + hex.EncodeToString(b)
}

// requireEnvironHolds reads the environment of pid inside the sandbox and fails unless it
// holds marker.
func requireEnvironHolds(t *testing.T, d *Driver, id runtime.SandboxID, pid, marker string) {
	t.Helper()
	res, err := d.Exec(context.Background(), id, runtime.ExecRequest{Cmd: []string{"cat", "/proc/" + pid + "/environ"}})
	if err != nil || res.ExitCode != 0 {
		t.Fatalf("read the environment of process %s in %s: err=%v result=%+v", pid, id, err, res)
	}
	if !bytes.Contains(res.Stdout, []byte(marker)) {
		t.Fatalf("process %s in %s does not hold the secret any more", pid, id)
	}
}

// requireNoFileHolds fails when any regular file under dir, on dir's own
// filesystem, contains marker. Another filesystem mounted under dir is not the
// disk: under the jailer each VM's snapshot tmpfs is RAM, and a restored VM's
// memory is there while it runs.
func requireNoFileHolds(t *testing.T, dir, marker, when string) {
	t.Helper()
	needle := []byte(marker)
	disk := deviceOf(t, dir)
	err := filepath.WalkDir(dir, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() && deviceOf(t, path) != disk {
			return filepath.SkipDir
		}
		if !entry.Type().IsRegular() {
			return nil
		}
		found, err := fileContains(path, needle)
		if err != nil {
			return err
		}
		if found {
			t.Errorf("%s: %s holds the secret value in clear text", when, path)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("%s: scan %s: %v", when, dir, err)
	}
}

func deviceOf(t *testing.T, path string) uint64 {
	t.Helper()
	var st syscall.Stat_t
	if err := syscall.Stat(path, &st); err != nil {
		t.Fatalf("stat %s: %v", path, err)
	}
	return uint64(st.Dev)
}

// fileContains streams path and reports whether needle occurs in it, across chunk borders too.
func fileContains(path string, needle []byte) (bool, error) {
	f, err := os.Open(path)
	if err != nil {
		return false, err
	}
	defer func() { _ = f.Close() }()
	buf := make([]byte, 1<<20)
	carry := 0
	for {
		n, err := f.Read(buf[carry:])
		if bytes.Contains(buf[:carry+n], needle) {
			return true, nil
		}
		if err == io.EOF {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		// Keep the tail, so a needle split across two reads is still found.
		keep := min(len(needle)-1, carry+n)
		copy(buf, buf[carry+n-keep:carry+n])
		carry = keep
	}
}
