package server

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"os"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/sanhaji182/lintasan-go/internal/auth"
	"github.com/sanhaji182/lintasan-go/internal/cache"
	"github.com/sanhaji182/lintasan-go/internal/circuit"
	"github.com/sanhaji182/lintasan-go/internal/combo"
	"github.com/sanhaji182/lintasan-go/internal/compress"
	"github.com/sanhaji182/lintasan-go/internal/config"
	"github.com/sanhaji182/lintasan-go/internal/cost"
	"github.com/sanhaji182/lintasan-go/internal/db"
	"github.com/sanhaji182/lintasan-go/internal/fallback"
	"github.com/sanhaji182/lintasan-go/internal/guard"
	"github.com/sanhaji182/lintasan-go/internal/lb"
	"github.com/sanhaji182/lintasan-go/internal/memory"
	"github.com/sanhaji182/lintasan-go/internal/metrics"
	"github.com/sanhaji182/lintasan-go/internal/mlrouter"
	"github.com/sanhaji182/lintasan-go/internal/netutil"
	"github.com/sanhaji182/lintasan-go/internal/optimizer"
	"github.com/sanhaji182/lintasan-go/internal/otel"
	"github.com/sanhaji182/lintasan-go/internal/plugin"
	"github.com/sanhaji182/lintasan-go/internal/provider"
	"github.com/sanhaji182/lintasan-go/internal/qoder"
	"github.com/sanhaji182/lintasan-go/internal/quality"
	"github.com/sanhaji182/lintasan-go/internal/quota"
	"github.com/sanhaji182/lintasan-go/internal/ratelimit"
	"github.com/sanhaji182/lintasan-go/internal/reasoning"
	"github.com/sanhaji182/lintasan-go/internal/reflect"
	"github.com/sanhaji182/lintasan-go/internal/retry"
	"github.com/sanhaji182/lintasan-go/internal/tokencount"
	"github.com/sanhaji182/lintasan-go/internal/webhook"
)

type ProxyHandler struct {
	cfg    *config.Config
	db     *db.DB
	pm     *plugin.Manager
	wm     *webhook.Manager
	quota  *quota.QuotaTracker
	client *http.Client

	rl            *ratelimit.Limiter          // rate limiter
	rlEnabled     bool                        // false = limiter bypassed
	fb            *fallback.Engine            // fallback chain engine
	cmb           *combo.Engine               // hybrid combo engine
	lb            *lb.LoadBalancer            // load balancer
	breakers      map[string]*circuit.Breaker // per-connection circuit breakers
	breakerMu     sync.RWMutex                // protects breakers map
	mem           *memory.MemoryStore         // vector memory (nil if Redis unavailable)
	compressor    *compress.Compressor        // context compression
	qf            *quality.Filter             // quality filter for multi-shot
	mlrMu         sync.RWMutex                // protects mlr config during hot-reload
	mlr           mlrouter.ModelPair          // ML router model pair config
	costCalc      *cost.Calculator            // cost calculator for cost-based routing
	costTracker   *cost.Tracker               // persistent cost & savings tracker
	otelExporter  *otel.Exporter              // optional OTLP/HTTP GenAI span exporter
	shadowSem     chan struct{}               // bounds concurrent async shadow traffic mirrors
	telemetry     *proxyTelemetry             // structured telemetry counters
	qualityMu     sync.RWMutex                // protects qualityScores
	qualityScores map[string]connQualityScore // quality feedback loop per connection

	// healthCache memoises per-(connection, model) liveness for a few seconds.
	// buildAutoCandidates asks for it once per candidate, and a provider that
	// advertises 28 models would otherwise cost 56 SQLite round-trips on EVERY
	// request (modelHealth runs two queries). Lazily initialised under
	// healthCacheMu so no constructor change is needed; a nil map is benign.
	healthCacheMu sync.Mutex
	healthCache   map[string]cachedModelHealth

	// --- Provider SDK (F1) ----------------------------------------------------
	// providerReg holds Official-track providers; defaultProvider is the generic
	// OpenAI-compatible fallback used for any unmigrated Format. providerSDK is
	// the kill-switch flag (default false): when false, doUpstream takes the
	// untouched legacy path. See provider_bootstrap.go.
	providerReg     *provider.Registry
	defaultProvider provider.Provider
	providerSDK     bool

	// qoderProvider is the Experimental Qoder provider, non-nil only when
	// qoder_enabled is true AND a request template has been provisioned. It is
	// deliberately NOT registered in providerReg: that registry resolves by
	// Format with a fallback to defaultProvider, and putting Qoder there would
	// widen its reach. It is reached only through the explicit format branch in
	// doUpstream. See qoder_wiring.go.
	qoderProvider *qoder.Provider

	// capabilityShadow is the F2.3 kill-switch (default false): when true, the
	// chat router evaluates candidate capability eligibility in OBSERVE-ONLY
	// mode (records would-exclude, never actually excludes). Read once at
	// startup in initProviderSDK. See provider_bootstrap.go + capability_shadow.go.
	capabilityShadow bool
	// capabilityEnforce is the F2.4 kill-switch (default false): when true, the
	// chat router ACTS on capability eligibility — it DROPS candidates that
	// positively fail the request's required caps (data-backed only; fail-open
	// for missing data; never empties the pool). Reuses the exact F2.3 resolver,
	// so enforce acts on precisely what shadow observed (zero drift). Read once
	// at startup in initProviderSDK. See provider_bootstrap.go + capability_enforce.go.
	capabilityEnforce bool
	// embedderSDK is the F2.5 kill-switch (default false): when false,
	// HandleEmbeddings takes the untouched inline path. When true, the upstream
	// /v1/embeddings request is BUILT by the provider Embedder and executed by
	// the handler, byte-for-byte identical to the inline path. Read once at
	// startup in initProviderSDK. See provider_bootstrap.go.
	embedderSDK bool
	// shadowStats aggregates F2.3 shadow evidence across requests (Option A,
	// observe-only). Written AFTER selection, never read by the routing path.
	// Surfaced read-only via GET /api/capabilities/shadow.
	shadowStats *provider.ShadowAggregator

	oauthMgr *auth.OAuthManager // IDE OAuth session → upstream bearer overlay

	// Multi-account pools: pool_id → MultiAccountLB
	mabMu           sync.RWMutex
	multiAccountLBs map[string]*lb.MultiAccountLB

	// responsesAPI is the Codex Official Layer kill-switch (default false):
	// when false, POST /v1/responses returns 404 (route inert, prod unchanged);
	// when true, M0 returns 501 (scaffolding, not yet implemented). Independent
	// of every other flag. Read once at startup in initProviderSDK. See
	// provider_bootstrap.go + handlers_responses.go. Streaming + tool loop land
	// in M2/M3 (proposals/codex-build-plan.md).
	responsesAPI bool
}

func NewProxyHandler(cfg *config.Config, database *db.DB) *ProxyHandler {
	ph := &ProxyHandler{
		cfg:   cfg,
		db:    database,
		pm:    plugin.NewManager(database.Conn()),
		wm:    webhook.NewManager(database.Conn()),
		quota: quota.NewTracker(database.Conn()),
		client: &http.Client{
			Timeout: 300 * time.Second,
			Transport: &http.Transport{
				MaxIdleConns:          256,
				MaxIdleConnsPerHost:   64,
				MaxConnsPerHost:       128,
				IdleConnTimeout:       180 * time.Second,
				ResponseHeaderTimeout: 30 * time.Second,
				DisableCompression:    true, // prevent Go from auto-decompressing upstream responses
				TLSClientConfig:       &tls.Config{InsecureSkipVerify: false},
			},
		},
	}
	// Rate limiter: per-key requests/min, burst. Defaults 60/30 (unchanged).
	// Override via env for benchmarking / tuning; 0 disables the limiter.
	//
	// The dashboard's Settings → "Rate limiting" toggle (settings.rate_limit_enabled)
	// must be honoured: it was written by the UI and read by NOTHING, so an
	// operator who turned the limiter off still got 429s at 60 req/min. Measured
	// 2026-11-18: five concurrent conversations (≈72 requests) tripped it while
	// the setting said false. An unset/unparseable value keeps the historic
	// default so existing deployments do not silently change behaviour.
	rlPerMin, rlBurst := 60, 30
	if ph.cfg.RateLimitPerMin > 0 {
		rlPerMin = ph.cfg.RateLimitPerMin
	}
	if ph.cfg.RateLimitBurst > 0 {
		rlBurst = ph.cfg.RateLimitBurst
	}
	if database != nil {
		if v, err := database.GetSetting(rateLimitEnabledSettingKey); err == nil {
			if enabled, ok := parseBoolSetting(v); ok && !enabled {
				rlPerMin = 0
			}
		}
	}
	ph.rlEnabled = rlPerMin > 0
	if ph.rlEnabled {
		ph.rl = ratelimit.New(rlPerMin, rlBurst)
	}
	ph.fb = fallback.New(database)
	ph.fb.LoadChains()
	ph.cmb = combo.New()
	if cbJSON, err := database.GetSetting("combos"); err == nil && cbJSON != "" {
		ph.cmb.LoadFromSettings(cbJSON)
	}
	ph.breakers = make(map[string]*circuit.Breaker)
	ph.lb = ph.initLoadBalancer()
	memDataDir := "data"
	if ph.cfg != nil && strings.TrimSpace(ph.cfg.DataDir) != "" {
		memDataDir = ph.cfg.DataDir
	}
	ph.mem = memory.NewAuto(memory.Config{Addr: "", DataDir: memDataDir})

	// Initialize context compressor with default settings
	// These can be overridden via settings if needed
	ph.compressor = compress.New(8000, 6, 8000)

	// Initialize quality filter for multi-shot routing
	qfThreshold := 0.4
	if v, err := database.GetSetting("quality_filter_threshold"); err == nil && v != "" {
		if t, err := strconv.ParseFloat(v, 64); err == nil && t > 0 && t < 1 {
			qfThreshold = t
		}
	}
	ph.qf = quality.New(qfThreshold, quality.Weights{})

	// ML router model pair from settings
	ph.mlr = mlrouter.ModelPair{
		CheapModel:     ph.getSettingFromDB(database, "ml_router_cheap_model", "gpt-4o-mini"),
		ExpensiveModel: ph.getSettingFromDB(database, "ml_router_expensive_model", "gpt-4o"),
		Threshold:      0.5,
	}
	if v, err := database.GetSetting("ml_router_threshold"); err == nil && v != "" {
		if t, err := strconv.ParseFloat(v, 64); err == nil && t > 0 && t < 1 {
			ph.mlr.Threshold = t
		}
	}

	ph.telemetry = newProxyTelemetry()
	ph.shadowSem = make(chan struct{}, 8)
	ph.qualityScores = map[string]connQualityScore{}
	ph.costCalc = cost.NewCalculator()
	if database != nil {
		ph.costTracker = cost.New(database.Conn())
	}
	ph.loadQuotaLimits(database)
	ph.initProviderSDK(database)
	ph.initQoder()
	ph.hydrateExperimentalProviders()
	ph.initMultiAccountPools()
	go ph.prewarmConnectionPool()

	return ph
}

// loadQuotaLimits reads the operator-configured "quota_limits" setting and
// installs per-connection daily token limits into the quota tracker. Without
// this, QuotaTracker.Allow() always returns true (no limit configured) and the
// quota gate in the request loop is a silent no-op. Format (JSON object):
//
//	{ "<connID>": { "max_tokens_per_day": 1000000, "max_tokens_per_month": 0,
//	                "max_requests_per_day": 0, "max_requests_per_month": 0 }, ... }
func (p *ProxyHandler) loadQuotaLimits(database *db.DB) {
	if p.quota == nil {
		return
	}
	raw, err := database.GetSetting("quota_limits")
	if err != nil || raw == "" {
		return
	}
	var limits map[string]struct {
		MaxTokensPerDay     int64 `json:"max_tokens_per_day"`
		MaxTokensPerMonth   int64 `json:"max_tokens_per_month"`
		MaxRequestsPerDay   int64 `json:"max_requests_per_day"`
		MaxRequestsPerMonth int64 `json:"max_requests_per_month"`
	}
	if err := json.Unmarshal([]byte(raw), &limits); err != nil {
		return
	}
	for connID, l := range limits {
		p.quota.SetLimit(connID, &quota.QuotaLimit{
			MaxTokensPerDay:     l.MaxTokensPerDay,
			MaxTokensPerMonth:   l.MaxTokensPerMonth,
			MaxRequestsPerDay:   l.MaxRequestsPerDay,
			MaxRequestsPerMonth: l.MaxRequestsPerMonth,
		})
	}
}

type Connection struct {
	ID            string `json:"id"`
	Name          string `json:"name"`
	BaseURL       string `json:"base_url"`
	APIKey        string `json:"api_key"`
	OAuthProvider string `json:"oauth_provider,omitempty"` // 9router OAuth id: xai, claude, github, ...
	PoolID        string `json:"pool_id,omitempty"`        // multi-account pool group
	Format        string `json:"format"`
	ChatPath      string `json:"chat_path"`
	AuthHeader    string `json:"auth_header"`
	AuthPrefix    string `json:"auth_prefix"`
	IsActive      int    `json:"is_active"`
	Priority      int    `json:"priority"`
	ProviderKind  string `json:"provider_kind"`
	TargetModel   string `json:"target_model,omitempty"`

	// SubscriptionEndsAt is the provider-reported end of the current billing
	// period. Zero when the provider does not report one. Informational for
	// routing order only — see subscription_rotation.go.
	SubscriptionEndsAt time.Time `json:"subscription_ends_at,omitempty"`

	// oauthSessionID identifies the resolved account on this per-request copy.
	// It is never persisted or serialized; 401/403 handling uses it to attribute
	// the rejection to the exact OAuth account that produced it.
	oauthSessionID string
}

func (p *ProxyHandler) getSetting(key, def string) string {
	val, err := p.db.GetSetting(key)
	if err != nil || val == "" {
		return def
	}
	return val
}

// rateLimitEnabledSettingKey is the dashboard Settings → "Rate limiting" toggle.
// The UI has always written it; before this constant nothing in Go read it, so
// disabling the limiter in the dashboard had no effect at all.
const rateLimitEnabledSettingKey = "rate_limit_enabled"

// rateLimitSettingEnabled reports the current toggle value at REQUEST time, so
// flipping it in the dashboard takes effect without a restart. Unset or
// unparseable keeps the historic default (enabled) rather than silently
// removing a protection someone may rely on.
func (p *ProxyHandler) rateLimitSettingEnabled() bool {
	if p.db == nil {
		return true
	}
	v, err := p.db.GetSetting(rateLimitEnabledSettingKey)
	if err != nil {
		return true
	}
	enabled, ok := parseBoolSetting(v)
	if !ok {
		return true
	}
	return enabled
}

// applyRateLimit enforces the per-key then per-IP limits. Returns false when the
// request was rejected (and the response written), true when it may proceed.
//
// Split out of HandleChatCompletions so the toggle can be tested against real
// limiter state instead of by counting HTTP responses from a mock upstream.
func (p *ProxyHandler) applyRateLimit(w http.ResponseWriter, r *http.Request) bool {
	if p.rl == nil || !p.rlEnabled || !p.rateLimitSettingEnabled() {
		return true
	}
	apiKey := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	clientIP := netutil.ClientIP(r)
	rpmOverride := 0
	if policy := virtualKeyPolicyFromContext(r); policy != nil && policy.RPMLimit > 0 {
		rpmOverride = policy.RPMLimit
	}

	allowed, remaining := p.rl.AllowKey(apiKey, rpmOverride)
	if !allowed {
		w.Header().Set("X-RateLimit-Remaining", "0")
		w.Header().Set("Retry-After", "60")
		http.Error(w, `{"error":{"message":"rate limit exceeded","type":"rate_limit"}}`, http.StatusTooManyRequests)
		return false
	}
	w.Header().Set("X-RateLimit-Remaining", fmt.Sprintf("%d", remaining))

	if !p.rl.AllowIP(clientIP) {
		http.Error(w, `{"error":{"message":"rate limit exceeded","type":"rate_limit"}}`, http.StatusTooManyRequests)
		return false
	}
	return true
}

// getSettingFromDB is a static helper that reads a setting from a DB instance.
// Used during initialization before ProxyHandler is fully constructed.
func (p *ProxyHandler) getSettingFromDB(database *db.DB, key, def string) string {
	val, err := database.GetSetting(key)
	if err != nil || val == "" {
		return def
	}
	return val
}

// ReloadSmartRoutingConfig re-reads the smart-routing settings into in-memory
// state so dashboard edits take effect WITHOUT a process restart. It refreshes
// the ML router model pair + threshold and reinstalls quota limits.
func (p *ProxyHandler) ReloadSmartRoutingConfig() {
	cheap := p.getSetting("ml_router_cheap_model", "gpt-4o-mini")
	expensive := p.getSetting("ml_router_expensive_model", "gpt-4o")
	threshold := 0.5
	if v, err := p.db.GetSetting("ml_router_threshold"); err == nil && v != "" {
		if t, err := strconv.ParseFloat(v, 64); err == nil && t > 0 && t < 1 {
			threshold = t
		}
	}
	p.mlrMu.Lock()
	p.mlr.CheapModel = cheap
	p.mlr.ExpensiveModel = expensive
	p.mlr.Threshold = threshold
	p.mlrMu.Unlock()
	p.loadQuotaLimits(p.db)
}

func (p *ProxyHandler) getBreaker(connID string) *circuit.Breaker {
	p.breakerMu.RLock()
	if b, ok := p.breakers[connID]; ok {
		p.breakerMu.RUnlock()
		return b
	}
	p.breakerMu.RUnlock()

	p.breakerMu.Lock()
	defer p.breakerMu.Unlock()
	if b, ok := p.breakers[connID]; ok {
		return b
	}
	b := circuit.New(3, 30*time.Second)
	p.breakers[connID] = b
	return b
}

// initLoadBalancer loads all active connections from the DB and creates a load balancer.
// Default strategy is Priority; can be changed via the "lb_strategy" setting.
func (p *ProxyHandler) initLoadBalancer() *lb.LoadBalancer {
	rows, err := p.db.Conn().Query(`
		SELECT id, priority, is_active
		FROM connections
		WHERE is_active = 1
		ORDER BY priority DESC
	`)
	if err != nil {
		// DB not ready yet, return empty LB
		return lb.New(lb.Priority, nil)
	}
	defer rows.Close()

	var conns []lb.Connection
	for rows.Next() {
		var c lb.Connection
		var isActive int
		if err := rows.Scan(&c.ID, &c.Priority, &isActive); err != nil {
			continue
		}
		c.Active = isActive == 1
		c.Weight = 1 // default weight; override if weight column exists
		conns = append(conns, c)
	}

	// Determine strategy from settings
	strategy := lb.Priority
	if s, err := p.db.GetSetting("lb_strategy"); err == nil && s != "" {
		switch lb.Strategy(s) {
		case lb.Priority, lb.RoundRobin, lb.LeastLatency, lb.Weighted, lb.Random:
			strategy = lb.Strategy(s)
		}
	}

	return lb.New(strategy, conns)
}

// UpdateLoadBalancerConnections refreshes the LB connection list from the DB.
// Call this after connections are added/removed/modified.
func (p *ProxyHandler) UpdateLoadBalancerConnections() {
	conns, err := p.loadLBConnections()
	if err != nil || len(conns) == 0 {
		return
	}
	p.lb.UpdateConnections(conns)
}

