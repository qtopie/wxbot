package main

import (
	"path/filepath"
	"testing"
)

func TestWxbot_TenantStateDirIsolation(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("WXBOT_STATE_DIR", "")
	t.Setenv("WXBOT_CONFIG_PATH", "")

	p := &wxbotPlugin{}

	// Single-user legacy path when COSMOS_TENANT_USER_ID is unset.
	t.Setenv("COSMOS_TENANT_USER_ID", "")
	wantLegacy := filepath.Join(home, ".cosmos-star", "plugins", pluginID)
	if got := p.resolveStateDir(); got != wantLegacy {
		t.Fatalf("expected legacy dir %q, got %q", wantLegacy, got)
	}

	// Per-user isolated state directory when COSMOS_TENANT_USER_ID is set.
	t.Setenv("COSMOS_TENANT_USER_ID", "bob")
	wantBob := filepath.Join(wantLegacy, "bob")
	if got := p.resolveStateDir(); got != wantBob {
		t.Fatalf("expected bob dir %q, got %q", wantBob, got)
	}

	// Traversal attempt must be ignored safely.
	t.Setenv("COSMOS_TENANT_USER_ID", "../alice")
	if got := p.resolveStateDir(); got != wantLegacy {
		t.Fatalf("expected traversal rejected (fallback %q), got %q", wantLegacy, got)
	}
}
