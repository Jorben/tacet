package netgate

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestGateRecordsSanitizedOutboundEvents(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/missing") {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	}))
	defer srv.Close()

	g := NewGate()
	if g.OutboundCount() != 0 || len(g.RecentEvents()) != 0 || g.NetworkActive() {
		t.Fatalf("fresh gate must start empty: count=%d recent=%v active=%v", g.OutboundCount(), g.RecentEvents(), g.NetworkActive())
	}

	lease, err := g.Acquire(Network)
	if err != nil {
		t.Fatal(err)
	}
	if !g.NetworkActive() {
		t.Fatal("NetworkActive must be true while Network lease is held")
	}

	c, err := lease.HTTPClient(Options{Hosts: []string{"127.0.0.1"}, TLS: tlsOf(srv), Purpose: "model_download"})
	if err != nil {
		t.Fatal(err)
	}

	// Blocked target must NOT increment OutboundCount or record an outbound event.
	if _, err := c.Get("https://example.invalid/secret/path"); err == nil {
		t.Fatal("non-allowlisted target must fail")
	}
	if g.OutboundCount() != 0 || len(g.RecentEvents()) != 0 {
		t.Fatalf("blocked request must not count as outbound: count=%d recent=%+v", g.OutboundCount(), g.RecentEvents())
	}

	// Allowed 200 request with secret path & query: only host, purpose, timestamp, status recorded.
	resp, err := c.Get(srv.URL + "/secret/private-doc.txt?token=supersecret")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()

	// Allowed 404 request records http_404.
	resp, err = c.Get(srv.URL + "/missing?x=1")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()

	// Dirty purpose is sanitized to "network".
	c2, err := lease.HTTPClient(Options{Hosts: []string{"127.0.0.1"}, TLS: tlsOf(srv), Purpose: "bad/purpose with spaces"})
	if err != nil {
		t.Fatal(err)
	}
	resp, err = c2.Get(srv.URL + "/ok")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()

	if err := lease.Release(); err != nil {
		t.Fatal(err)
	}
	if g.NetworkActive() {
		t.Fatal("NetworkActive must be false after lease release")
	}

	if got := g.OutboundCount(); got != 3 {
		t.Fatalf("OutboundCount = %d, want 3", got)
	}
	evs := g.RecentEvents()
	if len(evs) != 3 {
		t.Fatalf("RecentEvents len = %d, want 3", len(evs))
	}
	// Newest first.
	if evs[0].Purpose != "network" || evs[0].Status != "ok" || evs[0].Host != "127.0.0.1" {
		t.Fatalf("evs[0] = %+v", evs[0])
	}
	if evs[1].Purpose != "model_download" || evs[1].Status != "http_404" || evs[1].Host != "127.0.0.1" {
		t.Fatalf("evs[1] = %+v", evs[1])
	}
	if evs[2].Purpose != "model_download" || evs[2].Status != "ok" || evs[2].Host != "127.0.0.1" || evs[2].At <= 0 {
		t.Fatalf("evs[2] = %+v", evs[2])
	}
	for _, ev := range evs {
		if strings.Contains(ev.Host, "/") || strings.Contains(ev.Host, "secret") || strings.Contains(ev.Purpose, " ") {
			t.Fatalf("unsanitized event: %+v", ev)
		}
	}
}

func TestGateRecentEventsBounded(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	g := NewGate()
	lease, err := g.Acquire(Network)
	if err != nil {
		t.Fatal(err)
	}
	defer lease.Release()
	c, err := lease.HTTPClient(Options{Hosts: []string{"127.0.0.1"}, TLS: tlsOf(srv), Purpose: "model_download"})
	if err != nil {
		t.Fatal(err)
	}
	total := maxRecentEvents + 5
	for i := 0; i < total; i++ {
		resp, err := c.Get(srv.URL)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
	}
	if got := g.OutboundCount(); got != total {
		t.Fatalf("OutboundCount = %d, want %d", got, total)
	}
	if got := len(g.RecentEvents()); got != maxRecentEvents {
		t.Fatalf("RecentEvents len = %d, want %d", got, maxRecentEvents)
	}
}
