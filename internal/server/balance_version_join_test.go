package server

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

// TestFetchGenericRateLimitsDoesNotDoubleVersionSegment guards the balance /
// rate-limit probe. With a versioned base ("https://api.x.ai/v1") the old code
// appended "/v1/models" again, producing "/v1/v1/models" → 404, which surfaced
// as "HTTP 404" in the connection's rate-limit info even though the connection
// itself was healthy.
func TestFetchGenericRateLimitsDoesNotDoubleVersionSegment(t *testing.T) {
	var gotPath string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		if r.URL.Path != "/v1/models" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("x-ratelimit-remaining-requests", "42")
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	info := fetchGenericRateLimits("sk-test", srv.URL+"/v1", "xai")
	if gotPath != "/v1/models" {
		t.Fatalf("probe path = %q, want %q", gotPath, "/v1/models")
	}
	if info.Error != "" {
		t.Fatalf("balance probe reported error: %q", info.Error)
	}
	if info.RateInfo == "" {
		t.Fatal("expected rate info to be populated from upstream headers")
	}
}

// TestFetchGenericRateLimitsBareHostKeepsVersion is the complement.
func TestFetchGenericRateLimitsBareHostKeepsVersion(t *testing.T) {
	var gotPath string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		if r.URL.Path != "/v1/models" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	info := fetchGenericRateLimits("sk-test", srv.URL, "openai")
	if gotPath != "/v1/models" {
		t.Fatalf("probe path = %q, want %q", gotPath, "/v1/models")
	}
	if info.Error != "" {
		t.Fatalf("balance probe reported error: %q", info.Error)
	}
}

// TestFetchGenericRateLimitsCompleteModelsURLUntouched guards against the join
// being applied to a base that already ends in the endpoint.
func TestFetchGenericRateLimitsCompleteModelsURLUntouched(t *testing.T) {
	var gotPath string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	_ = fetchGenericRateLimits("sk-test", srv.URL+"/v1/models", "openai")
	if gotPath != "/v1/models" {
		t.Fatalf("probe path = %q, want %q", gotPath, "/v1/models")
	}
}
