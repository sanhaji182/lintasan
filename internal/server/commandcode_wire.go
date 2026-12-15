package server

import (
	"net/http"
	"os"
	"strings"
	"sync"
	"time"
)

// ---------------------------------------------------------------------------
// CommandCode wire identity
// ---------------------------------------------------------------------------
//
// CommandCode Alpha ($1 Go plan) enforces TWO independent gates on
// /alpha/generate, and they fail with different bodies:
//
//  1. CLI version floor. A request whose `x-command-code-version` is below the
//     plan's current floor is refused with HTTP 403:
//         {"success":false,"error":{"code":"upgrade_required","status":403,
//          "message":"This version of Command Code is no longer supported.
//           Upgrade to the latest version (1.96.0 or later) ...",
//          "minVersion":"1.96.0"}}
//     Measured on 2026-12-15: 1.95.0 → refused, 1.96.0 → accepted. The floor
//     moves over time, which is why the value here is a default that can be
//     overridden (see commandCodeCLIVersion) instead of a frozen literal.
//
//  2. Harness identity. Even at an accepted version, a request must look like
//     it comes from a first-party Command Code client. The discriminator is the
//     User-Agent: `cli` is accepted; `command-code/<ver> linux-x64`, a browser
//     UA, and `cli/<ver>` are all refused with HTTP 403:
//         {"success":false,"error":{"code":"FORBIDDEN","status":403,
//          "message":"This method is not allowed. The $1 Go plan can only be
//           used in the Command Code harness: the Command Code CLI, the
//           desktop app and the VS Code extension. ..."}}
//     Verified by bisection: version + environment + `User-Agent: cli` → 200;
//     the same request with any other UA → 403. The real CLI (command-code
//     1.96.2) sends exactly `User-Agent: cli`, plus x-cli-environment and
//     x-cli-surface, and does NOT send x-cli-version at all. Lintasan used to
//     send `x-cli-version`, which no real client emits.
//
// Both gates are wire contracts, not tunables: a wrong value is a 403 for every
// request on every CC connection. They live here so the proxy path, the
// dashboard model-test path, and the bulk-test path share one definition —
// they previously drifted apart as three separate hardcoded literals.

const (
	// commandCodeDefaultCLIVersion is the version Lintasan advertises when no
	// override is configured. It must stay at or above the upstream floor
	// (1.96.0 as of 2026-12-15).
	commandCodeDefaultCLIVersion = "1.96.2"

	// commandCodeHarnessUserAgent is the only UA value the $1 Go plan accepts.
	// This is not cosmetic: any other value returns the "not allowed" 403.
	commandCodeHarnessUserAgent = "cli"

	// commandCodeCLIEnvironment is what a real CLI sends. The CLI normalizes
	// "prod" to "production"; both are accepted upstream, "production" is what
	// an installed CLI actually transmits.
	commandCodeCLIEnvironment = "production"

	// commandCodeCLISurface identifies the client surface. "cli" for the
	// terminal harness, "vscode" for the extension.
	commandCodeCLISurface = "cli"
)

// commandCodeVersionSettingKey is the dashboard-overridable CLI version. The
// upstream floor moves (it went from 0.18.x to 1.96.0 over the life of this
// integration), so a rebuild should not be required to follow it.
const commandCodeVersionSettingKey = "commandcode_cli_version"

var (
	commandCodeVersionMu sync.RWMutex
	// commandCodeVersionCached mirrors the setting so the hot proxy path does
	// not hit SQLite for every request. Refreshed by the dashboard whenever the
	// setting is written, and by the TTL below as a safety net for direct DB
	// edits.
	commandCodeVersionCached  string
	commandCodeVersionFetched time.Time
)

// commandCodeVersionCacheTTL bounds staleness for out-of-band setting edits.
// The dashboard writes through setCommandCodeCLIVersion, so this only covers a
// raw SQL update. A minute of staleness is acceptable for a value that upstream
// changes on the order of releases, not seconds.
const commandCodeVersionCacheTTL = 60 * time.Second

// commandCodeCLIVersion returns the version to advertise upstream, in priority
// order: LINTASAN_COMMANDCODE_CLI_VERSION env (per-process escape hatch for
// incident response), the commandcode_cli_version setting (dashboard), then the
// compiled-in default.
func commandCodeCLIVersion(get func(string) (string, error)) string {
	if v := strings.TrimSpace(os.Getenv("LINTASAN_COMMANDCODE_CLI_VERSION")); v != "" {
		return v
	}
	if get == nil {
		return commandCodeDefaultCLIVersion
	}

	commandCodeVersionMu.RLock()
	cached, fetched := commandCodeVersionCached, commandCodeVersionFetched
	commandCodeVersionMu.RUnlock()
	if cached != "" && time.Since(fetched) < commandCodeVersionCacheTTL {
		return cached
	}

	v, err := get(commandCodeVersionSettingKey)
	if err != nil || strings.TrimSpace(v) == "" {
		v = commandCodeDefaultCLIVersion
	}
	v = strings.TrimSpace(v)
	commandCodeVersionMu.Lock()
	commandCodeVersionCached = v
	commandCodeVersionFetched = time.Now()
	commandCodeVersionMu.Unlock()
	return v
}

