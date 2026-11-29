package cluster

import (
	"errors"
	"sync"
	"time"
)

// A surviving ingress owns only placements it acknowledged. Gossip never supplies
// a replacement specification, address, port, or new recovery owner.
type recoveryTable struct {
	mu      sync.Mutex
	entries map[string]*recoveryEntry
}

type recoveryEntry struct {
	opMu          sync.Mutex // Serializes provisioning and explicit stop without blocking heartbeats.
	mu            sync.Mutex
	node          string
	lastSeen      time.Time
	lost, retired bool
	replacement   string
	// ensure creates or reconciles the same local backing identity on each retry.
	ensure  func() (string, error)
	publish func(string) error
}

func (t *recoveryTable) admit(id, node string, now time.Time, ensure func() (string, error), publish func(string) error, initialRoute func() error) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.entries == nil {
		t.entries = make(map[string]*recoveryEntry)
	}
	if _, exists := t.entries[id]; exists {
		return errors.New("stable workload already owned")
	}
	if initialRoute != nil {
		if err := initialRoute(); err != nil {
			return err
		}
	}
	t.entries[id] = &recoveryEntry{node: node, lastSeen: now, ensure: ensure, publish: publish}
	return nil
}

func (t *recoveryTable) snapshot() []*recoveryEntry {
	t.mu.Lock()
	defer t.mu.Unlock()
	entries := make([]*recoveryEntry, 0, len(t.entries))
	for _, entry := range t.entries {
		entries = append(entries, entry)
	}
	return entries
}

// A heartbeat arriving after a confirmed loss cannot undo recovery.
func (t *recoveryTable) member(node string, at time.Time, lost bool) {
	for _, e := range t.snapshot() {
		e.mu.Lock()
		if e.node == node && !e.lost {
			e.lastSeen = at
			e.lost = lost
		}
		e.mu.Unlock()
	}
}

func (t *recoveryTable) reconcile(now time.Time, stale time.Duration) error {
	var result error
	for _, e := range t.snapshot() {
		result = errors.Join(result, e.reconcile(now, stale))
	}
	return result
}

func (e *recoveryEntry) reconcile(now time.Time, stale time.Duration) error {
	e.opMu.Lock()
	defer e.opMu.Unlock()
	e.mu.Lock()
	if e.retired || e.node == "" || (!e.lost && now.Sub(e.lastSeen) < stale) {
		e.mu.Unlock()
		return nil
	}
	e.lost = true
	e.mu.Unlock()
	if e.replacement == "" {
		id, err := e.ensure()
		if err != nil {
			return err
		}
		if id == "" {
			return errors.New("replacement returned no ID")
		}
		e.replacement = id
	}
	if err := e.publish(e.replacement); err != nil {
		return err
	}
	// The backing workload is now on this ingress. Repeated loss reports
	// for its former node cannot schedule it again.
	e.mu.Lock()
	e.node = ""
	e.mu.Unlock()
	return nil
}

// Serialize explicit retirement with any in-flight replacement. The stop action
// receives a committed replacement even if publishing that route is still pending.
func (t *recoveryTable) stop(id string, action func(string) error) (bool, error) {
	t.mu.Lock()
	e := t.entries[id]
	t.mu.Unlock()
	if e == nil {
		return false, nil
	}
	e.opMu.Lock()
	defer e.opMu.Unlock()
	e.mu.Lock()
	e.retired = true
	e.mu.Unlock()
	if err := action(e.replacement); err != nil {
		return true, err
	}
	t.mu.Lock()
	delete(t.entries, id)
	t.mu.Unlock()
	return true, nil
}
