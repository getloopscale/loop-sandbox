package firecracker

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/aws/aws-sdk-go-v2/aws"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/feature/s3/manager"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/smithy-go"
)

// RemoteStore keeps the sealed files of paused sandboxes and named snapshots off
// the node, so they outlive the node's disk. The files are sealed before they get
// here (see sealed.go): the store only ever holds ciphertext.
type RemoteStore interface {
	// Upload stores the file at path under key.
	Upload(ctx context.Context, key, path string) error
	// Download writes the object under key to path. The error wraps
	// fs.ErrNotExist when there is no such object.
	Download(ctx context.Context, key, path string) error
	// Delete removes the objects under keys; a key with no object is not an error.
	Delete(ctx context.Context, keys []string) error
}

// The files of a stored snapshot, in a local directory and under a remote prefix alike.
var storedSnapshotFiles = []string{sealedStateFile, sealedMemFile, snapshotRootfsFile}

// The remote prefixes of a paused sandbox and of a named snapshot.
func pauseRemotePrefix(id string) string    { return "pause/" + sanitize(id) + "/" }
func snapshotRemotePrefix(id string) string { return "snapshots/" + sanitize(id) + "/" }

// pushSnapshot uploads the stored snapshot in dir under prefix. Without a remote
// store it does nothing.
func (d *Driver) pushSnapshot(ctx context.Context, dir, prefix string) error {
	if d.cfg.RemoteStore == nil {
		return nil
	}
	for _, name := range storedSnapshotFiles {
		if err := d.cfg.RemoteStore.Upload(ctx, prefix+name, filepath.Join(dir, name)); err != nil {
			return fmt.Errorf("upload %s: %w", name, err)
		}
	}
	return nil
}

// pullSnapshot makes sure dir holds the stored snapshot, downloading it from under
// prefix when the node no longer has it. The error wraps fs.ErrNotExist when
// neither has it.
func (d *Driver) pullSnapshot(ctx context.Context, dir, prefix string) error {
	if _, err := os.Stat(filepath.Join(dir, sealedStateFile)); err == nil || d.cfg.RemoteStore == nil {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(dir), 0o700); err != nil {
		return err
	}
	tmp, err := os.MkdirTemp(filepath.Dir(dir), "download-")
	if err != nil {
		return err
	}
	for _, name := range storedSnapshotFiles {
		if err := d.cfg.RemoteStore.Download(ctx, prefix+name, filepath.Join(tmp, name)); err != nil {
			_ = os.RemoveAll(tmp)
			return fmt.Errorf("download %s: %w", name, err)
		}
	}
	// A directory that exists holds a whole snapshot.
	_ = os.RemoveAll(dir)
	if err := os.Rename(tmp, dir); err != nil {
		_ = os.RemoveAll(tmp)
		return err
	}
	return nil
}

// dropRemoteSnapshot removes the stored snapshot under prefix from the remote store.
func (d *Driver) dropRemoteSnapshot(ctx context.Context, prefix string) error {
	if d.cfg.RemoteStore == nil {
		return nil
	}
	keys := make([]string, 0, len(storedSnapshotFiles))
	for _, name := range storedSnapshotFiles {
		keys = append(keys, prefix+name)
	}
	return d.cfg.RemoteStore.Delete(ctx, keys)
}

// S3Store is a RemoteStore in an S3 bucket.
type S3Store struct {
	client *s3.Client
	bucket string
	prefix string
}

// NewS3Store returns a store in bucket, under prefix. Its credentials and region
// come from the AWS SDK's default chain: on EKS, the pod's IAM role through IRSA
// or EKS Pod Identity. It takes no access key. endpoint, when set, is the address
// of an S3 compatible server other than AWS, reached with path-style requests.
func NewS3Store(ctx context.Context, bucket, prefix, endpoint string) (*S3Store, error) {
	if bucket == "" {
		return nil, errors.New("firecracker: the snapshot bucket name is empty")
	}
	cfg, err := awsconfig.LoadDefaultConfig(ctx)
	if err != nil {
		return nil, fmt.Errorf("firecracker: load AWS configuration for the snapshot bucket: %w", err)
	}
	if cfg.Region == "" {
		return nil, errors.New("firecracker: the snapshot bucket needs an AWS region: set AWS_REGION")
	}
	client := s3.NewFromConfig(cfg, func(o *s3.Options) {
		if endpoint != "" {
			o.BaseEndpoint = aws.String(endpoint)
			o.UsePathStyle = true
		}
	})
	return &S3Store{client: client, bucket: bucket, prefix: prefix}, nil
}

// Upload implements RemoteStore. Large files go up in parts, read from disk as
// they go.
func (s *S3Store) Upload(ctx context.Context, key, path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	_, err = manager.NewUploader(s.client).Upload(ctx, &s3.PutObjectInput{
		Bucket: aws.String(s.bucket), Key: aws.String(s.prefix + key), Body: f,
	})
	if err != nil {
		return fmt.Errorf("put s3://%s/%s%s: %w", s.bucket, s.prefix, key, err)
	}
	return nil
}

// Download implements RemoteStore.
func (s *S3Store) Download(ctx context.Context, key, path string) error {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	_, err = manager.NewDownloader(s.client).Download(ctx, f, &s3.GetObjectInput{
		Bucket: aws.String(s.bucket), Key: aws.String(s.prefix + key),
	})
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		_ = os.Remove(path)
		var missing *s3types.NoSuchKey
		var apiErr smithy.APIError
		if errors.As(err, &missing) || (errors.As(err, &apiErr) && (apiErr.ErrorCode() == "NoSuchKey" || apiErr.ErrorCode() == "NotFound")) {
			return fmt.Errorf("get s3://%s/%s%s: %w", s.bucket, s.prefix, key, os.ErrNotExist)
		}
		return fmt.Errorf("get s3://%s/%s%s: %w", s.bucket, s.prefix, key, err)
	}
	return nil
}

// Delete implements RemoteStore.
func (s *S3Store) Delete(ctx context.Context, keys []string) error {
	for _, key := range keys {
		_, err := s.client.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: aws.String(s.bucket), Key: aws.String(s.prefix + key)})
		if err != nil {
			return fmt.Errorf("delete s3://%s/%s%s: %w", s.bucket, s.prefix, key, err)
		}
	}
	return nil
}
