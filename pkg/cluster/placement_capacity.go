package cluster

import (
	"errors"
	"fmt"
	"sync"
)

type placementCapacity struct {
	mu                sync.Mutex
	reservedVCPU      int
	reservedMemoryMiB int
}

func (c *placementCapacity) reserve(usedVCPU, usedMemoryMiB, requestVCPU, requestMemoryMiB, cpuLimit, memoryLimitMiB int) (func(), error) {
	c.mu.Lock()
	if usedVCPU+c.reservedVCPU+requestVCPU > cpuLimit {
		reserved := c.reservedVCPU
		c.mu.Unlock()
		return nil, fmt.Errorf("cannot spawn container: vCPU capacity %d, in use %d, reserved %d, requested %d",
			cpuLimit, usedVCPU, reserved, requestVCPU)
	}
	if usedMemoryMiB+c.reservedMemoryMiB+requestMemoryMiB > memoryLimitMiB {
		c.mu.Unlock()
		return nil, errors.New("insufficient memory for Firecracker placement")
	}
	c.reservedVCPU += requestVCPU
	c.reservedMemoryMiB += requestMemoryMiB
	c.mu.Unlock()

	var once sync.Once
	return func() {
		once.Do(func() {
			c.mu.Lock()
			c.reservedVCPU -= requestVCPU
			c.reservedMemoryMiB -= requestMemoryMiB
			c.mu.Unlock()
		})
	}, nil
}
