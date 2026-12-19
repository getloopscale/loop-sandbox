package app

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/getloopscale/loop-sandbox/internal/domain"
	"github.com/getloopscale/loop-sandbox/internal/runtime"
)

// checkImage refuses, before anything is spent or provisioned, an image the
// driver does not run. field and ref are what the caller sent: the image itself,
// or the template that resolved to it. A driver that boots its own root
// filesystem would otherwise create a sandbox without the image's programs.
func (s *Service) checkImage(field, ref, image string) error {
	policy := runtime.ImagesOf(s.driver)
	if policy.Accepts(image) {
		return nil
	}
	fromTemplate := ref != image
	if !policy.Supported {
		subject := fmt.Sprintf("%q:", ref)
		if fromTemplate {
			subject = fmt.Sprintf("%q is the image %q, and", ref, image)
		}
		return &domain.ValidationError{Field: field, Reason: fmt.Sprintf(
			"%s this deployment's %s runtime boots its own root filesystem and runs no image; leave %q out, "+
				"or name in \"template\" a template built for this runtime (GET /v1/capabilities reports the images a deployment runs)",
			subject, s.driver.Name(), field)}
	}
	quoted := make([]string, len(policy.Allowed))
	for i, img := range policy.Allowed {
		quoted[i] = strconv.Quote(img)
	}
	subject := fmt.Sprintf("%q is not an image this deployment runs", ref)
	if fromTemplate {
		subject = fmt.Sprintf("%q is the image %q, which this deployment does not run", ref, image)
	}
	return &domain.ValidationError{Field: field, Reason: fmt.Sprintf(
		"%s; it runs %s. Send one of them, or the name of a template in \"template\" (GET /v1/templates lists them)",
		subject, strings.Join(quoted, ", "))}
}

// ImagePolicy reports which images the driver of this deployment runs.
func (s *Service) ImagePolicy() runtime.ImagePolicy { return runtime.ImagesOf(s.driver) }
