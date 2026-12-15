package server

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Dashboard contract for the expiry rotation toggle.
//
// The setting only works if BOTH sides agree: the backend reads
// subscription_rotation_enabled, and the settings page must render a control for
// it and send it back on save. A rename on either side leaves a toggle that looks
// live but changes nothing, so this test reads the actual Svelte source and pins
// the contract — the same approach the repo uses for other UI/backend pairs.

func settingsPageSource(t *testing.T) string {
	t.Helper()
	// internal/server → repo root → frontend
	path := filepath.Join("..", "..", "frontend", "src", "routes", "dashboard", "settings", "+page.svelte")
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read settings page: %v", err)
	}
	return string(b)
}

// TestSettingsPageExposesSubscriptionRotationToggle proves the control exists and
// is bound to the key the backend reads.
func TestSettingsPageExposesSubscriptionRotationToggle(t *testing.T) {
	src := settingsPageSource(t)

	if !strings.Contains(src, subscriptionRotationSettingKey) {
		t.Fatalf("settings page does not mention %q; the toggle would be invisible to operators", subscriptionRotationSettingKey)
	}
	// The onclick must toggle THIS key, not a copy-pasted neighbour.
	if !strings.Contains(src, "settings."+subscriptionRotationSettingKey+" = !") {
		t.Errorf("no onclick toggles %s; a rendered toggle that does not write the value is worse than none", subscriptionRotationSettingKey)
	}
}

// TestSettingsPageDefaultsRotationOn keeps the UI default aligned with the backend.
// A mismatch shows the operator "off" while the backend rotates.
func TestSettingsPageDefaultsRotationOn(t *testing.T) {
	src := settingsPageSource(t)

	// Both the load fallback and the reset defaults must carry it, otherwise a
	// reset silently disables rotation.
	if n := strings.Count(src, subscriptionRotationSettingKey+": true"); n < 2 {
		t.Errorf("found %d defaults for %s, want at least 2 (load fallback + reset defaults)", n, subscriptionRotationSettingKey)
	}
}

// TestSettingsPageParsesRotationAsBool guards the load path: the API returns
// strings, so without an explicit branch the value arrives as "true"/"false" and
// the toggle's `?? true` fallback renders the wrong state.
func TestSettingsPageParsesRotationAsBool(t *testing.T) {
	src := settingsPageSource(t)

	idx := strings.Index(src, "key === 'oauth_ide_enabled'")
	if idx < 0 {
		t.Skip("boolean-parsing branch not found; page structure changed")
	}
	// Look at the boolean branch line only.
	lineEnd := strings.Index(src[idx:], "\n")
	line := src[idx:]
	if lineEnd >= 0 {
		line = src[idx : idx+lineEnd]
	}
	if !strings.Contains(line, subscriptionRotationSettingKey) {
		t.Errorf("load path does not coerce %s to boolean (line: %s)", subscriptionRotationSettingKey, strings.TrimSpace(line))
	}
}
