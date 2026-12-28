package host

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jorben/tacet/internal/kernel"
	"github.com/jorben/tacet/internal/testenv"
)

// fakePeer starts an in-process JSON-RPC 2.0 peer on one side of net.Pipe so
// pool unit tests run in microseconds with real Session framing and validation.
func newFakePooledWorker(t *testing.T, key PoolKey, failHealth *atomic.Bool, terminated *atomic.Int64) (*PooledWorker, chan struct{}) {
	t.Helper()
	clientConn, serverConn := net.Pipe()
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer serverConn.Close()
		for {
			raw, err := ReadFrame(serverConn)
			if err != nil {
				return
			}
			var req struct {
				ID     uint64 `json:"id"`
				Method string `json:"method"`
			}
			if json.Unmarshal(raw, &req) != nil {
				return
			}
			var resp any
			switch req.Method {
			case "initialize":
				resp = map[string]any{
					"jsonrpc": "2.0",
					"id":      req.ID,
					"result": map[string]any{
						"protocol":     "1.0",
						"plugin":       map[string]string{"id": key.PluginID, "version": key.Version},
						"roles":        []string{"detect"},
						"capabilities": map[string]bool{},
					},
				}
			case "health":
				if failHealth != nil && failHealth.Load() {
					return // simulate dead/unhealthy peer
				}
				resp = map[string]any{
					"jsonrpc": "2.0",
					"id":      req.ID,
					"result":  map[string]string{"status": "ready"},
				}
			default:
				return
			}
			body, _ := json.Marshal(resp)
			if WriteFrame(serverConn, body) != nil {
				return
			}
		}
	}()
	sess, err := NewSession(clientConn)
	if err != nil {
		serverConn.Close()
		t.Fatal(err)
	}
	if err := sess.Initialize(context.Background(), key.PluginID, key.Version, key.OwnerGeneration); err != nil {
		sess.Close()
		serverConn.Close()
		t.Fatal(err)
	}
	var once sync.Once
	term := func(time.Duration) error {
		once.Do(func() {
			if terminated != nil {
				terminated.Add(1)
			}
			sess.Close()
			serverConn.Close()
			<-done
		})
		return nil
	}
	return &PooledWorker{
		Session:   sess,
		Done:      done,
		Terminate: term,
	}, done
}

func TestDigestStringsAvoidsConcatenationCollisions(t *testing.T) {
	a := DigestStrings("a", "bc")
	b := DigestStrings("ab", "c")
	if a == b {
		t.Fatalf("collision: %s == %s", a, b)
	}
	if a != DigestStrings("a", "bc") {
		t.Fatal("non-deterministic digest")
	}
}

