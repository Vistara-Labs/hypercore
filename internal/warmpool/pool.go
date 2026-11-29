// Package warmpool manages operator-owned, networkless prestarted guests.
// Each checkout transfers a fresh guest exactly once. Release only destroys.
package warmpool

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"sync"
	"time"
)

var ErrEmpty = errors.New("no prestarted guest ready")

// ErrRefillReconciled certifies that the failed backend attempt left no new guest or donor.
var ErrRefillReconciled = errors.New("failed standby attempt retired")

const MaxCapacity = 100

type Lease struct {
	ID        string    `json:"id"`
	Namespace string    `json:"namespace"`
	Token     string    `json:"lease"`
	Expires   time.Time `json:"expires"`
}

type Status struct {
	RefillFailures  uint64 `json:"refill_failures"`
	LastRefillError string `json:"last_refill_error"`
	Ready           int    `json:"ready"`
	Leased          int    `json:"leased"`
	Stopping        int    `json:"stopping"`
	Preparing       bool   `json:"preparing"`
	Capacity        int    `json:"capacity"`
}

type Backend interface {
	Start(context.Context) (string, error)
	Stop(context.Context, string) error
}

type Pool struct {
	refillFailures  uint64
	lastRefillError string
	consecutive     int
	nextRefill      time.Time
	mu              sync.Mutex
	backend         Backend
	namespace       string
	capacity        int
	ttl             time.Duration
	ready           []string
	leases          map[string]Lease
	stopping        map[string]bool
	preparing       bool
}

func New(backend Backend, namespace string, capacity int, ttl time.Duration) (*Pool, error) {
	if backend == nil || namespace == "" || capacity < 1 || capacity > MaxCapacity || ttl <= 0 {
		return nil, errors.New("invalid warm pool configuration")
	}
	return &Pool{backend: backend, namespace: namespace, capacity: capacity, ttl: ttl, leases: make(map[string]Lease), stopping: make(map[string]bool)}, nil
}

func (p *Pool) Status() Status {
	p.mu.Lock()
	defer p.mu.Unlock()
	return Status{RefillFailures: p.refillFailures, LastRefillError: p.lastRefillError,
		Ready: len(p.ready), Leased: len(p.leases), Stopping: len(p.stopping),
		Preparing: p.preparing, Capacity: p.capacity}
}

func (p *Pool) Acquire() (Lease, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.ready) == 0 {
		return Lease{}, ErrEmpty
	}
	var nonce [32]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return Lease{}, err
	}
	id := p.ready[0]
	p.ready = p.ready[1:]
	l := Lease{ID: id, Namespace: p.namespace, Token: hex.EncodeToString(nonce[:]), Expires: time.Now().Add(p.ttl)}
	p.leases[l.Token] = l
	return l, nil
}

// AcquireGroup checks out count distinct guests atomically: either every
// guest is leased under one lock or none is, so concurrent group requests
// cannot split a partially ready pool between them.
func (p *Pool) AcquireGroup(count int) ([]Lease, error) {
	if count < 1 || count > p.capacity {
		return nil, errors.New("invalid warm group size")
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.ready) < count {
		return nil, ErrEmpty
	}
	leases := make([]Lease, count)
	for i := range leases {
		var nonce [32]byte
		if _, err := rand.Read(nonce[:]); err != nil {
			return nil, err
		}
		leases[i] = Lease{ID: p.ready[i], Namespace: p.namespace, Token: hex.EncodeToString(nonce[:]), Expires: time.Now().Add(p.ttl)}
	}
	p.ready = p.ready[count:]
	for _, l := range leases {
		p.leases[l.Token] = l
	}
	return leases, nil
}

func (p *Pool) Release(token string) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	l, ok := p.leases[token]
	if !ok {
		return errors.New("unknown or expired lease")
	}
	delete(p.leases, token)
	p.stopping[l.ID] = true
	return nil
}

func (p *Pool) fill(ctx context.Context) error {
	p.mu.Lock()
	if time.Now().Before(p.nextRefill) || p.preparing || len(p.ready)+len(p.leases)+len(p.stopping) >= p.capacity {
		p.mu.Unlock()
		return nil
	}
	p.preparing = true
	p.mu.Unlock()

	id, err := p.backend.Start(ctx)
	p.mu.Lock()
	defer p.mu.Unlock()
	p.preparing = false
	if err != nil {
		p.lastRefillError = err.Error()
		if ctx.Err() == nil {
			p.refillFailures++
			p.consecutive++
			if errors.Is(err, ErrRefillReconciled) && p.consecutive <= 3 {
				p.nextRefill = time.Now().Add(time.Second << (p.consecutive - 1))
				return nil
			}
		}
		return err
	}
	p.consecutive = 0
	p.nextRefill = time.Time{}
	p.ready = append(p.ready, id)
	return nil
}

func (p *Pool) reap(ctx context.Context) error {
	p.mu.Lock()
	for token, l := range p.leases {
		if !time.Now().Before(l.Expires) {
			delete(p.leases, token)
			p.stopping[l.ID] = true
		}
	}
	var ids []string
	for id := range p.stopping {
		ids = append(ids, id)
	}
	p.mu.Unlock()
	for _, id := range ids {
		if err := p.backend.Stop(ctx, id); err != nil {
			return err
		}
		p.mu.Lock()
		delete(p.stopping, id)
		p.mu.Unlock()
	}
	return nil
}

// One worker fills, another expires leases even while a donor is booting.
// The caller must reconcile all owned containers after Run exits or restarts.
func (p *Pool) Run(ctx context.Context) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	results := make(chan error, 2)
	for _, step := range []func(context.Context) error{p.fill, p.reap} {
		go func(step func(context.Context) error) {
			ticker := time.NewTicker(100 * time.Millisecond)
			defer ticker.Stop()
			for ctx.Err() == nil {
				if err := step(ctx); err != nil {
					results <- err
					return
				}
				select {
				case <-ctx.Done():
				case <-ticker.C:
				}
			}
			results <- ctx.Err()
		}(step)
	}
	first := <-results
	cancel()
	<-results
	return first
}
