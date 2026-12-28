package host

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"os"
	"sync"
	"sync/atomic"
	"time"
)

var (
	ErrPoolClosed      = errors.New("WORKER_POOL_CLOSED")
	ErrPoolInvalid     = errors.New("WORKER_POOL_INVALID")
	ErrProxyNotEnabled = errors.New("WORKER_PROXY_NOT_ENABLED")
)

const (
	defaultMaxPerKey      = 2
	defaultMaxTotal       = 4
	defaultIdleTTL        = 60 * time.Second
	defaultMaxUses        = 100
	defaultHealthTimeout  = 2 * time.Second
	defaultTerminateGrace = time.Second
	defaultHandshakeWait  = 60 * time.Second
)

// PoolKey uniquely identifies a poolable worker configuration (architecture 2).
// Workers are reused only when plugin identity, environment, model/argument
// configuration, workspace ownership generation, and proxy mode all match.
type PoolKey struct {
	PluginID        string
	Version         string
	EnvDigest       string
	ConfigDigest    string
	OwnerGeneration uint64
	Proxy           bool
}

// DigestStrings returns a collision-free SHA-256 hex digest of an ordered list
// of strings (launch args, env entries, model digests, etc.).
func DigestStrings(parts ...string) string {
	h := sha256.New()
	var lenBuf [8]byte
	for _, s := range parts {
		binary.BigEndian.PutUint64(lenBuf[:], uint64(len(s)))
		h.Write(lenBuf[:])
		h.Write([]byte(s))
	}
	return "sha256:" + hex.EncodeToString(h.Sum(nil))
}

// WorkerSpec supplies the launch parameters used when the pool must spawn a
// fresh worker on a cache miss.
type WorkerSpec struct {
	Spec Spec
	// Marker, when set, generates a unique process-tree marker per spawned
	// worker instead of reusing Spec.Generation across spawns.
	Marker           func() string
	HandshakeTimeout time.Duration
}

// PooledWorker wraps a started worker session and its optional ResourceProxy
// plus a shutdown function. Custom Start functions in tests can return
// in-process sessions without spawning OS processes.
type PooledWorker struct {
	Worker    *Worker
	Session   *Session
	Proxy     *ResourceProxy
	Done      <-chan struct{}
	Terminate func(grace time.Duration) error
}

// PoolConfig configures bounds, eviction, health checking, and lifecycle hooks.
type PoolConfig struct {
	MaxPerKey      int
	MaxTotal       int
	IdleTTL        time.Duration // <= 0 disables idle TTL eviction
	MaxUses        int           // <= 0 disables max-uses rotation
	HealthCheck    bool          // verify Session.Health before reusing an idle worker
	HealthTimeout  time.Duration
	TerminateGrace time.Duration
	// Start overrides worker creation (defaults to Start + Initialize + optional ResourceProxy).
	Start func(ctx context.Context, key PoolKey, spec WorkerSpec) (*PooledWorker, error)
	// Now overrides the clock for deterministic TTL testing.
	Now func() time.Time
}

// PoolStats snapshots current pool occupancy and cumulative counters.
type PoolStats struct {
	Total     int
	Active    int
	Idle      int
	Hits      uint64
	Misses    uint64
	Evictions uint64
	Rotations uint64
}

type poolEntry struct {
	key      PoolKey
	pw       *PooledWorker
	keyGen   uint64
	uses     int
	lastUsed time.Time
	inUse    bool
	termOnce sync.Once
}

func (e *poolEntry) dead() bool {
	if e.pw == nil || e.pw.Session == nil || e.pw.Session.Closed() {
		return true
	}
	if e.pw.Done != nil {
		select {
		case <-e.pw.Done:
			return true
		default:
		}
	}
	return false
}

func (e *poolEntry) terminate(grace time.Duration) {
	e.termOnce.Do(func() {
		if e.pw == nil {
			return
		}
		if e.pw.Proxy != nil {
			_ = e.pw.Proxy.Close()
		}
		if e.pw.Terminate != nil {
			_ = e.pw.Terminate(grace)
		} else if e.pw.Worker != nil {
			_ = e.pw.Worker.Terminate(grace)
		} else if e.pw.Session != nil {
			_ = e.pw.Session.Close()
		}
		if e.pw.Proxy != nil {
			e.pw.Proxy.Wait()
		}
	})
}

