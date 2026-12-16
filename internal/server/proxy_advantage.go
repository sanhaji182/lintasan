package server

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/sanhaji182/lintasan-go/internal/lb"
	"github.com/sanhaji182/lintasan-go/internal/mlrouter"
)

type connQualityScore struct {
	SuccessEWMA float64   `json:"success_ewma"`
	LatencyEWMA float64   `json:"latency_ewma_ms"`
	UpdatedAt   time.Time `json:"updated_at"`
}

type proxyTelemetry struct {
	mu           sync.RWMutex
	Total        int64            `json:"total"`
	Cached       int64            `json:"cached"`
	Errors       int64            `json:"errors"`
	TotalLatency int64            `json:"total_latency_ms"`
	ByProvider   map[string]int64 `json:"by_provider"`
	ByTaskClass  map[string]int64 `json:"by_task_class"`
	ByMode       map[string]int64 `json:"by_mode"`
	UpdatedAt    time.Time        `json:"updated_at"`
}

func newProxyTelemetry() *proxyTelemetry {
	return &proxyTelemetry{
		ByProvider:  map[string]int64{},
		ByTaskClass: map[string]int64{},
		ByMode:      map[string]int64{},
		UpdatedAt:   time.Now(),
	}
}

func (t *proxyTelemetry) Observe(provider, taskClass, mode string, latencyMs int64, status int, cached bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.Total++
	t.TotalLatency += latencyMs
	if cached {
		t.Cached++
	}
	if status >= 400 {
		t.Errors++
	}
	if provider == "" {
		provider = "unknown"
	}
	if taskClass == "" {
		taskClass = "general"
	}
	if mode == "" {
		mode = "intelligent"
	}
	t.ByProvider[provider]++
	t.ByTaskClass[taskClass]++
	t.ByMode[mode]++
	t.UpdatedAt = time.Now()
}

func (t *proxyTelemetry) Snapshot() map[string]any {
	t.mu.RLock()
	defer t.mu.RUnlock()
	avg := float64(0)
	if t.Total > 0 {
		avg = float64(t.TotalLatency) / float64(t.Total)
	}
	providers := make(map[string]int64, len(t.ByProvider))
	for k, v := range t.ByProvider {
		providers[k] = v
	}
	classes := make(map[string]int64, len(t.ByTaskClass))
	for k, v := range t.ByTaskClass {
		classes[k] = v
	}
	modes := make(map[string]int64, len(t.ByMode))
	for k, v := range t.ByMode {
		modes[k] = v
	}
	return map[string]any{
		"total":          t.Total,
		"cached":         t.Cached,
		"errors":         t.Errors,
		"avg_latency_ms": avg,
		"by_provider":    providers,
		"by_task_class":  classes,
		"by_mode":        modes,
		"updated_at":     t.UpdatedAt.Format(time.RFC3339),
	}
}

func classifyTask(model string, messages []any) string {
	text := strings.ToLower(model + " " + flattenMessages(messages))
	switch {
	case strings.Contains(text, "refactor") || strings.Contains(text, "code") || strings.Contains(text, "function") || strings.Contains(text, "golang"):
		return "codegen"
	case strings.Contains(text, "translate") || strings.Contains(text, "terjemah"):
		return "translation"
	case strings.Contains(text, "analy") || strings.Contains(text, "debug") || strings.Contains(text, "trace"):
		return "analysis"
	default:
		return "general"
	}
}

func flattenMessages(messages []any) string {
	if len(messages) == 0 {
		return ""
	}
	var b strings.Builder
	for _, m := range messages {
		msg, ok := m.(map[string]any)
		if !ok {
			continue
		}
		if c, ok := msg["content"].(string); ok && c != "" {
			b.WriteString(c)
			b.WriteString(" ")
		}
	}
	return b.String()
}

func pickRouteProfile(taskClass, userAgent string) string {
	ua := strings.ToLower(userAgent)
	if strings.Contains(ua, "cursor") || strings.Contains(ua, "codex") || strings.Contains(ua, "claude") || strings.Contains(ua, "zed") || strings.Contains(ua, "aider") {
		return "agent-native"
	}
	switch taskClass {
	case "codegen":
		return "quality-first"
	case "translation":
		return "cost-first"
	default:
		return "latency-first"
	}
}

