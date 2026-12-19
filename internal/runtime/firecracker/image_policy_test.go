package firecracker

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/getloopscale/loop-sandbox/internal/runtime"
)

// A microVM boots the configured root filesystem or a template built for this
// driver; it never runs an OCI image. The driver says so instead of accepting
// an image and booting something else.
func TestTheDriverReportsThatItRunsNoImage(t *testing.T) {
	if got := (&Driver{}).Images(); got.Supported || got.Allowed != nil {
		t.Errorf("Images() = %+v, want supported false and no allowed list", got)
	}
}

func TestCreateWithAnImageIsRefusedBeforeAnyVMBoots(t *testing.T) {
	_, err := (&Driver{}).Create(context.Background(), runtime.CreateRequest{SandboxID: "sb", Image: "python:3.12-slim"})

	if !errors.Is(err, runtime.ErrImageNotAllowed) || !strings.Contains(err.Error(), "python:3.12-slim") {
		t.Errorf("Create = %v, want ErrImageNotAllowed naming the image", err)
	}
}
