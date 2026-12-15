package server

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// timeZero is far enough back that the version cache is always considered stale.
func timeZero() time.Time { return time.Time{} }

// The CommandCode $1 Go plan enforces two gates that fail with different 403
// bodies. Both were being tripped in production on 2026-12-15: a frozen
// x-command-code-version of 0.26.25 (floor had moved to 1.96.0) and a
// `command-code/<ver> linux-x64` User-Agent the plan refuses outright. These
// tests pin the wire contract so a future refactor cannot quietly reintroduce
// either half.

func TestApplyCommandCodeWireHeaders_SendsHarnessIdentity(t *testing.T) {
	h := http.Header{}
	applyCommandCodeWireHeaders(h, "1.96.2")

	if got := h.Get("x-command-code-version"); got != "1.96.2" {
		t.Errorf("x-command-code-version = %q, want 1.96.2", got)
	}
	// The $1 Go plan accepts exactly this UA. A version-suffixed or browser UA
	// returns 403 "can only be used in the Command Code harness".
	if got := h.Get("User-Agent"); got != "cli" {
		t.Errorf("User-Agent = %q, want %q (anything else is refused upstream)", got, "cli")
	}
	if got := h.Get("x-cli-environment"); got == "" {
		t.Error("x-cli-environment must be set")
	}
	if got := h.Get("x-cli-surface"); got == "" {
		t.Error("x-cli-surface must be set")
	}
	// No real Command Code client emits x-cli-version; it was an invention.
	if got := h.Get("x-cli-version"); got != "" {
		t.Errorf("x-cli-version must not be sent (got %q)", got)
	}
}

// TestApplyCommandCodeWireHeaders_OverridesInheritedValues is the regression
// test for the actual production failure: a stale value already present on the
// header (copied from extra_headers, a preset, or the downstream client) must be
// replaced, not preserved.
func TestApplyCommandCodeWireHeaders_OverridesInheritedValues(t *testing.T) {
	h := http.Header{}
	h.Set("x-command-code-version", "0.26.25") // the retired literal
	h.Set("User-Agent", "command-code/0.26.25 linux-x64")
	h.Set("x-cli-version", "0.26.25")
	h.Set("x-cli-environment", "cli")

	applyCommandCodeWireHeaders(h, "1.96.2")

	if got := h.Get("x-command-code-version"); got != "1.96.2" {
		t.Errorf("stale version not overridden: %q", got)
	}
	if got := h.Get("User-Agent"); got != "cli" {
		t.Errorf("stale UA not overridden: %q", got)
	}
	if got := h.Get("x-cli-version"); got != "" {
		t.Errorf("x-cli-version should have been deleted, got %q", got)
	}
}

func TestApplyCommandCodeWireHeaders_EmptyVersionFallsBackToDefault(t *testing.T) {
	h := http.Header{}
	applyCommandCodeWireHeaders(h, "")
	if got := h.Get("x-command-code-version"); got != commandCodeDefaultCLIVersion {
		t.Errorf("empty version should fall back to %q, got %q", commandCodeDefaultCLIVersion, got)
	}
}

// TestCommandCodeDefaultVersionMeetsKnownFloor pins the compiled-in default at
// or above the floor measured on 2026-12-15 (1.96.0). If upstream raises it
// again, the default must be bumped here — that is the point of the assertion.
func TestCommandCodeDefaultVersionMeetsKnownFloor(t *testing.T) {
	const measuredFloor = "1.96.0"
	if commandCodeDefaultCLIVersion < measuredFloor {
		t.Errorf("default CC version %q is below the measured upstream floor %q; "+
			"every CC request will 403 upgrade_required",
			commandCodeDefaultCLIVersion, measuredFloor)
	}
}

func TestCommandCodeVersionSettingOverridesDefault(t *testing.T) {
	get := func(key string) (string, error) {
		if key == commandCodeVersionSettingKey {
			return "9.9.9", nil
		}
		return "", nil
	}
	// Reset the cache so the setting is actually consulted.
	setCommandCodeCLIVersion("")
	commandCodeVersionMu.Lock()
	commandCodeVersionCached, commandCodeVersionFetched = "", timeZero()
	commandCodeVersionMu.Unlock()

	if got := commandCodeCLIVersion(get); got != "9.9.9" {
		t.Errorf("setting should win over default, got %q", got)
	}
	// And an env var wins over the setting (incident-response escape hatch).
	t.Setenv("LINTASAN_COMMANDCODE_CLI_VERSION", "8.8.8")
	if got := commandCodeCLIVersion(get); got != "8.8.8" {
		t.Errorf("env should win over setting, got %q", got)
	}
}

func TestCommandCodeVersionMissingSettingUsesDefault(t *testing.T) {
	get := func(key string) (string, error) { return "", nil }
	setCommandCodeCLIVersion("")
	commandCodeVersionMu.Lock()
	commandCodeVersionCached, commandCodeVersionFetched = "", timeZero()
	commandCodeVersionMu.Unlock()

	if got := commandCodeCLIVersion(get); got != commandCodeDefaultCLIVersion {
		t.Errorf("missing setting should use default %q, got %q", commandCodeDefaultCLIVersion, got)
	}
}