// applyMLRouting decides cheap-vs-expensive model using the mlrouter 15-feature
// complexity score (Gap #1). It activates only when the caller explicitly opts
// in — either by targeting the sentinel model "ml-auto"/"smart", or when the
// operator sets ml_router_enabled=true. Otherwise it returns ok=false and the
// literal model is used unchanged.
//
// Returns the chosen model, the tier ("cheap"|"expensive"), and ok.
func (p *ProxyHandler) applyMLRouting(model string, messages []any) (string, string, bool) {
	sentinel := model == "ml-auto" || model == "smart"
	if !sentinel && p.getSetting("ml_router_enabled", "false") != "true" {
		return "", "", false
	}
	p.mlrMu.RLock()
	pair := p.mlr
	p.mlrMu.RUnlock()
	if pair.CheapModel == "" || pair.ExpensiveModel == "" {
		return "", "", false
	}

	// Convert []any chat messages to the []map[string]any the router expects.
	msgs := make([]map[string]any, 0, len(messages))
	for _, m := range messages {
		if mm, ok := m.(map[string]any); ok {
			msgs = append(msgs, mm)
		}
	}

	dec := mlrouter.Route(msgs, pair)
	if dec.Model == "" {
		return "", "", false
	}
	return dec.Model, dec.Tier, true
}

// costQualityFloor is the minimum success-EWMA a provider must clear before
// cost-first routing will favor it on price. Below this, quality dominates so a
// cheap-but-failing provider never wins. Operator-tunable via cost_quality_floor.
func (p *ProxyHandler) costQualityFloor() float64 {
	if v := p.getSetting("cost_quality_floor", ""); v != "" {
		if f, err := strconv.ParseFloat(v, 64); err == nil && f >= 0 && f <= 1 {
			return f
		}
	}
	return 0.3
}

// costScoreForConnection returns a 0-1 cheapness score for a connection's
// primary model: 1.0 = free/cheapest, approaching 0 = most expensive. It reads
// real pricing from the cost calculator; connections named "free" or with no
// pricing data default to fully cheap (1.0).
func (p *ProxyHandler) costScoreForConnection(c *Connection) float64 {
	if strings.Contains(strings.ToLower(c.Name), "free") {
		return 1.0
	}
	if p.costCalc == nil {
		return 0.5
	}
	model := p.primaryModelForConnection(c.ID)
	if model == "" {
		return 0.5
	}
	// Cost of a representative 1K-in / 1K-out request for this model.
	rc := p.costCalc.CalculateCost(model, 1000, 1000)
	if rc.TotalCostUSD <= 0 {
		return 1.0 // free or unknown-but-zero
	}
	// Map cost to a 0-1 cheapness score. The anchor is the cost of an
	// "expensive" 2K-token request; anything at/above it scores ~0, cheaper
	// scales toward 1.0. Default $0.02 (~GPT-4o class), tunable per deployment
	// via the cost_expensive_anchor setting.
	expensiveAnchor := 0.02
	if v := p.getSetting("cost_expensive_anchor", ""); v != "" {
		if a, err := strconv.ParseFloat(v, 64); err == nil && a > 0 {
			expensiveAnchor = a
		}
	}
	score := 1.0 - (rc.TotalCostUSD / expensiveAnchor)
	if score < 0 {
		return 0
	}
	if score > 1 {
		return 1
	}
	return score
}

// primaryModelForConnection returns the first active model id on a connection.
func (p *ProxyHandler) primaryModelForConnection(connID string) string {
	var model string
	p.db.Conn().QueryRow(`SELECT model_id FROM discovered_models
		WHERE connection_id = ? AND is_active = 1 ORDER BY model_id LIMIT 1`, connID).Scan(&model)
	return model
}

func dedupMessages(messages []any) ([]any, int) {
	if len(messages) < 2 {
		return messages, 0
	}
	out := make([]any, 0, len(messages))
	seen := 0
	lastSig := ""
	for _, raw := range messages {
		m, ok := raw.(map[string]any)
		if !ok {
			out = append(out, raw)
			lastSig = ""
			continue
		}
		role, _ := m["role"].(string)
		// Never deduplicate tool-role messages, assistant tool-call turns, or
		// multimodal messages (non-string content) because their string content
		// is empty/non-string and collapsing them corrupts agentic conversations.
		content, isStr := m["content"].(string)
		if role == "tool" || m["tool_calls"] != nil || m["tool_call_id"] != nil || !isStr || strings.TrimSpace(content) == "" {
			out = append(out, raw)
			lastSig = ""
			continue
		}
		sig := role + "|" + strings.Join(strings.Fields(strings.TrimSpace(content)), " ")
		if sig == lastSig {
			seen++
			continue
		}
		lastSig = sig
		out = append(out, raw)
	}
	return out, seen
}

