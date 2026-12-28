//go:build darwin

package app

import (
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jorben/tacet/internal/netgate"
	"github.com/jorben/tacet/internal/platform"
)

func tlsConfigForServer(srv *httptest.Server) *tls.Config {
	pool := x509.NewCertPool()
	pool.AddCert(srv.Certificate())
	return &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}
}

func TestSecurityInfoSanitizedAndTracksNetgate(t *testing.T) {
	wsDir := filepath.Join(t.TempDir(), "secret-user-workspace")
	e := openEngine(t, wsDir, &memKey{}, true)
	defer e.Close()

	ctx := t.Context()
	info, err := e.SecurityInfo(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if info.OutboundCount != 0 || len(info.RecentConnections) != 0 || info.RecentConnections == nil {
		t.Fatalf("expected 0 outbound & empty non-nil connections: %+v", info)
	}
	if !info.WorkspaceEncrypted {
		t.Fatalf("expected WorkspaceEncrypted=true: %+v", info)
	}
	if info.KeychainProtected {
		t.Fatalf("memKey must report KeychainProtected=false: %+v", info)
	}
	if info.SandboxSupported != platform.SandboxSupported() || info.SandboxStatus != platform.SandboxStatus() {
		t.Fatalf("sandbox mismatch: got (%v, %q), want (%v, %q)", info.SandboxSupported, info.SandboxStatus, platform.SandboxSupported(), platform.SandboxStatus())
	}
	if !info.OfflineMode {
		t.Fatalf("expected OfflineMode=true when no network lease is held: %+v", info)
	}

	raw, err := json.Marshal(info)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), wsDir) || strings.Contains(string(raw), "secret-user-workspace") {
		t.Fatalf("SecurityInfo leaked workspace path: %s", string(raw))
	}

	// Simulate an outbound model download through e.gate and verify live posture + sanitized event.
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	lease, err := e.gate.Acquire(netgate.Network)
	if err != nil {
		t.Fatal(err)
	}
	during, err := e.SecurityInfo(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if during.OfflineMode {
		t.Fatalf("expected OfflineMode=false while Network lease is held: %+v", during)
	}

	client, err := lease.HTTPClient(netgate.Options{
		Hosts:   []string{"127.0.0.1"},
		TLS:     tlsConfigForServer(srv),
		Purpose: "model_download",
	})
	if err != nil {
		t.Fatal(err)
	}
	resp, err := client.Get(srv.URL + "/private/secret-file.bin?token=xyz")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if err := lease.Release(); err != nil {
		t.Fatal(err)
	}

	after, err := e.SecurityInfo(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if !after.OfflineMode {
		t.Fatalf("expected OfflineMode=true after lease release: %+v", after)
	}
	if after.OutboundCount != 1 || len(after.RecentConnections) != 1 {
		t.Fatalf("expected 1 outbound connection: %+v", after)
	}
	ev := after.RecentConnections[0]
	if ev.Host != "127.0.0.1" || ev.Purpose != "model_download" || ev.Status != "ok" || ev.Timestamp <= 0 {
		t.Fatalf("unexpected NetEvent: %+v", ev)
	}
	rawAfter, _ := json.Marshal(after)
	if strings.Contains(string(rawAfter), "secret-file") || strings.Contains(string(rawAfter), "xyz") {
		t.Fatalf("SecurityInfo leaked URL path/query: %s", string(rawAfter))
	}

	if err := e.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := e.SecurityInfo(ctx); !errors.Is(err, ErrClosed) {
		t.Fatalf("closed engine SecurityInfo = %v, want ErrClosed", err)
	}
}
