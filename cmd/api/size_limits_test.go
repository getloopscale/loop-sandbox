package main

import "testing"

func TestSandboxSizeLimitsComeFromTheEnvironment(t *testing.T) {
	t.Setenv("LOOPSANDBOX_MAX_SANDBOX_CPU_COUNT", "4")
	t.Setenv("LOOPSANDBOX_MAX_SANDBOX_MEMORY_MB", "2048")

	cpu, mem, err := sandboxSizeLimits()

	if err != nil || cpu != 4 || mem != 2048 {
		t.Errorf("sandboxSizeLimits() = %d, %d, %v; want 4, 2048, nil", cpu, mem, err)
	}
}

func TestSandboxSizeLimitsRejectAValueThatIsNotAPositiveNumber(t *testing.T) {
	for _, name := range []string{"LOOPSANDBOX_MAX_SANDBOX_CPU_COUNT", "LOOPSANDBOX_MAX_SANDBOX_MEMORY_MB"} {
		for _, raw := range []string{"0", "-1", "two"} {
			t.Run(name+"="+raw, func(t *testing.T) {
				t.Setenv(name, raw)
				if _, _, err := sandboxSizeLimits(); err == nil {
					t.Errorf("sandboxSizeLimits() with %s=%q: want an error", name, raw)
				}
			})
		}
	}
}
