package otel

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"
)

func TestExporter_ExportsGenAISpanWithTraceparent(t *testing.T) {
	var mu sync.Mutex
	var received []map[string]any
	var gotAuth string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		gotAuth = r.Header.Get("Authorization")
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err == nil {
			received = append(received, body)
		}
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	exp := NewExporter(Config{
		Endpoint:      srv.URL,
		ServiceName:   "lintasan-test",
		ServiceVer:    "0.30.0",
		Headers:       map[string]string{"Authorization": "Bearer otlp-secret"},
		BatchSize:     1,
		FlushInterval: 50 * time.Millisecond,
		HTTPClient:    srv.Client(),
	})

	now := time.Now()
	exp.Record(GenAISpan{
		Name:          "gen_ai.chat",
		Traceparent:   "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01",
		StartTime:     now.Add(-250 * time.Millisecond),
		EndTime:       now,
		Provider:      "openai",
		RequestModel:  "gpt-4.1",
		ResponseModel: "gpt-4.1",
		StatusCode:    200,
		InputTokens:   500,
		OutputTokens:  120,
		CachedTokens:  200,
		TTFTMs:        85,
		Stream:        true,
		RequestID:     "req_abc123",
	})

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	exp.Shutdown(ctx)

	exported, dropped, errs := exp.Stats()
	if exported != 1 || dropped != 0 || errs != 0 {
		t.Fatalf("stats: exported=%d dropped=%d errs=%d", exported, dropped, errs)
	}

	mu.Lock()
	defer mu.Unlock()
	if gotAuth != "Bearer otlp-secret" {
		t.Fatalf("expected Authorization header, got %q", gotAuth)
	}
	if len(received) != 1 {
		t.Fatalf("expected 1 OTLP batch, got %d", len(received))
	}
	rs := received[0]["resourceSpans"].([]any)[0].(map[string]any)
	ss := rs["scopeSpans"].([]any)[0].(map[string]any)
	sp := ss["spans"].([]any)[0].(map[string]any)
	if sp["traceId"] != "4bf92f3577b34da6a3ce929d0e0e4736" {
		t.Fatalf("traceId mismatch: %v", sp["traceId"])
	}
	if sp["parentSpanId"] != "00f067aa0ba902b7" {
		t.Fatalf("parentSpanId mismatch: %v", sp["parentSpanId"])
	}
}

func TestNewExporter_DisabledWhenEndpointEmpty(t *testing.T) {
	if exp := NewExporter(Config{}); exp != nil {
		t.Fatal("expected nil exporter when endpoint is empty")
	}
	// Calling methods on nil exporter must be safe no-ops.
	var nilExp *Exporter
	nilExp.Record(GenAISpan{RequestModel: "gpt-4o"})
	nilExp.Shutdown(context.Background())
}
