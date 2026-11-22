package server

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"encoding/json"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
)

// shadowMirrorConfig captures runtime settings for asynchronous A/B shadow traffic.
type shadowMirrorConfig struct {
	Enabled     bool
	TargetModel string
	SourceModel string
	SampleRate  float64
}

func (p *ProxyHandler) loadShadowMirrorConfig() shadowMirrorConfig {
	if p == nil || p.db == nil {
		return shadowMirrorConfig{}
	}
	if p.getSetting("shadow_mirror_enabled", "false") != "true" {
		return shadowMirrorConfig{}
	}
	target := strings.TrimSpace(p.getSetting("shadow_mirror_target_model", ""))
	if target == "" {
		return shadowMirrorConfig{}
	}
	rate := 0.1
	if v := strings.TrimSpace(p.getSetting("shadow_mirror_sample_rate", "0.1")); v != "" {
		if f, err := strconv.ParseFloat(v, 64); err == nil && f >= 0 && f <= 1 {
			rate = f
		}
	}
	return shadowMirrorConfig{
		Enabled:     true,
		TargetModel: target,
		SourceModel: strings.TrimSpace(p.getSetting("shadow_mirror_source_model", "")),
		SampleRate:  rate,
	}
}

func shouldSampleShadow(cfg shadowMirrorConfig, primaryModel string, roll float64) bool {
	if !cfg.Enabled || cfg.TargetModel == "" || cfg.SampleRate <= 0 {
		return false
	}
	// Never shadow a model onto itself (prevents infinite recursion or pointless duplicate calls).
	if strings.EqualFold(primaryModel, cfg.TargetModel) {
		return false
	}
	if cfg.SourceModel != "" && !strings.EqualFold(primaryModel, cfg.SourceModel) {
		return false
	}
	return roll < cfg.SampleRate
}

func cryptoUnitFloat() float64 {
	var b [8]byte
	_, _ = rand.Read(b[:])
	// Use top 53 bits for uniform [0.0, 1.0)
	v := binary.BigEndian.Uint64(b[:]) >> 11
	return float64(v) / (1 << 53)
}

// maybeMirrorShadow fires a bounded, completely asynchronous shadow request to
// compare a candidate model's latency, tokens, and USD cost against the primary
// response without adding any latency to the client.
func (p *ProxyHandler) maybeMirrorShadow(
	origReq map[string]any,
	primaryModel string,
	primaryLatencyMs int64,
	primaryInTok, primaryOutTok int,
) {
	if p == nil || p.shadowSem == nil {
		return
	}
	cfg := p.loadShadowMirrorConfig()
	if !shouldSampleShadow(cfg, primaryModel, cryptoUnitFloat()) {
		return
	}

	// Non-blocking acquire: drop shadow sample if all 8 worker slots are busy.
	select {
	case p.shadowSem <- struct{}{}:
	default:
		return
	}

	// Build an isolated non-streaming copy of the request targeting ShadowModel.
	shadowPayload := make(map[string]any, len(origReq))
	for k, v := range origReq {
		shadowPayload[k] = v
	}
	shadowPayload["model"] = cfg.TargetModel
	shadowPayload["stream"] = false
	delete(shadowPayload, "stream_options")
	shadowBody, err := json.Marshal(shadowPayload)
	if err != nil {
		<-p.shadowSem
		return
	}

	go func() {
		defer func() { <-p.shadowSem }()
		p.executeShadowComparison(cfg.TargetModel, primaryModel, shadowBody, primaryLatencyMs, primaryInTok, primaryOutTok)
	}()
}

func (p *ProxyHandler) executeShadowComparison(
	shadowModel, primaryModel string,
	shadowBody []byte,
	primaryLatencyMs int64,
	primaryInTok, primaryOutTok int,
) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	conn, err := p.findConnectionForModel(shadowModel)
	if err != nil || conn == nil {
		p.recordShadowComparison(primaryModel, shadowModel, primaryLatencyMs, 0, primaryInTok+primaryOutTok, 0, 0, "no connection for shadow model")
		return
	}

	dummyReq, err := http.NewRequestWithContext(ctx, http.MethodPost, "/v1/chat/completions", nil)
	if err != nil {
		return
	}

	shadowStart := time.Now()
	resp, err := p.doUpstream(dummyReq, conn, shadowBody)
	shadowLatencyMs := time.Since(shadowStart).Milliseconds()
	if err != nil {
		p.recordShadowComparison(primaryModel, shadowModel, primaryLatencyMs, shadowLatencyMs, primaryInTok+primaryOutTok, 0, 502, err.Error())
		return
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	sIn, sOut, _ := extractUsageFromJSON(b)
	if sIn == 0 {
		sIn = len(shadowBody) / 4
	}
	if sOut == 0 && resp.StatusCode >= 200 && resp.StatusCode < 300 {
		sOut = len(b) / 4
	}
	errMsg := ""
	if resp.StatusCode >= 400 {
		errMsg = string(b)
		if len(errMsg) > 256 {
			errMsg = errMsg[:256]
		}
	}
	p.recordShadowComparison(primaryModel, shadowModel, primaryLatencyMs, shadowLatencyMs, primaryInTok+primaryOutTok, sIn+sOut, resp.StatusCode, errMsg)
}

