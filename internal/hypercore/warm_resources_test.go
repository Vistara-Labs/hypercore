package hypercore

import (
	"strings"
	"testing"
)

func TestParseMemAvailable(t *testing.T) {
	available, err := parseMemAvailable([]byte("MemTotal: 65536000 kB\nMemAvailable: 62914560 kB\n"))
	if err != nil {
		t.Fatal(err)
	}
	if available != 60<<30 {
		t.Fatalf("available memory = %d bytes, want %d", available, uint64(60)<<30)
	}
	if _, err := parseMemAvailable([]byte("MemTotal: 65536000 kB\n")); err == nil {
		t.Fatal("missing MemAvailable was accepted")
	}
}

func TestWarmMemoryCapacityGate(t *testing.T) {
	if err := checkWarmMemoryCapacity(100, 512, uint64(60)<<30); err != nil {
		t.Fatalf("100 x 512 MiB should fit with reserve on a 60 GiB available host: %v", err)
	}
	err := checkWarmMemoryCapacity(100, 512, uint64(15)<<30)
	if err == nil || !strings.Contains(err.Error(), "15 GiB is available") {
		t.Fatalf("undersized host was not rejected with a useful error: %v", err)
	}
	if err := checkWarmMemoryCapacity(101, 512, uint64(128)<<30); err == nil {
		t.Fatal("capacity above the supported maximum was accepted")
	}
}