// loadLBConnections loads connections from the DB for the load balancer.
func (p *ProxyHandler) loadLBConnections() ([]lb.Connection, error) {
	rows, err := p.db.Conn().Query(`
		SELECT id, priority, is_active
		FROM connections
		WHERE is_active = 1
		ORDER BY priority DESC
	`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var conns []lb.Connection
	for rows.Next() {
		var c lb.Connection
		var isActive int
		if err := rows.Scan(&c.ID, &c.Priority, &isActive); err != nil {
			continue
		}
		c.Active = isActive == 1
		c.Weight = 1
		conns = append(conns, c)
	}
	return conns, nil
}

func (p *ProxyHandler) HandleChatCompletions(w http.ResponseWriter, r *http.Request) {
	defer func() {
		if rec := recover(); rec != nil {
			fmt.Fprintf(os.Stderr, "PANIC in HandleChatCompletions: %v\n", rec)
			buf := make([]byte, 4096)
			n := runtime.Stack(buf, false)
			fmt.Fprintf(os.Stderr, "Stack trace:\n%s\n", buf[:n])
			http.Error(w, fmt.Sprintf(`{"error":"internal server error: %v"}`, rec), http.StatusInternalServerError)
		}
	}()
	start := time.Now()
	// keyID is the dashboard API key that carried this request ("" for master
	// key / dashboard JWT traffic). Captured once here so every log row written
	// across the retry, hedge, and fallback paths attributes the turn to the same
	// key — the request cannot change key mid-flight, and re-reading the context
	// at each call site would invite one path silently forgetting it.
	keyID := apiKeyIDFromContext(r)

	const maxProxyRequestBytes = 32 << 20 // 32 MiB request body cap
	r.Body = http.MaxBytesReader(w, r.Body, maxProxyRequestBytes)
	body, err := io.ReadAll(r.Body)
	if err != nil {
		if strings.Contains(err.Error(), "request body too large") {
			http.Error(w, `{"error":"request body too large"}`, http.StatusRequestEntityTooLarge)
			return
		}
		http.Error(w, `{"error":"failed to read request body"}`, http.StatusBadRequest)
		return
	}
	defer r.Body.Close()

	var req map[string]any
	if err := json.Unmarshal(body, &req); err != nil {
		http.Error(w, `{"error":"invalid JSON body"}`, http.StatusBadRequest)
		return
	}

	model, _ := req["model"].(string)
	if model == "" {
		http.Error(w, `{"error":"model is required"}`, http.StatusBadRequest)
		return
	}

	// Enforce per-key virtual API key policy (model allowlist & telemetry header).
	if policy := virtualKeyPolicyFromContext(r); policy != nil {
		if policy.ID != "" {
			w.Header().Set("X-Lintasan-Key-ID", policy.ID)
		}
		if !policy.AllowsModel(model) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusForbidden)
			json.NewEncoder(w).Encode(map[string]any{
				"error": map[string]any{
					"message": fmt.Sprintf("model %q is not permitted for this API key", model),
					"type":    "permission_error",
				},
			})
			return
		}
	}

	stream, _ := req["stream"].(bool)
	messages, _ := req["messages"].([]any)
	taskClass := classifyTask(model, messages)
	routeProfile := pickRouteProfile(taskClass, r.Header.Get("User-Agent"))

	// ML routing (Gap #1): when the caller targets the ML sentinel model
	// ("ml-auto"/"smart") or the operator enables ml_router_enabled globally,
	// pick cheap-vs-expensive from the 15-feature complexity score instead of
	// the literal model. Header X-Lintasan-ML-Tier records the decision.
	if mlModel, tier, ok := p.applyMLRouting(model, messages); ok {
		w.Header().Set("X-Lintasan-ML-Tier", tier)
		w.Header().Set("X-Lintasan-ML-Model", mlModel)
		model = mlModel
		req["model"] = mlModel
	}

	directMode := p.isDirectEquivalentMode(r)
	modeLabel := "intelligent"
	if directMode {
		modeLabel = "direct-equivalent"
	}
	w.Header().Set("X-Lintasan-Task-Class", taskClass)
	w.Header().Set("X-Lintasan-Route-Profile", routeProfile)
	w.Header().Set("X-Lintasan-Mode", modeLabel)

	if deduped, removed := dedupMessages(messages); removed > 0 {
		messages = deduped
		req["messages"] = deduped
		w.Header().Set("X-Lintasan-Deduped", fmt.Sprintf("%d", removed))
	}
	p.applyTaskBudgetGuardrail(req, taskClass)

	// Rate Limiter — must execute before any reflection / upstream work.
	if p.rl != nil {
		if !p.applyRateLimit(w, r) {
			return
		}
	}

	// Input Guardrails (opt-in via settings.guardrails_enabled="true").
	// Modes: "shadow" (default, flag header only), "block" (400 rejection),
	// "redact" (replace PII spans in user messages before forwarding upstream).
	if !directMode && p.getSetting("guardrails_enabled", "false") == "true" {
		mode := strings.ToLower(strings.TrimSpace(p.getSetting("guardrails_mode", "shadow")))
		gCfg := guard.DefaultGuardConfig()
		var allViolations []guard.Violation
		for i, rawMsg := range messages {
			m, ok := rawMsg.(map[string]any)
			if !ok {
				continue
			}
			role, _ := m["role"].(string)
			content, isStr := m["content"].(string)
			if !isStr || content == "" || role == "assistant" {
				continue
			}
			vs := guard.Check(content, gCfg)
			if len(vs) > 0 {
				allViolations = append(allViolations, vs...)
				if mode == "redact" {
					m["content"] = guard.RedactPII(content)
					messages[i] = m
				}
			}
		}
		if len(allViolations) > 0 {
			w.Header().Set("X-Lintasan-Guardrail", "flagged")
			if mode == "block" {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusBadRequest)
				json.NewEncoder(w).Encode(map[string]any{
					"error": map[string]any{
						"message":    "request blocked by guardrails",
						"type":       "guardrail_blocked",
						"violations": allViolations,
					},
				})
				return
			}
			if mode == "redact" {
				req["messages"] = messages
				if updated, merr := json.Marshal(req); merr == nil {
					body = updated
				}
				w.Header().Set("X-Lintasan-Guardrail", "redacted")
			}
		}
	}

	// P7.4 Self-Review Loop — triggered by X-Lintasan-Reflect header
	// Must be BEFORE any upstream call so the reflect loop owns the full request flow
	if reflectHeader := r.Header.Get("X-Lintasan-Reflect"); reflectHeader != "" {
		maxTokens := 4096
		if mt, ok := req["max_tokens"].(float64); ok && mt > 0 {
			maxTokens = int(mt)
		}
		p.handleReflectLoop(r, model, messages, maxTokens, w)
		return
	}

	// Global max_tokens floor — only when not in direct-equivalent mode.
	if !directMode {
		if mt, ok := req["max_tokens"].(float64); !ok || mt < 1024 {
			req["max_tokens"] = 1024.0
		}
	}

	// Optimizer
	if !directMode && p.getSetting("prompt_optimizer_enabled", "false") == "true" {
		msgs, saved := optimizer.OptimizeMessages(messages)
		req["messages"] = msgs
		_ = saved
	}

	// Vector Memory — Prompt Injection
	// Search for similar past successes and inject as system context.
	// Gated by memory_injection_enabled (default false): the search runs on
	// EVERY request when the store is reachable and is a measured hot-path cost,
	// so it must be opt-in rather than implicitly on whenever Redis is up.
	var injectedMemories []memory.Memory
	if !directMode && p.getSetting("memory_injection_enabled", "false") == "true" && p.mem != nil && p.mem.Available() {
		promptText := buildPromptText(messages)
		if promptText != "" {
			queryEmb := memory.Embed(promptText)
			results, searchErr := p.mem.Store.Search(queryEmb, 3)
			if searchErr == nil {
				for _, m := range results {
					if m.Similarity > 0.75 {
						injectedMemories = append(injectedMemories, m)
					}
				}
				if len(injectedMemories) > 0 {
					// Inject context as a system message
					ctxLines := []string{"[Memory context from past Lintasan completions]"}
					for _, m := range injectedMemories {
						ctxLines = append(ctxLines, fmt.Sprintf("- %s (similarity: %.2f)", truncate(m.Text, 200), m.Similarity))
					}
					ctxMsg := map[string]any{"role": "system", "content": strings.Join(ctxLines, "\n")}
					msgs, ok := req["messages"].([]any)
					if !ok {
						msgs = []any{}
					}
					// Insert at position 0 so it comes before user messages
					req["messages"] = append([]any{ctxMsg}, msgs...)
				}
			}
		}
	}

	// Master cache setting: check directMode, client Cache-Control/Pragma, and master cache_enabled setting.
	clientNoCache := strings.Contains(strings.ToLower(r.Header.Get("Cache-Control")), "no-cache") ||
		strings.Contains(strings.ToLower(r.Header.Get("Pragma")), "no-cache")
	globalCacheEnabled := !directMode && !clientNoCache && p.getSetting("cache_enabled", "true") == "true"

	// Params that participate in the cache key. Built once from the whole
	// request so tools/tool_choice/response_format/stop/seed et al are covered.
	cacheParams := cacheParamsFromRequest(req)

	// Exact Hash Cache (fastest — check before semantic; non-stream only)
	exactCacheEnabled := globalCacheEnabled && p.getSetting("exact_cache_enabled", "true") == "true"
	if exactCacheEnabled && !stream {
		if respBody, ok := cache.GetExactMatch(p.db.Conn(), model, messages, cacheParams); ok {
			metrics.CacheHit()
			inTok, outTok, _ := extractUsageFromJSON([]byte(respBody))
			if inTok == 0 {
				inTok = len(body) / 4
			}
			if outTok == 0 {
				outTok = len(respBody) / 4
			}
			if p.costTracker != nil && p.costCalc != nil {
				sav := p.costCalc.CalculateCacheSavings(model, inTok, outTok)
				if sav.SavingsUSD > 0 {
					p.costTracker.RecordSavings(cost.SavingsEntry{
						Category:       string(cost.SavingsCache),
						Model:          model,
						OriginalModel:  model,
						InputTokens:    inTok,
						OutputTokens:   outTok,
						OriginalCost:   sav.OriginalCost,
						ActualCost:     0,
						SavingsUSD:     sav.SavingsUSD,
						SavingsPercent: 100,
						ConnectionID:   "exact-cache",
					})
				}
			}
			p.logRequest(model, "exact-cache", "cache", "", 200, time.Since(start).Milliseconds(), inTok, outTok, true, "", taskClass, modeLabel, keyID)
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("X-Cache", "HIT")
			w.Header().Set("X-Lintasan-Cache", "EXACT-HIT")
			w.Write([]byte(respBody))
			return
		}
	}

	// Stream Cache (check for streaming requests)
	streamCacheEnabled := globalCacheEnabled && p.getSetting("stream_cache_enabled", "false") == "true"
	if stream && streamCacheEnabled && !cacheRequestNeedsStrictKey(req) {
		if chunks, totalTokens, ok := cache.GetStreamMatch(p.db.Conn(), model, messages); ok {
			if p.costTracker != nil && p.costCalc != nil {
				sav := p.costCalc.CalculateCacheSavings(model, len(body)/4, totalTokens)
				if sav.SavingsUSD > 0 {
					p.costTracker.RecordSavings(cost.SavingsEntry{
						Category:       string(cost.SavingsCache),
						Model:          model,
						OriginalModel:  model,
						InputTokens:    len(body) / 4,
						OutputTokens:   totalTokens,
						OriginalCost:   sav.OriginalCost,
						ActualCost:     0,
						SavingsUSD:     sav.SavingsUSD,
						SavingsPercent: 100,
						ConnectionID:   "stream-cache",
					})
				}
			}
			p.logRequest(model, "stream-cache", "cache", "", 200, time.Since(start).Milliseconds(), 0, totalTokens, true, "", taskClass, modeLabel, keyID)
			w.Header().Set("X-Cache", "HIT")
			w.Header().Set("X-Lintasan-Cache", "STREAM-HIT")
			cache.ReplayStream(w, chunks)
			return
		}
	}

	// Semantic Cache (OFF by default — only when explicitly enabled with strict threshold)
	semanticEnabled := globalCacheEnabled && p.getSetting("semantic_cache_enabled", "false") == "true"
	if semanticEnabled {
		if respBody, score, ok := cache.GetSemanticMatch(p.db.Conn(), model, messages, 0.92, cacheParams); ok {
			metrics.CacheHit()
			inTok, outTok, _ := extractUsageFromJSON([]byte(respBody))
			if inTok == 0 {
				inTok = len(body) / 4
			}
			if outTok == 0 {
				outTok = len(respBody) / 4
			}
			if p.costTracker != nil && p.costCalc != nil {
				sav := p.costCalc.CalculateCacheSavings(model, inTok, outTok)
				if sav.SavingsUSD > 0 {
					p.costTracker.RecordSavings(cost.SavingsEntry{
						Category:       string(cost.SavingsCache),
						Model:          model,
						OriginalModel:  model,
						InputTokens:    inTok,
						OutputTokens:   outTok,
						OriginalCost:   sav.OriginalCost,
						ActualCost:     0,
						SavingsUSD:     sav.SavingsUSD,
						SavingsPercent: 100,
						ConnectionID:   "semantic-cache",
					})
				}
			}
			p.logRequest(model, "semantic-cache", "cache", "", 200, time.Since(start).Milliseconds(), inTok, outTok, true, fmt.Sprintf("score=%.3f", score), taskClass, modeLabel, keyID)

			if stream {
				w.Header().Set("Content-Type", "text/event-stream")
				w.Header().Set("Cache-Control", "no-cache")
				w.Header().Set("Connection", "keep-alive")
				w.Header().Set("X-Cache", "HIT")
				w.Header().Set("X-Lintasan-Cache", "SEMANTIC-HIT")
				w.WriteHeader(200)

				// Emit spec-compliant OpenAI SSE delta frames instead of raw non-stream JSON.
				w.Write(completionJSONToSSEFrames(model, []byte(respBody)))

				if flusher, ok := w.(http.Flusher); ok {
					flusher.Flush()
				}
			} else {
				w.Header().Set("Content-Type", "application/json")
				w.Header().Set("X-Cache", "HIT")
				w.Header().Set("X-Lintasan-Cache", "SEMANTIC-HIT")
				w.Write([]byte(respBody))
			}
			return
		}
	}

	// Cache miss: the request was cache-eligible (exact and/or semantic cache
	// was enabled) but fell through every cache check to an upstream call.
	// Recorded exactly once here, the single point all cache-eligible misses
	// funnel through. A request that bypassed caching entirely (direct mode or
	// both caches disabled) is NOT a miss and must not inflate the denominator.
	if exactCacheEnabled || semanticEnabled || streamCacheEnabled {
		metrics.CacheMiss()
		w.Header().Set("X-Cache", "MISS")
	} else if clientNoCache {
		w.Header().Set("X-Cache", "BYPASS")
	}

	// --- Experimental Provider interception (R2) ------------------------------
	// BEFORE normal routing: check for an explicit experimental opt-in signal.
	// If present, resolve + execute via the Agent interface and return. The
	// normal resolveRoute path is NEVER reached for experimental requests.
	// Membrane: the handler uses the explicit experimental door, never
	// ResolveRoutable. Official routing is byte-for-byte unchanged.
	if p.handleExperimentalRoute(w, r, model, req, body) {
		return
	}

	candidates, resolvedModel, comboName, err := p.resolveRoute(model)
	if err != nil || len(candidates) == 0 {
		http.Error(w, fmt.Sprintf(`{"error":"no route found for model %s"}`, model), http.StatusNotFound)
		return
	}

	// A connection wired to an OAuth provider with no static key and no mintable
	// token cannot answer: the upstream would 401 with no credentials at all.
	// Dropped BEFORE the load-balancer pick so a dead account cannot win it.
	// Applied here (every request, every route kind) as well as in the
	// catalogue, because advertising and routing must agree — the outage of
	// 2026-12-26 was exactly that disagreement.
	candidates, credentialless := p.dropCredentiallessOAuth(candidates)
	if len(candidates) == 0 && len(credentialless) > 0 {
		// findConnectionForModel returns exactly ONE connection (ORDER BY priority
		// DESC LIMIT 1), so dropping the dead winner can leave the list empty even
		// when another provider serves the very same model. Widen to the untried
		// accounts first — this is the same helper the 401/403 failover path uses,
		// with the same untried-ids guard, and it applies the credential rule
		// itself. Only when nothing is left does the request fail, and then it
		// fails with the real reason.
		candidates = p.findAlternateConnectionsForModel(model, credentialless)
	}
	if len(candidates) == 0 {
		// Every route for this model is an OAuth connection with no credential.
		// Say that, with the required action — the alternative is a 404 "no
		// route" for a model that IS wired, which is the class of lie this
		// whole change exists to remove.
		lastErr := fmt.Sprintf("no usable OAuth credential for model %s (connection %s needs a sign-in)",
			model, strings.Join(credentialless, ","))
		p.logRequest(model, strings.Join(credentialless, ","), "", "", http.StatusUnauthorized, 0, 0, 0, false, lastErr, taskClass, modeLabel, apiKeyIDFromContext(r))
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnauthorized)
		fmt.Fprintf(w, `{"error":{"message":"all routes failed","details":%q,"code":%q}}`,
			lastErr, antigravityReauthCode)
		return
	}

	// Use load balancer to pick best connection from candidates (only for single model routes, not combos)
	if comboName == "" {
		if lbConn, lbErr := p.lb.Pick(); lbErr == nil && lbConn != nil {
			for i, c := range candidates {
				if c.ID == lbConn.ID {
					if i > 0 {
						candidates[0], candidates[i] = candidates[i], candidates[0]
					}
					break
				}
			}
		}
		candidates = p.reorderCandidatesForTask(candidates, taskClass, routeProfile)
	}

	// Spend-expiring-first rotation. Applied AFTER the load-balancer pick and the
	// task-class reorder so it re-weights them rather than being overwritten by
	// them, and BEFORE the breaker walk so the ordering is what the request loop
	// actually iterates. It only reorders — every candidate stays available.
	candidates = p.orderCandidatesByExpiry(candidates)

	// Record what the router considered the primary account. Re-resolution on a
	// backoff retry pass replaces the candidate list, and without this the widened
	// list from resolveRoute would come back and be appended a second time.
	primaryCandidateID := ""
	if len(candidates) > 0 {
		primaryCandidateID = candidates[0].ID
	}

	// F2.3 capability shadow routing (observe-only, flag-gated, default OFF).
	// When enabled, evaluate whether each candidate would satisfy the request's
	// required capabilities and RECORD the result. This NEVER mutates, reorders,
	// or filters `candidates` — selection below is byte-identical regardless.
	// Enforcement (dropping non-satisfying candidates) is F2.4, gated separately.
	p.runCapabilityShadow(w, req, resolvedModel, stream, candidates)

	// F2.4 capability ENFORCEMENT (act, flag-gated, default OFF). When enabled,
	// drop candidates that positively fail the request's required capabilities
	// (data-backed only; fail-open for missing data; never empties the pool).
	// Reuses the EXACT F2.3 resolver, so it acts on precisely what the shadow
	// hook above observed. Flag OFF → returns `candidates` unchanged (byte-
	// identical legacy/shadow). Enforcement only narrows + preserves order.
	candidates = p.applyCapabilityEnforcement(w, req, resolvedModel, stream, candidates)
	if len(candidates) == 0 {
		// Defensive: the facade's R3 guard guarantees this never happens, but if
		// a future change ever broke that invariant, fail-open to a no-route error
		// rather than panic on an empty pool below.
		http.Error(w, fmt.Sprintf(`{"error":"no eligible route for model %s"}`, model), http.StatusNotFound)
		return
	}

	if len(candidates) > 1 {
		if sla, ok := parseAdaptiveSLA(r, p.getSetting("adaptive_routing_enabled", "false") == "true"); ok {
			candidates = p.rankCandidatesAdaptive(candidates, sla, resolvedModel)
			w.Header().Set("X-Lintasan-Adaptive-Goal", string(sla.Goal))
		}
	}

	if len(candidates) > 0 && candidates[0].TargetModel != "" {
		resolvedModel = candidates[0].TargetModel
	}
	req["model"] = resolvedModel
	body, _ = json.Marshal(req)

	// Plugin pre-request hook: transform request body before upstream
	if p.pm != nil {
		if transformedBody, err := p.pm.ExecuteRequestHook(r.Context(), comboName, resolvedModel, body); err != nil {
			fmt.Fprintf(os.Stderr, "plugin pre-request error: %v\n", err)
		} else {
			body = transformedBody
		}
	}

	// Context compression: compress messages if token count exceeds threshold
	var compressionStats compress.Stats
	compressionEnabled := p.getSetting("context_compression_enabled", "true") == "true"
	if compressionEnabled && p.compressor != nil {
		// Re-parse body to get messages
		var compressReq map[string]any
		if err := json.Unmarshal(body, &compressReq); err == nil {
			if messages, ok := compressReq["messages"].([]any); ok {
				// Convert []any to []map[string]any
				msgs := make([]map[string]any, 0, len(messages))
				for _, m := range messages {
					if msgMap, ok := m.(map[string]any); ok {
						msgs = append(msgs, msgMap)
					}
				}

				compressed, stats := p.compressor.Compress(msgs)
				compressionStats = stats

				if stats.WasCompressed {
					// Update messages in request
					anyMsgs := make([]any, len(compressed))
					for i, m := range compressed {
						anyMsgs[i] = m
					}
					compressReq["messages"] = anyMsgs
					body, _ = json.Marshal(compressReq)

					fmt.Fprintf(os.Stderr, "Context compressed: %d -> %d tokens (%.1f%% reduction, %d -> %d messages)\n",
						stats.OriginalTokens, stats.CompressedTokens,
						stats.CompressionRatio*100, stats.MessagesBefore, stats.MessagesAfter)
				}
			}
		}
	}

	if p.shouldHedge(stream, directMode || comboName != "", candidates) {
		if hedgeConn, hedgeResp, hedgeCleanup, hedgeErr := p.doHedgedUpstream(r, candidates, body); hedgeErr == nil && hedgeResp != nil {
			defer hedgeCleanup()
			defer hedgeResp.Body.Close()
			w.Header().Set("X-Lintasan-Hedge", "hit")
			for k, v := range hedgeResp.Header {
				for _, vv := range v {
					w.Header().Add(k, vv)
				}
			}
			// AFTER the upstream copy above: Set overwrites, so a provider
			// echoing our own header name can't stack onto ours.
			setProviderHeaders(w.Header(), hedgeConn.ID, hedgeConn.Name)
			if compressionStats.WasCompressed {
				w.Header().Set("X-Lintasan-Compressed", "true")
				w.Header().Set("X-Lintasan-Original-Tokens", fmt.Sprintf("%d", compressionStats.OriginalTokens))
				w.Header().Set("X-Lintasan-Compressed-Tokens", fmt.Sprintf("%d", compressionStats.CompressedTokens))
				w.Header().Set("X-Lintasan-Compression-Ratio", fmt.Sprintf("%.2f", compressionStats.CompressionRatio))
				w.Header().Set("X-Lintasan-Messages-Before", fmt.Sprintf("%d", compressionStats.MessagesBefore))
				w.Header().Set("X-Lintasan-Messages-After", fmt.Sprintf("%d", compressionStats.MessagesAfter))
			}
			var tokensIn, tokensOut int
			if ct := hedgeResp.Header.Get("x-tokens-input"); ct != "" {
				fmt.Sscanf(ct, "%d", &tokensIn)
			}
			if ct := hedgeResp.Header.Get("x-tokens-output"); ct != "" {
				fmt.Sscanf(ct, "%d", &tokensOut)
			}
			b, _ := io.ReadAll(hedgeResp.Body)
			if p.pm != nil {
				if transformedResp, err := p.pm.ExecuteResponseHook(r.Context(), hedgeConn.ID, resolvedModel, b); err == nil {
					b = transformedResp
				}
			}
			if hedgeConn.Format == "commandcode" && hedgeResp.StatusCode >= 200 && hedgeResp.StatusCode < 300 {
				b = translateCCAlphaToOpenAI(b)
			}
			b = reasoning.ExtractReasoningContent(b)
			b = normalizeOpenAIResponseBody(b)
			if uIn, uOut, _ := extractUsageFromJSON(b); uIn > 0 || uOut > 0 {
				if tokensIn == 0 && uIn > 0 {
					tokensIn = uIn
				}
				if tokensOut == 0 && uOut > 0 {
					tokensOut = uOut
				}
			}
			if tokensOut == 0 {
				tokensOut = len(b) / 4
			}
			if tokensIn == 0 {
				tokensIn = len(body) / 4
			}
			if hedgeResp.StatusCode == 200 {
				quota.RecordQuota(p.db.Conn(), hedgeConn.ID, tokensIn+tokensOut)
				if p.costTracker != nil {
					p.costTracker.Record(resolvedModel, hedgeConn.ID, tokensIn, tokensOut)
				}
				if p.wm != nil {
					p.wm.Fire("request.success", map[string]interface{}{
						"model":  resolvedModel,
						"status": hedgeResp.StatusCode,
					})
				}
			}
			w.WriteHeader(hedgeResp.StatusCode)
			w.Write(b)
			p.logRequest(resolvedModel, hedgeConn.ID, hedgeConn.Name, hedgeConn.oauthSessionID, hedgeResp.StatusCode, time.Since(start).Milliseconds(), tokensIn, tokensOut, false, "", taskClass, modeLabel, keyID)
			p.emitGenAISpan(r, start, hedgeConn.Name, model, resolvedModel, hedgeResp.StatusCode, tokensIn, tokensOut, 0, 0, false, false, "")
			if exactCacheEnabled && !stream && hedgeResp.StatusCode == 200 {
				params := cacheParamsFromRequest(req)
				_ = cache.SaveExactMatch(p.db.Conn(), model, messages, params, string(b), tokensIn, tokensOut, 3600)
			}
			if semanticEnabled && hedgeResp.StatusCode == 200 && !cacheRequestNeedsStrictKey(req) {
				cache.SaveSemanticMatch(p.db.Conn(), model, messages, string(b), 3600)
			}
			p.autoIndex(r, model, messages, string(b), tokensIn, tokensOut)
			return
		} else if hedgeErr != nil {
			w.Header().Set("X-Lintasan-Hedge", "miss")
		}
	}

	// Widen to the other accounts serving this model, applied AFTER the hedge
	// decision.
	//
	// Two invariants this must respect, both pinned by existing tests:
	//
	//  1. A COMBO is an explicit pin. When comboName != "" the operator chose that
	//     exact provider/model (or provider scope); widening would let a pinned
	//     route silently answer from an account it was never pinned to, which
	//     breaks the pin's meaning and its cost model. This is the same rule the
	//     401/403 failover path already follows.
	//  2. Widening before shouldHedge() makes plain model routes multi-candidate,
	//     so the hedge fires on routes that never hedged and bills two accounts
	//     per completion (measured on staging). Hence: after the hedge decision.
	//
	// This is NOT gated on subscription_rotation_enabled. Availability and order
	// are different questions: the setting chooses WHICH account to spend first,
	// it must never decide whether a fallback account exists at all. Gating both
	// on one flag produced a real regression — with rotation off, a spent primary
	// was tripped by the credit classifier and, having no sibling candidate, the
	// route answered 503 for every later request (reproduced on staging).
	if comboName == "" && !p.shouldHedge(stream, directMode, candidates) {
		candidates = p.widenCandidatesForRotation(candidates, resolvedModel)
	}

	var lastErr string
	var lastStatusCode int

	// maxRetryAfter carries the largest upstream backoff hint seen during this
	// request. It is updated by the stream-failure path when a Qoder queue state
	// arrives, and is surfaced as a Retry-After header when no route answers.
	var maxRetryAfter int

	// --- Upstream backoff retry passes (A+D, 2026-09-30) ---------------------
	// When every candidate reported a backoff hint (upstream asked us to wait),
	// honour it up to N passes before giving up. Applied generically to every
	// provider: the trigger is a backoff hint, not a provider-specific code.
	// Caps: perPassWaitCap bounds a single wait, totalBackoffBudget bounds the
	// whole request. Vars (not consts) so tests can shrink them.
	retryPassesLeft := maxBackoffRetryPasses
	backoffBudgetLeft := totalBackoffBudget
	deadline := time.Now().Add(totalBackoffBudget)