// Pool caches and reuses initialized worker sessions under strict per-key and
// global bounds, with idle TTL eviction, max-uses rotation, health checks, and
// zero-leak shutdown.
type Pool struct {
	cfg PoolConfig

	mu       sync.Mutex
	closed   bool
	total    int
	spawning int
	perKey   map[PoolKey]int
	idle     map[PoolKey][]*poolEntry
	live     map[*poolEntry]struct{}
	keyGen   map[PoolKey]uint64
	notify   chan struct{}

	hits      atomic.Uint64
	misses    atomic.Uint64
	evictions atomic.Uint64
	rotations atomic.Uint64

	wg          sync.WaitGroup // tracks background terminations & in-flight spawns
	closeCtx    context.Context
	closeCancel context.CancelFunc
	stopReaper  chan struct{}
	reaperDone  chan struct{}
	closeOnce   sync.Once
}

// NewPool creates a bounded WorkerPool. Call Close before discarding the pool
// to terminate all workers and stop the idle reaper goroutine.
func NewPool(cfg PoolConfig) *Pool {
	if cfg.MaxPerKey <= 0 {
		cfg.MaxPerKey = defaultMaxPerKey
	}
	if cfg.MaxTotal <= 0 {
		cfg.MaxTotal = defaultMaxTotal
	}
	if cfg.MaxPerKey > cfg.MaxTotal {
		cfg.MaxPerKey = cfg.MaxTotal
	}
	if cfg.HealthTimeout <= 0 {
		cfg.HealthTimeout = defaultHealthTimeout
	}
	if cfg.TerminateGrace <= 0 {
		cfg.TerminateGrace = defaultTerminateGrace
	}
	if cfg.Start == nil {
		cfg.Start = defaultPoolStart
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	closeCtx, closeCancel := context.WithCancel(context.Background())
	p := &Pool{
		cfg:         cfg,
		perKey:      make(map[PoolKey]int),
		idle:        make(map[PoolKey][]*poolEntry),
		live:        make(map[*poolEntry]struct{}),
		keyGen:      make(map[PoolKey]uint64),
		notify:      make(chan struct{}),
		closeCtx:    closeCtx,
		closeCancel: closeCancel,
	}
	if cfg.IdleTTL > 0 {
		p.stopReaper = make(chan struct{})
		p.reaperDone = make(chan struct{})
		go p.reapLoop()
	}
	return p
}

func defaultPoolStart(ctx context.Context, key PoolKey, ws WorkerSpec) (*PooledWorker, error) {
	spec := ws.Spec
	spec.Args = append([]string(nil), spec.Args...)
	spec.Env = append([]string(nil), spec.Env...)
	spec.ExtraFiles = append([]*os.File(nil), spec.ExtraFiles...)
	if spec.Sandbox != nil {
		cp := *spec.Sandbox
		cp.ReadPaths = append([]string(nil), cp.ReadPaths...)
		cp.WritePaths = append([]string(nil), cp.WritePaths...)
		spec.Sandbox = &cp
	}
	if ws.Marker != nil {
		spec.Generation = ws.Marker()
	}
	var proxy *ResourceProxy
	if key.Proxy {
		var err error
		proxy, err = NewResourceProxy()
		if err != nil {
			return nil, err
		}
		proxy.Attach(&spec)
	}
	w, err := Start(spec)
	if proxy != nil {
		proxy.ReleaseChildEnds()
	}
	if err != nil {
		if proxy != nil {
			_ = proxy.Close()
		}
		return nil, err
	}
	if proxy != nil {
		proxy.StartLoop()
	}
	wait := ws.HandshakeTimeout
	if wait <= 0 {
		wait = defaultHandshakeWait
	}
	ictx, cancel := context.WithTimeout(ctx, wait)
	defer cancel()
	if err := w.Session.Initialize(ictx, key.PluginID, key.Version, key.OwnerGeneration); err != nil {
		if proxy != nil {
			_ = proxy.Close()
		}
		_ = w.Terminate(defaultTerminateGrace)
		if proxy != nil {
			proxy.Wait()
		}
		return nil, err
	}
	return &PooledWorker{
		Worker:    w,
		Session:   w.Session,
		Proxy:     proxy,
		Done:      w.Done(),
		Terminate: w.Terminate,
	}, nil
}

// broadcast wakes all goroutines waiting in Acquire. Caller holds p.mu.
func (p *Pool) broadcastLocked() {
	close(p.notify)
	p.notify = make(chan struct{})
}

func (p *Pool) reapLoop() {
	defer close(p.reaperDone)
	interval := p.cfg.IdleTTL / 2
	if interval < 10*time.Millisecond {
		interval = 10 * time.Millisecond
	}
	if interval > 5*time.Second {
		interval = 5 * time.Second
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-p.stopReaper:
			return
		case <-ticker.C:
			p.evictExpired()
		}
	}
}

