package provider

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// TestDefaultProviderPrepareDoesNotDoubleVersionSegment locks the chat path
// against the same defect discover had: catalogue presets store base_url with
// the version segment ("https://api.x.ai/v1") while ChatPath repeats it
// ("/v1/chat/completions"). Naive concatenation produced
// "https://api.x.ai/v1/v1/chat/completions", which upstream answers 404 while
// the corrected URL answers 200 (both verified live against api.x.ai).
func TestDefaultProviderPrepareDoesNotDoubleVersionSegment(t *testing.T) {
	d := NewDefaultProvider("openai")

	tests := []struct {
		name     string
		baseURL  string
		chatPath string
		want     string
	}{
		{
			name:     "versioned base with versioned path",
			baseURL:  "https://api.x.ai/v1",
			chatPath: "/v1/chat/completions",
			want:     "https://api.x.ai/v1/chat/completions",
		},
		{
			name:     "bare host keeps the version segment",
			baseURL:  "https://api.x.ai",
			chatPath: "/v1/chat/completions",
			want:     "https://api.x.ai/v1/chat/completions",
		},
		{
			name:     "trailing slash on base is tolerated",
			baseURL:  "https://api.x.ai/v1/",
			chatPath: "/v1/chat/completions",
			want:     "https://api.x.ai/v1/chat/completions",
		},
		{
			name:     "empty chat_path falls back to the canonical path",
			baseURL:  "https://api.x.ai/v1",
			chatPath: "",
			want:     "https://api.x.ai/v1/chat/completions",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			req := &Request{Model: "grok-4.7", Body: []byte(`{"model":"grok-4.7"}`)}
			conn := &ConnConfig{ID: "c1", BaseURL: tc.baseURL, ChatPath: tc.chatPath, APIKey: "k"}
			up, err := d.Prepare(context.Background(), req, conn)
			if err != nil {
				t.Fatalf("Prepare: %v", err)
			}
			if up.URL != tc.want {
				t.Fatalf("URL = %q, want %q", up.URL, tc.want)
			}
		})
	}
}

// TestDefaultProviderPrepareReachesOnlyCorrectPath is the proof that the
// doubled segment is really what breaks the provider: an httptest upstream that
// serves ONLY the correct path must be reachable through Prepare's URL.
func TestDefaultProviderPrepareReachesOnlyCorrectPath(t *testing.T) {
	var gotPath string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		if r.URL.Path != "/v1/chat/completions" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"x","choices":[{"message":{"role":"assistant","content":"ok"}}]}`))
	}))
	defer server.Close()

	d := NewDefaultProvider("openai")
	req := &Request{Model: "grok-4.7", Body: []byte(`{"model":"grok-4.7"}`)}
	conn := &ConnConfig{ID: "c1", BaseURL: server.URL + "/v1", ChatPath: "/v1/chat/completions", APIKey: "k"}
	up, err := d.Prepare(context.Background(), req, conn)
	if err != nil {
		t.Fatalf("Prepare: %v", err)
	}

	resp, err := http.Post(up.URL, "application/json", strings.NewReader(string(req.Body)))
	if err != nil {
		t.Fatalf("post: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, _ := io.ReadAll(resp.Body)
	if gotPath != "/v1/chat/completions" {
		t.Fatalf("upstream path = %q, want %q", gotPath, "/v1/chat/completions")
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body %s)", resp.StatusCode, body)
	}
}