retryPass:
	for attempt := 0; attempt <= maxBackoffRetryPasses; attempt++ {
		if attempt > 0 {
			if retryPassesLeft <= 0 || backoffBudgetLeft <= 0 || maxRetryAfter <= 0 {
				break retryPass
			}
			wait := time.Duration(maxRetryAfter) * time.Second
			if wait > perPassWaitCap {
				wait = perPassWaitCap
			}
			if wait > backoffBudgetLeft {
				wait = backoffBudgetLeft
			}
			// Wait, but bail out the moment the client goes away. A departed
			// client must not keep slots or budget occupied.
			select {
			case <-r.Context().Done():
				// Client gone during backoff: stop retrying, no error to
				// report, breaker untouched (cancel is not upstream failure).
				return
			case <-time.After(wait):
			}
			retryPassesLeft--
			backoffBudgetLeft -= wait
			maxRetryAfter = 0 // fresh hint collection on the next pass
			// Re-resolve the pool: account states may have changed while we
			// waited — a queued account may have drained, a healthy one may
			// have filled. Stale candidates would waste the next pass.
			fresh, freshModel, freshCombo, rerr := p.resolveRoute(model)
			if rerr != nil || len(fresh) == 0 {
				break retryPass
			}
			// Same eligibility rule as the first pass: a fresh resolution must not
			// resurrect a connection that cannot authenticate.
			fresh = p.filterCredentiallessOAuth(fresh)
			if freshCombo != "" && freshCombo != comboName {
				// Combo definition changed mid-request; keep the original
				// resolution to avoid surprising route swaps.
				break retryPass
			}
			_ = freshModel
			// Take only the PRIMARY account from the fresh resolution.
			//
			// resolveRoute now widens to every account serving the model (that is
			// what makes expiry rotation possible), but the loop below widens again
			// on failure via findAlternateConnectionsForModel using the ids it has
			// already tried. Adopting the whole fresh list would double every
			// candidate: the widened copy iterated once here, then the same accounts
			// appended again when the last one fails. Restoring just the primary
			// keeps the invariant "candidates holds what this pass will try" and
			// leaves account discovery to the path that tracks tried ids.
			narrowed := fresh[:1]
			if primaryCandidateID != "" {
				for _, c := range fresh {
					if c.ID == primaryCandidateID {
						narrowed = []*Connection{c}
						break
					}
				}
			}
			candidates = narrowed
		}
		// NOTE: index loop, not "for i, conn := range candidates". The range form
		// evaluates len(candidates) ONCE at loop start, so appending a candidate
		// mid-loop (the auth-failover below, and the circuit-open connection
		// fallback) would never actually iterate to it — the appended candidate is
		// silently dropped. Re-checking len each iteration lets those appends work.
		for i := 0; i < len(candidates); i++ {
			// CLIENT-GONE GUARD (load-bearing: unbounded attempts without it).
			//
			// `auto` used to resolve to ONE model per connection, so a handful of
			// candidates. Task 6 made every (connection, model) pair its own
			// candidate: 2,424 of them on the production catalogue. Without this
			// guard a client that went away mid-request kept the loop firing
			// upstream at all 2,424 candidates; each attempt then failed against
			// a dead context and was logged as 502 "context canceled". Measured
			// on v0.29.3-326-g79bfae2: ONE cancelled client request wrote 2,424
			// request_logs rows (69x the previous release's 35). That is not just
			// wasted work — model_health reads the last 20 rows per
			// (connection, model) and marks a model dead below a 0.2 success
			// rate, so three such bursts declared 2,410 of 2,461 pairs dead,
			// including a model that was answering 200 seconds earlier.
			//
			// A departed client must not keep slots, budget, or the log busy.
			// Cancellation is not an upstream failure, so no log row and no
			// breaker failure: the breaker-release already lives in
			// failureUnlessClientGone, which the error paths still call for the
			// attempt in flight when the client goes away.
			if r.Context().Err() != nil {
				p.autoDebugf("client gone before attempt=%d/%d; stopping auto fallback", i+1, len(candidates))
				return
			}
			conn := candidates[i]

			// PER-ATTEMPT MODEL (Task 6). Each candidate may carry its own
			// TargetModel — that is how `auto*` routes now offer several models
			// per connection. Everything below (circuit-breaker and quota log
			// rows, the upstream body, the 401/502/429 attribution) must use
			// THIS attempt's model, not the request-wide resolvedModel: a log row
			// naming another candidate's model poisons per-model health, and
			// per-model health is what ranks the next request.
			attemptModel := resolvedModel
			if conn.TargetModel != "" {
				attemptModel = conn.TargetModel
			}
			p.autoDebugf("attempt=%d/%d conn=%s model=%s (requested=%s)",
				i+1, len(candidates), conn.ID, attemptModel, resolvedModel)

			// Circuit breaker check
			breaker := p.getBreaker(conn.ID)
			// A PARKED breaker is an account-level stop (spent credits, expired
			// allowance) that we already paid an upstream call to learn. Skip it
			// SILENTLY: no attempt, no log row, no breaker-failure noise. Logging
			// one 503 per parked account per request is what turned 4 spent
			// accounts into a steady flood of 503 rows (measured 2026-12-15:
			// 133 rows per account per 30 minutes) and it told the operator
			// nothing the park had not already established.
			if breaker.Parked() {
				lastErr = fmt.Sprintf("all accounts for %s are out of credits (parked)", attemptModel)
				lastStatusCode = http.StatusServiceUnavailable
				continue
			}
			if !breaker.Allow() {
				lastErr = fmt.Sprintf("circuit breaker open for %s", conn.ID)
				lastStatusCode = 503
				p.logRequest(attemptModel, conn.ID, conn.Name, conn.oauthSessionID, 503, time.Since(start).Milliseconds(), 0, 0, false, lastErr, taskClass, modeLabel, keyID)
				if p.fb != nil {
					p.fb.RecordEvent(attemptModel, "", fallback.ReasonCircuit, 503)
				}
				// Connection fallback chains are model-wide operator routes. A combo is
				// already an explicit request-lifetime scope (exact connection or
				// provider pool), so expanding its candidates here could escape that
				// scope when the selected connection's circuit is open.
				if comboName == "" {
					fallbackConns := p.fb.GetConnFallback(conn.ID)
					for _, fbID := range fallbackConns {
						fbConn, err := p.findConnectionByID(fbID)
						if err != nil {
							continue
						}
						candidates = append(candidates, fbConn)
					}
				}
				continue
			}

			// Quota gating (Gap #3): skip a connection whose daily token budget is
			// already exhausted, BEFORE spending an upstream call on it. Allow()
			// returns true when the connection has no configured limit, so this is a
			// no-op until an operator sets a quota limit for the connection.
			// estTokens uses the real cl100k tokenizer (char/4 fallback) rather than
			// a raw byte/4 guess, so the gate matches actual usage more closely.
			estTokens := tokencount.CountMessages(messages)
			if estTokens == 0 {
				estTokens = len(body) / 4
			}
			if p.quota != nil && !p.quota.Allow(conn.ID, estTokens) {
				lastErr = fmt.Sprintf("quota exhausted for %s", conn.ID)
				lastStatusCode = 429
				p.logRequest(attemptModel, conn.ID, conn.Name, conn.oauthSessionID, 429, time.Since(start).Milliseconds(), 0, 0, false, lastErr, taskClass, modeLabel, keyID)
				if p.fb != nil {
					p.fb.RecordEvent(attemptModel, "", fallback.Reason429, 429)
				}
				w.Header().Set("X-Lintasan-Quota-Skip", conn.ID)
				continue
			}

			// Target model override for combos and heterogeneous model fallbacks
			candidateBody := body
			candidateModel := attemptModel
			if conn.TargetModel != "" && conn.TargetModel != resolvedModel {
				candidateModel = conn.TargetModel
				reqCopy := make(map[string]any, len(req))
				for k, v := range req {
					reqCopy[k] = v
				}
				reqCopy["model"] = candidateModel
				if mb, err := json.Marshal(reqCopy); err == nil {
					candidateBody = mb
				}
			}

			// Retry wrapper around upstream call
			var resp *http.Response
			var poolAccountID string
			var usedConn *Connection
			retryErr := retry.Do(r.Context(), retry.DefaultConfig(), func() (bool, error) {
				var err error
				// Multi-account pool: pick account and inject into a copy
				retryConn := conn
				if conn.PoolID != "" {
					var pickedKey string
					pickedKey, poolAccountID = p.pickMultiAccountAPIKey(conn.PoolID, retryConn.APIKey)
					cpy := *retryConn
					cpy.APIKey = pickedKey
					retryConn = &cpy
				}
				// Resolve OAuth credentials on the per-attempt copy so the log
				// rows below can attribute this attempt to the exact session
				// that served it. doUpstream reuses the resolved copy.
				attemptConn := retryConn
				if strings.TrimSpace(conn.OAuthProvider) != "" {
					cpy := *retryConn
					p.applyConnectionAuth(&cpy)
					attemptConn = &cpy
				}
				usedConn = attemptConn
				resp, err = p.doUpstream(r, attemptConn, candidateBody)
				if err != nil {
					// A reauth failure is terminal for this attempt: the session is
					// gone and waiting cannot mint a new one, so retrying the SAME
					// connection only burns the backoff budget (3 retries ≈ 7s of
					// sleeping) before the request fails anyway. Return it
					// non-retryable and let the caller fall over to another
					// provider that actually has a live account.
					if isAntigravityReauth(err) {
						return false, err
					}
					return true, err // retry on connection errors
				}
				if resp.StatusCode == 429 {
					// Return 429 directly to the candidate loop so Retry-After parsing,
					// Qoder backoff hints, multi-account classified cooldowns, and
					// cross-provider failover execute instead of burning 7s on the same key.
					return false, nil
				}
				if resp.StatusCode >= 500 {
					// When alternate candidates exist, fail over immediately via the
					// candidate loop instead of retrying the failing upstream 3 times.
					if i < len(candidates)-1 {
						return false, nil
					}
					resp.Body.Close()
					return true, fmt.Errorf("upstream returned %d", resp.StatusCode)
				}
				return false, nil // success, don't retry
			})
			if usedConn != nil {
				conn = usedConn
			}
			if retryErr != nil {
				lastErr = retryErr.Error()
				// An OAuth connection that cannot produce a token is not a provider
				// outage — it needs a human to sign in again. Answer 401 with the
				// reauth code and flag the connection, so the failure is visible and
				// actionable instead of a 502 that looks like a transient blip and
				// invites the caller to retry a session that will never heal.
				if isAntigravityReauth(retryErr) {
					lastStatusCode = http.StatusUnauthorized
					p.flagConnectionReauth(conn.ID, candidateModel, lastErr)
					p.logRequest(candidateModel, conn.ID, conn.Name, conn.oauthSessionID, http.StatusUnauthorized, time.Since(start).Milliseconds(), 0, 0, false, lastErr, taskClass, modeLabel, keyID)
					// A dead session is an ACCOUNT problem, not a model problem:
					// other providers may serve this very model with a live key.
					// Without this widening the loop simply ends and the caller
					// gets 401 for a model another provider could have answered —
					// measured live on 2026-11-18: gemini-2.5-flash existed on
					// clouvia (healthy) yet every request failed here. Mirrors the
					// 401/403 path: same helper, same untried-ids guard, same
					// refusal to invent candidates.
					if i >= len(candidates)-1 && comboName == "" {
						tried := make([]string, 0, len(candidates))
						for _, c := range candidates {
							tried = append(tried, c.ID)
						}
						if alternates := p.findAlternateConnectionsForModel(candidateModel, tried); len(alternates) > 0 {
							candidates = append(candidates, alternates...)
						}
					}
					continue
				}
				failureUnlessClientGone(breaker, r.Context())
				p.recordMultiAccountResult(conn.PoolID, poolAccountID, false, false)
				p.logRequest(candidateModel, conn.ID, conn.Name, conn.oauthSessionID, 502, time.Since(start).Milliseconds(), 0, 0, false, lastErr, taskClass, modeLabel, keyID)
				if p.fb != nil {
					if should, reason := fallback.ShouldTriggerFallback(502, false, false); should {
						p.fb.RecordEvent(candidateModel, "", reason, 502)
					}
				}
				continue
			}

			lastStatusCode = resp.StatusCode

			// On 4xx/5xx errors (e.g. 400 insufficient credits, 402, 404, 5xx):
			// fallback when there is another candidate, or when the classifier
			// says this failure is worth failing over from.
			//
			// The status list used to be the whole policy: 429/401/403 were
			// excluded here and handled by their own blocks below, everything
			// else fell through to the success path. That made a spent account
			// terminal — CommandCode answers a spent account with HTTP 400
			// "insufficient credits", which is not in the excluded set, so it
			// skipped this block AND (because a plain model route yields exactly
			// one candidate) failed `i < len(candidates)-1`, then passed the
			// upstream's 400 body straight to the client. The account was never
			// cooled down either, so the next request picked it again: two spent
			// accounts out of five made every request on that model fail while
			// three healthy accounts sat idle.
			//
			// The classifier is now consulted for the statuses that have no
			// dedicated block, so a body saying "insufficient credits" (or any
			// other STOP-class wording) fails over even with a single candidate.
			if resp.StatusCode >= 400 && resp.StatusCode != 429 && resp.StatusCode != 401 && resp.StatusCode != 403 {
				b, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
				resp.Body.Close()
				lastErr = string(b)
				cls := lb.ClassifyUpstreamError(conn.Format, resp.StatusCode, lastErr, 0)
				if i < len(candidates)-1 || cls.ShouldFallback {
					if cls.ShouldFallback && cls.AccountStop {
						// A deterministic ACCOUNT stop (spent credits, expired
						// allowance) does not heal in 30s. The exponential
						// backoff alone capped out at 5 minutes, so the same
						// dead account came back on every few requests: the
						// 400/503 churn measured on production 2026-12-15.
						// Park it for the long window instead, and record the
						// provenance once so the dashboard can show it.
						breaker.Park(p.accountStopPark(lastErr))
						p.recordUpstreamStopProvenance(conn.ID, resp.StatusCode, b)
					} else if cls.ShouldFallback && !cls.Backoff {
						breaker.Failure()
					} else if cls.ShouldFallback {
						// Deterministic stop-class (spent account, plan gate): the
						// same answer will come back on the next request, so open
						// the breaker instead of spending two more calls to learn it.
						breaker.Trip()
					} else {
						breaker.Failure()
					}
					// Attribute the stop to the account so it sits out its
					// cooldown instead of being handed the next request. Without
					// this the failover works once per request and the dead
					// account is picked again immediately.
					if cls.ShouldFallback {
						p.recordMultiAccountResultClassified(conn.PoolID, poolAccountID, false, true, lastErr)
					} else {
						p.recordMultiAccountResult(conn.PoolID, poolAccountID, false, false)
					}
					p.logRequest(candidateModel, conn.ID, conn.Name, conn.oauthSessionID, resp.StatusCode, time.Since(start).Milliseconds(), 0, 0, false, lastErr, taskClass, modeLabel, keyID)
					if cls.AccountStop {
						// The upstream body is a fact about OUR account, not
						// about the caller's request: "You have insufficient
						// credits" tells a client nothing it can act on and
						// leaks our billing state. Surface a proxy-level 503
						// that names the condition instead.
						lastErr = fmt.Sprintf("all accounts for %s are out of credits", candidateModel)
						lastStatusCode = http.StatusServiceUnavailable
					}
					if p.fb != nil {
						if should, reason := fallback.ShouldTriggerFallback(resp.StatusCode, false, false); should {
							p.fb.RecordEvent(candidateModel, "", reason, resp.StatusCode)
						}
					}
					// Widen with other accounts serving this model when this was
					// the last candidate. B: the 401/403 path has always done
					// this; a 400-class account stop needs the same reach or a
					// single candidate means no failover at all.
					if i >= len(candidates)-1 && comboName == "" {
						tried := make([]string, 0, len(candidates))
						for _, c := range candidates {
							tried = append(tried, c.ID)
						}
						if alternates := p.findAlternateConnectionsForModel(candidateModel, tried); len(alternates) > 0 {
							candidates = append(candidates, alternates...)
						}
					}
					continue
				}
				// Classifier declined and this is the only candidate: not a
				// failover-class failure, so keep the original behaviour and let
				// the response flow through unchanged.
				resp.Body = io.NopCloser(bytes.NewReader(b))
			}

			// On 429: circuit breaker + fallback
			if resp.StatusCode == 429 {
				b, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
				resp.Body.Close()
				lastErr = string(b)
				lastStatusCode = resp.StatusCode
				// Generic provider backoff: honour a standard Retry-After header
				// (any provider) or a nested queue-state body (Qoder) so the
				// retry-pass loop can wait it out.
				if ra := resp.Header.Get("Retry-After"); ra != "" {
					if secs, err := strconv.Atoi(ra); err == nil && secs > maxRetryAfter {
						maxRetryAfter = secs
					}
				}
				if hint, queued := qoder.BackoffHintFromBody(b); queued && hint > maxRetryAfter {
					maxRetryAfter = hint
				}
				// An allowance refusal that states its own reset time is an
				// ACCOUNT stop with a KNOWN expiry, not a transient rate limit:
				// "You've reached your weekly usage limit for your plan. Your
				// limit resets at 2026-12-18T05:42:03.288Z." (CommandCode,
				// measured 2026-12-15). Backing off 30s and re-picking it made
				// this the largest churn source in production: a breaker that
				// opened and closed every few requests, one 429 + one 503 per
				// cycle, for days. Park until the provider says it can serve
				// again instead, and record the provenance once.
				if reset := planResetAt(lastErr); !reset.IsZero() {
					breaker.Park(p.accountStopPark(lastErr))
					p.recordUpstreamStopProvenance(conn.ID, resp.StatusCode, b)
					p.recordMultiAccountResultClassified(conn.PoolID, poolAccountID, false, true, lastErr)
					p.logRequest(candidateModel, conn.ID, conn.Name, conn.oauthSessionID, resp.StatusCode, time.Since(start).Milliseconds(), 0, 0, false, lastErr, taskClass, modeLabel, keyID)
					if p.fb != nil {
						p.fb.RecordEvent(candidateModel, "", fallback.Reason429, resp.StatusCode)
					}
					continue
				}
				// A rate limit is not a health failure. The upstream answered —
				// it read the request and asked for a pause — so counting it
				// against the account made a throughput problem look like an
				// outage: three 429s in a row opened the breaker and every other
				// request for the next cooldown got a 503 while the account was
				// demonstrably serving 200s. Measured on production 2026-12-24
				// (Baruna 449f22eb): 945 such 503s in 20 episodes, with 222
				// requests answered 200 during the same windows.
				//
				// The 429 response, its Retry-After and any reset hint still flow
				// to the client unchanged; this only stops the breaker from
				// reading throttling as account death.
				breaker.Backoff()
				// B1 classified: the 429 body may say something the classifier
				// recognises (e.g. "quota exceeded", "overloaded"); an unmatched
				// body keeps the pool's default 60s cooldown. lastErr carries the
				// upstream response body here.
				p.recordMultiAccountResultClassified(conn.PoolID, poolAccountID, false, true, lastErr)
				p.logRequest(candidateModel, conn.ID, conn.Name, conn.oauthSessionID, resp.StatusCode, time.Since(start).Milliseconds(), 0, 0, false, lastErr, taskClass, modeLabel, keyID)
				if p.fb != nil {
					p.fb.RecordEvent(candidateModel, "", fallback.Reason429, resp.StatusCode)
				}
				continue
			}

			// On 401/403: try the rest of the pool, then fail over to another
			// connection serving this model. A 401/403 is an auth or quota failure —
			// retrying the SAME key knocks on a locked door, and passing it through
			// hands the client a dead end (the "stuck here and stops" case).
			// findConnectionForModel returns only ONE connection, so the loop's
			// candidate list normally has no second entry for a plain model route.
			// Look one up here, ONLY on auth failure, so 429/5xx routing and its
			// single-candidate behaviour are completely untouched.
			if resp.StatusCode == 401 || resp.StatusCode == 403 {
				b, _ := io.ReadAll(resp.Body)
				lastErr = string(b)
				lastStatusCode = resp.StatusCode
				resp.Body.Close()

				// A 403 saying the MODEL refused this prompt's content is a fact
				// about the request, not about the account. Attributing it to the
				// account used to mark a healthy session 'restricted' forever —
				// measured 2026-12-26: one content refusal ("I'm sorry, I can't
				// help with that request.") cost a full day of 401/503 on
				// oauth-xai. Answer the caller with the upstream body verbatim:
				// no account rejection, no breaker failure, no failover to a
				// provider that would refuse the same content, and no retry
				// (re-sending the prompt upstream just spends another call).
				// See content_refusal.go.
				if isRequestScopedRefusal(resp.StatusCode, b) {
					p.logRequest(candidateModel, conn.ID, conn.Name, conn.oauthSessionID, resp.StatusCode, time.Since(start).Milliseconds(), 0, 0, false, lastErr, taskClass, modeLabel, keyID)
					breaker.Success()
					if ct := resp.Header.Get("Content-Type"); ct != "" {
						w.Header().Set("Content-Type", ct)
					} else {
						w.Header().Set("Content-Type", "application/json")
					}
					w.Header().Set("X-Lintasan-Request-Refused", conn.ID)
					w.WriteHeader(resp.StatusCode)
					_, _ = w.Write(b)
					return
				}

				// Attribute this hard auth rejection to the exact OAuth account
				// selected for this request. Non-OAuth connections are a no-op.
				p.recordOAuthAccountRejection(conn, true)

				// Queue states ride along on 403s (Qoder 10605). Collect the
				// backoff hint so the retry-pass loop can honour it once the
				// candidate walk is exhausted. Non-queue 403s (credential
				// expiry, plan gates) report IsQueued()==false and are skipped.
				if hint, queued := qoder.BackoffHintFromBody(b); queued && hint > maxRetryAfter {
					maxRetryAfter = hint
				}

				// A pooled connection holds several keys. One key being rejected
				// says nothing about the other four, so exhaust the pool BEFORE
				// writing off the whole provider. The rejected key is taken out of
				// rotation (a longer cooldown than a 429, since a bad key does not
				// heal in 60s) so the round-robin cannot hand it back on the next
				// pick and burn another request on the same locked door.
				//
				// Deliberately NOT inside retry.Do: that retries the same call with
				// backoff, and waiting is pointless when the fix is simply "use a
				// different key". Bounded by the account count, so a pool of dead
				// keys cannot spin.
				recovered := false
				if conn.PoolID != "" && poolAccountID != "" {
					// B1 classified: a 401/403 whose body says a
					// throughput-quota / capacity phrase is NOT a dead key — it
					// goes to the (shorter) rate-limit cooldown so the account
					// rejoins on backoff, instead of sitting out the 5-minute
					// auth-failure window for a quota that resets sooner.
					// markPoolAccountAuthFailed stays the default when the body
					// is silent or matches an auth-slot phrase; only a positive
					// match that says "short retry" downgrades to rate-limit.
					if cls := lb.ClassifyUpstreamError("", resp.StatusCode, lastErr, 0); cls.ShouldFallback && !cls.Backoff && cls.Cooldown <= lb.CooldownShort {
						p.recordMultiAccountResultClassified(conn.PoolID, poolAccountID, false, true, lastErr)
					} else {
						p.markPoolAccountAuthFailed(conn.PoolID, poolAccountID)
					}
					p.logRequest(candidateModel, conn.ID, conn.Name, conn.oauthSessionID, resp.StatusCode, time.Since(start).Milliseconds(), 0, 0, false, lastErr, taskClass, modeLabel, keyID)

					if poolResp, poolAcct := p.retryPoolAccounts(r, conn, candidateBody, candidateModel, start, taskClass, modeLabel, &lastErr, &lastStatusCode); poolResp != nil {
						if poolResp.StatusCode < 400 {
							resp = poolResp
							poolAccountID = poolAcct
							w.Header().Set("X-Lintasan-Pool-Retry", conn.PoolID)
							recovered = true
						} else {
							pb, _ := io.ReadAll(io.LimitReader(poolResp.Body, 1<<20))
							poolResp.Body.Close()
							lastErr = string(pb)
							lastStatusCode = poolResp.StatusCode
							if poolResp.StatusCode == 429 {
								p.recordMultiAccountResultClassified(conn.PoolID, poolAcct, false, true, lastErr)
							} else {
								p.recordMultiAccountResult(conn.PoolID, poolAcct, false, false)
							}
						}
					}
				} else {
					p.recordMultiAccountResult(conn.PoolID, poolAccountID, false, false)
					p.logRequest(candidateModel, conn.ID, conn.Name, conn.oauthSessionID, resp.StatusCode, time.Since(start).Milliseconds(), 0, 0, false, lastErr, taskClass, modeLabel, keyID)
				}

				if !recovered {
					// Either not pooled, or every key in the pool was rejected. Now
					// it IS the connection that is unusable.
					breaker.Failure()
					if p.fb != nil {
						p.fb.RecordEvent(candidateModel, "", fallback.Reason401, resp.StatusCode)
					}

					// If the loop still has candidates, just advance to the next.
					if i < len(candidates)-1 {
						continue
					}

					// Otherwise this was the last candidate. Try to widen it with
					// another active connection that serves the same model and has
					// not been tried yet. If there is none, the continue below exits
					// the loop and the exhausted-routes path reports the auth/quota
					// failure with its real status code.
					tried := make([]string, 0, len(candidates))
					for _, c := range candidates {
						tried = append(tried, c.ID)
					}
					if comboName == "" {
						if alternates := p.findAlternateConnectionsForModel(candidateModel, tried); len(alternates) > 0 {
							candidates = append(candidates, alternates...)
						}
					}
					continue
				}
				// recovered: fall through to the success path with the new response.
				lastStatusCode = resp.StatusCode
			}
			// We are now on the success/terminal path for this candidate; ensure
			// resp.Body is closed when HandleChatCompletions returns.
			defer resp.Body.Close()

			// Success! Record to breaker
			breaker.Success()
			p.recordMultiAccountResult(conn.PoolID, poolAccountID, true, false)
			// Clear a stale reauth flag: this connection just served a request, so
			// it is demonstrably not waiting for a login. Leaving the flag set would
			// tell the operator to re-authenticate an account that is working.
			if isAntigravityNativeConn(conn) {
				p.clearConnectionReauth(conn.ID)
			}

			// Record latency for load balancer
			latencyMs := float64(time.Since(start).Milliseconds())
			p.lb.RecordLatency(conn.ID, latencyMs)

			// Token counting from response headers
			var tokensIn, tokensOut int
			if ct := resp.Header.Get("x-tokens-input"); ct != "" {
				fmt.Sscanf(ct, "%d", &tokensIn)
			}
			if ct := resp.Header.Get("x-tokens-output"); ct != "" {
				fmt.Sscanf(ct, "%d", &tokensOut)
			}

			for k, v := range resp.Header {
				// Skip hop-by-hop and transport headers that conflict with the
				// downstream response writer. Go's http.Transport auto-decompresses
				// gzip and clears Content-Length; forwarding a stale or zero value
				// causes the client to see an empty body even when w.Write() has
				// data. Content-Encoding is likewise handled by the transport.
				switch strings.ToLower(k) {
				case "content-length", "content-encoding", "transfer-encoding":
					continue
				}
				for _, vv := range v {
					w.Header().Add(k, vv)
				}
			}

			// Add context compression headers if compression was applied
			if compressionStats.WasCompressed {
				w.Header().Set("X-Lintasan-Compressed", "true")
				w.Header().Set("X-Lintasan-Original-Tokens", fmt.Sprintf("%d", compressionStats.OriginalTokens))
				w.Header().Set("X-Lintasan-Compressed-Tokens", fmt.Sprintf("%d", compressionStats.CompressedTokens))
				w.Header().Set("X-Lintasan-Compression-Ratio", fmt.Sprintf("%.2f", compressionStats.CompressionRatio))
				w.Header().Set("X-Lintasan-Messages-Before", fmt.Sprintf("%d", compressionStats.MessagesBefore))
				w.Header().Set("X-Lintasan-Messages-After", fmt.Sprintf("%d", compressionStats.MessagesAfter))
			}

			// Tell the caller which upstream actually served this request. Routing
			// is dynamic — load balancing, task-class reordering, and (for
			// auto/tiered/multi-model routes) failover across candidates — so the
			// answer differs between two identical requests and is otherwise only
			// visible in server logs. Set before WriteHeader: on the streaming
			// branch below the header block is flushed with the first byte.
			setProviderHeaders(w.Header(), conn.ID, conn.Name)

			if stream {
				// ================================================================
				// STREAMING: BUFFER-UNTIL-FIRST-CONTENT (delayed header commit)
				// ================================================================
				//
				// The streaming branch used to call `w.WriteHeader(resp.StatusCode)`
				// before reading a single upstream frame. That commits the response
				// status, and every `continue` on the failover path below then becomes
				// impossible — the candidate loop can only reach them if nothing has
				// been written yet. The result was a class of failure this codebase
				// documents in its own comments and did not handle on this path:
				//
				//   Qoder reports a refused credential, a busy model and content
				//   moderation all INSIDE a stream that opened with HTTP 200.
				//
				// Status is not the signal for such a provider, so the 4xx/5xx checks
				// above sail past, the header is flushed, and the in-stream error is
				// merely logged and returned. The client receives an error frame on a
				// 200 — never a retry on another account.
				//
				// So the commit is deferred until we are CERTAIN this candidate is
				// serving: response status committed (if not 200) or first real frame
				// received (200). An in-stream failure before any content can then fall
				// through to the same `continue` the non-stream path uses, and the
				// client never learns a failed attempt happened.
				//
				// Once bytes ARE committed the request cannot be retried — the status
				// and any content are already on the wire. Carrying an attempt across
				// into the next candidate is a behaviour change beyond this fix; the
				// failure surfaces as a typed error frame exactly as it did before. See
				// `streamCommit.makeStreamFailure`.
				commit := &streamCommit{requestStart: start}
				qCostStream := costSample{}
				var streamErr error

				if resp.StatusCode < 200 || resp.StatusCode >= 300 {
					// Non-2xx already took its failover decisions above, so nothing
					// retries here. The status goes out with an empty body, exactly as
					// the pre-buffering code did. (A streaming request cannot be answered
					// as a stream after an error status, so there is no header set.)
					w.WriteHeader(resp.StatusCode)
					commit.MarkStatusWritten()
					commit.MarkBodyWritten()
					return
				}

				// NOTE: the 2xx status is deliberately NOT written here.
				//
				// Sending it is what closes the retry window, and a 2xx is exactly the
				// case that still has one open — Qoder reports failure INSIDE a 200.
				// Writing the status eagerly (the first version of this change did) set
				// statusWritten immediately, made the gate report "not retryable", and
				// the in-stream refusal was reported instead of retried: the fix looked
				// present and did nothing. The headers and status are sent by
				// streamCommit.FlushHeaders, from the first client-visible write, which is
				// also where the SSE Content-Type is required to be set by then.
				flusher, _ := w.(http.Flusher)

				var streamBuffer []byte
				switch {
				case p.isQoder(conn):
					// Qoder's frames are enveloped and its failures are in-stream, so this
					// is the one provider that must be consumed here rather than piped.
					// The commit gate is passed in: Qoder opens with a role-only chunk
					// before a refusal can arrive, so writing that chunk would commit the
					// response and strand the failover.
					streamBuffer, tokensOut, qCostStream, streamErr =
						p.streamQoderToOpenAICost(r.Context(), resp.Body, w, flusher, candidateModel, commit)
				case conn.Format == "commandcode":
					// CommandCode Alpha speaks NDJSON, not OpenAI SSE, so it needs its own
					// translator. It deliberately does NOT go through the commit gate: the
					// translator writes to the client itself and never reports a retryable
					// failure, so there is nothing to gate. Dropping this branch would have
					// pushed raw NDJSON to OpenAI clients — a regression introduced by the
					// buffering change and caught by reviewing every format branch, not by
					// the tests.
					//
					// It also does not set the SSE headers, because it never did: the status
					// came from the single WriteHeader that used to precede this branch, so
					// nothing was lost when that moved into the commit gate. Byte-for-byte
					// behaviour is preserved by sending the status and leaving the header
					// map alone, exactly as before.
					w.WriteHeader(resp.StatusCode)
					commit.MarkStatusWritten()
					streamBuffer, tokensOut = p.pipeCCAlphaStreamToOpenAI(resp.Body, w, flusher, candidateModel, commit)
					commit.MarkBodyWritten()
				case p.isAntigravityNative(conn):
					// Cloud Code SSE (data: {"response": <gemini>}) → OpenAI SSE.
					streamBuffer, tokensOut, streamErr = p.streamAntigravityToOpenAI(resp.Body, w, flusher, candidateModel, commit)
				default:
					// Every other provider: pump bytes straight through, committing on
					// the first frame that carries content. A transport-level failure
					// still reaches streamErr and is retryable while nothing has been
					// written, which is strictly more failover than the previous
					// unconditional write-then-pump.
					var perr error
					streamBuffer, perr = pumpStreamToClient(resp.Body, w, flusher, commit)
					streamErr = perr
					if perr == nil {
						tokensOut = len(streamBuffer) / 4
					}
				}

				if rehandled := p.handleStreamFailure(streamFailure{
					Err:      streamErr,
					Commit:   commit,
					Body:     resp.Body,
					Conn:     conn,
					Response: resp,
				}, w, flusher); rehandled {
					// The attempt was discarded, so this candidate is unusable for this
					// request. Advance.
					failureUnlessClientGone(breaker, r.Context())

					// If the upstream asked us to back off (Qoder queue state code 10605),
					// remember the hint so the final "all routes failed" answer can say
					// *how long* to wait instead of letting the client guess.
					if ue, ok := streamErr.(*qoder.UpstreamError); ok && ue.IsQueued() {
						if ue.RetryAfterSeconds > maxRetryAfter {
							maxRetryAfter = ue.RetryAfterSeconds
						}
					}

					lastErr = streamErr.Error()
					lastStatusCode = http.StatusBadGateway
					qCostStream = costSample{}

					p.logRequestCost(candidateModel, conn.ID, conn.Name, conn.oauthSessionID, 502, time.Since(start).Milliseconds(), 0, 0, false, lastErr, taskClass, modeLabel, qCostStream, keyID)

					// A plain model route yields exactly ONE candidate, so without this
					// the `continue` above would simply exit the loop and the client would
					// get the exhausted-routes error — the retry would have nothing to
					// retry onto. Widen the list with another active connection serving
					// the same model. This mirrors the 401/403 path exactly: same helper,
					// same untried-ids guard, and the same refusal to invent candidates.
					//
					// Only connections genuinely serving this model are added, so a Qoder
					// in-stream refusal can fall over to the next Qoder account while a
					// single-account provider simply finds nothing and reports as before.
					if i >= len(candidates)-1 {
						tried := make([]string, 0, len(candidates))
						for _, c := range candidates {
							tried = append(tried, c.ID)
						}
						if comboName == "" {
							if alternates := p.findAlternateConnectionsForModel(candidateModel, tried); len(alternates) > 0 {
								candidates = append(candidates, alternates...)
							}
						}
					}
					continue
				}

				// Committed or completed: the client has (or is about to get) the stream.
				// Finish the same bookkeeping the pre-buffering code did and leave the loop.
				if commit.Committing() || streamErr == nil {
					// A stream that produced only frames the gate held back (a role
					// preamble, or nothing at all) still has to be released — otherwise
					// the client gets a silent open-and-close. See streamCommit.Flush.
					if err := commit.Flush(w, flusher); err != nil {
						return
					}

					// Parse real provider usage from SSE chunks before falling back to len/4.
					if uIn, uOut, uCached := extractUsageFromSSE(streamBuffer); uIn > 0 || uOut > 0 || uCached > 0 {
						if tokensIn == 0 && uIn > 0 {
							tokensIn = uIn
						}
						if tokensOut == 0 && uOut > 0 {
							tokensOut = uOut
						}
						if qCostStream.CachedTokens == 0 && uCached > 0 {
							qCostStream.CachedTokens = uCached
						}
					}

					// Approximate token counts when the provider reported none.
					if tokensOut == 0 {
						tokensOut = len(streamBuffer) / 4
					}
					if tokensIn == 0 {
						tokensIn = len(body) / 4
					}

					if resp.StatusCode == 200 {
						quota.RecordQuota(p.db.Conn(), conn.ID, tokensIn+tokensOut)
						if p.costTracker != nil {
							p.costTracker.Record(candidateModel, conn.ID, tokensIn, tokensOut)
						}
						if p.wm != nil {
							p.wm.Fire("request.success", map[string]interface{}{
								"model":  candidateModel,
								"status": resp.StatusCode,
							})
						}
						if streamCacheEnabled && !cacheRequestNeedsStrictKey(req) {
							if chunksJSON, nChunks := extractSSEDataChunksJSON(streamBuffer); nChunks > 0 {
								_ = cache.SaveStreamMatch(p.db.Conn(), model, messages, chunksJSON, tokensOut, 3600)
							}
						}
					}

					p.logRequestCost(candidateModel, conn.ID, conn.Name, conn.oauthSessionID, resp.StatusCode, time.Since(start).Milliseconds(), tokensIn, tokensOut, false, "", taskClass, modeLabel, qCostStream, keyID)
					if ttft := commit.TTFT(); ttft > 0 {
						metrics.ObserveTTFT(ttft.Seconds())
					}
					p.emitGenAISpan(r, start, conn.Name, model, candidateModel, resp.StatusCode, tokensIn, tokensOut, qCostStream.CachedTokens, commit.TTFT().Milliseconds(), true, false, "")
					if resp.StatusCode == 200 {
						p.maybeMirrorShadow(req, candidateModel, time.Since(start).Milliseconds(), tokensIn, tokensOut)
					}

					if comboName != "" && resp.StatusCode == 200 {
						p.cmb.RecordSuccess(comboName)
						if combo.AutoAliasExists(comboName) {
							combo.RecordAutoSuccess(comboName, conn.ID)
						}
					}

					// Auto-Indexing: embed and store completion if header set
					p.autoIndex(r, model, messages, string(streamBuffer), tokensIn, tokensOut)

					// Plugin post-response hook (stream already sent, side-effects only)
					if p.pm != nil {
						p.pm.ExecuteResponseHook(r.Context(), conn.ID, candidateModel, streamBuffer)
					}
					return
				}

				// Reached only when an attempt failed AFTER committing. The error frame
				// (or the truncated body) is already on the wire, so there is nothing
				// left to fall back to.
				return
			}

			// A non-streaming client still needs an answer in bounded time, and this read
			// had no deadline. When an upstream opens a response and then stalls — which
			// Qoder does once its account pool is exhausted (HTTP 200, then nothing) — the
			// request sat here until the CLIENT gave up. Measured: a recorded 120,002 ms
			// with error "context canceled", i.e. the client cancelled; the server would
			// have waited longer.
			//
			// The allowance is generous relative to the streaming first-byte timeout: a
			// non-streaming client cannot observe progress, and a slow-but-working
			// reasoning model must not be cut off mid-answer.
			b, readErr := p.readUpstreamBodyBounded(r.Context(), resp.Body, p.qoderNonStreamReadTimeout())
			if readErr != nil {
				lastErr = readErr.Error()
				lastStatusCode = http.StatusGatewayTimeout
				failureUnlessClientGone(breaker, r.Context())
				p.logRequestCost(candidateModel, conn.ID, conn.Name, conn.oauthSessionID, http.StatusGatewayTimeout, time.Since(start).Milliseconds(), 0, 0, false, lastErr, taskClass, modeLabel, costSample{}, keyID)
				// Another candidate may still answer; the timeout is retryable in the same
				// sense a refused credential is — the connection is unusable for THIS
				// request, not permanently dead.
				continue
			}

			// Plugin post-response hook: transform response body
			if p.pm != nil {
				if transformedResp, err := p.pm.ExecuteResponseHook(r.Context(), conn.ID, candidateModel, b); err != nil {
					fmt.Fprintf(os.Stderr, "plugin post-response error: %v\n", err)
				} else {
					b = transformedResp
				}
			}

			// Translate CC Alpha SSE → OpenAI JSON (only for successful responses)
			if conn.Format == "commandcode" && resp.StatusCode >= 200 && resp.StatusCode < 300 {
				b = translateCCAlphaToOpenAI(b)
			}

			// Qoder: the upstream body is an enveloped frame stream, not an OpenAI
			// response. It is re-read through the frame parser rather than passed
			// through, because a passthrough would hand envelope JSON to the client.
			var qCostNonStream costSample
			if p.isQoder(conn) && resp.StatusCode >= 200 && resp.StatusCode < 300 {
				assembled, qCost, qErr := p.qoderNonStreamResponseCost(r.Context(), io.NopCloser(bytes.NewReader(b)), candidateModel)
				if qErr != nil {
					lastErr = qErr.Error()
					lastStatusCode = http.StatusBadGateway
					breaker.Failure()
					p.logRequestCost(candidateModel, conn.ID, conn.Name, conn.oauthSessionID, 502, time.Since(start).Milliseconds(), 0, 0, false, lastErr, taskClass, modeLabel, qCost, keyID)
					continue
				}
				qCostNonStream = qCost
				b = assembled
			}

			// Antigravity: the upstream body wraps a Gemini response in
			// {"response": ...}; translate it back to one OpenAI completion.
			if p.isAntigravityNative(conn) && resp.StatusCode >= 200 && resp.StatusCode < 300 {
				assembled, agPrompt, agCompletion, agErr := p.antigravityNonStreamResponse(b, candidateModel)
				if agErr != nil {
					lastErr = agErr.Error()
					lastStatusCode = http.StatusBadGateway
					breaker.Failure()
					p.logRequestCost(candidateModel, conn.ID, conn.Name, conn.oauthSessionID, 502, time.Since(start).Milliseconds(), 0, 0, false, lastErr, taskClass, modeLabel, costSample{}, keyID)
					continue
				}
				b = assembled
				if agPrompt > 0 {
					tokensIn = agPrompt
				}
				if agCompletion > 0 {
					tokensOut = agCompletion
				}
			}

			// Reasoning extraction: DeepSeek V4 Pro puts answer in reasoning_content not content
			b = reasoning.ExtractReasoningContent(b)
			b = normalizeOpenAIResponseBody(b)

			// Parse real upstream usage JSON before falling back to len/4 approximation.
			if uIn, uOut, uCached := extractUsageFromJSON(b); uIn > 0 || uOut > 0 || uCached > 0 {
				if tokensIn == 0 && uIn > 0 {
					tokensIn = uIn
				}
				if tokensOut == 0 && uOut > 0 {
					tokensOut = uOut
				}
				if qCostNonStream.CachedTokens == 0 && uCached > 0 {
					qCostNonStream.CachedTokens = uCached
				}
			}

			// Approximate token counts for non-stream
			if tokensOut == 0 {
				tokensOut = len(b) / 4
			}
			if tokensIn == 0 {
				tokensIn = len(body) / 4
			}

			// Synthetic quote / fake completion validation guard (P0-1 prevention)
			if resp.StatusCode >= 200 && resp.StatusCode < 300 && isSyntheticOrMotivationalResponse(b) {
				lastErr = "upstream returned synthetic motivational text"
				lastStatusCode = http.StatusBadGateway
				breaker.Failure()
				p.logRequest(candidateModel, conn.ID, conn.Name, conn.oauthSessionID, 502, time.Since(start).Milliseconds(), 0, 0, false, lastErr, taskClass, modeLabel, keyID)
				continue
			}

			// Quota & cost recording with actual tokens
			if resp.StatusCode == 200 {
				quota.RecordQuota(p.db.Conn(), conn.ID, tokensIn+tokensOut)
				if p.costTracker != nil {
					p.costTracker.Record(candidateModel, conn.ID, tokensIn, tokensOut)
					if compressionStats.WasCompressed && compressionStats.OriginalTokens > compressionStats.CompressedTokens && p.costCalc != nil {
						sav := p.costCalc.CalculateCompressionSavings(candidateModel, compressionStats.OriginalTokens, compressionStats.CompressedTokens, tokensOut)
						if sav.SavingsUSD > 0 {
							p.costTracker.RecordSavings(cost.SavingsEntry{
								Category:       string(cost.SavingsCompression),
								Model:          candidateModel,
								OriginalModel:  candidateModel,
								InputTokens:    compressionStats.OriginalTokens - compressionStats.CompressedTokens,
								OutputTokens:   0,
								OriginalCost:   sav.OriginalCost,
								ActualCost:     sav.ActualCost,
								SavingsUSD:     sav.SavingsUSD,
								SavingsPercent: sav.SavingsPercent,
								ConnectionID:   conn.ID,
							})
						}
					}
				}
			}

			w.WriteHeader(resp.StatusCode)
			w.Write(b)
			p.logRequestCost(candidateModel, conn.ID, conn.Name, conn.oauthSessionID, resp.StatusCode, time.Since(start).Milliseconds(), tokensIn, tokensOut, false, "", taskClass, modeLabel, qCostNonStream, keyID)
			p.emitGenAISpan(r, start, conn.Name, model, candidateModel, resp.StatusCode, tokensIn, tokensOut, qCostNonStream.CachedTokens, 0, false, false, "")
			if resp.StatusCode == 200 {
				p.maybeMirrorShadow(req, candidateModel, time.Since(start).Milliseconds(), tokensIn, tokensOut)
			}

			if comboName != "" && resp.StatusCode == 200 {
				p.cmb.RecordSuccess(comboName)
				if combo.AutoAliasExists(comboName) {
					combo.RecordAutoSuccess(comboName, conn.ID)
				}
			}

			if p.wm != nil {
				p.wm.Fire("request.success", map[string]interface{}{
					"model":  candidateModel,
					"status": resp.StatusCode,
				})
			}

			if exactCacheEnabled && !stream && resp.StatusCode == 200 {
				params := cacheParamsFromRequest(req)
				_ = cache.SaveExactMatch(p.db.Conn(), model, messages, params, string(b), tokensIn, tokensOut, 3600)
			}

			if semanticEnabled && resp.StatusCode == 200 && !cacheRequestNeedsStrictKey(req) {
				cache.SaveSemanticMatch(p.db.Conn(), model, messages, string(b), 3600)
			}

			// Auto-Indexing: embed and store completion if header set
			p.autoIndex(r, model, messages, string(b), tokensIn, tokensOut)

			return
		}

		if p.wm != nil {
			p.wm.Fire("request.error", map[string]interface{}{
				"model": model,
				"error": lastErr,
			})
		}

		// Candidate walk exhausted. If upstream asked us to back off and we
		// still have a retry pass + budget, do another pass over a freshly
		// resolved pool instead of failing the client immediately.
		if attempt < maxBackoffRetryPasses && retryPassesLeft > 0 && backoffBudgetLeft > 0 && maxRetryAfter > 0 && time.Now().Before(deadline) {
			continue retryPass
		}

		// If every queued candidate reported an upstream backoff hint, surface the
		// largest one to the client. A single Retry-After lets a well-behaved client
		// wait out a queue storm instead of hammering the pool into the ground.
		if maxRetryAfter > 0 {
			w.Header().Set("Retry-After", strconv.Itoa(maxRetryAfter))
		}

		// Use the last established status code from the fallback chain rather than
		// always returning 502. If a specific route returned 429 (rate limit), 503
		// (circuit breaker), or another meaningful code, propagate it. Fall back to
		// 502 when lastStatusCode is 0 (no route was tried at all).
		errCode := lastStatusCode
		if errCode == 0 {
			errCode = http.StatusBadGateway
		}
		http.Error(w, fmt.Sprintf(`{"error":{"message":"all routes failed","details":%q}}`, lastErr), errCode)
		return
	}
}

