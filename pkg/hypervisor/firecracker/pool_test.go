package firecracker

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"syscall"
	"testing"
)

func donor(dir string) error {
	return os.WriteFile(filepath.Join(dir, "state"), []byte("test donor"), 0600)
}

func TestPoolPublishesAfterDonorIsReaped(t *testing.T) {
	pool := filepath.Join(t.TempDir(), "pool")
	if _, err := ClaimPoolSlot(pool); !errors.Is(err, ErrPoolEmpty) {
		t.Fatalf("missing pool should be empty: %v", err)
	}
	sentinel := errors.New("incomplete donor")
	err := BuildPoolSlot(context.Background(), pool, func(dir string) error {
		if err := donor(dir); err != nil {
			t.Fatal(err)
		}
		if _, err := ClaimPoolSlot(pool); !errors.Is(err, ErrPoolEmpty) {
			t.Errorf("partial donor became visible: %v", err)
		}
		return sentinel
	})
	if !errors.Is(err, sentinel) {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(pool)
	if err != nil || len(entries) != 0 {
		t.Fatalf("failed build left entries: %v %v", entries, err)
	}
	if err := BuildPoolSlot(context.Background(), pool, donor); err != nil {
		t.Fatal(err)
	}
	path, err := ClaimPoolSlot(pool)
	if err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(filepath.Join(path, "state")); err != nil || string(b) != "test donor" {
		t.Fatalf("spent slot unreadable: %s %v", b, err)
	}
	if _, err := ClaimPoolSlot(pool); !errors.Is(err, ErrPoolEmpty) {
		t.Fatalf("claimed donor became replayable: %v", err)
	}
}

func TestConcurrentPoolClaimsAreSingleUse(t *testing.T) {
	pool := filepath.Join(t.TempDir(), "pool")
	const donors = 5
	for i := 0; i < donors; i++ {
		if err := BuildPoolSlot(context.Background(), pool, donor); err != nil {
			t.Fatal(err)
		}
	}
	claimed := make(chan string, donors*4)
	var workers sync.WaitGroup
	for i := 0; i < cap(claimed); i++ {
		workers.Add(1)
		go func() {
			defer workers.Done()
			path, err := ClaimPoolSlot(pool)
			if errors.Is(err, ErrPoolEmpty) {
				return
			}
			if err != nil {
				t.Error(err)
				return
			}
			claimed <- path
		}()
	}
	workers.Wait()
	close(claimed)
	seen := make(map[string]bool)
	for path := range claimed {
		if seen[path] {
			t.Fatalf("snapshot reused: %v", path)
		}
		seen[path] = true
	}
	if len(seen) != donors {
		t.Fatalf("claimed %d distinct slots, want %d", len(seen), donors)
	}
}

func TestPoolCountsUnfinishedReservations(t *testing.T) {
	pool := filepath.Join(t.TempDir(), "pool")
	if err := os.Mkdir(pool, 0700); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < MaxPoolSlots; i++ {
		if err := os.Mkdir(filepath.Join(pool, fmt.Sprintf(".building-%d", i)), 0700); err != nil {
			t.Fatal(err)
		}
	}
	if err := BuildPoolSlot(context.Background(), pool, donor); !errors.Is(err, ErrPoolFull) {
		t.Fatalf("uncounted reservation: %v", err)
	}
}

func TestPoolRejectsForeignOrCanceledArtifacts(t *testing.T) {
	pool := filepath.Join(t.TempDir(), "pool")
	if err := BuildPoolSlot(context.Background(), pool, func(dir string) error {
		return os.Symlink("/outside-pool", filepath.Join(dir, "memory"))
	}); err == nil {
		t.Fatal("published a symlink")
	}
	ctx, cancel := context.WithCancel(context.Background())
	if err := BuildPoolSlot(ctx, pool, func(dir string) error {
		cancel()
		return donor(dir)
	}); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled build: %v", err)
	}
	if _, err := ClaimPoolSlot(pool); !errors.Is(err, ErrPoolEmpty) {
		t.Fatalf("unexpected ready slot: %v", err)
	}
	if err := os.Chmod(pool, 0755); err != nil {
		t.Fatal(err)
	}
	if err := BuildPoolSlot(context.Background(), pool, donor); err == nil {
		t.Fatal("published snapshot in readable directory")
	}
}

func TestReconciliationWaitsForInheritedVMMLease(t *testing.T) {
	pool := filepath.Join(t.TempDir(), "pool")
	if err := BuildPoolSlot(context.Background(), pool, donor); err != nil {
		t.Fatal(err)
	}
	const taskID = "0f5dce99-e3a9-4afd-9f4c-c01524335a13"
	spent, lease, err := claimPoolSlot(pool, taskID)
	if err != nil {
		t.Fatal(err)
	}
	defer lease.Close()
	child := exec.Command("sleep", "30")
	child.ExtraFiles = []*os.File{lease}
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	defer child.Process.Kill()
	// The shim disappears, but its successor VMM can still fault in
	// memory and holds an inherited open file description.
	if err := lease.Close(); err != nil {
		t.Fatal(err)
	}
	if err := reapUnusedSlots(pool, taskID); !errors.Is(err, syscall.EWOULDBLOCK) {
		t.Fatalf("live slot cleanup: %v", err)
	}
	if err := reapUnusedSlots(pool, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(spent); err != nil {
		t.Fatal("removed live VMM memory", err)
	}
	if err := child.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	_ = child.Wait()
	if err := reapUnusedSlots(pool, taskID); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(spent); !os.IsNotExist(err) {
		t.Fatalf("orphan slot remains: %v", err)
	}
}

func TestAbandonedBuildReservationIsCollected(t *testing.T) {
	pool := filepath.Join(t.TempDir(), "pool")
	if err := os.Mkdir(pool, 0700); err != nil {
		t.Fatal(err)
	}
	stage, lease, err := reserveSlot(pool)
	if err != nil {
		t.Fatal(err)
	}
	if err := reapUnusedSlots(pool, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(stage); err != nil {
		t.Fatal("removed active reservation", err)
	}
	if err := lease.Close(); err != nil {
		t.Fatal(err)
	}
	if err := BuildPoolSlot(context.Background(), pool, donor); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(stage); !os.IsNotExist(err) {
		t.Fatalf("orphan staging directory remains: %v", err)
	}
}

func TestRetirePrivatePoolKeepsLiveDonorLease(t *testing.T) {
	dir := t.TempDir()
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := BuildPoolSlot(context.Background(), dir, func(string) error { return nil }); err != nil {
		t.Fatal(err)
	}
	slot, lease, err := claimPoolSlot(dir, "00000000-0000-4000-8000-000000000001")
	if err != nil {
		t.Fatal(err)
	}
	if err := RetirePrivatePool(dir); err == nil {
		t.Fatal("retired active donor")
	}
	if _, err := os.Stat(slot); err != nil {
		t.Fatal("lost live donor", err)
	}
	lease.Close()
	if err := RetirePrivatePool(dir); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatal("pool still exists", err)
	}
}
