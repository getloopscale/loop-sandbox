//go:build fakedriver

package main

import (
	"github.com/getloopscale/loop-sandbox/internal/runtime"
	"github.com/getloopscale/loop-sandbox/internal/runtime/fake"
)

// The fake driver isolates nothing, so only a test build (-tags fakedriver) can
// select it.
func init() {
	taggedDrivers["fake"] = func() (runtime.Driver, error) { return fake.New(), nil }
}