func TestPoolReuseMaxUsesAndDiscard(t *testing.T) {
	var spawned, terminated atomic.Int64
	pool := NewPool(PoolConfig{
		MaxPerKey: 2,
		MaxTotal:  4,
		MaxUses:   3,
		Start: func(_ context.Context, key PoolKey, _ WorkerSpec) (*PooledWorker, error) {
			spawned.Add(1)
			pw, _ := newFakePooledWorker(t, key, nil, &terminated)
			return pw, nil
		},
	})
	defer pool.Close(time.Second)

	key := PoolKey{PluginID: "p.test", Version: "0.1.0", EnvDigest: "e1", ConfigDigest: "c1", OwnerGeneration: 1}
	ctx := context.Background()

	// Use 1: cold start
	l1, err := pool.Acquire(ctx, key, WorkerSpec{})
	if err != nil {
		t.Fatal(err)
	}
	if l1.Reused() || l1.Uses() != 1 {
		t.Fatalf("expected fresh lease uses=1, got reused=%v uses=%d", l1.Reused(), l1.Uses())
	}
	sess1 := l1.Session()
	l1.Release(false)

	// Use 2: reused same session
	l2, err := pool.Acquire(ctx, key, WorkerSpec{})
	if err != nil {
		t.Fatal(err)
	}
	if !l2.Reused() || l2.Uses() != 2 || l2.Session() != sess1 {
		t.Fatalf("expected reused session, uses=%d same=%v", l2.Uses(), l2.Session() == sess1)
	}
	l2.Release(false)

	// Use 3: hits MaxUses=3, so Release rotates (terminates) it
	l3, err := pool.Acquire(ctx, key, WorkerSpec{})
	if err != nil {
		t.Fatal(err)
	}
	if l3.Uses() != 3 || l3.Session() != sess1 {
		t.Fatalf("expected 3rd use of same session, uses=%d", l3.Uses())
	}
	l3.Release(false)

	if terminated.Load() != 1 {
		t.Fatalf("expected rotated worker to be terminated, got %d", terminated.Load())
	}
	st := pool.Stats()
	if st.Rotations != 1 || st.Hits != 2 || st.Misses != 1 || st.Idle != 0 {
		t.Fatalf("unexpected stats after rotation: %+v", st)
	}

	// Use 4: spawns a fresh worker; Release(discard=true) terminates it immediately
	l4, err := pool.Acquire(ctx, key, WorkerSpec{})
	if err != nil {
		t.Fatal(err)
	}
	if l4.Reused() || l4.Session() == sess1 || spawned.Load() != 2 {
		t.Fatalf("expected fresh worker after rotation, spawned=%d", spawned.Load())
	}
	l4.Release(true)
	l4.Release(true) // idempotent
	if terminated.Load() != 2 {
		t.Fatalf("expected discarded worker to terminate once, got %d", terminated.Load())
	}
}

func TestPoolBoundsWaitAndCrossKeyLRUEviction(t *testing.T) {
	var nowMu sync.Mutex
	clock := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	now := func() time.Time {
		nowMu.Lock()
		defer nowMu.Unlock()
		return clock
	}
	advance := func(d time.Duration) {
		nowMu.Lock()
		clock = clock.Add(d)
		nowMu.Unlock()
	}

	var terminated atomic.Int64
	pool := NewPool(PoolConfig{
		MaxPerKey: 2,
		MaxTotal:  2,
		Now:       now,
		Start: func(_ context.Context, key PoolKey, _ WorkerSpec) (*PooledWorker, error) {
			pw, _ := newFakePooledWorker(t, key, nil, &terminated)
			return pw, nil
		},
	})
	defer pool.Close(time.Second)

	keyA := PoolKey{PluginID: "p.a", Version: "1", OwnerGeneration: 1}
	keyB := PoolKey{PluginID: "p.b", Version: "1", OwnerGeneration: 1}
	ctx := context.Background()

	// Saturate MaxTotal=2 with keyA.
	a1, err := pool.Acquire(ctx, keyA, WorkerSpec{})
	if err != nil {
		t.Fatal(err)
	}
	a2, err := pool.Acquire(ctx, keyA, WorkerSpec{})
	if err != nil {
		t.Fatal(err)
	}

	// Third acquire must block and respect context cancellation.
	shortCtx, cancel := context.WithTimeout(ctx, 40*time.Millisecond)
	defer cancel()
	if _, err := pool.Acquire(shortCtx, keyB, WorkerSpec{}); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected deadline while saturated, got %v", err)
	}

	// Release a1 at t=1s, a2 at t=2s.
	advance(time.Second)
	a1.Release(false)
	advance(time.Second)
	a2.Release(false)

	// Acquiring keyB while MaxTotal=2 are idle for keyA must evict the oldest idle (a1).
	b1, err := pool.Acquire(ctx, keyB, WorkerSpec{})
	if err != nil {
		t.Fatal(err)
	}
	if terminated.Load() != 1 {
		t.Fatalf("expected 1 LRU eviction, got %d", terminated.Load())
	}
	b1.Release(false)

	// Re-acquiring keyA must get a2 (the newer idle one, not evicted).
	aAgain, err := pool.Acquire(ctx, keyA, WorkerSpec{})
	if err != nil {
		t.Fatal(err)
	}
	if !aAgain.Reused() || aAgain.Session() != a2.Session() {
		t.Fatal("expected newer keyA worker to survive LRU eviction")
	}
	aAgain.Release(false)
}

