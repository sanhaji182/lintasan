// Package otel provides a lightweight, zero-dependency OpenTelemetry OTLP/HTTP
// JSON span exporter tailored for LLM gateway observability using the
// OpenTelemetry GenAI semantic conventions (gen_ai.*).
//
// Design goals:
//   - Pure Go stdlib only (no heavyweight OTel SDK dependency tree).
//   - Non-blocking on the proxy hot path: spans are queued into a bounded ring
//     channel and flushed in batches asynchronously. If the collector is down or
//     slow, spans are dropped rather than stalling LLM responses.
//   - Compatible with Grafana Tempo, Jaeger, Langfuse, Arize Phoenix, Datadog,
//     and any OTLP/HTTP JSON collector (/v1/traces).
package otel

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// Config controls the OTLP/HTTP exporter.
type Config struct {
	Endpoint      string            // e.g. "http://127.0.0.1:4318/v1/traces" (empty = disabled)
	ServiceName   string            // default "lintasan-gateway"
	ServiceVer    string            // e.g. version.Version
	Headers       map[string]string // optional headers (e.g. Authorization)
	BatchSize     int               // default 32
	FlushInterval time.Duration     // default 5s
	HTTPClient    *http.Client      // optional override (for tests)
}

// ConfigFromEnv builds an OTel Config from standard OTLP env vars:
//   - OTEL_EXPORTER_OTLP_TRACES_ENDPOINT or OTEL_EXPORTER_OTLP_ENDPOINT
//   - OTEL_EXPORTER_OTLP_HEADERS (comma-separated "k=v" pairs)
//   - OTEL_SERVICE_NAME
func ConfigFromEnv(serviceVer string) Config {
	endpoint := strings.TrimSpace(os.Getenv("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT"))
	if endpoint == "" {
		base := strings.TrimSpace(os.Getenv("OTEL_EXPORTER_OTLP_ENDPOINT"))
		if base != "" {
			endpoint = strings.TrimRight(base, "/") + "/v1/traces"
		}
	}
	serviceName := strings.TrimSpace(os.Getenv("OTEL_SERVICE_NAME"))
	if serviceName == "" {
		serviceName = "lintasan-gateway"
	}
	headers := parseHeaderEnv(os.Getenv("OTEL_EXPORTER_OTLP_HEADERS"))
	return Config{
		Endpoint:    endpoint,
		ServiceName: serviceName,
		ServiceVer:  serviceVer,
		Headers:     headers,
	}
}

func parseHeaderEnv(raw string) map[string]string {
	out := map[string]string{}
	for _, part := range strings.Split(raw, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		k, v, ok := strings.Cut(part, "=")
		if !ok {
			continue
		}
		k = strings.TrimSpace(k)
		v = strings.TrimSpace(v)
		if k != "" {
			out[k] = v
		}
	}
	return out
}

// GenAISpan captures one LLM gateway request/completion span following
// OpenTelemetry GenAI semantic conventions.
type GenAISpan struct {
	Name          string
	Traceparent   string // incoming W3C traceparent ("00-<trace>-<parent>-01")
	StartTime     time.Time
	EndTime       time.Time
	Provider      string
	RequestModel  string
	ResponseModel string
	StatusCode    int
	InputTokens   int
	OutputTokens  int
	CachedTokens  int
	TTFTMs        int64
	Stream        bool
	CacheHit      bool
	RequestID     string
	KeyID         string
	ErrorMsg      string
}

// Exporter batches and sends GenAI spans to an OTLP/HTTP JSON endpoint.
type Exporter struct {
	cfg     Config
	client  *http.Client
	ch      chan GenAISpan
	stopCh  chan struct{}
	doneCh  chan struct{}
	closeMu sync.Mutex
	closed  bool

	exported atomic.Uint64
	dropped  atomic.Uint64
	errors   atomic.Uint64
}

// NewExporter creates and starts an Exporter. Returns nil when cfg.Endpoint is empty.
func NewExporter(cfg Config) *Exporter {
	cfg.Endpoint = strings.TrimSpace(cfg.Endpoint)
	if cfg.Endpoint == "" {
		return nil
	}
	if cfg.ServiceName == "" {
		cfg.ServiceName = "lintasan-gateway"
	}
	if cfg.BatchSize <= 0 {
		cfg.BatchSize = 32
	}
	if cfg.FlushInterval <= 0 {
		cfg.FlushInterval = 5 * time.Second
	}
	client := cfg.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: 5 * time.Second}
	}
	e := &Exporter{
		cfg:    cfg,
		client: client,
		ch:     make(chan GenAISpan, 512),
		stopCh: make(chan struct{}),
		doneCh: make(chan struct{}),
	}
	go e.loop()
	return e
}

// Record enqueues a span without blocking. Safe to call on a nil Exporter.
func (e *Exporter) Record(span GenAISpan) {
	if e == nil {
		return
	}
	if span.EndTime.IsZero() {
		span.EndTime = time.Now()
	}
	if span.StartTime.IsZero() {
		span.StartTime = span.EndTime
	}
	e.closeMu.Lock()
	closed := e.closed
	e.closeMu.Unlock()
	if closed {
		return
	}
	select {
	case e.ch <- span:
	default:
		e.dropped.Add(1)
	}
}

// Stats returns cumulative (exported, dropped, errors) counters.
func (e *Exporter) Stats() (exported, dropped, errs uint64) {
	if e == nil {
		return 0, 0, 0
	}
	return e.exported.Load(), e.dropped.Load(), e.errors.Load()
}

