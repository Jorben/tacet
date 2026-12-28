package app

import (
	"context"

	"github.com/jorben/tacet/internal/keys"
	"github.com/jorben/tacet/internal/platform"
)

// SecurityInfo reports the engine's sanitized local security posture for the
// local security dashboard. It never returns file paths, secrets, or document
// content (INV-07).
func (e *Engine) SecurityInfo(ctx context.Context) (SecurityInfo, error) {
	if err := ctx.Err(); err != nil {
		return SecurityInfo{}, err
	}
	e.mu.Lock()
	closed := e.closed
	e.mu.Unlock()
	if closed {
		return SecurityInfo{}, ErrClosed
	}

	recent := e.gate.RecentEvents()
	events := make([]NetEvent, 0, len(recent))
	for _, ev := range recent {
		events = append(events, NetEvent{
			Host:      ev.Host,
			Purpose:   ev.Purpose,
			Timestamp: ev.At,
			Status:    ev.Status,
		})
	}

	_, keychainProtected := e.opt.UserKey.(*keys.OSUserKeyStore)
	return SecurityInfo{
		OutboundCount:      e.gate.OutboundCount(),
		RecentConnections:  events,
		WorkspaceEncrypted: e.ws != nil,
		KeychainProtected:  keychainProtected,
		SandboxSupported:   platform.SandboxSupported(),
		SandboxStatus:      platform.SandboxStatus(),
		OfflineMode:        !e.gate.NetworkActive(),
	}, nil
}
