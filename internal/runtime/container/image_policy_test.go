package container

import (
	"slices"
	"testing"
)

func TestTheDriverReportsItsImageCatalogSorted(t *testing.T) {
	d := New(nil, "busybox:latest", "", []string{"python:3.12-slim", "node:20-slim", ""})

	got := d.Images()

	if !got.Supported || !slices.Equal(got.Allowed, []string{"busybox:latest", "node:20-slim", "python:3.12-slim"}) {
		t.Errorf("Images() = %+v, want supported true and the sorted catalog with the default image", got)
	}
}