func (p *Pool) evictExpired() {
	now := p.cfg.Now()
	var victims []*poolEntry
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return
	}
	for key, list := range p.idle {
		kept := list[:0]
		for _, e := range list {
			if e.dead() || now.Sub(e.lastUsed) >= p.cfg.IdleTTL {
				victims = append(victims, e)
				p.removeLocked(e)
			} else {
				kept = append(kept, e)
			}
		}
		if len(kept) == 0 {
			delete(p.idle, key)
		} else {
			p.idle[key] = kept
		}
	}
	if len(victims) > 0 {
		p.evictions.Add(uint64(len(victims)))
		p.broadcastLocked()
	}
	p.mu.Unlock()
	for _, v := range victims {
		v.terminate(p.cfg.TerminateGrace)
	}
}

// removeLocked decrements occupancy counters and removes e from live. Caller holds p.mu.
func (p *Pool) removeLocked(e *poolEntry) {
	delete(p.live, e)
	p.total--
	if n := p.perKey[e.key] - 1; n <= 0 {
		delete(p.perKey, e.key)
	} else {
		p.perKey[e.key] = n
	}
}

// evictOldestIdleLocked pops and removes the least-recently-used idle entry
// across all keys (used when total == MaxTotal and another key needs a slot).
func (p *Pool) evictOldestIdleLocked() *poolEntry {
	var oldestKey PoolKey
	oldestIdx := -1
	var oldest *poolEntry
	for k, list := range p.idle {
		for i, e := range list {
			if oldest == nil || e.lastUsed.Before(oldest.lastUsed) {
				oldest = e
				oldestKey = k
				oldestIdx = i
			}
		}
	}
	if oldest == nil {
		return nil
	}
	list := p.idle[oldestKey]
	list = append(list[:oldestIdx], list[oldestIdx+1:]...)
	if len(list) == 0 {
		delete(p.idle, oldestKey)
	} else {
		p.idle[oldestKey] = list
	}
	p.removeLocked(oldest)
	p.evictions.Add(1)
	return oldest
}

