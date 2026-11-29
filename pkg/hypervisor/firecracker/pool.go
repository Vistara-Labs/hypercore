package firecracker

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/google/uuid"
)

// MaxPoolSlots bounds the number of idle and in-progress donors per pool.
// Active VMs own spent slots separately until their VMM exits.
const MaxPoolSlots = 100

var (
	ErrPoolEmpty = errors.New("no ready snapshot in pool")
	ErrPoolFull  = errors.New("snapshot pool at capacity")
)

// A pool lives under an operator-controlled parent directory. Each completed
// build represents a different guest whose source VMM was terminated paused.
func checkPool(path string) error {
	if !filepath.IsAbs(path) || path != filepath.Clean(path) || path == "/" {
		return errors.New("snapshot pool requires a dedicated absolute directory")
	}
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || !info.IsDir() || info.Mode().Perm()&0077 != 0 || int(stat.Uid) != os.Geteuid() {
		return errors.New("snapshot pool must be a private directory owned by the runtime")
	}
	return nil
}

func syncPath(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	return f.Sync()
}

// Only inventory changes need serialization. Snapshot builds and fsyncs of
// large memory files run outside the lock.
func withPoolLock(pool string, action func(*os.File) error) error {
	return withPoolLockMode(pool, syscall.LOCK_EX, action)
}

func withPoolLockMode(pool string, mode int, action func(*os.File) error) error {
	dir, err := os.Open(pool)
	if err != nil {
		return err
	}
	defer dir.Close()
	if err := syscall.Flock(int(dir.Fd()), mode); err != nil {
		return err
	}
	return action(dir)
}

func reserveSlot(pool string) (string, *os.File, error) {
	var path string
	var lease *os.File
	err := withPoolLock(pool, func(dir *os.File) error {
		if err := reapUnusedSlots(pool, ""); err != nil {
			return err
		}
		names, err := dir.Readdirnames(-1)
		if err != nil {
			return err
		}
		count := 0
		for _, name := range names {
			if strings.HasPrefix(name, "ready-") || strings.HasPrefix(name, ".building-") {
				count++
			}
		}
		if count >= MaxPoolSlots {
			return ErrPoolFull
		}
		id, err := uuid.NewRandom()
		if err != nil {
			return err
		}
		path = filepath.Join(pool, ".building-v2-"+id.String())
		if err := os.Mkdir(path, 0700); err != nil {
			return err
		}
		lease, err = lockSlot(path)
		if err != nil {
			os.Remove(path)
		}
		return err
	})
	return path, lease, err
}

// BuildPoolSlot publishes state, memory and the manifest together. The builder
// must capture a fresh pre-workload donor and reap it without resuming it before
// returning success. Files stay in this slot for the restored VM's lifetime.
func BuildPoolSlot(ctx context.Context, pool string, build func(slotDir string) error) error {
	if build == nil {
		return errors.New("missing snapshot builder")
	}
	return buildPoolSlot(ctx, pool, func(path string, _ *os.File) error { return build(path) })
}