func (p *ProxyHandler) isDirectEquivalentMode(r *http.Request) bool {
	if strings.EqualFold(r.Header.Get("X-Lintasan-Direct"), "true") {
		return true
	}
	return p.getSetting("direct_equivalent_mode", "false") == "true"
}

func (p *ProxyHandler) applyTaskBudgetGuardrail(req map[string]any, taskClass string) {
	var capTokens float64
	switch taskClass {
	case "codegen":
		capTokens = 16384
	case "analysis":
		capTokens = 8192
	case "translation":
		capTokens = 4096
	default:
		capTokens = 6144
	}
	if v := p.getSetting("budget_guardrail_max_tokens", ""); v != "" {
		if n, err := strconv.ParseFloat(v, 64); err == nil && n > 0 {
			capTokens = n
		}
	}
	if mt, ok := req["max_tokens"].(float64); ok && mt > 0 {
		if mt > capTokens {
			req["max_tokens"] = capTokens
		}
		return
	}
	req["max_tokens"] = capTokens
}

func (p *ProxyHandler) reorderCandidatesForTask(candidates []*Connection, taskClass, routeProfile string) []*Connection {
	if len(candidates) <= 1 {
		return candidates
	}
	out := append([]*Connection(nil), candidates...)

	// Precompute per-connection cost scores ONCE before sorting. costScore does
	// a DB lookup, so calling it inside the sort comparator would run it
	// O(n log n) times per request (and under the quality lock). Compute up
	// front into a map keyed by connection ID.
	costScores := make(map[string]float64, len(out))
	if routeProfile == "cost-first" {
		for _, c := range out {
			costScores[c.ID] = p.costScoreForConnection(c)
		}
	}
	qualityFloor := p.costQualityFloor()

	p.qualityMu.RLock()
	defer p.qualityMu.RUnlock()

	scoreFor := func(c *Connection) float64 {
		quality := 0.5
		latency := 0.5
		if q, ok := p.qualityScores[c.ID]; ok {
			quality = q.SuccessEWMA
			if q.LatencyEWMA > 0 {
				latency = 1.0 / (1.0 + (q.LatencyEWMA / 1000.0))
			}
		}
		priorityScore := float64(c.Priority) / 100.0
		switch routeProfile {
		case "quality-first":
			return quality*0.6 + latency*0.2 + priorityScore*0.2
		case "cost-first":
			// Real cost-based ranking (Gap #4): use the cost calculator's
			// pricing table for this connection's model rather than only a
			// "free" name heuristic. Cheaper models score higher, but a quality
			// floor still applies so we never pick a broken-but-free provider.
			costHint := costScores[c.ID]
			if quality < qualityFloor {
				// Below the quality floor: heavily penalize so healthier (even
				// pricier) providers win.
				return costHint*0.15 + quality*0.6 + latency*0.25
			}
			return costHint*0.5 + quality*0.3 + latency*0.2
		default:
			if taskClass == "codegen" {
				return quality*0.5 + latency*0.3 + priorityScore*0.2
			}
			return latency*0.5 + quality*0.3 + priorityScore*0.2
		}
	}

	sort.SliceStable(out, func(i, j int) bool {
		return scoreFor(out[i]) > scoreFor(out[j])
	})
	return out
}

func (p *ProxyHandler) observeQuality(connID string, status int, latencyMs int64) {
	const alpha = 0.2
	success := 0.0
	if status >= 200 && status < 400 {
		success = 1.0
	}
	p.qualityMu.Lock()
	defer p.qualityMu.Unlock()
	q := p.qualityScores[connID]
	if q.UpdatedAt.IsZero() {
		q.SuccessEWMA = success
		q.LatencyEWMA = float64(latencyMs)
		q.UpdatedAt = time.Now()
		p.qualityScores[connID] = q
		return
	}
	q.SuccessEWMA = alpha*success + (1-alpha)*q.SuccessEWMA
	q.LatencyEWMA = alpha*float64(latencyMs) + (1-alpha)*q.LatencyEWMA
	q.UpdatedAt = time.Now()
	p.qualityScores[connID] = q
}