func (p *ProxyHandler) findConnectionByID(id string) (*Connection, error) {
	row := p.db.Conn().QueryRow(`
		SELECT id, name, base_url, api_key, COALESCE(oauth_provider,''), format, chat_path, auth_header, auth_prefix, is_active, priority, COALESCE(pool_id,'')
		FROM connections
		WHERE id = ? AND is_active = 1
		LIMIT 1
	`, id)

	var conn Connection
	err := row.Scan(&conn.ID, &conn.Name, &conn.BaseURL, &conn.APIKey, &conn.OAuthProvider, &conn.Format, &conn.ChatPath, &conn.AuthHeader, &conn.AuthPrefix, &conn.IsActive, &conn.Priority, &conn.PoolID)
	if err != nil {
		return nil, fmt.Errorf("connection not found: %s", id)
	}
	p.applyConnectionAuth(&conn)
	return &conn, nil
}

func (p *ProxyHandler) doUpstream(r *http.Request, conn *Connection, body []byte) (*http.Response, error) {
	conn = p.connForUpstream(conn)

	// --- Qoder (Experimental, explicit format branch) -------------------------
	// This MUST precede the Provider SDK seam below. That seam builds a generic
	// OpenAI-compatible request through the SDK provider resolved by Format, and
	// it accepts any format except commandcode. Left to reach it, a Qoder
	// connection would be sent as a plain POST to {base_url}/chat/completions with
	// the raw credential — which the upstream cloud rejects with
	// "TOKEN_INVALID: invalid apikey", an error that looks like a bad credential
	// and hides the real problem: the request never went through this provider at
	// all. Ordering is therefore load-bearing, and it is why providerSDKEligible
	// also excludes qoder as a second line of defence.
	// Mirrors the commandcode precedent rather than the Provider SDK: Qoder needs
	// a credential exchange and an envelope-encoded body, neither of which the
	// SDK's Prepare-only request path performs. Kept as an explicit branch so the
	// shared SDK path every Official provider travels is untouched.
	//
	// Guarded on qoderProvider being non-nil, which itself requires both the
	// qoder_enabled kill-switch and a provisioned request template. A Qoder
	// connection on a deployment that has not enabled it therefore falls through
	// to the legacy path and fails there visibly, rather than silently doing
	// something half-configured.
	if p.isQoder(conn) && p.qoderEnabled() {
		qReq, qErr := p.qoderUpstream(r.Context(), conn, body)
		if qErr != nil {
			return nil, qErr
		}
		return p.client.Do(qReq)
	}

	// --- Antigravity native (Cloud Code Assist) ------------------------------
	// OAuth IDE Antigravity connections do not speak OpenAI; they need the
	// v1internal project/model/requestId envelope. This branch must precede the
	// SDK seam so an antigravity connection can never be sent to the generic
	// /v1/chat/completions path (which returns an HTML 404 from Google).
	if p.isAntigravityNative(conn) {
		agReq, agErr := p.antigravityUpstream(r.Context(), conn, body)
		if agErr != nil {
			return nil, agErr
		}
		return p.client.Do(agReq)
	}

	// --- Provider SDK seam (F1) ----------------------------------------------
	// When the kill-switch flag is on AND this is not a commandcode connection,
	// build the upstream request via the Provider SDK (Prepare-only). The HTTP
	// call itself stays here (p.client.Do), so reliability wrapping and the
	// streaming response path in the caller are untouched. Flag off => legacy
	// path below runs verbatim (bit-for-bit identical to pre-F1).
	if p.providerSDKEligible(conn) {
		upReq, err := p.buildUpstreamViaSDK(r.Context(), conn, body, r.Header)
		if err != nil {
			return nil, err
		}
		// X-Command-Code-Version passthrough is commandcode-only and is excluded
		// by providerSDKEligible, so it is intentionally not replayed here.
		upReq.Header.Set("Accept-Encoding", "identity") // prevent upstream gzip issues
		return p.client.Do(upReq)
	}

	// --- Legacy path (unchanged) ---------------------------------------------
	chatPath := conn.ChatPath
	if chatPath == "" {
		chatPath = "/v1/chat/completions"
	}
	// JoinUpstreamPath, not naive concatenation. Presets store base_url with the
	// version segment ("https://api.x.ai/v1") while chat_path repeats it
	// ("/v1/chat/completions"), so concatenation produced
	// "https://api.x.ai/v1/v1/chat/completions" → 404 upstream (verified live:
	// the corrected URL answers 200). A bare-host base_url is left untouched.
	upstreamURL := provider.JoinUpstreamPath(conn.BaseURL, chatPath)

	// Format translation: OpenAI body → commandcode body
	requestBody := body
	if conn.Format == "commandcode" {
		// Read thinking mode setting
		thinkingMode := "auto"
		if v, err := p.db.GetSetting("thinking_mode"); err == nil && v != "" {
			thinkingMode = v
		}
		requestBody = transformForCommandCode(body, thinkingMode)
	}

	upReq, err := http.NewRequestWithContext(r.Context(), "POST", upstreamURL, strings.NewReader(string(requestBody)))
	if err != nil {
		return nil, err
	}
	upReq.Header.Set("Content-Type", "application/json")
	upReq.Header.Set("Accept-Encoding", "identity") // prevent upstream from gzipping if body isn't actually compressed
	if reqID := r.Header.Get("X-Request-ID"); reqID != "" {
		upReq.Header.Set("X-Request-ID", reqID)
	}
	if tp := r.Header.Get("traceparent"); tp != "" {
		upReq.Header.Set("traceparent", tp)
	}
	authHeader := conn.AuthHeader
	if authHeader == "" {
		authHeader = "Authorization"
	}
	authPrefix := conn.AuthPrefix
	if authPrefix == "" && strings.EqualFold(authHeader, "Authorization") {
		authPrefix = "Bearer "
	}
	if conn.APIKey != "" {
		upReq.Header.Set(authHeader, authPrefix+conn.APIKey)
	}
	if xcc := r.Header.Get("X-Command-Code-Version"); xcc != "" {
		upReq.Header.Set("X-Command-Code-Version", xcc)
	}
	// CommandCode Alpha wire identity. Both the CLI version floor and the
	// harness User-Agent are enforced upstream; a wrong value in either is a
	// 403 that reads like an auth/plan failure. See commandcode_wire.go for
	// the measured contract. The version is read per request so an operator can
	// raise it from the dashboard without a restart.
	if conn.Format == "commandcode" {
		applyCommandCodeWireHeaders(upReq.Header, commandCodeCLIVersion(p.db.GetSetting))
	}
	// OpenCode Zen is fail-closed behind opencode_zen_enabled. When on, apply
	// the CLI fingerprint headers + built-in tools that the upstream requires;
	// without them the free lane answers 403 FreeTierError. The flag is read
	// per request so the dashboard toggle takes effect without a restart.
	if strings.EqualFold(conn.Format, "opencodezen") && opencodeZenEnabled(p) {
		requestBody = applyOpencodeZenWire(
			upReq, requestBody, r.Header.Get("User-Agent"), conn.APIKey, "cli", time.Now(),
		)
		upReq.Body = io.NopCloser(strings.NewReader(string(requestBody)))
		upReq.ContentLength = int64(len(requestBody))
	}
	// OpenCode Go inference lane requires x-opencode-session. Without it the
	// upstream answers 400 MissingSessionID. Fail-closed behind
	// opencode_go_enabled; preset connections carry format=openai, so flag +
	// opencode.ai host is the discriminator (no schema change).
	if goEnabledSetting(p) && strings.Contains(strings.ToLower(conn.BaseURL), "opencode.ai") {
		applyOpenCodeGoHeaders(upReq.Header, r.Header.Get("User-Agent"),
			r.Header.Get("x-opencode-session"), "cli")
	}
	return p.client.Do(upReq)
}

