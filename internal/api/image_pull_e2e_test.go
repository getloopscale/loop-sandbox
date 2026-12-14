//go:build fakedriver

package api_test

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/getloopscale/loop-sandbox/internal/api"
	"github.com/getloopscale/loop-sandbox/internal/app"
	"github.com/getloopscale/loop-sandbox/internal/auth"
	"github.com/getloopscale/loop-sandbox/internal/clock"
	"github.com/getloopscale/loop-sandbox/internal/persistence/memory"
	"github.com/getloopscale/loop-sandbox/internal/runtime"
	"github.com/getloopscale/loop-sandbox/internal/runtime/fake"
	"github.com/prometheus/client_golang/prometheus"
)

func createWithPullFailure(t *testing.T, pullErr *runtime.ImagePullError) (int, string, string) {
	t.Helper()
	svc := app.NewService(memory.New(), fake.NewFailing(pullErr), clock.Fixed{T: time.Unix(0, 0).UTC()},
		api.PrefixedIDGen{Prefix: "sbx_"}, noAudit{}, nil, nil)
	srv := api.NewRouter(api.NewHandler(svc, memory.NewIdempotency()), auth.Middleware(stubAuth{}), prometheus.NewRegistry())

	rec := post(srv, "key-a", `{"image":"`+pullErr.Image+`"}`)

	var body struct {
		Error struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("body is not an error document: %v; body=%s", err, rec.Body.String())
	}
	return rec.Code, body.Error.Code, body.Error.Message
}

func TestCreateWhoseImageTheRegistryDoesNotHaveAnswers502NamingTheImage(t *testing.T) {
	const image = "ghcr.io/example/missing:1"
	status, code, message := createWithPullFailure(t, &runtime.ImagePullError{
		Image: image, Missing: true, Err: errors.New("not found"),
	})

	if status != http.StatusBadGateway || code != "image_pull_failed" {
		t.Errorf("answer = %d %q, want 502 image_pull_failed", status, code)
	}
	if !strings.Contains(message, image) {
		t.Errorf("message = %q, want it to name %s", message, image)
	}
}

func TestCreateWhoseImagePullFailsForAnotherReasonAnswers503NamingTheImage(t *testing.T) {
	const image = "ghcr.io/example/flaky:1"
	status, code, message := createWithPullFailure(t, &runtime.ImagePullError{
		Image: image, Err: errors.New("dial tcp: i/o timeout"),
	})

	if status != http.StatusServiceUnavailable || code != "image_pull_failed" {
		t.Errorf("answer = %d %q, want 503 image_pull_failed", status, code)
	}
	if !strings.Contains(message, image) {
		t.Errorf("message = %q, want it to name %s", message, image)
	}
	if strings.Contains(message, "dial tcp") {
		t.Errorf("message = %q, want the daemon's error kept out of the answer", message)
	}
}
