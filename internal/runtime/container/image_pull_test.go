package container

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/docker/docker/client"
	"github.com/getloopscale/loop-sandbox/internal/runtime"
)

const pulledImage = "ghcr.io/example/missing:template-base-1"

// newDriverOnDaemon returns a driver whose Docker client talks to a fake daemon.
// The image is never present locally, and pull answers what the handler writes.
func newDriverOnDaemon(t *testing.T, pull http.HandlerFunc) *Driver {
	t.Helper()
	daemon := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/json") && strings.Contains(r.URL.Path, "/images/"):
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"message":"No such image"}`))
		case strings.HasSuffix(r.URL.Path, "/images/create"):
			pull(w, r)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(daemon.Close)
	cli, err := client.NewClientWithOpts(
		client.WithHost("tcp://"+strings.TrimPrefix(daemon.URL, "http://")),
		client.WithVersion("1.47"),
	)
	if err != nil {
		t.Fatalf("docker client: %v", err)
	}
	return New(cli, "busybox:latest", "", []string{pulledImage})
}

func pullError(t *testing.T, err error) *runtime.ImagePullError {
	t.Helper()
	var pull *runtime.ImagePullError
	if !errors.As(err, &pull) {
		t.Fatalf("err = %v, want a *runtime.ImagePullError", err)
	}
	if pull.Image != pulledImage {
		t.Errorf("Image = %q, want %q", pull.Image, pulledImage)
	}
	return pull
}

func TestImagePullThatTheRegistryAnswersNotFoundIsAMissingImage(t *testing.T) {
	d := newDriverOnDaemon(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"message":"failed to resolve reference \"` + pulledImage + `\": not found"}`))
	})

	err := d.ensureImage(context.Background(), pulledImage)

	if pull := pullError(t, err); !pull.Missing {
		t.Errorf("Missing = false, want true for a registry that has no such image")
	}
}

func TestImagePullThatTheRegistryRefusesIsAMissingImage(t *testing.T) {
	d := newDriverOnDaemon(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"message":"unauthorized: authentication required"}`))
	})

	err := d.ensureImage(context.Background(), pulledImage)

	if pull := pullError(t, err); !pull.Missing {
		t.Errorf("Missing = false, want true for a registry that refuses access")
	}
}

func TestImagePullThatFailsOnTheDaemonIsNotAMissingImage(t *testing.T) {
	d := newDriverOnDaemon(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`{"message":"Get \"https://ghcr.io/v2/\": dial tcp: i/o timeout"}`))
	})

	err := d.ensureImage(context.Background(), pulledImage)

	if pull := pullError(t, err); pull.Missing {
		t.Errorf("Missing = true, want false for a failure a retry can fix")
	}
}

// The daemon can accept the pull and report the failure inside the progress
// stream, with a 200 status.
func TestImagePullThatFailsInTheProgressStreamIsAnError(t *testing.T) {
	d := newDriverOnDaemon(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"status":"Pulling from example/missing"}` + "\n" +
			`{"errorDetail":{"message":"manifest unknown"},"error":"manifest unknown"}` + "\n"))
	})

	err := d.ensureImage(context.Background(), pulledImage)

	if pull := pullError(t, err); !strings.Contains(pull.Error(), "manifest unknown") {
		t.Errorf("err = %v, want the stream's error message", pull)
	}
}

func TestImagePullThatSucceedsReturnsNoError(t *testing.T) {
	d := newDriverOnDaemon(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"status":"Pulling from example/missing"}` + "\n" +
			`{"status":"Status: Downloaded newer image"}` + "\n"))
	})

	if err := d.ensureImage(context.Background(), pulledImage); err != nil {
		t.Fatalf("ensureImage = %v, want nil", err)
	}
}