// transformForCommandCode converts an OpenAI-format chat completions body
// into the CommandCode Alpha format (threadId/config/params).
// thinkingMode: "auto" (default), "enabled" (force reasoning), "disabled" (no reasoning)
func transformForCommandCode(body []byte, thinkingMode string) []byte {
	var req map[string]any
	if err := json.Unmarshal(body, &req); err != nil {
		return body
	}

	// Extract model — CC Alpha needs provider prefix for DeepSeek models
	model, _ := req["model"].(string)
	// CC Alpha recognizes "deepseek/deepseek-v4-pro" but not bare "deepseek-v4-pro"
	if strings.HasPrefix(model, "deepseek-v4") && !strings.Contains(model, "/") {
		model = "deepseek/" + model
	}

	// Detect DeepSeek reasoning models for thinking control
	isDeepSeekReasoning := strings.Contains(model, "deepseek-v4-pro") || strings.Contains(model, "deepseek-r1")

	// Extract system prompt from messages.
	//
	// CommandCode Alpha's params.messages schema accepts only "user" and
	// "assistant" roles. Verbatim OpenAI `role: "tool"` messages make every
	// follow-up turn of a tool-using conversation fail with:
	//   400 ... expected one of "user"|"assistant" at params.messages[N].role
	// Fold tool results into a user-role message so the result text survives
	// and the conversation keeps working. Assistant tool_calls are left
	// untouched — the upstream accepts them.
	var systemPrompt string
	var userMessages []map[string]any
	var pendingToolBlocks []string
	flushToolBlocks := func() {
		if len(pendingToolBlocks) == 0 {
			return
		}
		userMessages = append(userMessages, map[string]any{
			"role":    "user",
			"content": strings.Join(pendingToolBlocks, "\n\n"),
		})
		pendingToolBlocks = nil
	}
	if msgs, ok := req["messages"].([]any); ok {
		for _, m := range msgs {
			msg, _ := m.(map[string]any)
			role, _ := msg["role"].(string)
			switch {
			case role == "system" || role == "developer":
				flushToolBlocks()
				if content, ok := msg["content"].(string); ok {
					systemPrompt += content + "\n\n"
				}
			case role == "tool" || role == "function":
				// Fold the tool result into a user-role message. Include the
				// tool_call_id when present so the model can correlate it with
				// the assistant tool_calls that preceded it.
				var sb strings.Builder
				if id, ok := msg["tool_call_id"].(string); ok && id != "" {
					fmt.Fprintf(&sb, "[tool result id=%s]", id)
					if name, ok := msg["name"].(string); ok && name != "" {
						fmt.Fprintf(&sb, " name=%s", name)
					}
					sb.WriteString("\n")
				}
				switch content := msg["content"].(type) {
				case string:
					sb.WriteString(content)
				case []any:
					// Some clients send structured tool content; flatten the
					// textual parts rather than dropping the result entirely.
					var parts []string
					for _, item := range content {
						if pm, ok := item.(map[string]any); ok {
							if text, ok := pm["text"].(string); ok {
								parts = append(parts, text)
							}
						}
					}
					sb.WriteString(strings.Join(parts, "\n"))
				}
				pendingToolBlocks = append(pendingToolBlocks, sb.String())
			default:
				// A real user/assistant message breaks the run of tool results,
				// so flush what we have before appending it.
				flushToolBlocks()
				userMessages = append(userMessages, msg)
			}
		}
		flushToolBlocks()
	}
	systemPrompt = strings.TrimSpace(systemPrompt)

	// Max tokens — dynamic floor based on thinking mode
	// When thinking is disabled, lower floor since no reasoning tokens needed
	floorTokens := 8192.0
	if isDeepSeekReasoning && thinkingMode == "disabled" {
		floorTokens = 1024
	}
	maxTokens := 16384.0
	if mt, ok := req["max_tokens"].(float64); ok && mt > 0 {
		if mt > 200000 {
			maxTokens = 200000
		} else if mt < floorTokens {
			maxTokens = floorTokens
		} else {
			maxTokens = mt
		}
	}

	// Stream: CC Alpha only supports streaming. Always send stream=true;
	// the handler will convert SSE → JSON for non-streaming clients.
	stream := true

	params := map[string]any{
		"model":      model,
		"messages":   userMessages,
		"system":     systemPrompt,
		"max_tokens": int(maxTokens),
		"stream":     stream,
	}

	// Thinking mode control for DeepSeek models (mirrors 9router's thinking.type injection)
	if isDeepSeekReasoning && thinkingMode != "auto" {
		params["thinking"] = map[string]any{"type": thinkingMode}
		if thinkingMode == "enabled" {
			params["reasoning_effort"] = "max"
		}
	}

	// CommandCode Alpha expects Anthropic-style tool declarations
	// {name, description, input_schema}. Ported verbatim from 9router's
	// openai-to-commandcode.js:190-210 (convertTools) and the Go fork's
	// commandcodeTools(). Without this the tools are dropped and the model
	// cannot emit native tool_calls.
	if rawTools, ok := req["tools"].([]any); ok && len(rawTools) > 0 {
		projected := make([]any, 0, len(rawTools))
		for _, raw := range rawTools {
			tool, ok := raw.(map[string]any)
			if !ok || tool == nil {
				continue
			}
			var name, description string
			var schema any
			toolType, _ := tool["type"].(string)
			if strings.EqualFold(toolType, "function") {
				fn, _ := tool["function"].(map[string]any)
				if fn != nil {
					name, _ = fn["name"].(string)
					description, _ = fn["description"].(string)
					schema = fn["parameters"]
				}
			} else if n, ok := tool["name"].(string); ok && n != "" {
				name = n
				description, _ = tool["description"].(string)
				if s, ok := tool["input_schema"]; ok {
					schema = s
				} else {
					schema = tool["parameters"]
				}
			}
			if name == "" {
				continue
			}
			if schema == nil {
				schema = map[string]any{"type": "object"}
			}
			entry := map[string]any{"name": name, "input_schema": schema}
			if description != "" {
				entry["description"] = description
			}
			projected = append(projected, entry)
		}
		if len(projected) > 0 {
			params["tools"] = projected
		}
	}

	out := map[string]any{
		"threadId": uuid.New().String(),
		"memory":   "",
		"config": map[string]any{
			"workingDir":    "/tmp",
			"date":          time.Now().Format("2006-01-02"),
			"environment":   "linux",
			"structure":     []any{},
			"isGitRepo":     false,
			"currentBranch": "",
			"mainBranch":    "",
			"gitStatus":     "",
			"recentCommits": []any{},
		},
		"params": params,
	}

	result, _ := json.Marshal(out)
	return result
}

