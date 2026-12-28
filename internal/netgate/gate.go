package netgate

import (
	"context"
	"errors"
	"strings"
	"sync"
	"time"
)

const maxRecentEvents = 32

// Event is a sanitized record of one outbound HTTP request admitted by a Network
// lease. It carries only host name, closed purpose tag, timestamp (unix seconds),
// and outcome status — never paths, URLs, headers, or document content.
type Event struct {
	Host    string
	Purpose string
	At      int64
	Status  string
}

var ErrLeaseKind = errors.New("ACTIVITY_KIND_INVALID")
var ErrLeaseReleased = errors.New("ACTIVITY_LEASE_RELEASED")

// BusyError contains only the activity class, never a path or task detail.
type BusyError struct{ Held LeaseKind }

func (e *BusyError) Error() string { return CodeActivityBusy }

// Gate is the single application activity coordinator (MD-19). Processing
// excludes both network and maintenance. Multiple non-conflicting holders are
// reference-counted, so releasing one task cannot unblock a live sibling.
// Activity acquisition never queues or starts work implicitly: whoever waits for
// a lease to go away asks again when OnRelease tells it one has.
type Gate struct {
	mu        sync.Mutex
	held      map[LeaseKind]uint64
	listeners []func()
	outbound  int
	recent    []Event
}

type Lease struct {
	gate     *Gate
	kind     LeaseKind
	released bool // protected by gate.mu
	ctx      context.Context
	cancel   context.CancelFunc
}

func NewGate() *Gate { return &Gate{held: make(map[LeaseKind]uint64)} }

func validKind(kind LeaseKind) bool {
	return kind == Processing || kind == Network || kind == Maintenance
}

func (g *Gate) Acquire(kind LeaseKind) (*Lease, error) {
	if !validKind(kind) {
		return nil, ErrLeaseKind
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.held == nil {
		g.held = make(map[LeaseKind]uint64)
	}
	if kind == Processing {
		for _, other := range []LeaseKind{Network, Maintenance} {
			if g.held[other] > 0 {
				return nil, &BusyError{Held: other}
			}
		}
	} else if g.held[Processing] > 0 {
		return nil, &BusyError{Held: Processing}
	}
	g.held[kind]++
	ctx, cancel := context.WithCancel(context.Background())
	return &Lease{gate: g, kind: kind, ctx: ctx, cancel: cancel}, nil
}

// OnRelease adds a listener called after every release, once the lease no longer
// counts: a listener that acquires at that moment does not find it held, so one
// who was refused cannot miss the release it waits for. A release of one of several
// holders notifies too; asking again settles what it means. A listener runs outside the
// gate's lock, on the goroutine releasing, which may hold locks of its own
// (Ticket.Finish holds the queue's): a listener only signals, it never blocks.
func (g *Gate) OnRelease(listener func()) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.listeners = append(g.listeners, listener)
}

func (l *Lease) Release() error {
	if l == nil || l.gate == nil {
		return ErrLeaseReleased
	}
	l.gate.mu.Lock()
	if l.released {
		l.gate.mu.Unlock()
		return ErrLeaseReleased
	}
	l.released = true
	l.gate.held[l.kind]--
	l.cancel() // in-flight work bound to the lease stops with it
	listeners := l.gate.listeners
	l.gate.mu.Unlock()
	for _, listener := range listeners {
		listener()
	}
	return nil
}

// WhileHeld executes only a short admission callback, ordered against Release.
// It must not perform network I/O or call Acquire/Release on the same gate.
// The outbound client uses it to admit connection attempts before dial; active
// connections must hold their lease until shutdown, not only until admission.
func (l *Lease) WhileHeld(admit func() error) error {
	if l == nil || l.gate == nil {
		return ErrLeaseReleased
	}
	l.gate.mu.Lock()
	defer l.gate.mu.Unlock()
	if l.released {
		return ErrLeaseReleased
	}
	return admit()
}

func (g *Gate) State() map[LeaseKind]uint64 {
	g.mu.Lock()
	defer g.mu.Unlock()
	copy := make(map[LeaseKind]uint64, len(g.held))
	for kind, count := range g.held {
		if count > 0 {
			copy[kind] = count
		}
	}
	return copy
}

// NetworkActive reports whether a Network lease is currently held.
func (g *Gate) NetworkActive() bool {
	if g == nil {
		return false
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.held[Network] > 0
}

// OutboundCount returns the total number of outbound HTTP requests attempted
// through this gate since start-up.
func (g *Gate) OutboundCount() int {
	if g == nil {
		return 0
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.outbound
}

// RecentEvents returns a defensive copy of the most recent sanitized outbound
// connection records, newest first (at most maxRecentEvents entries).
func (g *Gate) RecentEvents() []Event {
	if g == nil {
		return nil
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if len(g.recent) == 0 {
		return nil
	}
	out := make([]Event, len(g.recent))
	for i := range g.recent {
		out[i] = g.recent[len(g.recent)-1-i]
	}
	return out
}

func (g *Gate) recordEvent(ev Event) {
	if g == nil {
		return
	}
	ev.Host = sanitizeHost(ev.Host)
	ev.Purpose = sanitizePurpose(ev.Purpose)
	ev.Status = sanitizeStatus(ev.Status)
	if ev.At == 0 {
		ev.At = time.Now().Unix()
	}
	g.mu.Lock()
	g.outbound++
	if len(g.recent) >= maxRecentEvents {
		copy(g.recent, g.recent[1:])
		g.recent[len(g.recent)-1] = ev
	} else {
		g.recent = append(g.recent, ev)
	}
	g.mu.Unlock()
}

func sanitizeHost(h string) string {
	h = strings.ToLower(strings.TrimSpace(h))
	if h == "" || len(h) > 253 || strings.ContainsAny(h, "/\\:@?# \t\r\n") {
		return "unknown"
	}
	return h
}

func sanitizePurpose(p string) string {
	p = strings.ToLower(strings.TrimSpace(p))
	if p == "" || len(p) > 32 {
		return "network"
	}
	for i := 0; i < len(p); i++ {
		c := p[i]
		if !((c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '_' || c == '-') {
			return "network"
		}
	}
	return p
}

func sanitizeStatus(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	if s == "" || len(s) > 32 {
		return "unknown"
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '_') {
			return "unknown"
		}
	}
	return s
}