// The two refusal bodies are byte-accurate captures from upstream on
// 2026-12-15, so the classifier is tested against the real shapes.
const (
	realUpgradeRequiredBody = `{"success":false,"error":{"code":"upgrade_required","status":403,"message":"This version of Command Code is no longer supported. Upgrade to the latest version (1.96.0 or later) to keep using the $1 Go plan: run ` + "`cmd update`" + ` or ` + "`npm i -g command-code@latest`" + `.","docs":"https://commandcode.ai/docs/plans/go#command-code-only","minVersion":"1.96.0"}}`

	realHarnessRefusedBody = `{"success":false,"error":{"code":"FORBIDDEN","status":403,"message":"This method is not allowed. The $1 Go plan can only be used in the Command Code harness: the Command Code CLI, the desktop app and the VS Code extension. Use your subscription in Command Code, upgrade to GOAT or above for API access from other harnesses, or use MOAT to use the API without usage limits, anywhere. See https://commandcode.ai/pricing","docs":"https://commandcode.ai/docs/plans/go#command-code-only"}}`

	elderUpgradeBody = `{"error":{"code":"upgrade_required","message":"Your Command Code CLI is out of date. Run ` + "`cmd update`" + ` or ` + "`npm i -g command-code`" + ` to upgrade.","minVersion":"0.18.10"}}`
)

func TestCommandCodeUpgradeRequired(t *testing.T) {
	min, ok := commandCodeUpgradeRequired([]byte(realUpgradeRequiredBody))
	if !ok {
		t.Fatal("new upgrade_required shape not detected")
	}
	if min != "1.96.0" {
		t.Errorf("minVersion = %q, want 1.96.0", min)
	}

	min, ok = commandCodeUpgradeRequired([]byte(elderUpgradeBody))
	if !ok {
		t.Fatal("elder upgrade_required shape not detected")
	}
	if min != "0.18.10" {
		t.Errorf("minVersion = %q, want 0.18.10", min)
	}

	if _, ok := commandCodeUpgradeRequired([]byte(realHarnessRefusedBody)); ok {
		t.Error("harness refusal must not be classified as a version problem")
	}
}

func TestCommandCodeHarnessRefused(t *testing.T) {
	if !commandCodeHarnessRefused([]byte(realHarnessRefusedBody)) {
		t.Error("harness refusal not detected")
	}
	if commandCodeHarnessRefused([]byte(realUpgradeRequiredBody)) {
		t.Error("version refusal must not be classified as a harness problem")
	}
}

// TestCommandCodeFailureHint_DistinguishesGates is the operator-facing payoff:
// the two 403s must produce different advice, because "rotate the key" is only
// correct for one of them (and for neither of these two).
func TestCommandCodeFailureHint_DistinguishesGates(t *testing.T) {
	vHint := commandCodeFailureHint([]byte(realUpgradeRequiredBody))
	if vHint == "" {
		t.Fatal("no hint for version refusal")
	}
	if !strings.Contains(vHint, "1.96.0") {
		t.Errorf("version hint should name the upstream floor, got %q", vHint)
	}
	if !strings.Contains(vHint, commandCodeVersionSettingKey) {
		t.Errorf("version hint should name the setting to change, got %q", vHint)
	}

	hHint := commandCodeFailureHint([]byte(realHarnessRefusedBody))
	if hHint == "" {
		t.Fatal("no hint for harness refusal")
	}
	if strings.Contains(hHint, commandCodeVersionSettingKey) {
		t.Errorf("harness hint must not point at the version setting, got %q", hHint)
	}
	if !strings.Contains(strings.ToLower(hHint), "key") {
		t.Errorf("harness hint should warn that rotating the key will not help, got %q", hHint)
	}

	if got := commandCodeFailureHint([]byte(`{"error":{"message":"upstream is on fire"}}`)); got != "" {
		t.Errorf("unrelated body should yield no hint, got %q", got)
	}
}

// TestCommandCodeAlphaPresetCarriesNoVersion pins the preset fix: a connection
// created from the preset must not persist a version, because that value
// outlives the release it was written for and silently kills the connection.
func TestCommandCodeAlphaPresetCarriesNoVersion(t *testing.T) {
	blob := commandCodeAlphaPresetExtraHeaders()
	if strings.Contains(blob, "version") {
		t.Errorf("preset extra_headers must not pin a version (got %s); "+
			"the live setting is the only authority", blob)
	}
	if !strings.Contains(blob, "cli-environment") {
		t.Errorf("preset should still carry the stable environment header, got %s", blob)
	}

	var found bool
	for _, p := range providerPresets() {
		if p["id"] != "commandcode-alpha" {
			continue
		}
		found = true
		eh, _ := p["extraHeaders"].(string)
		if strings.Contains(eh, "version") || strings.Contains(eh, "0.26.25") {
			t.Errorf("commandcode-alpha preset extraHeaders still pins a version: %s", eh)
		}
	}
	if !found {
		t.Fatal("commandcode-alpha preset missing")
	}
}