func (p *ProxyHandler) prewarmConnectionPool() {
	rows, err := p.db.Conn().Query(`SELECT base_url FROM connections WHERE is_active=1 ORDER BY priority DESC LIMIT 8`)
	if err != nil {
		return
	}
	// Collect URLs and close cursor BEFORE issuing any outbound HTTP requests:
	// holding sql.Rows open during network I/O starves SQLite's MaxOpenConns(1) pool.
	var urls []string
	for rows.Next() {
		var baseURL string
		if err := rows.Scan(&baseURL); err == nil && strings.TrimSpace(baseURL) != "" {
			urls = append(urls, strings.TrimRight(strings.TrimSpace(baseURL), "/"))
		}
	}
	rows.Close()

	prewarmClient := &http.Client{
		Timeout:   5 * time.Second,
		Transport: p.client.Transport,
	}
	for _, baseURL := range urls {
		req, reqErr := http.NewRequest("GET", baseURL+"/health", nil)
		if reqErr != nil {
			continue
		}
		resp, err := prewarmClient.Do(req)
		if err == nil && resp != nil {
			resp.Body.Close()
		}
	}
}

func (p *ProxyHandler) telemetrySnapshot() map[string]any {
	snap := map[string]any{}
	if p.telemetry != nil {
		snap = p.telemetry.Snapshot()
	}
	p.qualityMu.RLock()
	quality := make(map[string]connQualityScore, len(p.qualityScores))
	for k, v := range p.qualityScores {
		quality[k] = v
	}
	p.qualityMu.RUnlock()
	snap["quality_scores"] = quality
	snap["features"] = map[string]any{
		"agent_aware_router":        true,
		"latency_slo_hedge":         true,
		"direct_equivalent_mode":    true,
		"prefix_context_dedup":      true,
		"warm_pool_keepalive":       true,
		"task_budget_guardrail":     true,
		"quality_feedback_loop":     true,
		"structured_telemetry":      true,
		"ide_profile_normalization": true,
	}
	return snap
}

func normalizeOpenAIResponseBody(body []byte) []byte {
	var obj map[string]any
	if err := json.Unmarshal(body, &obj); err != nil {
		return body
	}
	choices, _ := obj["choices"].([]any)
	if len(choices) == 0 {
		return body
	}
	c0, _ := choices[0].(map[string]any)
	if c0 == nil {
		return body
	}
	msg, _ := c0["message"].(map[string]any)
	if msg == nil {
		return body
	}
	content, _ := msg["content"].(string)
	if strings.TrimSpace(content) == "" {
		if reasoningContent, ok := msg["reasoning_content"].(string); ok && strings.TrimSpace(reasoningContent) != "" {
			msg["content"] = reasoningContent
			c0["message"] = msg
			choices[0] = c0
			obj["choices"] = choices
			fixed, _ := json.Marshal(obj)
			return fixed
		}
	}
	return body
}

func parseLatencySLO(p *ProxyHandler) time.Duration {
	s := p.getSetting("latency_slo_ms", "1400")
	ms, err := strconv.Atoi(s)
	if err != nil || ms < 300 {
		ms = 1400
	}
	return time.Duration(ms) * time.Millisecond
}

func (p *ProxyHandler) shouldHedge(stream, directMode bool, candidates []*Connection) bool {
	if stream || directMode || len(candidates) < 2 {
		return false
	}
	// Widening candidates (spend-expiring-first rotation, 4xx failover) makes a
	// plain model route multi-candidate for the first time. Hedging duplicates the
	// upstream call — same tokens billed twice — so it must only fire when a
	// sibling is genuinely interchangeable. Two conditions:
	//
	//  1. Both candidates must be HEALTHY. A tripped breaker means one side is a
	//     known-dead account; racing it just bills the healthy one twice and
	//     delays the answer by the stagger.
	//  2. The route must be strategy-driven (load balanced), not a rotation
	//     ordering. When rotation reorders the SAME model across accounts, the
	//     correct behaviour is to try the soonest-expiring account and move on if
	//     it refuses — not to pay for two accounts at once.
	if !p.hedgeCandidatesInterchangeable(candidates) {
		return false
	}
	return p.getSetting("hedged_requests_enabled", "true") == "true"
}