// translateCCAlphaToOpenAI converts CC Alpha SSE events into a standard OpenAI
// JSON chat completion response. CC Alpha streams line-delimited JSON events with
// types like "text-delta", "reasoning-delta", "finish", "provider-metadata", etc.
func translateCCAlphaToOpenAI(raw []byte) []byte {
	var errCheck struct {
		Success *bool `json:"success"`
		Error   *struct {
			Message string `json:"message"`
			Code    string `json:"code"`
		} `json:"error"`
	}
	if err := json.Unmarshal(raw, &errCheck); err == nil && errCheck.Error != nil {
		errResp := map[string]any{
			"error": map[string]any{
				"message": errCheck.Error.Message,
				"type":    "upstream_error",
				"code":    errCheck.Error.Code,
			},
		}
		out, _ := json.Marshal(errResp)
		return out
	}

	lines := strings.Split(string(raw), "\n")
	var contentText, reasoningText strings.Builder
	var finishReason string
	var usage map[string]any
	var modelUsed string
	type ccToolCall struct {
		id, name string
		input    any
	}
	var toolCalls []ccToolCall

	for _, line := range lines {
		line = strings.TrimSpace(line)
		if line == "" || line == "null" || !strings.HasPrefix(line, "{") {
			continue
		}

		var event map[string]any
		if err := json.Unmarshal([]byte(line), &event); err != nil {
			continue
		}

		typ, _ := event["type"].(string)
		switch typ {
		case "text-delta":
			if t, ok := event["text"].(string); ok {
				contentText.WriteString(t)
			}
		case "tool-call":
			// CommandCode emits a tool-call event; expose it as an OpenAI
			// tool_calls entry so clients can execute the tool.
			id, _ := event["toolCallId"].(string)
			name, _ := event["toolName"].(string)
			if name != "" {
				toolCalls = append(toolCalls, ccToolCall{id: id, name: name, input: event["input"]})
			}
		case "reasoning-start":
			// Just an event marker — no text
		case "reasoning-delta":
			if t, ok := event["text"].(string); ok {
				reasoningText.WriteString(t)
			}
		case "reasoning-end":
			// Marker event
		case "finish", "finish-step":
			if fr, ok := event["finishReason"].(string); ok && finishReason == "" {
				finishReason = fr
			}
			if u, ok := event["totalUsage"].(map[string]any); ok && usage == nil {
				usage = u
			}
			if u, ok := event["usage"].(map[string]any); ok && usage == nil {
				usage = u
			}
		case "provider-metadata":
			// Extract model from provider metadata
			if pm, ok := event["providerMetadata"].(map[string]any); ok {
				if g, ok := pm["gateway"].(map[string]any); ok {
					if r, ok := g["routing"].(map[string]any); ok {
						if slug, ok := r["canonicalSlug"].(string); ok && modelUsed == "" {
							modelUsed = slug
						}
					}
				}
			}
		case "start-step":
			// Extract model from request body
			if req, ok := event["request"].(map[string]any); ok {
				if body, ok := req["body"].(map[string]any); ok {
					if opts, ok := body["providerOptions"].(map[string]any); ok {
						if gw, ok := opts["gateway"].(map[string]any); ok {
							if only, ok := gw["only"].([]any); ok && len(only) > 0 && modelUsed == "" {
								if s, ok := only[0].(string); ok {
									modelUsed = s
								}
							}
						}
					}
				}
			}
		}
	}

	content := strings.TrimSpace(contentText.String())
	reasoning := strings.TrimSpace(reasoningText.String())

	if content == "" && reasoning == "" && finishReason == "" && len(toolCalls) == 0 {
		return raw
	}
	if finishReason == "tool-calls" {
		finishReason = "tool_calls"
	}
	if finishReason == "" && len(toolCalls) > 0 {
		finishReason = "tool_calls"
	}

	if modelUsed == "" {
		modelUsed = "deepseek-v4-pro"
	}

	// Build OpenAI-compatible response
	message := map[string]any{
		"role": "assistant",
	}
	if content != "" {
		message["content"] = content
	}
	if reasoning != "" {
		message["reasoning_content"] = reasoning
	}
	if len(toolCalls) > 0 {
		openAITools := make([]map[string]any, 0, len(toolCalls))
		for i, tc := range toolCalls {
			args := tc.input
			if args == nil {
				args = map[string]any{}
			}
			argBytes, _ := json.Marshal(args)
			toolID := tc.id
			if toolID == "" {
				toolID = "call_" + uuid.New().String()[:8]
			}
			openAITools = append(openAITools, map[string]any{
				"id":   toolID,
				"type": "function",
				"function": map[string]any{
					"name":      tc.name,
					"arguments": string(argBytes),
				},
				"index": i,
			})
		}
		message["tool_calls"] = openAITools
	}

	resp := map[string]any{
		"id":      "cc-alpha-" + uuid.New().String()[:8],
		"object":  "chat.completion",
		"created": time.Now().Unix(),
		"model":   modelUsed,
		"choices": []map[string]any{
			{
				"index":         0,
				"message":       message,
				"finish_reason": finishReason,
			},
		},
	}
	if usage != nil {
		resp["usage"] = usage
	}

	out, _ := json.Marshal(resp)
	return out
}

// pipeCCAlphaStreamToOpenAI reads raw line-delimited NDJSON events from CommandCode Alpha
// and streams them as standard OpenAI SSE chunks (data: {...}\n\n) to the client writer.
func (p *ProxyHandler) pipeCCAlphaStreamToOpenAI(body io.Reader, w http.ResponseWriter, flusher http.Flusher, model string, commit *streamCommit) ([]byte, int) {
	scanner := bufio.NewScanner(body)
	buf := make([]byte, 64*1024)
	scanner.Buffer(buf, 256*1024)

	var streamBuffer bytes.Buffer
	reqID := "chatcmpl-" + uuid.New().String()[:12]
	created := time.Now().Unix()
	tokensOut := 0
	toolCallIdx := 0

	// firstContent marks the first frame that carries something a client renders.
	// The 200 for this lane is already on the wire, so the TTFT header cannot be
	// set; the timestamp still feeds metrics.ObserveTTFT, which would otherwise
	// report this lane as infinitely fast (count 0) instead of unmeasured.
	firstContent := func() {
		if commit != nil {
			commit.noteFirstContentFrame()
		}
	}

	for scanner.Scan() {
		line := bytes.TrimSpace(scanner.Bytes())
		if len(line) == 0 || bytes.Equal(line, []byte("null")) || line[0] != '{' {
			continue
		}

		var event map[string]any
		if err := json.Unmarshal(line, &event); err != nil {
			continue
		}

		typ, _ := event["type"].(string)
		switch typ {
		case "text-delta":
			if t, ok := event["text"].(string); ok && t != "" {
				firstContent()
				chunk := map[string]any{
					"id":      reqID,
					"object":  "chat.completion.chunk",
					"created": created,
					"model":   model,
					"choices": []map[string]any{
						{
							"index":         0,
							"delta":         map[string]any{"content": t},
							"finish_reason": nil,
						},
					},
				}
				if chunkBytes, err := json.Marshal(chunk); err == nil {
					w.Write([]byte("data: "))
					w.Write(chunkBytes)
					w.Write([]byte("\n\n"))
					if flusher != nil {
						flusher.Flush()
					}
				}
				streamBuffer.WriteString(t)
				tokensOut++
			}
		case "tool-call":
			// Emit an OpenAI-style tool_call delta chunk. CommandCode's
			// `input` object is the already-parsed arguments.
			id, _ := event["toolCallId"].(string)
			name, _ := event["toolName"].(string)
			if id != "" && name != "" {
				argBytes, _ := json.Marshal(event["input"])
				if event["input"] == nil {
					argBytes = []byte("{}")
				}
				chunk := map[string]any{
					"id":      reqID,
					"object":  "chat.completion.chunk",
					"created": created,
					"model":   model,
					"choices": []map[string]any{
						{
							"index":         0,
							"delta":         map[string]any{"tool_calls": []any{map[string]any{"index": toolCallIdx, "id": id, "type": "function", "function": map[string]any{"name": name, "arguments": string(argBytes)}}}},
							"finish_reason": nil,
						},
					},
				}
				toolCallIdx++
				if chunkBytes, err := json.Marshal(chunk); err == nil {
					w.Write([]byte("data: "))
					w.Write(chunkBytes)
					w.Write([]byte("\n\n"))
					if flusher != nil {
						flusher.Flush()
					}
				}
			}
		case "reasoning-delta":
			if t, ok := event["text"].(string); ok && t != "" {
				chunk := map[string]any{
					"id":      reqID,
					"object":  "chat.completion.chunk",
					"created": created,
					"model":   model,
					"choices": []map[string]any{
						{
							"index":         0,
							"delta":         map[string]any{"reasoning_content": t},
							"finish_reason": nil,
						},
					},
				}
				if chunkBytes, err := json.Marshal(chunk); err == nil {
					w.Write([]byte("data: "))
					w.Write(chunkBytes)
					w.Write([]byte("\n\n"))
					if flusher != nil {
						flusher.Flush()
					}
				}
				tokensOut++
			}
		case "finish", "finish-step":
			fr := "stop"
			if rfr, ok := event["finishReason"].(string); ok && rfr != "" {
				if rfr == "tool-calls" {
					fr = "tool_calls"
				} else {
					fr = rfr
				}
			}
			chunk := map[string]any{
				"id":      reqID,
				"object":  "chat.completion.chunk",
				"created": created,
				"model":   model,
				"choices": []map[string]any{
					{
						"index":         0,
						"delta":         map[string]any{},
						"finish_reason": fr,
					},
				},
			}
			if chunkBytes, err := json.Marshal(chunk); err == nil {
				w.Write([]byte("data: "))
				w.Write(chunkBytes)
				w.Write([]byte("\n\n"))
				if flusher != nil {
					flusher.Flush()
				}
			}
		}
	}

	w.Write([]byte("data: [DONE]\n\n"))
	if flusher != nil {
		flusher.Flush()
	}

	return streamBuffer.Bytes(), tokensOut
}

func (p *ProxyHandler) resolveRoute(model string) ([]*Connection, string, string, error) {
	model = p.resolveAlias(model)

	// Auto-combo (Gap #2): "auto", "auto/coding", "auto/fast", "auto/cheap"
	// resolve to the live connection ranked best-first by the 6-factor scorer
	// (health, quota, cost, latency, success, freshness). Falls through to the
	// normal path if no providers can be assembled.
	if combo.AutoAliasExists(model) {
		if conns, resolved, ok := p.resolveAutoCombo(model); ok && len(conns) > 0 {
			return conns, resolved, model, nil
		}
	}

	// Tiered fallback (Gap #5): the "tiered" alias orders candidates by tier —
	// subscription → api_key → cheap → free — and auto-downgrades when a tier is
	// exhausted. Built from live providers grouped by cost.
	if model == "tiered" || model == "tier" {
		if conns, resolved, ok := p.resolveTieredCombo(); ok && len(conns) > 0 {
			return conns, resolved, model, nil
		}
	}

	if conns, resolved, ok := p.resolveCombo(model); ok && len(conns) > 0 {
		return conns, resolved, model, nil
	}
	conn, err := p.findConnectionForModel(model)
	if err != nil {
		return nil, model, "", err
	}
	candidates := []*Connection{conn}

	// Model-level fallback (Gap #6): append connections that serve the
	// configured fallback models for this model. When every connection for the
	// primary model fails, the request loop continues onto these instead of
	// giving up — fallback across MODELS, not just across connections of the
	// same model. Deduplicated by connection ID.
	candidates = p.appendModelFallbacks(candidates, model)
	// Deduplicate by pool: keep only one connection per pool_id
	candidates = p.dedupCandidatesByPool(candidates)

	// Spend-expiring-first, applied here so every caller of resolveRoute sees the
	// router's intended ORDER. Widening to the other accounts serving the model is
	// deliberately NOT done here: it happens in the request path after the hedge
	// decision (see widenCandidatesForRotation), because a multi-candidate list at
	// this point would make plain model routes hedge and bill two accounts.
	candidates = p.orderCandidatesByExpiry(candidates)
	return candidates, model, "", nil
}

// dedupCandidatesByPool returns a deduplicated slice where at most one
// connection per non-empty pool_id is kept (any extra connections from
// the same pool are dropped). Connections with empty pool_id are kept.
func (p *ProxyHandler) dedupCandidatesByPool(candidates []*Connection) []*Connection {
	seenPools := make(map[string]bool)
	out := make([]*Connection, 0, len(candidates))
	for _, c := range candidates {
		if c == nil {
			continue
		}
		if c.PoolID != "" {
			if seenPools[c.PoolID] {
				continue // already have a connection from this pool
			}
			seenPools[c.PoolID] = true
		}
		out = append(out, c)
	}
	return out
}

// appendModelFallbacks expands a candidate list with connections serving the
// fallback models configured for `model` (via the fallback engine's model
// chains). Existing connection IDs are not duplicated.
func (p *ProxyHandler) appendModelFallbacks(candidates []*Connection, model string) []*Connection {
	if p.fb == nil {
		return candidates
	}
	fallbackModels := p.fb.GetModelFallback(model)
	if len(fallbackModels) == 0 {
		return candidates
	}
	seen := map[string]bool{}
	for _, c := range candidates {
		seen[c.ID] = true
	}
	for _, fm := range fallbackModels {
		if fm == "" || fm == model {
			continue
		}
		for _, c := range p.connectionsForModelAndIDs(fm, nil) {
			if c == nil || seen[c.ID] {
				continue
			}
			seen[c.ID] = true
			candidates = append(candidates, c)
		}
	}
	return candidates
}

// resolveAutoCombo builds the ordered candidate list for an auto alias.
//
// BEHAVIOUR CHANGE (Task 5 + 6): the returned []*Connection is no longer "one
// connection, one model chosen globally". Each returned connection is a
// per-candidate COPY whose TargetModel is THAT candidate's model, and the same
// connection may legitimately appear several times with different models. The
// request loop already honours conn.TargetModel per attempt (it rewrites the
// outbound body when TargetModel != resolvedModel), so attempt N uses candidate
// N's model — that is Task 6, and it is why this widening is safe.
//
// Previously this sorted CONNECTIONS with combo.ResolveAuto and pinned the top
// connection's model for every attempt. With several models per connection that
// would have sent each attempt a model belonging to a different candidate.
func (p *ProxyHandler) resolveAutoCombo(mode string) ([]*Connection, string, bool) {
	cands := p.buildAutoCandidatesForMode(mode)
	if len(cands) == 0 {
		return nil, mode, false
	}

	// combo.ResolveAuto still gets a say in connection ORDERING (it knows the
	// lane's connection weights: quota, cost, freshness), but the model set and
	// the per-model ranking come from buildAutoCandidatesForMode. Resolving to
	// combined keys keeps one entry per (connection, model).
	providers, _, _ := p.autoProvidersFromCandidates(cands)
	if len(providers) > 0 {
		ranked := combo.ResolveAuto(mode, providers)
		if len(ranked) > 0 {
			byKey := make(map[string]autoCandidate, len(cands))
			for _, ac := range cands {
				byKey[ac.key()] = ac
			}
			ordered := make([]autoCandidate, 0, len(cands))
			used := make(map[string]bool, len(cands))
			for _, pr := range ranked {
				if ac, ok := byKey[pr.ID]; ok && !used[pr.ID] {
					used[pr.ID] = true
					ordered = append(ordered, ac)
				}
			}
			// Anything ResolveAuto did not return (it returns all inputs today,
			// but this must not depend on that) keeps its per-model rank, after
			// the ones it ordered.
			for _, ac := range cands {
				if !used[ac.key()] {
					ordered = append(ordered, ac)
				}
			}
			cands = ordered
		}
	}

	out := make([]*Connection, 0, len(cands))
	resolvedModel := ""
	for _, ac := range cands {
		out = append(out, ac.conn)
		if resolvedModel == "" {
			resolvedModel = ac.model
		}
	}
	if len(out) == 0 {
		return nil, mode, false
	}

	// Operator diagnostic: this is the evidence that auto-routing considers MORE
	// THAN ONE model/connection, which used to be impossible (one model per
	// connection, chosen alphabetically). Gated behind auto_router_debug.
	if len(cands) > 1 {
		var b strings.Builder
		for i, ac := range cands {
			if i > 0 {
				b.WriteString(" > ")
			}
			fmt.Fprintf(&b, "%s/%s", ac.conn.ID, ac.model)
			if !ac.health.Alive {
				b.WriteString("(dead)")
			}
		}
		p.autoDebugf("mode=%s candidates=%d conns=%d order: %s",
			mode, len(cands), countDistinctConns(cands), b.String())
	}

	return out, resolvedModel, true
}