func TestPoolIdleTTLEviction(t *testing.T) {
	var nowMu sync.Mutex
	clock := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	now := func() time.Time {
		nowMu.Lock()
		defer nowMu.Unlock()
		return clock
	}
	advance := func(d time.Duration) {
		nowMu.Lock()
		clock = clock.Add(d)
		nowMu.Unlock()
	}

	var terminated atomic.Int64
	pool := NewPool(PoolConfig{
		MaxPerKey: 2,
		MaxTotal:  2,
		IdleTTL:   30 * time.Millisecond,
		Now:       now,
		Start: func(_ context.Context, key PoolKey, _ WorkerSpec) (*PooledWorker, error) {
			pw, _ := newFakePooledWorker(t, key, nil, &terminated)
			return pw, nil
		},
	})
	defer pool.Close(time.Second)

	key := PoolKey{PluginID: "p.ttl", Version: "1", OwnerGeneration: 1}
	l, err := pool.Acquire(context.Background(), key, WorkerSpec{})
	if err != nil {
		t.Fatal(err)
	}
	l.Release(false)

	advance(50 * time.Millisecond)

	// Proactive reaper should evict the expired idle worker.
	deadline := time.Now().Add(2 * time.Second)
	for terminated.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if terminated.Load() != 1 {
		t.Fatalf("expected reaper to evict expired idle worker, terminated=%d", terminated.Load())
	}
	if st := pool.Stats(); st.Total != 0 || st.Idle != 0 {
		t.Fatalf("expected empty pool after TTL eviction, got %+v", st)
	}
}

func TestPoolHealthCheckAndDeadWorkerEviction(t *testing.T) {
	var failHealth atomic.Bool
	var spawned, terminated atomic.Int64
	pool := NewPool(PoolConfig{
		MaxPerKey:   2,
		MaxTotal:    2,
		HealthCheck: true,
		Start: func(_ context.Context, key PoolKey, _ WorkerSpec) (*PooledWorker, error) {
			spawned.Add(1)
			pw, _ := newFakePooledWorker(t, key, &failHealth, &terminated)
			return pw, nil
		},
	})
	defer pool.Close(time.Second)

	key := PoolKey{PluginID: "p.hc", Version: "1", OwnerGeneration: 1}
	l1, err := pool.Acquire(context.Background(), key, WorkerSpec{})
	if err != nil {
		t.Fatal(err)
	}
	sess1 := l1.Session()
	l1.Release(false)

	// Healthy reuse succeeds.
	l2, err := pool.Acquire(context.Background(), key, WorkerSpec{})
	if err != nil {
		t.Fatal(err)
	}
	if l2.Session() != sess1 {
		t.Fatal("expected healthy worker to be reused")
	}
	l2.Release(false)

	// Fail next health check -> pool evicts sess1 and spawns fresh worker.
	failHealth.Store(true)
	l3, err := pool.Acquire(context.Background(), key, WorkerSpec{})
	if err != nil {
		t.Fatal(err)
	}
	if l3.Session() == sess1 || spawned.Load() != 2 || terminated.Load() != 1 {
		t.Fatalf("expected unhealthy worker replaced, spawned=%d terminated=%d", spawned.Load(), terminated.Load())
	}
	// Simulate crash/session close while leased -> Release evicts instead of pooling.
	l3.Session().Close()
	l3.Release(false)
	if terminated.Load() != 2 || pool.Stats().Idle != 0 {
		t.Fatalf("expected closed session to be evicted on release, terminated=%d stats=%+v", terminated.Load(), pool.Stats())
	}
}

