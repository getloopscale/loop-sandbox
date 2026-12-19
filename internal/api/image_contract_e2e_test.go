//go:build fakedriver

package api_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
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
)

// rootfsDriver boots a root filesystem of its own and runs no image, the way the
// firecracker driver does.
type rootfsDriver struct{ *fake.Driver }

func (rootfsDriver) Images() runtime.ImagePolicy { return runtime.ImagePolicy{Supported: false} }

// catalogDriver runs the images of a fixed list, the way the container driver does.
type catalogDriver struct{ *fake.Driver }

func (catalogDriver) Images() runtime.ImagePolicy {
	return runtime.ImagePolicy{Supported: true, Allowed: []string{"busybox:latest", "python:3.12-slim"}}
}

// refusingExecDriver refuses every command with a reason written for the caller.
type refusingExecDriver struct{ *fake.Driver }

func (refusingExecDriver) Exec(context.Context, runtime.SandboxID, runtime.ExecRequest) (*runtime.ExecResult, error) {
	return nil, fmt.Errorf("%w: the working directory /workspace/gone does not exist", runtime.ErrInvalidRequest)
}

func serverOn(d runtime.Driver) http.Handler {
	store := memory.New()
	svc := app.NewService(store, d, clock.Fixed{T: time.Unix(0, 0).UTC()},
		api.PrefixedIDGen{Prefix: "sbx_"}, noAudit{}, nil, nil)
	return api.NewRouter(api.NewHandler(svc, memory.NewIdempotency()), auth.Middleware(stubAuth{}), nil)
}

type errorReply struct {
	Error struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
}

func errorOf(t *testing.T, rec interface{ Bytes() []byte }) errorReply {
	t.Helper()
	var out errorReply
	if err := json.Unmarshal(rec.Bytes(), &out); err != nil {
		t.Fatalf("decode error body: %v (%s)", err, rec.Bytes())
	}
	return out
}

// A runtime that boots its own root filesystem used to accept any image and
// ignore it, so the sandbox lacked the image's programs (python in
// python:3.12-slim) and a command failed later with a 400 that said nothing.
func TestCreateWithAnImageOnARuntimeThatRunsNoImageIsRefusedWithTheWayOut(t *testing.T) {
	srv := serverOn(rootfsDriver{fake.New()})

	rec := post(srv, "key-a", `{"image":"python:3.12-slim"}`)

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400: %s", rec.Code, rec.Body.String())
	}
	msg := errorOf(t, rec.Body).Error.Message
	for _, want := range []string{"image", "python:3.12-slim", "no image", "leave"} {
		if !strings.Contains(msg, want) {
			t.Errorf("message = %q, want it to mention %q", msg, want)
		}
	}
	if list := listSandboxes(t, srv, "key-a", ""); len(list.Sandboxes) != 0 {
		t.Errorf("a refused create left %d sandboxes behind", len(list.Sandboxes))
	}
}

func TestCreateWithoutAnImageOnARuntimeThatRunsNoImageBootsItsRootFilesystem(t *testing.T) {
	srv := serverOn(rootfsDriver{fake.New()})

	if rec := post(srv, "key-a", `{}`); rec.Code != http.StatusCreated {
		t.Fatalf("status = %d, want 201: %s", rec.Code, rec.Body.String())
	}
}

// A built-in template is an OCI image, so a runtime that runs no image refuses it
// too, and the answer names the field the caller sent.
func TestCreateFromAnImageTemplateOnARuntimeThatRunsNoImageNamesTheTemplate(t *testing.T) {
	srv := serverOn(rootfsDriver{fake.New()})

	rec := post(srv, "key-a", `{"template":"python"}`)

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400: %s", rec.Code, rec.Body.String())
	}
	if msg := errorOf(t, rec.Body).Error.Message; !strings.HasPrefix(msg, "template:") || !strings.Contains(msg, "python") {
		t.Errorf("message = %q, want a refusal of field template that names it", msg)
	}
}

func TestCreateWithAnImageOutsideTheRuntimeCatalogNamesTheImagesItRuns(t *testing.T) {
	srv := serverOn(catalogDriver{fake.New()})

	rec := post(srv, "key-a", `{"image":"ubuntu:24.04"}`)

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400: %s", rec.Code, rec.Body.String())
	}
	msg := errorOf(t, rec.Body).Error.Message
	for _, want := range []string{"ubuntu:24.04", "busybox:latest", "python:3.12-slim", "template"} {
		if !strings.Contains(msg, want) {
			t.Errorf("message = %q, want it to mention %q", msg, want)
		}
	}
	if rec := post(srv, "key-a", `{"image":"python:3.12-slim"}`); rec.Code != http.StatusCreated {
		t.Errorf("an image of the catalog: status = %d, want 201: %s", rec.Code, rec.Body.String())
	}
}

type imagesBody struct {
	Images *struct {
		Supported bool     `json:"supported"`
		Allowed   []string `json:"allowed"`
	} `json:"images"`
}

func capabilityImages(t *testing.T, srv http.Handler) imagesBody {
	t.Helper()
	return decode[imagesBody](t, call(srv, http.MethodGet, "/v1/capabilities", "key-a", ""), http.StatusOK)
}

// A client reads which images a deployment runs before it creates a sandbox,
// instead of discovering it from a refusal.
func TestCapabilitiesReportWhichImagesTheDeploymentRuns(t *testing.T) {
	t.Run("runtime_that_runs_no_image", func(t *testing.T) {
		got := capabilityImages(t, serverOn(rootfsDriver{fake.New()}))
		if got.Images == nil || got.Images.Supported || len(got.Images.Allowed) != 0 {
			t.Errorf("images = %+v, want supported false and no allowed image", got.Images)
		}
	})
	t.Run("runtime_with_a_catalog", func(t *testing.T) {
		got := capabilityImages(t, serverOn(catalogDriver{fake.New()}))
		if got.Images == nil || !got.Images.Supported || !slices.Equal(got.Images.Allowed, []string{"busybox:latest", "python:3.12-slim"}) {
			t.Errorf("images = %+v, want supported true and the catalog", got.Images)
		}
	})
	t.Run("runtime_that_runs_any_image", func(t *testing.T) {
		got := capabilityImages(t, serverOn(fake.New()))
		if got.Images == nil || !got.Images.Supported || got.Images.Allowed != nil {
			t.Errorf("images = %+v, want supported true and no allowed list", got.Images)
		}
	})
}

// A runtime's refusal reaches the caller with its reason. It used to be replaced
// by the fixed text "invalid argument".
func TestARuntimeRefusalKeepsItsReason(t *testing.T) {
	srv := serverOn(refusingExecDriver{fake.New()})
	id := createSandbox(t, srv, "key-a")

	rec := call(srv, http.MethodPost, "/v1/sandboxes/"+id+"/executions", "key-a", `{"cmd":["true"]}`)

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400: %s", rec.Code, rec.Body.String())
	}
	reply := errorOf(t, rec.Body)
	if reply.Error.Code != "invalid_request" || reply.Error.Message != "the working directory /workspace/gone does not exist" {
		t.Errorf("error = %+v, want invalid_request with the runtime's reason and nothing else", reply.Error)
	}
}