// TestDoUpstream_CommandCodeSendsHarnessWire is the end-to-end check through the
// real proxy request builder: what actually leaves the process for a
// commandcode connection must carry the accepted version and UA.
func TestDoUpstream_CommandCodeSendsHarnessWire(t *testing.T) {
	var cap capturedReq
	srv := newCapturingUpstream(t, &cap)
	p := buildHandler(t, false)
	conn := openAICompatConn(srv.URL, "commandcode")

	body := []byte(`{"model":"deepseek-v4-pro","messages":[{"role":"user","content":"hi"}],"max_tokens":16}`)
	runDoUpstream(t, p, conn, body, nil, &cap)

	if got := cap.header.Get("x-command-code-version"); got != commandCodeDefaultCLIVersion {
		t.Errorf("dispatch advertised version %q, want %q", got, commandCodeDefaultCLIVersion)
	}
	if got := cap.header.Get("User-Agent"); got != "cli" {
		t.Errorf("dispatch UA = %q, want cli", got)
	}
	if got := cap.header.Get("x-cli-version"); got != "" {
		t.Errorf("dispatch must not send x-cli-version, got %q", got)
	}
}

// TestDoUpstream_CommandCodeHonoursSettingVersion proves the dashboard setting
// reaches the wire through the real doUpstream path — the whole point of making
// the version configurable rather than a constant.
func TestDoUpstream_CommandCodeHonoursSettingVersion(t *testing.T) {
	var cap capturedReq
	srv := newCapturingUpstream(t, &cap)
	p := buildHandler(t, false)
	if err := p.db.SetSetting(commandCodeVersionSettingKey, "2.5.0"); err != nil {
		t.Fatalf("set version: %v", err)
	}
	setCommandCodeCLIVersion("2.5.0")

	conn := openAICompatConn(srv.URL, "commandcode")
	body := []byte(`{"model":"deepseek-v4-pro","messages":[{"role":"user","content":"hi"}],"max_tokens":16}`)
	runDoUpstream(t, p, conn, body, nil, &cap)

	if got := cap.header.Get("x-command-code-version"); got != "2.5.0" {
		t.Errorf("dispatch advertised version %q, want the configured 2.5.0", got)
	}
}

// TestPingChatAlphaUsesHarnessWire guards the probe path. It previously sent a
// browser UA and the retired version, so the dashboard Test button reported
// success against a door that real traffic could not use.
func TestPingChatAlphaUsesHarnessWire(t *testing.T) {
	var cap capturedReq
	srv := newCapturingUpstream(t, &cap)

	if _, _, err := pingChatAlpha(srv.URL, "key", "1.96.2"); err != nil {
		t.Fatalf("pingChatAlpha: %v", err)
	}
	if got := cap.header.Get("x-command-code-version"); got != "1.96.2" {
		t.Errorf("probe version = %q, want 1.96.2", got)
	}
	if got := cap.header.Get("User-Agent"); got != "cli" {
		t.Errorf("probe UA = %q, want cli (a browser UA is refused by the Go plan)", got)
	}
	if got := cap.header.Get("x-cli-version"); got != "" {
		t.Errorf("probe must not send x-cli-version, got %q", got)
	}
	if got := cap.header.Get("Accept"); got != "text/event-stream" {
		t.Errorf("probe Accept = %q, want text/event-stream", got)
	}
	if got := cap.header.Get("Authorization"); got != "Bearer key" {
		t.Errorf("probe Authorization = %q", got)
	}
	if cap.path != "/alpha/generate" {
		t.Errorf("probe path = %q, want /alpha/generate", cap.path)
	}
}

// TestUpdateSettingsPrimesCommandCodeVersionCache covers the write-through: a
// saved version must apply immediately, not after the cache TTL.
func TestUpdateSettingsPrimesCommandCodeVersionCache(t *testing.T) {
	p := buildHandler(t, false)
	s := &Server{db: p.db}

	// Poison the cache with a stale value first.
	setCommandCodeCLIVersion("0.26.25")
	if got := commandCodeCLIVersion(p.db.GetSetting); got != "0.26.25" {
		t.Fatalf("cache not poisoned: %q", got)
	}

	req := httptest.NewRequest(http.MethodPut, "/api/settings",
		strings.NewReader(`{"commandcode_cli_version":"1.96.2"}`))
	rr := httptest.NewRecorder()
	s.handleUpdateSettings(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("handleUpdateSettings status = %d body=%s", rr.Code, rr.Body.String())
	}

	if got := commandCodeCLIVersion(p.db.GetSetting); got != "1.96.2" {
		t.Errorf("cache not primed on write: got %q, want 1.96.2", got)
	}
}