// Acquire returns a leased, initialized worker matching key. It reuses a
// healthy idle worker when available, spawns a new worker within MaxPerKey and
// MaxTotal bounds (evicting the oldest idle worker of another key if needed),
// or waits until capacity becomes available or ctx is cancelled.
func (p *Pool) Acquire(ctx context.Context, key PoolKey, spec WorkerSpec) (*Lease, error) {
	if key.PluginID == "" || key.Version == "" || key.OwnerGeneration == 0 {
		return nil, ErrPoolInvalid
	}
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}

		p.mu.Lock()
		if p.closed {
			p.mu.Unlock()
			return nil, ErrPoolClosed
		}

		// 1. Try to reuse an idle worker for this key (LIFO keeps warm workers hot).
		var stale []*poolEntry
		var picked *poolEntry
		now := p.cfg.Now()
		curGen := p.keyGen[key]
		for list := p.idle[key]; len(list) > 0; {
			e := list[len(list)-1]
			list = list[:len(list)-1]
			if len(list) == 0 {
				delete(p.idle, key)
			} else {
				p.idle[key] = list
			}
			expired := p.cfg.IdleTTL > 0 && now.Sub(e.lastUsed) >= p.cfg.IdleTTL
			if e.keyGen != curGen || expired || e.dead() {
				p.removeLocked(e)
				p.evictions.Add(1)
				stale = append(stale, e)
				continue
			}
			e.inUse = true
			e.uses++
			picked = e
			break
		}
		if len(stale) > 0 {
			p.broadcastLocked()
		}
		if picked != nil {
			p.mu.Unlock()
			for _, s := range stale {
				s.terminate(p.cfg.TerminateGrace)
			}
			if p.cfg.HealthCheck {
				hctx, cancel := context.WithTimeout(ctx, p.cfg.HealthTimeout)
				err := picked.pw.Session.Health(hctx)
				cancel()
				if err != nil {
					p.discardEntry(picked, true)
					if ctx.Err() != nil {
						return nil, ctx.Err()
					}
					continue
				}
			}
			p.hits.Add(1)
			return &Lease{pool: p, key: key, entry: picked}, nil
		}

		// 2. No idle worker for this key; check whether we can spawn one.
		var evicted *poolEntry
		canSpawn := false
		if p.perKey[key] < p.cfg.MaxPerKey {
			if p.total < p.cfg.MaxTotal {
				canSpawn = true
			} else if victim := p.evictOldestIdleLocked(); victim != nil {
				evicted = victim
				canSpawn = true
			}
		}

		if canSpawn {
			p.total++
			p.perKey[key]++
			p.spawning++
			spawnGen := p.keyGen[key]
			p.wg.Add(1)
			p.mu.Unlock()

			for _, s := range stale {
				s.terminate(p.cfg.TerminateGrace)
			}
			if evicted != nil {
				evicted.terminate(p.cfg.TerminateGrace)
			}

			return p.finishSpawn(ctx, key, spec, spawnGen)
		}

		// 3. Saturated (all slots busy); wait for any release, eviction, cancel, or close.
		waitCh := p.notify
		p.mu.Unlock()
		for _, s := range stale {
			s.terminate(p.cfg.TerminateGrace)
		}
		select {
		case <-waitCh:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

func (p *Pool) finishSpawn(ctx context.Context, key PoolKey, spec WorkerSpec, spawnGen uint64) (*Lease, error) {
	defer p.wg.Done()
	spawnCtx, cancel := context.WithCancel(ctx)
	stop := context.AfterFunc(p.closeCtx, cancel)
	pw, err := p.cfg.Start(spawnCtx, key, spec)
	stop()
	cancel()
	if err != nil {
		p.mu.Lock()
		closed := p.closed
		p.spawning--
		p.total--
		if n := p.perKey[key] - 1; n <= 0 {
			delete(p.perKey, key)
		} else {
			p.perKey[key] = n
		}
		p.broadcastLocked()
		p.mu.Unlock()
		if closed && ctx.Err() == nil {
			return nil, ErrPoolClosed
		}
		return nil, err
	}
	entry := &poolEntry{
		key:    key,
		pw:     pw,
		keyGen: spawnGen,
		uses:   1,
		inUse:  true,
	}
	p.mu.Lock()
	p.spawning--
	if p.closed {
		p.total--
		if n := p.perKey[key] - 1; n <= 0 {
			delete(p.perKey, key)
		} else {
			p.perKey[key] = n
		}
		p.broadcastLocked()
		p.mu.Unlock()
		entry.terminate(p.cfg.TerminateGrace)
		return nil, ErrPoolClosed
	}
	p.live[entry] = struct{}{}
	p.mu.Unlock()
	p.misses.Add(1)
	return &Lease{pool: p, key: key, entry: entry}, nil
}

func (p *Pool) discardEntry(e *poolEntry, isEviction bool) {
	p.mu.Lock()
	if _, present := p.live[e]; present {
		p.removeLocked(e)
		if isEviction {
			p.evictions.Add(1)
		}
		p.broadcastLocked()
	}
	p.mu.Unlock()
	e.terminate(p.cfg.TerminateGrace)
}

func (p *Pool) release(e *poolEntry, discard bool) {
	now := p.cfg.Now()
	p.mu.Lock()
	if _, present := p.live[e]; !present {
		// Already removed by Close.
		p.mu.Unlock()
		return
	}
	e.inUse = false
	rotated := p.cfg.MaxUses > 0 && e.uses >= p.cfg.MaxUses
	invalidated := e.keyGen != p.keyGen[e.key]
	if discard || p.closed || invalidated || rotated || e.dead() {
		p.removeLocked(e)
		if rotated && !discard && !p.closed && !invalidated {
			p.rotations.Add(1)
		} else if !p.closed {
			p.evictions.Add(1)
		}
		p.broadcastLocked()
		p.mu.Unlock()
		e.terminate(p.cfg.TerminateGrace)
		return
	}
	e.lastUsed = now
	p.idle[e.key] = append(p.idle[e.key], e)
	p.broadcastLocked()
	p.mu.Unlock()
}

// Invalidate retires all workers associated with key: idle workers are
// terminated immediately, and any currently leased workers will be terminated
// upon Release instead of returning to the idle pool.
func (p *Pool) Invalidate(key PoolKey) {
	var victims []*poolEntry
	p.mu.Lock()
	p.keyGen[key]++
	if list := p.idle[key]; len(list) > 0 {
		victims = append(victims, list...)
		delete(p.idle, key)
		for _, e := range victims {
			p.removeLocked(e)
		}
		p.evictions.Add(uint64(len(victims)))
		p.broadcastLocked()
	}
	p.mu.Unlock()
	for _, v := range victims {
		v.terminate(p.cfg.TerminateGrace)
	}
}

// EvictIdle terminates all currently idle workers across all keys (e.g. under
// system memory pressure, module design 3.3). Active leases are untouched.
func (p *Pool) EvictIdle() {
	var victims []*poolEntry
	p.mu.Lock()
	for key, list := range p.idle {
		victims = append(victims, list...)
		delete(p.idle, key)
		for _, e := range list {
			p.removeLocked(e)
		}
	}
	if len(victims) > 0 {
		p.evictions.Add(uint64(len(victims)))
		p.broadcastLocked()
	}
	p.mu.Unlock()
	for _, v := range victims {
		v.terminate(p.cfg.TerminateGrace)
	}
}

// Close shuts down the pool, stops the idle reaper, unblocks all waiters, and
// terminates every idle, active, and in-flight worker so zero processes or
// goroutines remain when Close returns. Safe to call multiple times.
func (p *Pool) Close(grace time.Duration) error {
	if grace <= 0 {
		grace = p.cfg.TerminateGrace
	}
	p.closeOnce.Do(func() {
		p.closeCancel()
		if p.stopReaper != nil {
			close(p.stopReaper)
		}
		p.mu.Lock()
		p.closed = true
		victims := make([]*poolEntry, 0, len(p.live))
		for e := range p.live {
			victims = append(victims, e)
		}
		clear(p.live)
		clear(p.idle)
		clear(p.perKey)
		p.total = p.spawning
		p.broadcastLocked()
		p.mu.Unlock()

		var termWG sync.WaitGroup
		for _, v := range victims {
			termWG.Add(1)
			go func(e *poolEntry) {
				defer termWG.Done()
				e.terminate(grace)
			}(v)
		}
		termWG.Wait()
		// Wait for any in-flight spawns (they observe p.closed and terminate).
		p.wg.Wait()
		if p.reaperDone != nil {
			<-p.reaperDone
		}
	})
	return nil
}

// Stats returns a point-in-time snapshot of pool occupancy and counters.
func (p *Pool) Stats() PoolStats {
	p.mu.Lock()
	idleCount := 0
	for _, list := range p.idle {
		idleCount += len(list)
	}
	activeCount := len(p.live) - idleCount
	total := p.total
	p.mu.Unlock()
	return PoolStats{
		Total:     total,
		Active:    activeCount,
		Idle:      idleCount,
		Hits:      p.hits.Load(),
		Misses:    p.misses.Load(),
		Evictions: p.evictions.Load(),
		Rotations: p.rotations.Load(),
	}
}

// Lease represents exclusive temporary ownership of one pooled worker.
// The caller MUST call Release when finished with the worker.
type Lease struct {
	pool     *Pool
	key      PoolKey
	entry    *poolEntry
	mu       sync.Mutex
	unbind   func()
	released atomic.Bool
}

// Session returns the initialized protocol Session for this leased worker.
func (l *Lease) Session() *Session {
	if l == nil || l.entry == nil || l.entry.pw == nil {
		return nil
	}
	return l.entry.pw.Session
}

// Worker returns the underlying OS Worker (nil for synthetic test workers).
func (l *Lease) Worker() *Worker {
	if l == nil || l.entry == nil || l.entry.pw == nil {
		return nil
	}
	return l.entry.pw.Worker
}

// Uses returns how many times this worker has been leased (including this lease).
func (l *Lease) Uses() int {
	if l == nil || l.entry == nil {
		return 0
	}
	return l.entry.uses
}

// Reused reports whether this lease came from the idle pool rather than a cold start.
func (l *Lease) Reused() bool { return l.Uses() > 1 }

// Bind attaches per-call file bindings to the worker's ResourceProxy.
// The returned unbind function should be deferred by the caller; Release also
// enforces unbinding automatically so files never stay accessible in the pool.
func (l *Lease) Bind(bindings ...ProxyBinding) (func(), error) {
	if l == nil || l.released.Load() {
		return nil, ErrPoolClosed
	}
	proxy := l.entry.pw.Proxy
	if proxy == nil {
		return nil, ErrProxyNotEnabled
	}
	unbind, err := proxy.Bind(bindings...)
	if err != nil {
		return nil, err
	}
	l.mu.Lock()
	if l.released.Load() {
		l.mu.Unlock()
		unbind()
		return nil, ErrPoolClosed
	}
	l.unbind = unbind
	l.mu.Unlock()
	return func() {
		l.mu.Lock()
		fn := l.unbind
		l.unbind = nil
		l.mu.Unlock()
		if fn != nil {
			fn()
		}
	}, nil
}

// Release returns the worker to the pool (when discard is false and the worker
// is still healthy, valid, and under MaxUses) or terminates it otherwise.
// Release is idempotent and always unbinds any active ResourceProxy handles.
func (l *Lease) Release(discard bool) {
	if l == nil || !l.released.CompareAndSwap(false, true) {
		return
	}
	l.mu.Lock()
	fn := l.unbind
	l.unbind = nil
	l.mu.Unlock()
	if fn != nil {
		fn()
	}
	l.pool.release(l.entry, discard)
}
