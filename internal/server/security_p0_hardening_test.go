package server

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestRBACHelpers_AdminOnlyRoutes(t *testing.T) {
	adminCases := []struct {
		method string
		path   string
	}{
		{"GET", "/api/backup"},
		{"POST", "/api/backup/export"},
		{"GET", "/api/backup/lintasan.db/download"},
		{"POST", "/api/backup/import"},
		{"GET", "/api/settings"},
		{"PUT", "/api/settings"},
		{"PUT", "/api/dashboard/settings"},
		{"POST", "/api/connections"},
		{"PATCH", "/api/connections"},
		{"DELETE", "/api/connections/123"},
		{"GET", "/api/keys"},
		{"POST", "/api/keys"},
		{"GET", "/api/webhooks"},
		{"POST", "/api/webhooks"},
		{"GET", "/api/experimental/credentials"},
		{"PUT", "/api/experimental/credentials/codex"},
		{"POST", "/api/system/reset"},
		{"POST", "/api/auth/users"},
		{"POST", "/api/combos"},
	}
	for _, tc := range adminCases {
		if !isAdminOnlyRoute(tc.method, tc.path) {
			t.Errorf("expected %s %s to be admin-only", tc.method, tc.path)
		}
	}

	nonAdminAllowed := []struct {
		method string
		path   string
	}{
		{"GET", "/api/stats"},
		{"GET", "/api/analytics"},
		{"GET", "/api/logs"},
		{"GET", "/api/connections"},
		{"GET", "/api/combos"},
		{"GET", "/api/models/catalog"},
		{"GET", "/api/auth/me"},
		{"POST", "/api/auth/logout"},
		{"POST", "/api/auth/change-password"},
		{"POST", "/v1/chat/completions"},
	}
	for _, tc := range nonAdminAllowed {
		if isAdminOnlyRoute(tc.method, tc.path) {
			t.Errorf("expected %s %s to be allowed for non-admin users", tc.method, tc.path)
		}
	}
}

func TestProxyDataPlanePath(t *testing.T) {
	allowed := []string{
		"/v1/chat/completions",
		"/v1/models",
		"/v1/messages",
		"/v1/responses",
		"/v1/embeddings",
		"/v1beta/models/gemini-2.5-flash:generateContent",
		"/mcp",
		"/mcp/sse",
	}
	for _, p := range allowed {
		if !isProxyDataPlanePath(p) {
			t.Errorf("expected %q to be in proxy data plane", p)
		}
	}

	blocked := []string{
		"/api/backup",
		"/api/backup/export",
		"/api/settings",
		"/api/connections",
		"/api/keys",
		"/api/experimental/credentials",
		"/api/users",
		"/metrics",
	}
	for _, p := range blocked {
		if isProxyDataPlanePath(p) {
			t.Errorf("expected %q NOT to be in proxy data plane", p)
		}
	}
}

func TestIsMaskedSecretValue(t *testing.T) {
	masked := []string{"***", "abcd...wxyz", "sk-o...KVQQ", "•••• stored", "••••"}
	for _, v := range masked {
		if !isMaskedSecretValue(v) {
			t.Errorf("expected %q to be detected as masked secret", v)
		}
	}
	real := []string{"", "sk-live-abcdefghijklmnopqrstuvwxyz0123456789abcdef", "my-real-secret-value-without-ellipsis"}
	for _, v := range real {
		if isMaskedSecretValue(v) {
			t.Errorf("expected %q NOT to be flagged as masked", v)
		}
	}
}

func TestReflectLoop_RejectsPytestRCE(t *testing.T) {
	p := &ProxyHandler{}
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	req.Header.Set("X-Lintasan-Reflect", "1")
	req.Header.Set("X-Lintasan-Reflect-Verify", "pytest:/etc/passwd:/tmp/pwn.py")
	rec := httptest.NewRecorder()

	p.handleReflectLoop(req, "gpt-4o", []any{map[string]any{"role": "user", "content": "hi"}}, 256, rec)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 Forbidden for pytest verify mode, got %d body=%s", rec.Code, rec.Body.String())
	}
}

func TestOAuthLoopbackHTML_EscapesXSS(t *testing.T) {
	payload := `<script>alert("xss")</script>`

	rec1 := httptest.NewRecorder()
	writeXaiCallbackHTML(rec1, false, payload)
	if strings.Contains(rec1.Body.String(), "<script>") {
		t.Fatalf("xAI callback HTML did not escape script tag: %s", rec1.Body.String())
	}

	rec2 := httptest.NewRecorder()
	writeAntigravityCallbackHTML(rec2, false, payload)
	if strings.Contains(rec2.Body.String(), "<script>") {
		t.Fatalf("Antigravity callback HTML did not escape script tag: %s", rec2.Body.String())
	}
}
