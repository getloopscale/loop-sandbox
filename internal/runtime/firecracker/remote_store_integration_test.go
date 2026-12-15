//go:build firecracker

package firecracker

import (
	"bytes"
	"context"
	"errors"
	"io"
	"io/fs"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/johannesboyne/gofakes3"
	"github.com/johannesboyne/gofakes3/backend/s3mem"

	"github.com/getloopscale/loop-sandbox/internal/runtime"
)

// localS3 starts an S3 server in this process with one bucket, and returns a
// store on it built the way NewFromEnv builds one: the credentials and region come
// from the SDK's default chain, here the environment, never from an argument.
func localS3(t *testing.T) (*S3Store, *s3.Client) {
	t.Helper()
	srv := httptest.NewServer(gofakes3.New(s3mem.New()).Server())
	t.Cleanup(srv.Close)
	t.Setenv("AWS_ACCESS_KEY_ID", "local")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "local")
	t.Setenv("AWS_REGION", "us-east-1")
	t.Setenv("AWS_EC2_METADATA_DISABLED", "true")
	store, err := NewS3Store(context.Background(), "lsb-snapshots", "fc/", srv.URL)
	if err != nil {
		t.Fatalf("NewS3Store: %v", err)
	}
	if _, err := store.client.CreateBucket(context.Background(), &s3.CreateBucketInput{Bucket: aws.String("lsb-snapshots")}); err != nil {
		t.Fatalf("create the bucket: %v", err)
	}
	return store, store.client
}

// remoteKeys lists the object keys in the store's bucket.
func remoteKeys(t *testing.T, client *s3.Client) []string {
	t.Helper()
	out, err := client.ListObjectsV2(context.Background(), &s3.ListObjectsV2Input{Bucket: aws.String("lsb-snapshots")})
	if err != nil {
		t.Fatalf("list the bucket: %v", err)
	}
	keys := make([]string, 0, len(out.Contents))
	for _, o := range out.Contents {
		keys = append(keys, aws.ToString(o.Key))
	}
	return keys
}

func requireFileHolds(t *testing.T, d *Driver, id runtime.SandboxID, path, want, when string) {
	t.Helper()
	res, err := d.Exec(context.Background(), id, runtime.ExecRequest{Cmd: []string{"cat", path}})
	if err != nil || strings.TrimSpace(string(res.Stdout)) != want {
		t.Fatalf("%s: %s in %s: err=%v result=%+v, want %q", when, path, id, err, res, want)
	}
}

// With a remote store, a paused sandbox and a named snapshot come back with the
// same content after the node has lost every local file of them.
func TestFirecracker_pause_and_snapshot_come_back_from_s3_after_the_node_loses_them(t *testing.T) {
	store, client := localS3(t)
	d := testDriver(t)
	d.cfg.RemoteStore = store
	ctx := context.Background()

	if _, err := d.Create(ctx, runtime.CreateRequest{SandboxID: "remote", TenantID: "t"}); err != nil {
		t.Fatalf("Create: %v", err)
	}
	if res, err := d.Exec(ctx, "remote", runtime.ExecRequest{Cmd: []string{"sh", "-c", "echo before-pause > /tmp/marker"}}); err != nil || res.ExitCode != 0 {
		t.Fatalf("write the marker: err=%v result=%+v", err, res)
	}

	if err := d.Pause(ctx, "remote"); err != nil {
		t.Fatalf("Pause: %v", err)
	}
	pausedDir := filepath.Join(d.cfg.StateDir, "paused-"+sanitize("remote"))
	if _, err := os.Stat(pausedDir); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("the node still holds the pause snapshot at %s (err=%v)", pausedDir, err)
	}
	keys := remoteKeys(t, client)
	if len(keys) != len(storedSnapshotFiles) {
		t.Errorf("the bucket holds %v, want the %d files of the pause snapshot", keys, len(storedSnapshotFiles))
	}
	// The guest memory holds the marker; the bucket holds it only sealed.
	for _, key := range keys {
		obj, err := client.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String("lsb-snapshots"), Key: aws.String(key)})
		if err != nil {
			t.Fatalf("get %s: %v", key, err)
		}
		body, err := io.ReadAll(obj.Body)
		_ = obj.Body.Close()
		if err != nil {
			t.Fatalf("read %s: %v", key, err)
		}
		if bytes.Contains(body, []byte("before-pause")) {
			t.Errorf("%s holds the guest's data in clear text", key)
		}
	}
	if err := d.Resume(ctx, "remote"); err != nil {
		t.Fatalf("Resume from the bucket: %v", err)
	}
	requireFileHolds(t, d, "remote", "/tmp/marker", "before-pause", "after a resume from the bucket")
	if keys := remoteKeys(t, client); len(keys) != 0 {
		t.Errorf("after the resume the bucket still holds %v", keys)
	}

	if _, err := d.CreateSnapshot(ctx, "remote", "snap-remote"); err != nil {
		t.Fatalf("CreateSnapshot: %v", err)
	}
	if err := os.RemoveAll(d.namedSnapshotDir("snap-remote")); err != nil {
		t.Fatalf("remove the local copy of the snapshot: %v", err)
	}
	if _, err := d.RestoreSnapshot(ctx, "snap-remote", "restored"); err != nil {
		t.Fatalf("RestoreSnapshot from the bucket: %v", err)
	}
	requireFileHolds(t, d, "restored", "/tmp/marker", "before-pause", "in a sandbox restored from the bucket")

	if err := d.DeleteSnapshot(ctx, "snap-remote"); err != nil {
		t.Fatalf("DeleteSnapshot: %v", err)
	}
	if keys := remoteKeys(t, client); len(keys) != 0 {
		t.Errorf("after the delete the bucket still holds %v", keys)
	}
	if _, err := d.RestoreSnapshot(ctx, "snap-remote", "gone"); !errors.Is(err, runtime.ErrSnapshotNotFound) {
		t.Errorf("RestoreSnapshot of a deleted snapshot: err = %v, want ErrSnapshotNotFound", err)
	}
	for _, id := range []runtime.SandboxID{"remote", "restored"} {
		if err := d.Destroy(ctx, id); err != nil {
			t.Errorf("Destroy %s: %v", id, err)
		}
	}
}