// hedgeCandidatesInterchangeable reports whether racing the first two candidates
// is worth a second billed call.
func (p *ProxyHandler) hedgeCandidatesInterchangeable(candidates []*Connection) bool {
	if len(candidates) < 2 {
		return false
	}
	for _, c := range candidates[:2] {
		if c == nil {
			return false
		}
		// A disabled or tripped account must not be raced: the race would bill the
		// healthy sibling twice to discover what the breaker already knows.
		if c.IsActive != 1 {
			return false
		}
		if b := p.getBreaker(c.ID); b != nil && !b.Allow() {
			return false
		}
	}
	return true
}

// hedgeIsReject reports whether a hedged upstream result must be discarded in
// favour of the sibling. It returns a short reason for logs, or "" to accept.
//
// THE BUG THIS REPLACES: the check used to be `status == 429 || status >= 500`,
// so EVERY other non-2xx — including 400 — counted as a winning answer. A spent
// CommandCode account replies 400 "insufficient credits" instantly, while a
// healthy account takes a second to generate; the hedge therefore handed the
// client the spent account's 400 and cancelled the account that was about to
// answer. Widening candidates (spend-expiring-first rotation) made this path
// reachable for ordinary model routes, which is how it surfaced.
//
// Accepting a non-2xx is still correct in one case: a genuine request error that
// BOTH accounts would answer identically (malformed body). Those do not match a
// stop-class rule, so they are accepted rather than retried forever.
func hedgeIsReject(status int, body []byte) string {
	if status == 429 {
		return "429"
	}
	if status >= 500 {
		return "5xx"
	}
	if status >= 400 {
		// A stop-class 4xx (spent account, dead key, quota) is an ACCOUNT problem:
		// the sibling candidate may still serve the request.
		if cls := lb.ClassifyUpstreamError("", status, string(body), 0); cls.ShouldFallback {
			return fmt.Sprintf("%d stop-class", status)
		}
	}
	return ""
}

// recordHedgeRejection attributes a discarded hedged attempt to its connection.
//
// The hedge bypasses the candidate loop entirely on success, so without this a
// stop-class rejection (spent account, dead key) was invisible: the account was
// skipped for THIS request and then handed the next one, forever. Recording the
// failure here is what makes the breaker and the provenance columns reflect what
// actually happened upstream.
func (p *ProxyHandler) recordHedgeRejection(conn *Connection, status int, body []byte) {
	if p == nil || conn == nil {
		return
	}
	// A stop-class refusal is deterministic: open the breaker now instead of
	// burning two more requests to prove it. An ACCOUNT stop (spent credits)
	// additionally parks the account, because a 30s breaker let the next
	// request rediscover the same dead account.
	cls := lb.ClassifyUpstreamError("", status, string(body), 0)
	if cls.AccountStop {
		p.getBreaker(conn.ID).Park(p.accountParkDuration())
	} else {
		p.getBreaker(conn.ID).Trip()
	}
	p.recordUpstreamStopProvenance(conn.ID, status, body)
}

// upstreamStopCode extracts the provider's own error code from a refusal body.
// Informational only (provenance for the dashboard); returns "" when the body is
// not the shape we know.
func upstreamStopCode(body []byte) string {
	var payload struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		return ""
	}
	code := strings.TrimSpace(payload.Error.Code)
	// Keep it short: this lands in a DB column shown in the UI.
	if len(code) > 64 {
		code = code[:64]
	}
	return code
}

// recordUpstreamStopProvenance persists WHY an account was stopped, using the
// existing informational columns (last_error_code / last_error_at /
// credit_limit_hits). Nothing routes on these — disabling an account stays a
// human act through is_active — but without a record the dashboard cannot show
// that an account is refusing traffic, and an operator has to read logs to learn
// that two of five accounts are spent.
func (p *ProxyHandler) recordUpstreamStopProvenance(connID string, status int, body []byte) {
	if p == nil || connID == "" {
		return
	}
	code := upstreamStopCode(body)
	if code == "" {
		code = fmt.Sprintf("HTTP %d", status)
	}
	now := time.Now().UTC().Format(time.RFC3339)
	// credit_limit_hits counts refusals that mean "this account has no allowance
	// left" — the number an operator needs to notice a drying-up account.
	if _, err := p.db.Conn().Exec(
		`UPDATE connections
		    SET last_error_code = ?, last_error_at = ?,
		        credit_limit_hits = credit_limit_hits + 1
		  WHERE id = ?`,
		code, now, connID,
	); err != nil {
		return
	}
}

