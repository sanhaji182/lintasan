package mcp

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestHandleSSE_AdvertisesMCPEndpointAndExitsCleanlyOnCancel(t *testing.T) {
	s := NewServer("lintasan", "test")
	ctx, cancel := context.WithCancel(context.Background())
	req := httptest.NewRequest(http.MethodGet, "/mcp/sse", nil).WithContext(ctx)
	rec := httptest.NewRecorder()

	done := make(chan struct{})
	go func() {
		defer close(done)
		s.HandleSSE(rec, req)
	}()

	time.Sleep(25 * time.Millisecond)
	cancel()

	select {
	case <-done:
	case <-time.After(1 * time.Second):
		t.Fatal("HandleSSE did not exit cleanly after context cancellation")
	}

	body := rec.Body.String()
	if !strings.Contains(body, "event: endpoint\ndata: /mcp\n\n") {
		t.Fatalf("expected SSE endpoint event for /mcp, got: %q", body)
	}
}
