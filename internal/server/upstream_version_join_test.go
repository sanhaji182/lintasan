package server

import (
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
)

// TestLegacyPathDoesNotDoubleVersionSegment locks the legacy doUpstream branch.
// With provider_sdk_enabled ON, an OpenAI-compatible connection takes the SDK
// branch, so this test forces the legacy branch via a Format the SDK rejects
// (commandcode is excluded) while still asserting the joined URL. The defect it
// guards: base_url "https://api.x.ai/v1" + chat_path "/v1/chat/completions"
// produced "/v1/v1/chat/completions" → 404 upstream (verified live: the
// corrected URL answers 200 with grok-4.7).
func TestLegacyPathDoesNotDoubleVersionSegment(t *testing.T) {
	var cap capturedReq
	srv := newCapturingUpstream(t, &cap)
	p := buildHandler(t, false) // flag OFF ⇒ always legacy branch

	conn := openAICompatConn(srv.URL+"/v1", "openai") // base already versioned
	conn.ChatPath = "/v1/chat/completions"            // path repeats the version

	inbound := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	resp, err := p.doUpstream(inbound, conn, []byte(`{"model":"grok-4.7"}`))
	if err != nil {
		t.Fatalf("doUpstream: %v", err)
	}
	defer resp.Body.Close()
	_, _ = io.ReadAll(resp.Body)

	if cap.path != "/v1/chat/completions" {
		t.Fatalf("upstream path = %q, want %q (raw %q)", cap.path, "/v1/chat/completions", cap.rawURL)
	}
}

// TestLegacyPathBareHostKeepsVersionSegment is the complement: a bare-host
// base_url must still reach /v1/chat/completions.
func TestLegacyPathBareHostKeepsVersionSegment(t *testing.T) {
	var cap capturedReq
	srv := newCapturingUpstream(t, &cap)
	p := buildHandler(t, false)

	conn := openAICompatConn(srv.URL, "openai") // bare host
	conn.ChatPath = "/v1/chat/completions"

	inbound := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	resp, err := p.doUpstream(inbound, conn, []byte(`{"model":"grok-4.7"}`))
	if err != nil {
		t.Fatalf("doUpstream: %v", err)
	}
	defer resp.Body.Close()
	_, _ = io.ReadAll(resp.Body)

	if cap.path != "/v1/chat/completions" {
		t.Fatalf("upstream path = %q, want %q (raw %q)", cap.path, "/v1/chat/completions", cap.rawURL)
	}
}
