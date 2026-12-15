package firecracker

import (
	"context"
	"strings"
	"testing"
)

func TestNewS3StoreWithoutARegionIsRefused(t *testing.T) {
	t.Setenv("AWS_REGION", "")
	t.Setenv("AWS_DEFAULT_REGION", "")
	t.Setenv("AWS_CONFIG_FILE", "/nonexistent")
	t.Setenv("AWS_SHARED_CREDENTIALS_FILE", "/nonexistent")

	_, err := NewS3Store(context.Background(), "bucket", "", "")

	if err == nil || !strings.Contains(err.Error(), "AWS_REGION") {
		t.Errorf("NewS3Store without a region: err = %v, want one that names AWS_REGION", err)
	}
}

func TestNewS3StoreNeedsNoAccessKey(t *testing.T) {
	t.Setenv("AWS_REGION", "us-east-1")
	t.Setenv("AWS_ACCESS_KEY_ID", "")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "")
	t.Setenv("AWS_CONFIG_FILE", "/nonexistent")
	t.Setenv("AWS_SHARED_CREDENTIALS_FILE", "/nonexistent")

	// Credentials are resolved when a request is signed, from the pod's role on EKS,
	// so building the store asks for none.
	if _, err := NewS3Store(context.Background(), "bucket", "", ""); err != nil {
		t.Errorf("NewS3Store with no access key in the environment: %v", err)
	}
}
