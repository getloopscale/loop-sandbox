package app

import (
	"fmt"

	"github.com/getloopscale/loop-sandbox/internal/domain"
	"github.com/getloopscale/loop-sandbox/internal/runtime"
)

// Default ceilings of a sandbox's size, when the deployment does not set them.
const (
	DefaultMaxSandboxCPUCount = 8
	DefaultMaxSandboxMemoryMB = 8192
)

// MinSandboxMemoryMB is the smallest memory a sandbox may ask for. Below it the
// guest of a microVM has no room for the agent and a workload.
const MinSandboxMemoryMB = 128

// SetSandboxSizeLimits sets the most vCPUs and MiB of memory one sandbox may ask
// for. Zero or less keeps the default.
func (s *Service) SetSandboxSizeLimits(maxCPUCount, maxMemoryMB int) {
	s.maxCPUCount, s.maxMemoryMB = maxCPUCount, maxMemoryMB
}

func (s *Service) sizeLimits() (maxCPU, maxMem int) {
	maxCPU, maxMem = s.maxCPUCount, s.maxMemoryMB
	if maxCPU <= 0 {
		maxCPU = DefaultMaxSandboxCPUCount
	}
	if maxMem <= 0 {
		maxMem = DefaultMaxSandboxMemoryMB
	}
	return maxCPU, maxMem
}

// validateSize checks the size a create asks for. Zero leaves that part to the
// runtime's default.
func (s *Service) validateSize(cpuCount, memoryMB int) error {
	maxCPU, maxMem := s.sizeLimits()
	if cpuCount < 0 || cpuCount > maxCPU {
		return &domain.ValidationError{Field: "cpu_count", Reason: fmt.Sprintf("must be from 1 to %d", maxCPU)}
	}
	if memoryMB != 0 && (memoryMB < MinSandboxMemoryMB || memoryMB > maxMem) {
		return &domain.ValidationError{Field: "memory_mb", Reason: fmt.Sprintf("must be from %d to %d", MinSandboxMemoryMB, maxMem)}
	}
	return nil
}

// sizeRequest puts a sandbox's size into the units of the runtime.
func sizeRequest(req *runtime.CreateRequest, cpuCount, memoryMB int) {
	req.CPUNanos = int64(cpuCount) * 1_000_000_000
	req.MemoryBytes = int64(memoryMB) << 20
}
