package hypercore

import (
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"

	"vistara-node/internal/warmpool"
)

const warmHostReserveBytes uint64 = 4 << 30
const bytesPerMiB uint64 = 1 << 20

func parseMemAvailable(data []byte) (uint64, error) {
	for _, line := range strings.Split(string(data), "\n") {
		fields := strings.Fields(line)
		if len(fields) == 3 && fields[0] == "MemAvailable:" && fields[2] == "kB" {
			kib, err := strconv.ParseUint(fields[1], 10, 64)
			if err != nil || kib > ^uint64(0)/1024 {
				return 0, errors.New("invalid MemAvailable value in /proc/meminfo")
			}
			return kib * 1024, nil
		}
	}
	return 0, errors.New("MemAvailable is missing from /proc/meminfo")
}

func availableHostMemory() (uint64, error) {
	data, err := os.ReadFile("/proc/meminfo")
	if err != nil {
		return 0, fmt.Errorf("read host memory availability: %w", err)
	}
	return parseMemAvailable(data)
}

func checkWarmMemoryCapacity(capacity int, guestMemoryMiB int32, availableBytes uint64) error {
	if capacity < 1 || capacity > warmpool.MaxCapacity || guestMemoryMiB <= 0 {
		return errors.New("invalid warm capacity or guest memory size")
	}
	guestBytes := uint64(capacity) * uint64(guestMemoryMiB) * bytesPerMiB
	if guestBytes > ^uint64(0)-warmHostReserveBytes {
		return errors.New("warm guest memory requirement overflows")
	}
	required := guestBytes + warmHostReserveBytes
	if availableBytes < required {
		return fmt.Errorf("warm capacity %d at %d MiB per guest requires %d GiB available including a 4 GiB host reserve; %d GiB is available",
			capacity, guestMemoryMiB, (required+(1<<30)-1)>>30, availableBytes>>30)
	}
	return nil
}
