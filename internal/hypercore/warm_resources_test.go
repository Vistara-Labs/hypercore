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

func TestWarmAdmissionMiB(t *testing.T) {
	if got, err := warmAdmissionMiB(512, 0); err != nil || got != 512 {
		t.Fatalf("default admission = %d, %v; want the full 512 MiB guest size", got, err)
	}
	if got, err := warmAdmissionMiB(256, 64); err != nil || got != 64 {
		t.Fatalf("measured admission = %d, %v; want 64", got, err)
	}
	if got, err := warmAdmissionMiB(256, 256); err != nil || got != 256 {
		t.Fatalf("admission equal to guest size = %d, %v; want 256", got, err)
	}
	for _, bad := range []int{-1, 1, minAdmitGuestMiB - 1, 257} {
		if _, err := warmAdmissionMiB(256, bad); err == nil {
			t.Fatalf("--admit-guest-mib %d was accepted for a 256 MiB guest", bad)
		}
	}
	if _, err := warmAdmissionMiB(0, 64); err == nil {
		t.Fatal("zero guest memory was accepted")
	}
}

func TestMeasuredAdmissionFitsWhereDefaultRefuses(t *testing.T) {
	// 100 guests of 256 MiB on a host with about 14 GiB available (16 GB machine):
	// the default rule needs 25 GiB + 4 GiB and refuses; charging a measured
	// 64 MiB per guest needs about 6.25 GiB + 4 GiB and fits.
	available := uint64(14) << 30
	if err := checkWarmMemoryCapacity(100, 256, available); err == nil {
		t.Fatal("default admission should refuse 100 x 256 MiB on 14 GiB")
	}
	admit, err := warmAdmissionMiB(256, 64)
	if err != nil {
		t.Fatal(err)
	}
	if err := checkWarmMemoryCapacity(100, admit, available); err != nil {
		t.Fatalf("measured admission should fit 100 guests: %v", err)
	}
	if err := checkWarmMemoryCapacity(100, admit, uint64(9)<<30); err == nil {
		t.Fatal("measured admission must still keep the 4 GiB host reserve")
	}
}
