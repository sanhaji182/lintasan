package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestHandleConnectionUsageNotFound(t *testing.T) {
	srv, ts := newTestServer(t, nil)
	defer ts.Close()
	req := httptest.NewRequest("GET", "/api/usage/non-existent-id", nil)
	rec := httptest.NewRecorder()
	srv.mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("expected status 404, got %d", rec.Code)
	}
}

func TestHandleQuotaProviders(t *testing.T) {
	srv, ts := newTestServer(t, nil)
	defer ts.Close()
	req := httptest.NewRequest("GET", "/api/quota/providers", nil)
	rec := httptest.NewRecorder()
	srv.mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected status 200, got %d", rec.Code)
	}
	var res map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &res); err != nil {
		t.Fatalf("decode json: %v", err)
	}
	if res["success"] != true {
		t.Fatalf("expected success: true, got %v", res["success"])
	}
}

func TestHandleQuotaProvidersIncludesXAI(t *testing.T) {
	srv, ts := newTestServer(t, nil)
	defer ts.Close()
	_, err := srv.db.Conn().Exec(`INSERT INTO connections (id,name,base_url,api_key,format,oauth_provider,is_active) VALUES ('xai-quota-test','xai-test','https://api.x.ai/v1','','openai','xai',1)`)
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest("GET", "/api/quota/providers", nil)
	rec := httptest.NewRecorder()
	srv.mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	var result struct {
		Providers []map[string]any `json:"providers"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &result); err != nil {
		t.Fatal(err)
	}
	for _, provider := range result.Providers {
		if provider["connection_id"] == "xai-quota-test" {
			return
		}
	}
	t.Fatalf("x.ai connection missing from quota providers: %s", rec.Body.String())
}

func TestParseXAIWeeklyBilling(t *testing.T) {
	payload := []byte(`{"config":{"currentPeriod":{"type":"USAGE_PERIOD_TYPE_WEEKLY","start":"2026-12-25T20:08:34Z","end":"2027-01-01T20:08:34Z"},"creditUsagePercent":46,"productUsage":[{"product":"Api","usagePercent":46}]}}`)
	got, err := parseXAIWeeklyBilling(payload)
	if err != nil {
		t.Fatal(err)
	}
	if got["provider"] != "xai" {
		t.Fatalf("provider=%v", got["provider"])
	}
	quotas := got["quotas"].(map[string]any)
	weekly := quotas["weekly"].(map[string]any)
	if weekly["remainingPercentage"] != 54.0 {
		t.Fatalf("remaining=%v", weekly["remainingPercentage"])
	}
	if weekly["resetAt"] != "2027-01-01T20:08:34Z" {
		t.Fatalf("resetAt=%v", weekly["resetAt"])
	}
	product := quotas["product_api"].(map[string]any)
	if product["remainingPercentage"] != 54.0 {
		t.Fatalf("product remaining=%v", product["remainingPercentage"])
	}
}

func TestParseXAIWeeklyBillingClampsAndRequiresUsage(t *testing.T) {
	for _, tc := range []struct {
		name, payload string
		want          float64
		wantErr       bool
	}{
		{"clamp", `{"config":{"credit_usage_percent":130}}`, 0, false},
		{"missing", `{"config":{"billingPeriodEnd":"2027-01-01"}}`, 0, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := parseXAIWeeklyBilling([]byte(tc.payload))
			if (err != nil) != tc.wantErr {
				t.Fatalf("err=%v wantErr=%v", err, tc.wantErr)
			}
			if err == nil {
				weekly := got["quotas"].(map[string]any)["weekly"].(map[string]any)
				if weekly["remainingPercentage"] != tc.want {
					t.Fatalf("remaining=%v want=%v", weekly["remainingPercentage"], tc.want)
				}
			}
		})
	}
}

func TestFetchXAIQuotaFromURL(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/billing" || r.URL.Query().Get("format") != "credits" {
			t.Errorf("unexpected URL: %s", r.URL.String())
		}
		if got := r.Header.Get("Authorization"); got != "Bearer test-token" {
			t.Errorf("Authorization=%q", got)
		}
		_, _ = w.Write([]byte(`{"config":{"creditUsagePercent":25,"billingPeriodEnd":"2027-01-01T00:00:00Z"}}`))
	}))
	defer ts.Close()
	got := fetchXAIQuotaFromURL(httptest.NewRequest("GET", "/", nil).Context(), "conn", "xai-test", "test-token", ts.URL+"/billing?format=credits")
	if got["error"] != nil {
		t.Fatalf("unexpected error: %v", got["error"])
	}
	if got["connection_id"] != "conn" || got["name"] != "xai-test" {
		t.Fatalf("identity fields: %#v", got)
	}
}