func buildPoolSlot(ctx context.Context, pool string, build func(string, *os.File) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	// Validate the path lexically before attempting to create it.
	if !filepath.IsAbs(pool) || pool != filepath.Clean(pool) || pool == "/" {
		return errors.New("snapshot pool requires a dedicated absolute directory")
	}
	if err := os.MkdirAll(pool, 0700); err != nil {
		return err
	}
	if err := checkPool(pool); err != nil {
		return err
	}
	staging, lease, err := reserveSlot(pool)
	if err != nil {
		return err
	}
	defer lease.Close()
	defer os.RemoveAll(staging)
	if err := build(staging, lease); err != nil {
		return err
	}

	// Firecracker closes its snapshot FDs before the builder returns; synchronize
	// all bytes and directory entries before publishing the slot.
	dirs := []string{}
	err = filepath.WalkDir(staging, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if d.IsDir() {
			dirs = append(dirs, path)
			return nil
		}
		if !d.Type().IsRegular() {
			return fmt.Errorf("unexpected entry in snapshot slot: %s", d.Name())
		}
		return syncPath(path)
	})
	if err != nil {
		return err
	}
	for i := len(dirs) - 1; i >= 0; i-- {
		if err := syncPath(dirs[i]); err != nil {
			return err
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	id := strings.TrimPrefix(filepath.Base(staging), ".building-v2-")
	return withPoolLock(pool, func(dir *os.File) error {
		if err := os.Rename(staging, filepath.Join(pool, "ready-"+id)); err != nil {
			return err
		}
		// Release the build lease before unlocking the inventory so any
		// subsequent claimant can immediately acquire the published slot.
		return errors.Join(lease.Close(), dir.Sync())
	})
}

// ClaimPoolSlot durably consumes a donor before the caller starts its restore.
// It never returns a slot to ready, including after unsuccessful restores.
// The caller must retain the spent slot until the successor process is reaped.
func ClaimPoolSlot(pool string) (string, error) {
	path, lease, err := claimPoolSlot(pool, "")
	if lease != nil {
		lease.Close()
	}
	return path, err
}

func canonicalUUID(text string) bool {
	id, err := uuid.Parse(text)
	return err == nil && id.String() == text
}

func lockSlot(path string) (*os.File, error) {
	dir, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(dir.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		dir.Close()
		return nil, err
	}
	return dir, nil
}

// Under the inventory lock, collect only entries of the lease-aware format.
// An inherited open file description keeps a running VMM's memory protected
// even while containerd restarts or a shim is being reaped.
func reapUnusedSlots(pool, owner string) error {
	entries, err := os.ReadDir(pool)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		name := entry.Name()
		if !entry.IsDir() {
			continue
		}
		if id, ok := strings.CutPrefix(name, ".building-v2-"); ok {
			if owner != "" || !canonicalUUID(id) {
				continue
			}
		} else {
			rest, ok := strings.CutPrefix(name, "spent-v2-")
			if !ok || len(rest) != 73 || rest[36] != '_' || !canonicalUUID(rest[:36]) || !canonicalUUID(rest[37:]) || (owner != "" && rest[:36] != owner) {
				continue
			}
		}
		path := filepath.Join(pool, name)
		lease, err := lockSlot(path)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if errors.Is(err, syscall.EWOULDBLOCK) && owner == "" {
			continue
		}
		if err != nil {
			return err
		}
		err = os.RemoveAll(path)
		lease.Close()
		if err != nil {
			return err
		}
	}
	return nil
}

func claimPoolSlot(pool, owner string) (path string, lease *os.File, err error) {
	if owner != "" && !canonicalUUID(owner) {
		return "", nil, errors.New("invalid snapshot task ID")
	}
	if err := checkPool(pool); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return "", nil, ErrPoolEmpty
		}
		return "", nil, err
	}
	err = withPoolLock(pool, func(dir *os.File) error {
		if err := reapUnusedSlots(pool, ""); err != nil {
			return err
		}
		entries, err := os.ReadDir(pool)
		if err != nil {
			return err
		}
		for _, e := range entries {
			id, ok := strings.CutPrefix(e.Name(), "ready-")
			if !ok {
				continue
			}
			if !canonicalUUID(id) || !e.IsDir() {
				return fmt.Errorf("invalid ready snapshot entry %q", e.Name())
			}
			src := filepath.Join(pool, e.Name())
			lease, err = lockSlot(src)
			// A just-published slot can remain locked until its builder returns.
			if errors.Is(err, syscall.EWOULDBLOCK) {
				continue
			}
			if err != nil {
				return err
			}
			name := "spent-" + id
			if owner != "" {
				name = "spent-v2-" + owner + "_" + id
			}
			path = filepath.Join(pool, name)
			if err := os.Rename(src, path); err != nil {
				return err
			}
			return dir.Sync()
		}
		return ErrPoolEmpty
	})
	if err != nil && lease != nil {
		lease.Close()
		lease = nil
	}
	return
}

// RetirePrivatePool removes the idle inventory of an exclusively stopped
// supervisor. Live spent or building leases prevent directory removal.
func RetirePrivatePool(path string) error {
	if err := checkPool(path); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return err
	}
	return withPoolLock(path, func(*os.File) error {
		if err := reapUnusedSlots(path, ""); err != nil {
			return err
		}
		entries, err := os.ReadDir(path)
		if err != nil {
			return err
		}
		for _, entry := range entries {
			id, ok := strings.CutPrefix(entry.Name(), "ready-")
			if !entry.IsDir() || !ok || !canonicalUUID(id) {
				return fmt.Errorf("cannot retire pool with active or unrecognized entry %q", entry.Name())
			}
			slot := filepath.Join(path, entry.Name())
			lease, err := lockSlot(slot)
			if err != nil {
				return err
			}
			err = os.RemoveAll(slot)
			lease.Close()
			if err != nil {
				return err
			}
		}
		return os.Remove(path)
	})
}