// countDistinctConns counts how many distinct connections a candidate list spans.
func countDistinctConns(cands []autoCandidate) int {
	seen := make(map[string]bool, len(cands))
	for _, ac := range cands {
		seen[ac.conn.ID] = true
	}
	return len(seen)
}

// resolveTieredCombo orders candidates across tiers (subscription → api_key →
// cheap → free) using combo.AutoBuildCombo, which groups live providers by
// cost-per-token. The current (highest-priority non-exhausted) tier's providers
// come first, then remaining tiers as fallback. This gives the request loop a
// tier-ordered candidate list so it naturally downgrades on failure.
//
// Each returned connection is a per-candidate copy carrying its own TargetModel,
// so a tier change also changes the model actually sent (same contract as
// resolveAutoCombo — see the Task 5/6 note there).
func (p *ProxyHandler) resolveTieredCombo() ([]*Connection, string, bool) {
	cands := p.buildAutoCandidates()
	if len(cands) == 0 {
		return nil, "tiered", false
	}
	byKey := make(map[string]autoCandidate, len(cands))
	for _, ac := range cands {
		byKey[ac.key()] = ac
	}

	providers, _, _ := p.autoProvidersFromCandidates(cands)
	if len(providers) == 0 {
		return nil, "tiered", false
	}
	tc := combo.AutoBuildCombo(providers)
	if tc == nil {
		return nil, "tiered", false
	}

	// Current active tier first, then the remaining providers as fallback.
	seen := make(map[string]bool, len(cands))
	out := make([]*Connection, 0, len(cands))
	appendProvider := func(pr combo.Provider) {
		if seen[pr.ID] {
			return
		}
		if ac, ok := byKey[pr.ID]; ok {
			seen[pr.ID] = true
			out = append(out, ac.conn)
		}
	}
	for _, pr := range tc.Resolve() {
		appendProvider(pr)
	}
	for _, pr := range providers {
		appendProvider(pr)
	}
	if len(out) == 0 {
		return nil, "tiered", false
	}
	// The resolved model is the TOP candidate's model, and each candidate still
	// carries its own — the loop overrides per attempt.
	resolvedModel := out[0].TargetModel
	if resolvedModel == "" {
		resolvedModel = cands[0].model
	}
	return out, resolvedModel, true
}

// buildAutoProviders projects the connection × model candidate set into the
// combo.Provider shape that combo.ResolveAuto / combo.AutoBuildCombo consume.
//
// THE BEHAVIOUR CHANGE (Task 5): this used to return ONE provider per
// connection, built from a `ORDER BY model_id LIMIT 1` subquery. It now returns
// one provider per (connection, selected model) pair, so a provider advertising
// 28 models contributes 28 providers instead of 1.
//
// The three return values keep their original contract for existing callers:
//
//	providers — the flat, unranked list (ResolveAuto/AutoBuildCombo do the sorting)
//	connByID  — keyed by combo.Provider.ID, which is now the COMPOSITE
//	            connection+model identity, because a connection appears once per
//	            model and a bare connection id would collide
//	modelByID — same composite key → that provider's model id
//
// Callers that only need "the connection for this provider" keep working
// unchanged, since connByID lookup returns the right connection for either key
// shape present in `providers`. proxy.go's resolveAutoCombo/resolveTieredCombo
// are updated in the same commit to use the candidate set directly and no longer
// depend on a one-entry-per-connection assumption.
func (p *ProxyHandler) buildAutoProviders() ([]combo.Provider, map[string]*Connection, map[string]string) {
	return p.autoProvidersFromCandidates(p.buildAutoCandidates())
}

// autoProvidersFromCandidates is buildAutoProviders on an ALREADY BUILT candidate
// set.
//
// Split out because resolveAutoCombo and resolveTieredCombo need both the
// candidates (for per-model ordering and per-attempt models) AND the
// combo.Provider view (for the lane's connection weighting). Building the
// candidate set twice would mean two per-connection model queries and two
// ranking passes for one request; this way each request builds it once.
func (p *ProxyHandler) autoProvidersFromCandidates(cands []autoCandidate) ([]combo.Provider, map[string]*Connection, map[string]string) {
	if len(cands) == 0 {
		return nil, nil, nil
	}

	providers := make([]combo.Provider, 0, len(cands))
	connByID := make(map[string]*Connection, len(cands))
	modelByID := make(map[string]string, len(cands))

	for _, ac := range cands {
		health, quotaRemaining, costPerToken, latency, successRate, lastUsed :=
			p.connAutoMetrics(ac.conn.ID, ac.conn.Name)

		key := ac.key()
		connByID[key] = ac.conn
		modelByID[key] = ac.model

		providers = append(providers, combo.Provider{
			ID:             key,
			Name:           ac.conn.Name,
			Model:          ac.model,
			ConnectionID:   ac.conn.ID,
			APIKey:         ac.conn.APIKey,
			Health:         health,
			QuotaRemaining: quotaRemaining,
			CostPerToken:   costPerToken,
			Latency:        latency,
			SuccessRate:    successRate,
			LastUsed:       lastUsed,
		})
	}

	// Legacy key: also register the bare connection id, but ONLY when it is
	// unambiguous (one model for that connection). A connection with several
	// models must not silently resolve to "whichever model was written last" —
	// that is the class of bug this whole change removes.
	seenConn := make(map[string]int, len(cands))
	for _, ac := range cands {
		seenConn[ac.conn.ID]++
	}
	for _, ac := range cands {
		if seenConn[ac.conn.ID] != 1 {
			continue
		}
		connByID[ac.conn.ID] = ac.conn
		modelByID[ac.conn.ID] = ac.model
	}

	return providers, connByID, modelByID
}

// quotaRemainingFraction returns how much of a connection's daily token budget
// is left, as a 0-1 fraction. Returns 1.0 when no limit is configured.
func (p *ProxyHandler) quotaRemainingFraction(connID string) float64 {
	if p.quota == nil {
		return 1.0
	}
	limit := p.quota.GetLimit(connID)
	if limit == nil || limit.MaxTokensPerDay <= 0 {
		return 1.0
	}
	usage := quota.GetQuota(p.db.Conn(), connID)
	tokensToday, _ := usage["tokens_today"].(int)
	remaining := float64(limit.MaxTokensPerDay-int64(tokensToday)) / float64(limit.MaxTokensPerDay)
	if remaining < 0 {
		return 0
	}
	if remaining > 1 {
		return 1
	}
	return remaining
}

func (p *ProxyHandler) resolveAlias(model string) string {
	v, _ := p.db.GetSetting("aliases")
	if v == "" {
		return model
	}

	// Try array format: [{name: "X", target: "Y"}, ...]
	var arr []any
	if json.Unmarshal([]byte(v), &arr) == nil {
		for _, item := range arr {
			m, _ := item.(map[string]any)
			if m == nil {
				continue
			}
			name, _ := m["name"].(string)
			alias, _ := m["alias"].(string)
			if name == model || alias == model {
				if target, _ := m["target"].(string); target != "" {
					return target
				}
				if mod, _ := m["model"].(string); mod != "" {
					return mod
				}
			}
		}
		return model
	}

	// Try map format: {"alias": {"model": "..."}, ...}
	var m map[string]any
	if json.Unmarshal([]byte(v), &m) == nil {
		if raw, ok := m[model]; ok {
			switch t := raw.(type) {
			case string:
				return t
			case map[string]any:
				if s, _ := t["model"].(string); s != "" {
					return s
				}
			}
		}
	}
	return model
}

func (p *ProxyHandler) resolveCombo(name string) ([]*Connection, string, bool) {
	resolved, err := p.cmb.Resolve(name)
	if err != nil || len(resolved) == 0 {
		return nil, name, false
	}

	// determined below: the first concrete model in candidate order

	var out []*Connection
	resolvedModel := ""
	for _, entry := range resolved {
		// Pool entry: "*" expands to every model this upstream currently
		// serves that the operator selected, ranked best-first. Lets a combo
		// survive upstream model renames without editing the routing.
		if entry.Model == "*" {
			for _, ac := range p.expandPoolEntry(entry.ConnectionID, entry.ProviderID, nil) {
				if resolvedModel == "" {
					resolvedModel = ac.model
				}
				cCopy := *ac.conn
				cCopy.TargetModel = ac.model
				if entry.APIKey != "" {
					cCopy.APIKey = entry.APIKey
				}
				out = append(out, &cCopy)
			}
			continue
		}
		var conns []*Connection
		if entry.ProviderID != "" {
			conns = p.connectionsForModelAndProvider(entry.Model, entry.ProviderID)
		} else if entry.ConnectionID != "" {
			conns = p.connectionsForModelAndIDs(entry.Model, []string{entry.ConnectionID})
		} else {
			conns = p.connectionsForModelAndIDs(entry.Model, nil)
		}
		if resolvedModel == "" && len(conns) > 0 {
			resolvedModel = entry.Model
		}
		for _, c := range conns {
			cCopy := *c
			cCopy.TargetModel = entry.Model
			// If the combo entry specifies an API key, override the connection's key
			if entry.APIKey != "" {
				cCopy.APIKey = entry.APIKey
			}
			out = append(out, &cCopy)
		}
	}
	if len(out) == 0 {
		return nil, name, false
	}
	if resolvedModel == "" {
		resolvedModel = resolved[0].Model
	}
	return out, resolvedModel, true
}

func stringSlice(v any) []string {
	arr, _ := v.([]any)
	out := []string{}
	for _, x := range arr {
		if s, ok := x.(string); ok {
			out = append(out, s)
		}
	}
	return out
}

func (p *ProxyHandler) connectionsForModelAndProvider(model, providerID string) []*Connection {
	rows, err := p.db.Conn().Query(`SELECT c.id, c.name, c.base_url, c.api_key,
		COALESCE(c.oauth_provider,''), c.format, c.chat_path, c.auth_header,
		c.auth_prefix, c.is_active, c.priority, COALESCE(c.pool_id,'')
		FROM discovered_models m JOIN connections c ON m.connection_id=c.id
		WHERE m.model_id=? AND m.is_active=1 AND c.is_active=1 ORDER BY c.priority DESC`, model)
	if err != nil {
		return nil
	}
	var out []*Connection
	for rows.Next() {
		var c Connection
		if rows.Scan(&c.ID, &c.Name, &c.BaseURL, &c.APIKey, &c.OAuthProvider, &c.Format, &c.ChatPath, &c.AuthHeader, &c.AuthPrefix, &c.IsActive, &c.Priority, &c.PoolID) != nil {
			continue
		}
		if provider.RoutingPoolIdentity(c.Format, c.BaseURL, c.ChatPath, c.PoolID) != providerID {
			continue
		}
		c.TargetModel = model
		out = append(out, &c)
	}
	// Close rows before applyConnectionAuth to avoid SQLite MaxOpenConns(1) deadlock.
	rows.Close()
	for _, c := range out {
		p.applyConnectionAuth(c)
	}
	// Combo model entries scope by provider, so this is a routing candidate list
	// and must obey the same credential rule as every other one.
	return p.filterCredentiallessOAuth(out)
}

func (p *ProxyHandler) connectionsForModelAndIDs(model string, ids []string) []*Connection {
	query := `SELECT c.id, c.name, c.base_url, c.api_key, COALESCE(c.oauth_provider,''), c.format, c.chat_path, c.auth_header, c.auth_prefix, c.is_active, c.priority, COALESCE(c.pool_id,'') FROM discovered_models m JOIN connections c ON m.connection_id=c.id WHERE m.model_id=? AND m.is_active=1 AND c.is_active=1`
	args := []any{model}
	var validIDs []string
	for _, id := range ids {
		if strings.TrimSpace(id) != "" {
			validIDs = append(validIDs, id)
		}
	}
	if len(validIDs) > 0 {
		ph := make([]string, len(validIDs))
		for i, id := range validIDs {
			ph[i] = "?"
			args = append(args, id)
		}
		query += " AND c.id IN (" + strings.Join(ph, ",") + ")"
	}
	query += " ORDER BY c.priority DESC"
	rows, err := p.db.Conn().Query(query, args...)
	if err != nil {
		return nil
	}
	var out []*Connection
	for rows.Next() {
		var c Connection
		if rows.Scan(&c.ID, &c.Name, &c.BaseURL, &c.APIKey, &c.OAuthProvider, &c.Format, &c.ChatPath, &c.AuthHeader, &c.AuthPrefix, &c.IsActive, &c.Priority, &c.PoolID) == nil {
			c.TargetModel = model
			out = append(out, &c)
		}
	}
	// Close rows before applyConnectionAuth to avoid SQLite MaxOpenConns(1) deadlock.
	rows.Close()
	for _, c := range out {
		p.applyConnectionAuth(c)
	}
	// Same rule for the explicit-id path: it is how model-level fallbacks and
	// pinned combo entries resolve their candidates.
	return p.filterCredentiallessOAuth(out)
}

// isSyntheticOrMotivationalResponse detects dummy motivational quotes returned
// by broken/unsupported mock upstreams (such as bandelbanget).
func isSyntheticOrMotivationalResponse(body []byte) bool {
	var resp struct {
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
	}
	if err := json.Unmarshal(body, &resp); err != nil || len(resp.Choices) == 0 {
		return false
	}
	content := strings.ToLower(strings.TrimSpace(resp.Choices[0].Message.Content))
	if content == "" {
		return false
	}
	dummyPhrases := []string{
		"actions speak louder than words",
		"keep your eyes on the stars",
		"turn your setbacks into comebacks",
		"nothing worth having comes easy",
		"success is not final, failure is not fatal",
		"small steps every day lead to big results",
		"keep pushing forward, one step at a time",
	}
	for _, phrase := range dummyPhrases {
		if strings.Contains(content, phrase) {
			return true
		}
	}
	return false
}

// widenCandidatesForRotation adds the other accounts serving this model so the
// expiry rotation has something to rotate over, and so a spent account can fail
// over to a healthy one on the same provider.
//
// Why it lives in the request path instead of resolveRoute: resolveRoute runs
// BEFORE the hedge decision, so widening there made plain model routes
// multi-candidate and the hedge fired on them — two billed upstream calls per
// completion (measured on staging). This is called after hedging has been decided,
// and only when hedging is off for this request.
func (p *ProxyHandler) widenCandidatesForRotation(candidates []*Connection, model string) []*Connection {
	if len(candidates) == 0 {
		return candidates
	}
	tried := make([]string, 0, len(candidates))
	seen := make(map[string]bool, len(candidates))
	for _, c := range candidates {
		if c == nil {
			continue
		}
		tried = append(tried, c.ID)
		seen[c.ID] = true
	}
	others := p.findAlternateConnectionsForModel(model, tried)
	if len(others) == 0 {
		return candidates
	}
	out := candidates
	for _, c := range others {
		if c == nil || seen[c.ID] {
			continue
		}
		seen[c.ID] = true
		out = append(out, c)
	}
	out = p.dedupCandidatesByPool(out)
	// Re-apply the order: the appended accounts may expire sooner than the one the
	// router originally picked, and the whole point is to spend them first.
	return p.orderCandidatesByExpiry(out)
}

func (p *ProxyHandler) findConnectionForModel(model string) (*Connection, error) {
	row := p.db.Conn().QueryRow(`
		SELECT c.id, c.name, c.base_url, c.api_key, COALESCE(c.oauth_provider,''), c.format, c.chat_path, c.auth_header, c.auth_prefix, c.is_active, c.priority, COALESCE(c.pool_id,''), COALESCE(c.subscription_ends_at,'')
		FROM discovered_models m
		JOIN connections c ON m.connection_id = c.id
		WHERE m.model_id = ? AND m.is_active = 1 AND c.is_active = 1
		ORDER BY c.priority DESC
		LIMIT 1
	`, model)

	var conn Connection
	var subEnds string
	err := row.Scan(&conn.ID, &conn.Name, &conn.BaseURL, &conn.APIKey, &conn.OAuthProvider, &conn.Format, &conn.ChatPath, &conn.AuthHeader, &conn.AuthPrefix, &conn.IsActive, &conn.Priority, &conn.PoolID, &subEnds)
	if err != nil {
		return nil, fmt.Errorf("model not found: %s", model)
	}
	conn.SubscriptionEndsAt = parseSubscriptionEnd(conn.ID, subEnds)
	p.applyConnectionAuth(&conn)
	return &conn, nil
}

// scanConnections runs the shared connection-column query and folds every row
// into a Connection. Used where more than one candidate is needed
// (findConnectionForModel deliberately returns just one).
//
// CRITICAL: the auth overlay is deferred until AFTER the rowset is drained and
// closed. applyConnectionAuth may touch the database (oauthIdeEnabled ->
// GetSetting) and the pool ceiling is 1 connection, so calling it inside the
// rows.Next() loop made the query wait forever for a connection that the open
// rowset was itself holding. That deadlocked every OAuth IDE provider
// (Antigravity in production) with no log line and no timeout; plain
// connections were unaffected because applyConnectionAuth returns early when
// oauth_provider is empty. See scan_connections_deadlock_test.go.
func (p *ProxyHandler) scanConnections(rows *sql.Rows) []*Connection {
	var out []*Connection
	for rows.Next() {
		var conn Connection
		var subEnds string
		if err := rows.Scan(&conn.ID, &conn.Name, &conn.BaseURL, &conn.APIKey, &conn.OAuthProvider, &conn.Format, &conn.ChatPath, &conn.AuthHeader, &conn.AuthPrefix, &conn.IsActive, &conn.Priority, &conn.PoolID, &subEnds); err != nil {
			continue
		}
		conn.SubscriptionEndsAt = parseSubscriptionEnd(conn.ID, subEnds)
		out = append(out, &conn)
	}
	// Release the only pooled connection before any per-connection auth lookup
	// asks for one. The caller's `defer rows.Close()` is not enough: it runs
	// after this function returns.
	rows.Close()

	for _, conn := range out {
		p.applyConnectionAuth(conn)
	}
	return out
}

// Upstream backoff retry-pass tuning (A+D, 2026-09-30). When every candidate
// reports a backoff hint (Qoder 10605 retryAfterSeconds, or a plain 429/503
// Retry-After header), the request waits per the hint and retries the whole
// pool. Values are vars so tests can shrink them instead of sleeping real
// seconds.
var (
	// maxBackoffRetryPasses bounds how many times a request may re-walk the
	// pool after honouring an upstream backoff hint.
	maxBackoffRetryPasses = 3
	// perPassWaitCap bounds a single wait, even when the hint is larger.
	perPassWaitCap = 45 * time.Second
	// totalBackoffBudget bounds the total time one request may spend in
	// backoff waits across all passes.
	totalBackoffBudget = 90 * time.Second
)

// failureUnlessClientGone records a circuit-breaker failure for the connection,
// UNLESS the request context is already cancelled — a client that gave up mid-request
// is not evidence the upstream is dead. Without this, three clients timing out on a
// slow-but-healthy account open its breaker and take it out of the pool for 30s.
//
// This is deliberately separate from breaker.Failure() rather than a wrapper inside
// the circuit package: the decision "does this attempt count as a failure" belongs
// to the request loop, which is the only place that knows the request context state.
// The breaker itself stays a pure state machine.
//
// Callers that already know the attempt failed for a transport reason (readUpstreamBodyBounded
// returning context.DeadlineExceeded, etc.) should still call this — the context check is
// the cheapest way to distinguish "upstream dead" from "client gone".
func failureUnlessClientGone(breaker *circuit.Breaker, ctx context.Context) {
	if ctx.Err() != nil {
		// Release any HalfOpen probe slot so client cancellation never wedges
		// the circuit breaker permanently in StateHalfOpen.
		breaker.ReleaseHalfOpen()
		return
	}
	breaker.Failure()
}