func (p *ProxyHandler) recordShadowComparison(
	primaryModel, shadowModel string,
	primaryLatencyMs, shadowLatencyMs int64,
	primaryTokens, shadowTokens int,
	shadowStatus int,
	shadowErr string,
) {
	if p.db == nil {
		return
	}
	var primaryCost, shadowCost float64
	if p.costCalc != nil {
		// Split 60/40 in/out approximation when only total is passed
		pIn := primaryTokens * 6 / 10
		pOut := primaryTokens - pIn
		sIn := shadowTokens * 6 / 10
		sOut := shadowTokens - sIn
		primaryCost = p.costCalc.CalculateCost(primaryModel, pIn, pOut).TotalCostUSD
		shadowCost = p.costCalc.CalculateCost(shadowModel, sIn, sOut).TotalCostUSD
	}
	_, _ = p.db.Conn().Exec(`
		INSERT INTO shadow_comparisons
		(id, primary_model, shadow_model, primary_latency_ms, shadow_latency_ms,
		 primary_tokens, shadow_tokens, primary_cost_usd, shadow_cost_usd,
		 shadow_status, shadow_error, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, datetime('now', 'localtime'))
	`, uuid.New().String(), primaryModel, shadowModel, primaryLatencyMs, shadowLatencyMs,
		primaryTokens, shadowTokens, primaryCost, shadowCost, shadowStatus, shadowErr)
}

func (s *Server) handleShadowComparisons(w http.ResponseWriter, r *http.Request) {
	rows, err := s.db.Conn().Query(`
		SELECT id, primary_model, shadow_model, primary_latency_ms, shadow_latency_ms,
		       primary_tokens, shadow_tokens, primary_cost_usd, shadow_cost_usd,
		       shadow_status, shadow_error, created_at
		FROM shadow_comparisons
		ORDER BY created_at DESC
		LIMIT 100
	`)
	if err != nil {
		writeData(w, []any{})
		return
	}
	defer rows.Close()

	out := []map[string]any{}
	for rows.Next() {
		var id, pm, sm, serr, ts string
		var plat, slat int64
		var ptok, stok, st int
		var pcost, scost float64
		if rows.Scan(&id, &pm, &sm, &plat, &slat, &ptok, &stok, &pcost, &scost, &st, &serr, &ts) == nil {
			out = append(out, map[string]any{
				"id":                 id,
				"primary_model":      pm,
				"shadow_model":       sm,
				"primary_latency_ms": plat,
				"shadow_latency_ms":  slat,
				"primary_tokens":     ptok,
				"shadow_tokens":      stok,
				"primary_cost_usd":   pcost,
				"shadow_cost_usd":    scost,
				"shadow_status":      st,
				"shadow_error":       serr,
				"created_at":         ts,
			})
		}
	}
	writeData(w, out)
}

func (s *Server) handleShadowSummary(w http.ResponseWriter, r *http.Request) {
	rows, err := s.db.Conn().Query(`
		SELECT primary_model, shadow_model, COUNT(*),
		       COALESCE(AVG(primary_latency_ms), 0), COALESCE(AVG(shadow_latency_ms), 0),
		       COALESCE(SUM(primary_cost_usd), 0), COALESCE(SUM(shadow_cost_usd), 0),
		       SUM(CASE WHEN shadow_status >= 200 AND shadow_status < 300 THEN 1 ELSE 0 END)
		FROM shadow_comparisons
		GROUP BY primary_model, shadow_model
		ORDER BY COUNT(*) DESC
	`)
	if err != nil {
		writeData(w, []any{})
		return
	}
	defer rows.Close()

	out := []map[string]any{}
	for rows.Next() {
		var pm, sm string
		var total, okCount int
		var avgP, avgS, sumPCost, sumSCost float64
		if rows.Scan(&pm, &sm, &total, &avgP, &avgS, &sumPCost, &sumSCost, &okCount) == nil {
			savingsPct := 0.0
			if sumPCost > 0 {
				savingsPct = (sumPCost - sumSCost) / sumPCost * 100
			}
			successRate := 0.0
			if total > 0 {
				successRate = float64(okCount) / float64(total) * 100
			}
			out = append(out, map[string]any{
				"primary_model":         pm,
				"shadow_model":          sm,
				"samples":               total,
				"avg_primary_ms":        avgP,
				"avg_shadow_ms":         avgS,
				"primary_cost_usd":      sumPCost,
				"shadow_cost_usd":       sumSCost,
				"projected_savings_pct": savingsPct,
				"shadow_success_rate":   successRate,
			})
		}
	}
	writeData(w, out)
}