// doHedgedUpstream races two candidates with a staggered launch. The returned
// cleanup function cancels the sibling request and MUST be called by the caller
// AFTER finishing reading the winning resp.Body (calling cancel earlier would
// abort reading the winner's body).
func (p *ProxyHandler) doHedgedUpstream(r *http.Request, candidates []*Connection, body []byte) (*Connection, *http.Response, func(), error) {
	if len(candidates) < 2 {
		return nil, nil, func() {}, fmt.Errorf("need >= 2 candidates")
	}
	type hr struct {
		idx  int
		conn *Connection
		resp *http.Response
		err  error
	}
	ch := make(chan hr, 2)
	ctxs := [2]context.Context{}
	cancels := [2]context.CancelFunc{}
	ctxs[0], cancels[0] = context.WithCancel(r.Context())
	ctxs[1], cancels[1] = context.WithCancel(r.Context())

	launch := func(idx int, conn *Connection, delay time.Duration) {
		go func() {
			ctx := ctxs[idx]
			// Honour the circuit breaker. doHedgedUpstream used to call doUpstream
			// directly, so an account the breaker had already declared OPEN kept
			// receiving traffic from this path — the candidate loop respected the
			// breaker, the hedge did not. A tripped account was therefore retried on
			// every single request, which is exactly what the breaker exists to
			// prevent.
			if b := p.getBreaker(conn.ID); b != nil && !b.Allow() {
				ch <- hr{idx: idx, conn: conn, err: fmt.Errorf("circuit breaker open for %s", conn.ID)}
				return
			}
			if delay > 0 {
				select {
				case <-time.After(delay):
				case <-ctx.Done():
					ch <- hr{idx: idx, err: ctx.Err()}
					return
				}
			}
			r2 := r.Clone(ctx)
			resp, err := p.doUpstream(r2, conn, body)
			ch <- hr{idx: idx, conn: conn, resp: resp, err: err}
		}()
	}

	slo := parseLatencySLO(p)
	delay := slo / 3
	if delay < 120*time.Millisecond {
		delay = 120 * time.Millisecond
	}
	launch(0, candidates[0], 0)
	launch(1, candidates[1], delay)

	var firstErr string
	for i := 0; i < 2; i++ {
		res := <-ch
		if res.err != nil {
			if firstErr == "" {
				firstErr = res.err.Error()
			}
			continue
		}
		if res.resp == nil {
			continue
		}
		// Read a bounded prefix before deciding: a stop-class 4xx body ("insufficient
		// credits") means this candidate is unusable for THIS request, even though a
		// bare 4xx used to count as a winner. Non-2xx bodies are small error payloads.
		peek, _ := io.ReadAll(io.LimitReader(res.resp.Body, 64<<10))
		res.resp.Body.Close()
		if reason := hedgeIsReject(res.resp.StatusCode, peek); reason != "" {
			// This candidate lost the race for a reason that outlives the request:
			// record it so the account is cooled down instead of being picked again.
			p.recordHedgeRejection(res.conn, res.resp.StatusCode, peek)
			if firstErr == "" {
				firstErr = fmt.Sprintf("status %d (%s)", res.resp.StatusCode, reason)
			}
			continue
		}
		res.resp.Body = io.NopCloser(bytes.NewReader(peek))
		// Cancel only the losing candidate immediately; drain its response body
		// asynchronously if it still finishes so no socket leaks.
		loser := 1 - res.idx
		cancels[loser]()
		if i == 0 {
			go func() {
				other := <-ch
				if other.resp != nil && other.resp.Body != nil {
					other.resp.Body.Close()
				}
			}()
		}
		cleanup := func() {
			cancels[res.idx]()
			cancels[loser]()
		}
		return res.conn, res.resp, cleanup, nil
	}
	cancels[0]()
	cancels[1]()
	if firstErr == "" {
		firstErr = "hedge failed"
	}
	return nil, nil, func() {}, fmt.Errorf(firstErr)
}