// findAlternateConnectionsForModel returns every OTHER active connection that
// serves the model, best-first, excluding ones already tried. It exists for a
// single purpose: auth/quota failover. findConnectionForModel returns only the
// top connection (LIMIT 1), so on a 401/403 there is normally no second
// candidate in the loop — the request dies at the locked door. This query is
// run ONLY at the auth-failure point, so normal 429/5xx routing and its
// single-candidate behaviour are untouched.
func (p *ProxyHandler) findAlternateConnectionsForModel(model string, excludeIDs []string) []*Connection {
	// Build the NOT IN clause from the already-tried ids. These come from our
	// own candidate loop, not from user input, so interpolation cannot be
	// influenced by a caller.
	placeholders := make([]string, len(excludeIDs))
	args := []any{model}
	for i, id := range excludeIDs {
		placeholders[i] = "?"
		args = append(args, id)
	}
	exclude := ""
	if len(placeholders) > 0 {
		exclude = " AND c.id NOT IN (" + strings.Join(placeholders, ",") + ")"
	}

	rows, err := p.db.Conn().Query(`
		SELECT c.id, c.name, c.base_url, c.api_key, COALESCE(c.oauth_provider,''), c.format, c.chat_path, c.auth_header, c.auth_prefix, c.is_active, c.priority, COALESCE(c.pool_id,''), COALESCE(c.subscription_ends_at,'')
		FROM discovered_models m
		JOIN connections c ON m.connection_id = c.id
		WHERE m.model_id = ? AND m.is_active = 1 AND c.is_active = 1`+exclude+`
		ORDER BY c.priority DESC
	`, args...)
	if err != nil {
		return nil
	}
	defer rows.Close()
	// Failover alternates must obey the same credential rule as the first pass:
	// appending a connection that cannot mint a token just moves the 401 one
	// candidate later and burns the breaker on the way. Sign-in state is the
	// operator's to fix; routing must not keep re-discovering it.
	return p.filterCredentiallessOAuth(p.scanConnections(rows))
}

func (p *ProxyHandler) getFirstConnection() (*Connection, error) {
	row := p.db.Conn().QueryRow(`
		SELECT id, name, base_url, api_key, COALESCE(oauth_provider,''), format, chat_path, auth_header, auth_prefix, is_active, priority, COALESCE(pool_id,'')
		FROM connections
		WHERE is_active = 1
		ORDER BY priority DESC
		LIMIT 1
	`)

	var conn Connection
	err := row.Scan(&conn.ID, &conn.Name, &conn.BaseURL, &conn.APIKey, &conn.OAuthProvider, &conn.Format, &conn.ChatPath, &conn.AuthHeader, &conn.AuthPrefix, &conn.IsActive, &conn.Priority, &conn.PoolID)
	if err != nil {
		return nil, fmt.Errorf("no active connections")
	}
	p.applyConnectionAuth(&conn)
	return &conn, nil
}

func (p *ProxyHandler) logRequest(model, connID, provider, oauthSessionID string, status int, latencyMs int64, tokensIn, tokensOut int, cached bool, errMsg, taskClass, mode, keyID string) {
	p.logRequestCost(model, connID, provider, oauthSessionID, status, latencyMs, tokensIn, tokensOut, cached, errMsg, taskClass, mode, costSample{}, keyID)
}

// costSample carries an upstream-reported charge alongside a request log row.
//
// Reported is separate from Credits on purpose. A provider that reports 0 credits
// and one that reports nothing are different facts, and collapsing them writes a
// free-looking row for a turn whose price is simply unknown.
type costSample struct {
	Credits      float64
	CachedTokens int
	Reported     bool
}

// logRequestCost is logRequest plus the provider's own cost figures.
//
// The columns stay NULL when nothing was reported, never 0: every non-Qoder
// provider leaves them NULL, and a stored 0 would read as "this request was free"
// on the dashboard. Qoder is the provider that populates them, from its usage
// frame's `credits` and `prompt_tokens_details.cached_tokens`.
func (p *ProxyHandler) logRequestCost(model, connID, provider, oauthSessionID string, status int, latencyMs int64, tokensIn, tokensOut int, cached bool, errMsg, taskClass, mode string, cost costSample, keyID string) {
	cachedInt := 0
	if cached {
		cachedInt = 1
	}
	var creditsVal, cachedTokVal any
	if cost.Reported {
		creditsVal = cost.Credits
		cachedTokVal = cost.CachedTokens
	} else if cost.CachedTokens > 0 {
		cachedTokVal = cost.CachedTokens
	}
	id := uuid.New().String()
	p.db.Conn().Exec(`
		INSERT INTO request_logs (id, connection_id, provider, oauth_session_id, model, status, input_tokens, output_tokens, latency_ms, cached, error, created_at, credits, cached_tokens, key_id)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, datetime('now'), ?, ?, ?)
	`, id, connID, provider, oauthSessionID, model, status, tokensIn, tokensOut, latencyMs, cachedInt, errMsg, creditsVal, cachedTokVal, keyID)
	if p.telemetry != nil {
		p.telemetry.Observe(provider, taskClass, mode, latencyMs, status, cached)
	}
	if connID != "" {
		p.observeQuality(connID, status, latencyMs)
	}
}

func (p *ProxyHandler) emitGenAISpan(r *http.Request, start time.Time, providerName, reqModel, respModel string, status, inTok, outTok, cachedTok int, ttftMs int64, stream, cacheHit bool, errMsg string) {
	if p == nil || p.otelExporter == nil {
		return
	}
	var keyID string
	if pol := virtualKeyPolicyFromContext(r); pol != nil {
		keyID = pol.ID
	}
	p.otelExporter.Record(otel.GenAISpan{
		Name:          "gen_ai.chat",
		Traceparent:   r.Header.Get("traceparent"),
		StartTime:     start,
		EndTime:       time.Now(),
		Provider:      providerName,
		RequestModel:  reqModel,
		ResponseModel: respModel,
		StatusCode:    status,
		InputTokens:   inTok,
		OutputTokens:  outTok,
		CachedTokens:  cachedTok,
		TTFTMs:        ttftMs,
		Stream:        stream,
		CacheHit:      cacheHit,
		RequestID:     r.Header.Get("X-Request-ID"),
		KeyID:         keyID,
		ErrorMsg:      errMsg,
	})
}

func (p *ProxyHandler) HandleEmbeddings(w http.ResponseWriter, r *http.Request) {
	const maxProxyRequestBytes = 32 << 20 // 32 MiB request body cap
	r.Body = http.MaxBytesReader(w, r.Body, maxProxyRequestBytes)
	body, err := io.ReadAll(r.Body)
	if err != nil {
		if strings.Contains(err.Error(), "request body too large") {
			http.Error(w, `{"error":"request body too large"}`, http.StatusRequestEntityTooLarge)
			return
		}
		http.Error(w, `{"error":"failed to read request body"}`, http.StatusBadRequest)
		return
	}
	defer r.Body.Close()

	var req map[string]any
	if err := json.Unmarshal(body, &req); err != nil {
		http.Error(w, `{"error":"invalid JSON body"}`, http.StatusBadRequest)
		return
	}

	model, _ := req["model"].(string)
	if model == "" {
		model = "text-embedding-3-small"
	}

	conn, err := p.findConnectionForModel(model)
	if err != nil {
		conn, err = p.getFirstConnection()
		if err != nil {
			http.Error(w, fmt.Sprintf(`{"error":"no connection found for model %s"}`, model), http.StatusNotFound)
			return
		}
	}

	var upReq *http.Request
	if p.embedderSDK {
		// F2.5 SDK path: build the upstream request via the provider Embedder.
		// This produces a byte-for-byte identical request to the inline path
		// below (same URL, POST, Content-Type, faithful auth, body passthrough).
		upReq, err = p.buildEmbeddingsViaSDK(r.Context(), conn, body)
		if err != nil {
			http.Error(w, `{"error":"failed to create upstream request"}`, http.StatusInternalServerError)
			return
		}
	} else {
		// Legacy inline path: default OFF. The URL join goes through
		// provider.JoinUpstreamPath so a base that already ends in "/v1" does
		// not yield "/v1/v1/embeddings"; the SDK path applies the same rule, so
		// the two stay byte-identical.
		upstreamURL := provider.JoinUpstreamPath(conn.BaseURL, "/v1/embeddings")
		upReq, err = http.NewRequestWithContext(r.Context(), "POST", upstreamURL, strings.NewReader(string(body)))
		if err != nil {
			http.Error(w, `{"error":"failed to create upstream request"}`, http.StatusInternalServerError)
			return
		}

		upReq.Header.Set("Content-Type", "application/json")
		upReq.Header.Set("Accept-Encoding", "identity")
		authHeader := conn.AuthHeader
		if authHeader == "" {
			authHeader = "Authorization"
		}
		authPrefix := conn.AuthPrefix
		if authPrefix == "" {
			authPrefix = "Bearer "
		}
		if conn.APIKey != "" {
			upReq.Header.Set(authHeader, authPrefix+conn.APIKey)
		}
	}

	resp, err := p.client.Do(upReq)
	if err != nil {
		http.Error(w, fmt.Sprintf(`{"error":"upstream error: %s"}`, err.Error()), http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()

	for k, v := range resp.Header {
		// Skip hop-by-hop and transport headers that conflict with the
		// downstream response writer. Go's http.Transport auto-decompresses
		// gzip and clears Content-Length; forwarding a stale or zero value
		// causes the client to see an empty body even when w.Write() has
		// data. Content-Encoding is likewise handled by the transport.
		switch strings.ToLower(k) {
		case "content-length", "content-encoding", "transfer-encoding":
			continue
		}
		for _, vv := range v {
			w.Header().Add(k, vv)
		}
	}
	w.WriteHeader(resp.StatusCode)
	io.Copy(w, resp.Body)
}

// modelFromNonChatRequest extracts the model a non-chat request is asking for.
// Two wire shapes reach these endpoints:
//
//   - JSON (embeddings, images, audio/speech): a top-level "model" field.
//   - multipart/form-data (audio/transcriptions): a "model" form field, which
//     never appears in the JSON decode and would otherwise be invisible.
//
// The body bytes are already buffered by the caller, so parsing here consumes
// nothing — the original bytes are still forwarded verbatim. An unparseable or
// model-less body yields "", which the caller treats as "fall back to the first
// connection", preserving the pre-change behaviour.
func modelFromNonChatRequest(contentType string, body []byte) string {
	if mt, params, err := mime.ParseMediaType(contentType); err == nil && strings.HasPrefix(mt, "multipart/") {
		boundary := params["boundary"]
		if boundary == "" {
			return ""
		}
		mr := multipart.NewReader(bytes.NewReader(body), boundary)
		for {
			part, err := mr.NextPart()
			if err != nil {
				return ""
			}
			if part.FormName() == "model" && part.FileName() == "" {
				v, err := io.ReadAll(io.LimitReader(part, 1<<12))
				part.Close()
				if err != nil {
					return ""
				}
				return strings.TrimSpace(string(v))
			}
			part.Close()
		}
	}

	var parsed map[string]any
	if err := json.Unmarshal(body, &parsed); err != nil {
		return ""
	}
	model, _ := parsed["model"].(string)
	return strings.TrimSpace(model)
}

// resolveNonChatConnection picks the connection that serves the requested
// model, falling back to the first active connection when the model is absent
// or unknown to any connection.
//
// Non-chat endpoints previously called getFirstConnection() unconditionally,
// so in any install with more than one connection the request went to whichever
// connection ranked highest by priority — not the one that actually owns the
// model. The fallback is retained deliberately: a body with no "model" field is
// legal for some providers, and turning those into a 404 would be a regression.
func (p *ProxyHandler) resolveNonChatConnection(model string) (*Connection, error) {
	if model != "" {
		if conn, err := p.findConnectionForModel(model); err == nil {
			return conn, nil
		}
	}
	return p.getFirstConnection()
}

func (p *ProxyHandler) proxyPath(w http.ResponseWriter, r *http.Request, upstreamPath string) {
	body, _ := io.ReadAll(r.Body)
	var reqBody io.Reader = bytes.NewReader(body)
	// Route on the model named in the body, not on "whatever connection sorts
	// first". Reading the body for routing is safe: reqBody above wraps the
	// same bytes, so the upstream still receives them unchanged.
	conn, err := p.resolveNonChatConnection(modelFromNonChatRequest(r.Header.Get("Content-Type"), body))
	if err != nil {
		http.Error(w, `{"error":"no active connections"}`, 404)
		return
	}
	// provider.JoinUpstreamPath, not naive concatenation: every catalogue preset
	// stores a base URL that already ends in "/v1", and appending the canonical
	// "/v1/..." path to that produced "/v1/v1/..." — a 404 on every provider.
	upReq, err := http.NewRequestWithContext(r.Context(), "POST", provider.JoinUpstreamPath(conn.BaseURL, upstreamPath), reqBody)
	if err != nil {
		http.Error(w, err.Error(), 500)
		return
	}

	upReq.Header.Set("Content-Type", r.Header.Get("Content-Type"))
	if upReq.Header.Get("Content-Type") == "" {
		upReq.Header.Set("Content-Type", "application/json")
	}
	upReq.Header.Set("Accept-Encoding", "identity")
	if conn.APIKey != "" {
		h := conn.AuthHeader
		if h == "" {
			h = "Authorization"
		}
		pfx := conn.AuthPrefix
		if pfx == "" {
			pfx = "Bearer "
		}
		upReq.Header.Set(h, pfx+conn.APIKey)
	}
	resp, err := p.client.Do(upReq)
	if err != nil {
		http.Error(w, fmt.Sprintf(`{"error":"upstream error: %s"}`, err.Error()), 502)
		return
	}
	defer resp.Body.Close()
	for k, v := range resp.Header {
		// Skip hop-by-hop and transport headers that conflict with the
		// downstream response writer. Go's http.Transport auto-decompresses
		// gzip and clears Content-Length; forwarding a stale or zero value
		// causes the client to see an empty body even when w.Write() has
		// data. Content-Encoding is likewise handled by the transport.
		switch strings.ToLower(k) {
		case "content-length", "content-encoding", "transfer-encoding":
			continue
		}
		for _, vv := range v {
			w.Header().Add(k, vv)
		}
	}
	w.WriteHeader(resp.StatusCode)
	io.Copy(w, resp.Body)
}

func (p *ProxyHandler) HandleImages(w http.ResponseWriter, r *http.Request) {
	p.proxyPath(w, r, "/v1/images/generations")
}
func (p *ProxyHandler) HandleAudioSpeech(w http.ResponseWriter, r *http.Request) {
	p.proxyPath(w, r, "/v1/audio/speech")
}
func (p *ProxyHandler) HandleAudioTranscriptions(w http.ResponseWriter, r *http.Request) {
	p.proxyPath(w, r, "/v1/audio/transcriptions")
}

// buildPromptText extracts the user-facing text from chat messages for memory embedding.
func buildPromptText(messages []any) string {
	var b strings.Builder
	for _, m := range messages {
		msg, ok := m.(map[string]any)
		if !ok {
			continue
		}
		role, _ := msg["role"].(string)
		content, _ := msg["content"].(string)
		if content != "" && (role == "user" || role == "system") {
			b.WriteString(content)
			b.WriteString(" ")
		}
	}
	return strings.TrimSpace(b.String())
}

// truncate shortens text to maxLen characters.
func truncate(s string, maxLen int) string {
	runes := []rune(s)
	if len(runes) <= maxLen {
		return s
	}
	return string(runes[:maxLen]) + "..."
}

// handleReflectLoop runs the self-review auto-fix loop triggered by X-Lintasan-Reflect header.
// Must be called BEFORE any upstream response is written — it owns the full request flow.
func (p *ProxyHandler) handleReflectLoop(r *http.Request, model string, messages []any, maxTokens int, w http.ResponseWriter) {
	reflectHeader := r.Header.Get("X-Lintasan-Reflect")
	maxIter := 3
	if n, err := strconv.Atoi(reflectHeader); err == nil && n >= 1 && n <= 5 {
		maxIter = n
	}

	verifyRaw := r.Header.Get("X-Lintasan-Reflect-Verify")
	if verifyRaw == "" {
		verifyRaw = "text"
	}

	// Parse verify mode. Host filesystem pytest execution is permanently
	// disabled over HTTP because caller-controlled file paths + unsandboxed
	// subprocess execution constitute arbitrary file write and host RCE.
	var verifyMode string
	var testFile, codeModule string
	if strings.HasPrefix(verifyRaw, "pytest:") || verifyRaw == "pytest" {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`{"error":"host pytest reflection is disabled for security"}`))
		return
	}
	verifyMode = verifyRaw

	// Build initial prompt from the last user message
	initialPrompt := ""
	for i := len(messages) - 1; i >= 0; i-- {
		msg, ok := messages[i].(map[string]any)
		if !ok {
			continue
		}
		role, _ := msg["role"].(string)
		if role == "user" {
			if content, ok := msg["content"].(string); ok {
				initialPrompt = content
			}
			break
		}
	}
	if initialPrompt == "" {
		http.Error(w, `{"error":"no user message found for reflect loop"}`, http.StatusBadRequest)
		return
	}

	ctx := r.Context()

	// Create LLM generator that resolves connection + calls upstream with format translation
	generator := func(prompt string, prevErrors []string) (string, error) {
		conn, err := p.findConnectionForModel(model)
		if err != nil {
			return "", fmt.Errorf("no connection for model %s: %w", model, err)
		}

		perIterTokens := maxTokens / maxIter
		if perIterTokens < 256 {
			perIterTokens = 256
		}

		reqBody := map[string]any{
			"model": model,
			"messages": []map[string]any{
				{"role": "user", "content": prompt},
			},
			"max_tokens": float64(perIterTokens),
			"stream":     false,
		}
		bodyBytes, err := json.Marshal(reqBody)
		if err != nil {
			return "", err
		}

		resp, err := p.doUpstream(r, conn, bodyBytes)
		if err != nil {
			return "", err
		}
		defer resp.Body.Close()

		respBytes, err := io.ReadAll(resp.Body)
		if err != nil {
			return "", err
		}

		// CC Alpha format translation
		if conn.Format == "commandcode" {
			respBytes = translateCCAlphaToOpenAI(respBytes)
		}

		// Extract text from OpenAI response
		var respObj map[string]any
		if err := json.Unmarshal(respBytes, &respObj); err != nil {
			return string(respBytes), nil
		}
		if choices, ok := respObj["choices"].([]any); ok && len(choices) > 0 {
			if choice, ok := choices[0].(map[string]any); ok {
				if msg, ok := choice["message"].(map[string]any); ok {
					if content, ok := msg["content"].(string); ok {
						return content, nil
					}
					// DeepSeek: content might be empty, reasoning_content has answer
					if rc, ok := msg["reasoning_content"].(string); ok && rc != "" {
						return rc, nil
					}
				}
			}
		}
		return string(respBytes), nil
	}

	// Create verifier
	var verifier reflect.Verifier
	switch verifyMode {
	case "pytest":
		verifier = reflect.NewPytestVerifier(testFile, codeModule)
	case "syntax":
		verifier = reflect.NewSyntaxVerifier()
	default:
		// Text verifier: just checks response is non-empty
		verifier = func(output string) reflect.VerifyResult {
			if output == "" {
				return reflect.VerifyResult{Score: 0, Errors: []string{"empty response"}}
			}
			return reflect.VerifyResult{Score: 1.0, Passed: 1, Total: 1}
		}
	}

	result, err := reflect.Reflect(ctx, maxIter, generator, verifier, initialPrompt, true)
	if err != nil {
		http.Error(w, fmt.Sprintf(`{"error":"reflect loop failed: %s"}`, err.Error()), http.StatusInternalServerError)
		return
	}

	// Build OpenAI-compatible response with best result
	resp := map[string]any{
		"id":      "reflect-" + uuid.New().String()[:8],
		"object":  "chat.completion",
		"created": time.Now().Unix(),
		"model":   model,
		"choices": []map[string]any{
			{
				"index": 0,
				"message": map[string]any{
					"role":    "assistant",
					"content": result.BestResponse,
				},
				"finish_reason": "stop",
			},
		},
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("X-Lintasan-Reflect-Iterations", fmt.Sprintf("%d", result.Iterations))
	w.Header().Set("X-Lintasan-Reflect-Score", fmt.Sprintf("%.0f", result.BestScore*100))
	json.NewEncoder(w).Encode(resp)

	fmt.Fprintf(os.Stderr, "reflect: %d iterations, best=%.0f%%, duration=%v\n",
		result.Iterations, result.BestScore*100, result.Duration)
}

// autoIndex stores a completion in vector memory when X-Lintasan-Index header is "true".
func (p *ProxyHandler) autoIndex(r *http.Request, model string, messages []any, response string, promptTokens, completionTokens int) {
	if r.Header.Get("X-Lintasan-Index") != "true" {
		return
	}
	if p.mem == nil || !p.mem.Available() {
		return
	}

	// Build prompt from messages
	prompt := memory.Prompt{Model: model}
	for _, m := range messages {
		msg, ok := m.(map[string]any)
		if !ok {
			continue
		}
		role, _ := msg["role"].(string)
		content, _ := msg["content"].(string)
		prompt.Messages = append(prompt.Messages, memory.Message{Role: role, Content: content})
	}

	tags := []string{model, time.Now().UTC().Format("2006-01-02")}
	_, _, err := p.mem.Store.IndexCompletion(prompt, response, 0, tags, promptTokens, completionTokens)
	if err != nil {
		fmt.Fprintf(os.Stderr, "memory: auto-index failed: %v\n", err)
	}
}
