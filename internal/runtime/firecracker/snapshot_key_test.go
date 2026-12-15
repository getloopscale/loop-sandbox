package firecracker

import (
	"strings"
	"testing"
)

// A malformed snapshot key stops the driver at startup instead of falling back to a
// random key that would make every named snapshot unreadable after a restart.
func TestNewFromEnvRejectsAMalformedSnapshotKey(t *testing.T) {
	for _, key := range []string{"not-hex", strings.Repeat("ab", 16)} {
		t.Setenv("LOOPSANDBOX_FC_SNAPSHOT_KEY", key)
		if _, err := NewFromEnv(); err == nil || !strings.Contains(err.Error(), "LOOPSANDBOX_FC_SNAPSHOT_KEY") {
			t.Errorf("key %q: err = %v, want an error that names LOOPSANDBOX_FC_SNAPSHOT_KEY", key, err)
		}
	}
}