// setCommandCodeCLIVersion primes the cache after a settings write so the very
// next upstream request uses the new value instead of waiting out the TTL.
func setCommandCodeCLIVersion(v string) {
	v = strings.TrimSpace(v)
	if v == "" {
		v = commandCodeDefaultCLIVersion
	}
	commandCodeVersionMu.Lock()
	commandCodeVersionCached = v
	commandCodeVersionFetched = time.Now()
	commandCodeVersionMu.Unlock()
}

// applyCommandCodeWireHeaders makes an outbound request look like a first-party
// Command Code CLI request. This is the single place the CC wire identity is
// assembled; every CC call site must go through it, because a missing or wrong
// value here is an immediate 403 that looks like an auth/plan failure.
//
// It deliberately sets User-Agent unconditionally: inheriting a downstream UA
// (or a stale "command-code/0.26.25" one) is precisely the 403 this fixes.
func applyCommandCodeWireHeaders(h http.Header, version string) {
	if h == nil {
		return
	}
	if strings.TrimSpace(version) == "" {
		version = commandCodeDefaultCLIVersion
	}
	h.Set("x-command-code-version", version)
	h.Set("x-cli-environment", commandCodeCLIEnvironment)
	h.Set("x-cli-surface", commandCodeCLISurface)
	// The real CLI sends exactly "cli". Anything version-suffixed is refused.
	h.Set("User-Agent", commandCodeHarnessUserAgent)
	// No real client emits this; it is dropped explicitly so a downstream
	// header copied into the request cannot resurrect it.
	h.Del("x-cli-version")
}

// commandCodeUpgradeRequired reports whether an upstream CC error body is the
// version-floor refusal. Used to turn an opaque 403 into an actionable message
// that names the setting to change, instead of leaving the operator to diff
// upstream release notes.
func commandCodeUpgradeRequired(body []byte) (minVersion string, ok bool) {
	s := string(body)
	if !strings.Contains(s, "upgrade_required") &&
		!strings.Contains(s, "no longer supported") {
		return "", false
	}
	// Pull "minVersion":"x.y.z" without pulling in a JSON dependency here; the
	// body may be a mixed envelope and this only needs one field.
	const marker = `"minVersion":"`
	if i := strings.Index(s, marker); i >= 0 {
		rest := s[i+len(marker):]
		if j := strings.IndexByte(rest, '"'); j > 0 {
			minVersion = rest[:j]
		}
	}
	if minVersion == "" {
		// The elder body shape nests it under error.minVersion.
		const alt = `"minVersion": "`
		if i := strings.Index(s, alt); i >= 0 {
			rest := s[i+len(alt):]
			if j := strings.IndexByte(rest, '"'); j > 0 {
				minVersion = rest[:j]
			}
		}
	}
	return minVersion, true
}

// commandCodeHarnessRefused reports whether an upstream CC body is the
// "not allowed ... only used in the Command Code harness" refusal, which means
// the wire identity (UA/headers) was rejected rather than the credential.
func commandCodeHarnessRefused(body []byte) bool {
	s := string(body)
	return strings.Contains(s, "can only be used in the Command Code harness") ||
		strings.Contains(s, "This method is not allowed")
}

// commandCodeFailureHint turns a CC refusal body into an operator-actionable
// sentence. Both 403 shapes are indistinguishable from "the key is bad" in a
// generic error panel, so without this the natural reaction is to rotate a
// perfectly good credential while the real cause is a wire/version mismatch.
// Returns "" when the body is not one of the two known gates.
func commandCodeFailureHint(body []byte) string {
	if min, ok := commandCodeUpgradeRequired(body); ok {
		if min != "" {
			return "upstream raised its CLI version floor to " + min +
				": raise '" + commandCodeVersionSettingKey + "' in Settings → Providers (or LINTASAN_COMMANDCODE_CLI_VERSION)"
		}
		return "upstream rejected the advertised CLI version: raise '" +
			commandCodeVersionSettingKey + "' in Settings → Providers"
	}
	if commandCodeHarnessRefused(body) {
		return "upstream rejected the client identity, not the key: the $1 Go plan only serves the real CLI harness. " +
			"Lintasan must send the harness User-Agent/headers (see commandcode_wire.go); rotating the API key will not help"
	}
	return ""
}

// commandCodeProbeTimeout bounds CC probe requests (dashboard Test button,
// bulk test). Kept short: a probe that hangs is worse than a probe that fails.
const commandCodeProbeTimeout = 30 * time.Second
