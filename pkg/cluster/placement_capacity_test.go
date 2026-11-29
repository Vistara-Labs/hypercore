package cluster

import (
	"sync"
	"testing"
)

func TestPlacementReservationsAdmitConcurrentGroupWithinCapacity(t *testing.T) {
	var capacity placementCapacity
	const guests = 5
	var reservations []func()
	for range guests {
		release, err := capacity.reserve(0, 0, 1, 512, guests, guests*512)
		if err != nil {
			t.Fatalf("reserve guest: %v", err)
		}
		reservations = append(reservations, release)
	}
	if _, err := capacity.reserve(0, 0, 1, 512, guests, guests*512); err == nil {
		t.Fatal("admitted a guest beyond reserved CPU and memory")
	}
	var release sync.WaitGroup
	for _, done := range reservations {
		release.Add(1)
		go func(done func()) {
			defer release.Done()
			done()
			done()
		}(done)
	}
	release.Wait()
	if _, err := capacity.reserve(0, 0, guests, guests*512, guests, guests*512); err != nil {
		t.Fatalf("released capacity was not available: %v", err)
	}
}

func TestPlacementReservationsRejectConcurrentOvercommit(t *testing.T) {
	var capacity placementCapacity
	const workers = 16
	var started sync.WaitGroup
	var finished sync.WaitGroup
	started.Add(workers)
	finished.Add(workers)
	admitted := make(chan func(), workers)
	for range workers {
		go func() {
			defer finished.Done()
			started.Done()
			started.Wait()
			release, err := capacity.reserve(0, 0, 1, 512, 5, 5*512)
			if err == nil {
				admitted <- release
			}
		}()
	}
	finished.Wait()
	close(admitted)
	var releases []func()
	for release := range admitted {
		releases = append(releases, release)
	}
	if len(releases) != 5 {
		t.Fatalf("admitted %d reservations, want 5", len(releases))
	}
	for _, release := range releases {
		release()
	}
}