func TestPoolInvalidateEvictIdleAndCloseUnblocksWaiters(t *testing.T) {
	var terminated atomic.Int64
	spawnBlock := make(chan struct{})
	var blockNextSpawn atomic.Bool
	spawnStarted := make(chan struct{}, 1)

	pool := NewPool(PoolConfig{
		MaxPerKey: 2,
		MaxTotal:  2,
		Start: func(ctx context.Context, key PoolKey, _ WorkerSpec) (*PooledWorker, error) {
			if blockNextSpawn.Load() {
				spawnStarted <- struct{}{}
				<-spawnBlock
			}
			pw, _ := newFakePooledWorker(t, key, nil, &terminated)
			return pw, nil
		},
	})

	key := PoolKey{PluginID: "p.inv", Version: "1", OwnerGeneration: 1}
	ctx := context.Background()

	l1, err := pool.Acquire(ctx, key, WorkerSpec{})
	if err != nil {
		t.Fatal(err)
	}
	l2, err := pool.Acquire(ctx, key, WorkerSpec{})
	if err != nil {
		t.Fatal(err)
	}
	l1.Release(false) // idle

	// Invalidate immediately evicts idle l1 and marks active l2 for eviction on Release.
	pool.Invalidate(key)
	if terminated.Load() != 1 {
		t.Fatalf("expected idle worker evicted by Invalidate, got %d", terminated.Load())
	}
	l2.Release(false)
	if terminated.Load() != 2 {
		t.Fatalf("expected invalidated active worker evicted on Release, got %d", terminated.Load())
	}

	// EvictIdle clears idle workers without touching active ones.
	l3, err := pool.Acquire(ctx, key, WorkerSpec{})
	if err != nil {
		t.Fatal(err)
	}
	l4, err := pool.Acquire(ctx, key, WorkerSpec{})
	if err != nil {
		t.Fatal(err)
	}
	l3.Release(false)
	pool.EvictIdle()
	if terminated.Load() != 3 || pool.Stats().Active != 1 || pool.Stats().Idle != 0 {
		t.Fatalf("unexpected state after EvictIdle: terminated=%d stats=%+v", terminated.Load(), pool.Stats())
	}

	// Start an in-flight spawn AND a blocked waiter, then call Close:
	// Close must unblock the waiter and terminate both l4 and the in-flight spawn.
	blockNextSpawn.Store(true)
	spawnErrCh := make(chan error, 1)
	go func() {
		_, err := pool.Acquire(ctx, key, WorkerSpec{})
		spawnErrCh <- err
	}()
	<-spawnStarted

	waitErrCh := make(chan error, 1)
	go func() {
		_, err := pool.Acquire(ctx, key, WorkerSpec{})
		waitErrCh <- err
	}()

	closeDone := make(chan error, 1)
	go func() {
		closeDone <- pool.Close(time.Second)
	}()

	// Waiter should fail immediately with ErrPoolClosed even while spawn is blocked.
	select {
	case err := <-waitErrCh:
		if !errors.Is(err, ErrPoolClosed) {
			t.Fatalf("waiter expected ErrPoolClosed, got %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("waiter was not unblocked by Close")
	}

	// Unblock in-flight spawn; it must observe closed and terminate itself so Close completes.
	close(spawnBlock)
	if err := <-spawnErrCh; !errors.Is(err, ErrPoolClosed) {
		t.Fatalf("in-flight spawn expected ErrPoolClosed, got %v", err)
	}
	if err := <-closeDone; err != nil {
		t.Fatalf("Close error: %v", err)
	}
	l4.Release(false) // safe after Close
	if terminated.Load() != 5 {
		t.Fatalf("expected all 5 workers terminated (no leaks), got %d", terminated.Load())
	}
}

func TestPoolRealPythonStatelessWorkerReuse(t *testing.T) {
	python := testenv.Python(t)
	fixture, err := filepath.Abs(filepath.Join("..", "..", "python", "tests", "worker_fixture.py"))
	if err != nil {
		t.Fatal(err)
	}
	pool := NewPool(PoolConfig{
		MaxPerKey:   1,
		MaxTotal:    2,
		HealthCheck: true,
		MaxUses:     10,
	})
	defer pool.Close(time.Second)

	key := PoolKey{
		PluginID:        "fixture.test",
		Version:         "0.1.0",
		EnvDigest:       DigestStrings("PATH=/usr/bin:/bin"),
		ConfigDigest:    DigestStrings("-I", fixture),
		OwnerGeneration: 7,
	}
	spec := WorkerSpec{
		Spec: Spec{
			Path: python,
			Args: []string{"-I", fixture},
			Env:  []string{"PATH=/usr/bin:/bin"},
		},
		HandshakeTimeout: 10 * time.Second,
	}

	ctx := t.Context()
	var firstWorker *Worker
	for i := 0; i < 4; i++ {
		lease, err := pool.Acquire(ctx, key, spec)
		if err != nil {
			t.Fatalf("acquire %d: %v", i, err)
		}
		if i == 0 {
			firstWorker = lease.Worker()
			if lease.Reused() {
				t.Fatal("first acquire should be cold start")
			}
		} else if !lease.Reused() || lease.Worker() != firstWorker {
			t.Fatalf("acquire %d expected same worker reused", i)
		}
		attempt := kernel.AttemptRef{
			JobID:           "job1",
			AttemptID:       "att_" + string(rune('a'+i)),
			OwnerGeneration: 7,
			JobVersion:      1,
		}
		seen := 0
		out, err := lease.Session().Stream(ctx, "fixture.stream", attempt, nil, func(_ context.Context, _ json.RawMessage) error {
			seen++
			return nil
		})
		lease.Release(err != nil)
		if err != nil || out.Status != "completed" || seen != 3 {
			t.Fatalf("call %d failed: out=%+v seen=%d err=%v", i, out, seen, err)
		}
	}

	if err := pool.Close(time.Second); err != nil {
		t.Fatal(err)
	}
	select {
	case <-firstWorker.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("pooled python worker did not exit after Pool.Close")
	}
	st := pool.Stats()
	if st.Misses != 1 || st.Hits != 3 {
		t.Fatalf("expected 1 miss + 3 hits, got %+v", st)
	}
}

func TestPoolCloseCancelsInFlightStartPromptly(t *testing.T) {
	started := make(chan struct{}, 1)
	pool := NewPool(PoolConfig{
		MaxPerKey: 1,
		MaxTotal:  1,
		Start: func(ctx context.Context, _ PoolKey, _ WorkerSpec) (*PooledWorker, error) {
			started <- struct{}{}
			<-ctx.Done()
			return nil, ctx.Err()
		},
	})

	key := PoolKey{PluginID: "p.hang", Version: "1", OwnerGeneration: 1}
	acqErr := make(chan error, 1)
	go func() {
		// Caller passes Background (no deadline): Pool.Close must cancel Start.
		_, err := pool.Acquire(context.Background(), key, WorkerSpec{})
		acqErr <- err
	}()
	<-started

	closeDone := make(chan error, 1)
	go func() { closeDone <- pool.Close(time.Second) }()

	select {
	case err := <-closeDone:
		if err != nil {
			t.Fatalf("Close error: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Pool.Close hung waiting for in-flight Start")
	}
	select {
	case err := <-acqErr:
		if !errors.Is(err, ErrPoolClosed) {
			t.Fatalf("expected ErrPoolClosed, got %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Acquire did not return after Pool.Close")
	}
}

func TestResourceProxyCloseAndWaitWithoutStartLoop(t *testing.T) {
	proxy, err := NewResourceProxy()
	if err != nil {
		t.Fatal(err)
	}
	if err := proxy.Close(); err != nil {
		t.Fatal(err)
	}
	// StartLoop after Close must be a safe no-op, and Wait must not deadlock.
	proxy.StartLoop()
	done := make(chan struct{})
	go func() {
		proxy.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("ResourceProxy.Wait deadlocked after Close without StartLoop")
	}
}