// Shutdown flushes queued spans and stops the background worker.
func (e *Exporter) Shutdown(ctx context.Context) {
	if e == nil {
		return
	}
	e.closeMu.Lock()
	if e.closed {
		e.closeMu.Unlock()
		return
	}
	e.closed = true
	close(e.stopCh)
	e.closeMu.Unlock()

	select {
	case <-e.doneCh:
	case <-ctx.Done():
	}
}

func (e *Exporter) loop() {
	defer close(e.doneCh)
	ticker := time.NewTicker(e.cfg.FlushInterval)
	defer ticker.Stop()

	batch := make([]GenAISpan, 0, e.cfg.BatchSize)
	flush := func() {
		if len(batch) == 0 {
			return
		}
		e.sendBatch(batch)
		batch = batch[:0]
	}

	for {
		select {
		case sp := <-e.ch:
			batch = append(batch, sp)
			if len(batch) >= e.cfg.BatchSize {
				flush()
			}
		case <-ticker.C:
			flush()
		case <-e.stopCh:
			for {
				select {
				case sp := <-e.ch:
					batch = append(batch, sp)
					if len(batch) >= e.cfg.BatchSize {
						flush()
					}
				default:
					flush()
					return
				}
			}
		}
	}
}

func (e *Exporter) sendBatch(spans []GenAISpan) {
	payload := e.buildOTLPPayload(spans)
	body, err := json.Marshal(payload)
	if err != nil {
		e.errors.Add(1)
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, e.cfg.Endpoint, bytes.NewReader(body))
	if err != nil {
		e.errors.Add(1)
		return
	}
	req.Header.Set("Content-Type", "application/json")
	for k, v := range e.cfg.Headers {
		req.Header.Set(k, v)
	}
	resp, err := e.client.Do(req)
	if err != nil {
		e.errors.Add(1)
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		e.errors.Add(1)
		return
	}
	e.exported.Add(uint64(len(spans)))
}

// ParseTraceparent extracts (traceID, parentSpanID) from a W3C traceparent header.
func ParseTraceparent(tp string) (traceID, parentSpanID string) {
	parts := strings.Split(strings.TrimSpace(tp), "-")
	if len(parts) == 4 && len(parts[1]) == 32 && len(parts[2]) == 16 {
		return parts[1], parts[2]
	}
	return "", ""
}

func randomHex(nBytes int) string {
	b := make([]byte, nBytes)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func (e *Exporter) buildOTLPPayload(spans []GenAISpan) map[string]any {
	otlpSpans := make([]map[string]any, 0, len(spans))
	for _, s := range spans {
		traceID, parentSpanID := ParseTraceparent(s.Traceparent)
		if traceID == "" {
			traceID = randomHex(16)
		}
		spanID := randomHex(8)
		name := s.Name
		if name == "" {
			name = "gen_ai.chat"
		}

		attrs := []map[string]any{
			strAttr("gen_ai.operation.name", "chat"),
			strAttr("gen_ai.system", s.Provider),
			strAttr("gen_ai.request.model", s.RequestModel),
			strAttr("gen_ai.response.model", s.ResponseModel),
			intAttr("gen_ai.usage.input_tokens", int64(s.InputTokens)),
			intAttr("gen_ai.usage.output_tokens", int64(s.OutputTokens)),
			intAttr("http.response.status_code", int64(s.StatusCode)),
			boolAttr("lintasan.stream", s.Stream),
			boolAttr("lintasan.cache_hit", s.CacheHit),
		}
		if s.CachedTokens > 0 {
			attrs = append(attrs, intAttr("gen_ai.usage.cached_tokens", int64(s.CachedTokens)))
		}
		if s.TTFTMs > 0 {
			attrs = append(attrs, intAttr("lintasan.ttft_ms", s.TTFTMs))
		}
		if s.RequestID != "" {
			attrs = append(attrs, strAttr("lintasan.request_id", s.RequestID))
		}
		if s.KeyID != "" {
			attrs = append(attrs, strAttr("lintasan.key_id", s.KeyID))
		}

		statusCode := 1 // STATUS_CODE_OK
		statusMsg := ""
		if s.StatusCode >= 400 || s.ErrorMsg != "" {
			statusCode = 2 // STATUS_CODE_ERROR
			statusMsg = s.ErrorMsg
		}

		spanObj := map[string]any{
			"traceId":           traceID,
			"spanId":            spanID,
			"name":              name,
			"kind":              2, // SPAN_KIND_SERVER
			"startTimeUnixNano": fmt.Sprintf("%d", s.StartTime.UnixNano()),
			"endTimeUnixNano":   fmt.Sprintf("%d", s.EndTime.UnixNano()),
			"attributes":        attrs,
			"status":            map[string]any{"code": statusCode, "message": statusMsg},
		}
		if parentSpanID != "" {
			spanObj["parentSpanId"] = parentSpanID
		}
		otlpSpans = append(otlpSpans, spanObj)
	}

	return map[string]any{
		"resourceSpans": []map[string]any{
			{
				"resource": map[string]any{
					"attributes": []map[string]any{
						strAttr("service.name", e.cfg.ServiceName),
						strAttr("service.version", e.cfg.ServiceVer),
					},
				},
				"scopeSpans": []map[string]any{
					{
						"scope": map[string]any{"name": "github.com/sanhaji182/lintasan-go/internal/otel"},
						"spans": otlpSpans,
					},
				},
			},
		},
	}
}

func strAttr(k, v string) map[string]any {
	return map[string]any{"key": k, "value": map[string]any{"stringValue": v}}
}

func intAttr(k string, v int64) map[string]any {
	return map[string]any{"key": k, "value": map[string]any{"intValue": fmt.Sprintf("%d", v)}}
}

func boolAttr(k string, v bool) map[string]any {
	return map[string]any{"key": k, "value": map[string]any{"boolValue": v}}
}
