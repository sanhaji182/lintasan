package server

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/sanhaji182/lintasan-go/internal/auth"
	"github.com/sanhaji182/lintasan-go/internal/cache"
	"github.com/sanhaji182/lintasan-go/internal/config"
	"github.com/sanhaji182/lintasan-go/internal/conversation"
	"github.com/sanhaji182/lintasan-go/internal/db"
	"github.com/sanhaji182/lintasan-go/internal/discover"
	"github.com/sanhaji182/lintasan-go/internal/freeproviders"
	"github.com/sanhaji182/lintasan-go/internal/logging"
	"github.com/sanhaji182/lintasan-go/internal/mcp"
	"github.com/sanhaji182/lintasan-go/internal/metrics"
	"github.com/sanhaji182/lintasan-go/internal/mitm"
	"github.com/sanhaji182/lintasan-go/internal/models"
	"github.com/sanhaji182/lintasan-go/internal/netutil"
	"github.com/sanhaji182/lintasan-go/internal/otel"
	"github.com/sanhaji182/lintasan-go/internal/plugin"
	"github.com/sanhaji182/lintasan-go/internal/ratelimit"
	"github.com/sanhaji182/lintasan-go/internal/rtk"
	"github.com/sanhaji182/lintasan-go/internal/version"
	"github.com/sanhaji182/lintasan-go/internal/websearch"
)

type Server struct {
	cfg            *config.Config
	db             *db.DB
	mux            *http.ServeMux
	proxy          *ProxyHandler
	memHandler     *MemoryHandler         // vector memory API handler
	mitmProxy      *mitm.MITMProxy        // MITM bridge for IDE interception
	oauthMgr       *auth.OAuthManager     // OAuth session manager
	userMgr        *auth.UserManager      // Dashboard user manager
	authHandler    *auth.AuthHandler      // HTTP auth handlers
	pluginMgr      *plugin.Manager        // JS plugin engine (also in proxy.pm)
	discoverer     *discover.Discoverer   // auto model discovery
	fpScanner      *freeproviders.Scanner // free provider scanner
	rtkComp        *rtk.Compressor        // RTK token compressor
	webSearch      *websearch.Engine      // web search engine
	mcpServer      *mcp.Server            // MCP protocol server
	mitmOnce       sync.Once              // ensures MITM starts exactly once
	mitmSecret     string                 // random per-boot MITM bypass secret (empty = disabled)
	setup          setupState             // bootstrap/active one-way latch
	metrics        *metrics.Registry      // Prometheus metrics registry (/metrics)
	startTime      time.Time              // server boot timestamp, used by /health
	accessLogStore *logging.LogStore      // in-memory access log ring buffer
	comboMu        sync.Mutex             // serializes combo read-check-write mutations

	// Persistent chat conversations (dashboard "Chat" surface). Lazily built on
	// first use so servers constructed before this feature existed still work,
	// and so a migration failure surfaces per-request instead of at boot.
	chatStore    *conversation.Store
	chatStoreErr error
	chatStoreMu  sync.Mutex

	// chatUpstreamURL overrides the loopback gateway address used for chat turns.
	// Empty means "this process's own /v1/chat/completions", which is what
	// production always uses. Tests set it to a stub server; nothing else should.
	chatUpstreamURL string

	// muse2api sidecar admin proxy. The admin key is server-side only; the
	// dashboard calls /api/muse/* and never sees it. See muse_handlers.go.
	museBaseURL  string
	museAdminKey string
	museClient   *http.Client

	// One-time import tokens for the browser extension. They authenticate only
	// POST /muse/import (cookie upload) and expire after museImportTokenTTL.
	museImportMu     sync.Mutex
	museImportTokens map[string]time.Time

	// Remote browser login: an isolated browser context inside the sidecar's
	// Chromium. The user logs into muse.ai through screenshot frames; cookies
	// are captured automatically. See muse_browser.go.
	museCDPURL          string
	museBrowserMu       sync.Mutex
	museBrowserSessions map[string]*museBrowserSession

	// loginLimiter throttles POST /api/auth/login attempts per client IP.
	loginLimiter *ratelimit.Limiter
	// otelExporter exports GenAI spans via OTLP/HTTP when OTEL_EXPORTER_OTLP_ENDPOINT is set.
	otelExporter *otel.Exporter
}

type authPrincipalCtxKey struct{}

const (
	authPrincipalMasterKey = "master_key"
	authPrincipalAPIKey    = "api_key"
)

func isMasterKeyRequest(r *http.Request) bool {
	if r == nil {
		return false
	}
	v, _ := r.Context().Value(authPrincipalCtxKey{}).(string)
	return v == authPrincipalMasterKey
}

func isProxyAPIKeyRequest(r *http.Request) bool {
	if r == nil {
		return false
	}
	v, _ := r.Context().Value(authPrincipalCtxKey{}).(string)
	return v == authPrincipalAPIKey
}

// isProxyDataPlanePath reports whether path is part of the LLM proxy / MCP
// data plane that dashboard-issued API keys are permitted to call.
func isProxyDataPlanePath(path string) bool {
	return strings.HasPrefix(path, "/v1/") ||
		strings.HasPrefix(path, "/v1beta/") ||
		path == "/mcp" ||
		path == "/mcp/sse"
}

// isAdminOnlyRoute reports whether an authenticated non-admin dashboard user
// (role != "admin") must be denied access to this route.
func isAdminOnlyRoute(method, path string) bool {
	// Backups expose raw SQLite snapshots containing all secrets and credentials.
	if strings.HasPrefix(path, "/api/backup") {
		return true
	}
	// System reset, users, experimental credentials, OAuth IDE, Muse sidecar,
	// migrations, API keys, webhooks, plugins, and settings management are admin-only.
	adminPrefixes := []string{
		"/api/system",
		"/api/auth/users",
		"/api/users",
		"/api/experimental/credentials",
		"/api/webhooks",
		"/api/keys",
		"/api/settings",
		"/api/dashboard/settings",
		"/api/migrate",
		"/api/muse",
		"/api/oauth",
		"/api/mcp/upstreams",
	}
	for _, p := range adminPrefixes {
		if path == p || strings.HasPrefix(path, p+"/") {
			return true
		}
	}
	// Any state-changing mutation on gateway configuration requires admin.
	if method != http.MethodGet && method != http.MethodHead && method != http.MethodOptions {
		mutatingAdminPrefixes := []string{
			"/api/connections",
			"/api/combos",
			"/api/fallback",
			"/api/aliases",
			"/api/load-balancer",
			"/api/smart-routing",
			"/api/plugins",
			"/api/presets",
			"/api/preset-categories",
			"/api/teams",
			"/api/experimental",
			"/api/routing",
		}
		for _, p := range mutatingAdminPrefixes {
			if path == p || strings.HasPrefix(path, p+"/") {
				return true
			}
		}
	}
	return false
}

func New(cfg *config.Config, database *db.DB) *Server {
	s := &Server{
		cfg:            cfg,
		db:             database,
		mux:            http.NewServeMux(),
		metrics:        metrics.NewRegistry(),
		accessLogStore: logging.NewLogStore(),
		loginLimiter:   ratelimit.New(15, 15), // 15 login attempts/min per IP
	}
	// Register pull-based metric collectors. These run on every /metrics scrape
	// and emit only numeric counters/gauges + bounded labels — no secrets.
	s.metrics.RegisterCollector(buildInfoCollector)
	s.metrics.RegisterCollector(memorySearchCollector)
	s.metrics.RegisterCollector(cacheCollector)
	s.metrics.RegisterCollector(responsesCollector)
	s.metrics.RegisterCollector(metrics.TTFTCollector)
	s.metrics.RegisterCollector(metrics.RuntimeCollector)

	// muse2api sidecar admin proxy. Configuration is env-only so the admin key
	// is never stored in or exposed through the dashboard database.
	museBase := strings.TrimRight(strings.TrimSpace(os.Getenv("LINTASAN_MUSE2API_URL")), "/")
	if museBase == "" {
		museBase = strings.TrimRight(strings.TrimSpace(os.Getenv("MUSE2API_URL")), "/")
	}
	if museBase == "" {
		museBase = "http://127.0.0.1:18610"
	}
	museKey := strings.TrimSpace(os.Getenv("LINTASAN_MUSE2API_ADMIN_KEY"))
	if museKey == "" {
		museKey = strings.TrimSpace(os.Getenv("MUSE2API_ADMIN_KEY"))
	}
	s.museBaseURL = museBase
	s.museAdminKey = museKey
	s.museClient = &http.Client{
		Timeout: 30 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	s.museImportTokens = make(map[string]time.Time)

	museCDP := strings.TrimRight(strings.TrimSpace(os.Getenv("LINTASAN_MUSE2API_CDP_URL")), "/")
	if museCDP == "" {
		museCDP = strings.TrimRight(strings.TrimSpace(os.Getenv("MUSE2API_CDP_URL")), "/")
	}
	if museCDP == "" {
		museCDP = "http://127.0.0.1:19210"
	}
	s.museCDPURL = museCDP
	s.museBrowserSessions = make(map[string]*museBrowserSession)

	s.oauthMgr = auth.NewOAuthManager(database)
	s.proxy = NewProxyHandler(cfg, database)
	s.proxy.SetOAuthManager(s.oauthMgr)
	otelCfg := otel.ConfigFromEnv(version.Version)
	if otelCfg.Endpoint == "" && database != nil {
		if ep, err := database.GetSetting("otel_otlp_endpoint"); err == nil && strings.TrimSpace(ep) != "" {
			otelCfg.Endpoint = strings.TrimSpace(ep)
		}
	}
	s.otelExporter = otel.NewExporter(otelCfg)
	s.proxy.otelExporter = s.otelExporter
	s.memHandler = NewMemoryHandler(s.proxy.mem)

	// OAuth manager also used by dashboard OAuth handlers

	// Wire dashboard auth (JWT token-based)
	jwtSecret := os.Getenv("LINTASAN_JWT_SECRET")
	if jwtSecret == "" {
		// Generate a random secret if not set (survives restarts because stored in DB)
		var err error
		jwtSecret, err = database.GetSetting("jwt_secret")
		if err != nil || jwtSecret == "" {
			rawSecret := make([]byte, 32)
			if _, rerr := rand.Read(rawSecret); rerr != nil {
				panic(fmt.Sprintf("crypto/rand failed generating jwt_secret: %v", rerr))
			}
			jwtSecret = hex.EncodeToString(rawSecret)
			if setErr := database.SetSetting("jwt_secret", jwtSecret); setErr != nil {
				fmt.Fprintf(os.Stderr, "Warning: failed to persist auto-generated JWT secret: %v\n", setErr)
			}
		}
	}
	s.userMgr = auth.NewUserManager(database.Conn(), jwtSecret)
	s.authHandler = auth.NewAuthHandler(s.userMgr)

	// Seed default admin account if no users exist. The password is RANDOM
	// (never hardcoded) and the account is flagged must_change_password. The
	// generated password is printed once to stderr for first-run setup only.
	if pw, err := s.userMgr.SeedAdmin("admin"); err != nil {
		fmt.Fprintf(os.Stderr, "Warning: admin seed failed: %v\n", err)
	} else if pw != "" {
		fmt.Fprintf(os.Stderr, "\n========================================================\n"+
			"  FIRST-RUN: seeded admin account\n"+
			"    username: admin\n"+
			"    password: %s\n"+
			"  You MUST change this password on first login.\n"+
			"========================================================\n\n", pw)
	}

	// Wire plugin manager (shared with proxy so both have access)
	s.pluginMgr = s.proxy.pm

	// Wire model discoverer
	s.discoverer = discover.NewDiscoverer(database)
	s.discoverer.SetOAuthCredentialResolver(func(provider string) (*discover.OAuthCredential, error) {
		cred, err := s.oauthMgr.ResolveUpstreamCredentialFull(provider, s.oauthIdeEnabled())
		if err != nil || cred == nil {
			return nil, err
		}
		return &discover.OAuthCredential{
			Token:      cred.Token,
			AuthHeader: cred.AuthHeader,
			AuthPrefix: cred.AuthPrefix,
		}, nil
	})

	// Wire free provider scanner
	s.fpScanner = freeproviders.New(database.Conn())

	// Wire RTK compressor with default config
	s.rtkComp = rtk.New(rtk.DefaultConfig())

	// Wire web search engine (SerpAPI key from settings)
	serpKey, _ := database.GetSetting("serpapi_key")
	s.webSearch = websearch.New(serpKey)

	// Wire MCP server with all local tools + persisted federated upstreams
	s.mcpServer = mcp.NewServer("lintasan", version.Version)
	mcp.RegisterAllTools(s.mcpServer, database.Conn())
	s.hydrateMCPUpstreams()

	// Sync any dashboard-configured webhooks into the SQL table read by proxy.wm.
	s.syncAllWebhooksToSQL()

	// Wire MITM proxy ONLY when explicitly enabled. Default is disabled.
	// When enabled, generate a random per-boot bypass secret — there is no
	// static, source-guessable bypass value anymore.
	if cfg.MITMEnabled {
		secret := make([]byte, 24)
		if _, err := rand.Read(secret); err == nil {
			s.mitmSecret = base64.RawURLEncoding.EncodeToString(secret)
		}
		s.mitmProxy = mitm.New(cfg.MITMPort, cfg.Port, database, s.mitmSecret)
		// Persist so a standalone `lintasan mitm start` bridge can read the
		// same per-boot secret. Rotated on every server boot.
		database.SetSetting("mitm_secret", s.mitmSecret)
		fmt.Fprintf(os.Stderr, "⚠️  MITM bridge ENABLED on :%d (per-boot bypass secret active; IDE bridge only — do NOT expose publicly)\n", cfg.MITMPort)
	}

	s.routes()
	return s
}

func (s *Server) Start() error {
	s.startTime = time.Now()
	// Reconcile OAuth connections against the accounts that actually exist.
	//
	// Doing this only on account add/remove leaves pre-existing rows stranded
	// forever: production had an antigravity connection created before the
	// cleanup existed, so no event ever fired for it and the Connections page
	// kept showing a provider asking for a login that no longer had an account.
	// Reconcile at boot so the state converges no matter how the drift happened.
	go s.reconcileOAuthConnections()
	// Start MITM bridge if configured
	if s.mitmProxy != nil {
		go func() {
			fmt.Printf("🔒 MITM bridge listening on :%d → forwarding to Lintasan on :%d\n", s.mitmProxy.GetListenPort(), s.cfg.Port)
			if err := s.mitmProxy.Start(); err != nil {
				fmt.Fprintf(os.Stderr, "MITM proxy error: %v\n", err)
			}
		}()
	}

	srv := &http.Server{
		Addr:         fmt.Sprintf(":%d", s.cfg.Port),
		Handler:      s.corsMiddleware(s.metricsMiddleware(s.authMiddleware(s.mux))),
		ReadTimeout:  30 * time.Second,
		WriteTimeout: 300 * time.Second, // Long for streaming
		IdleTimeout:  120 * time.Second,
	}

	// Graceful shutdown on SIGINT / SIGTERM: drain in-flight HTTP/SSE requests,
	// stop background limiters/MITM bridge, and return cleanly so main()'s
	// deferred database.Close() checkpoints SQLite WAL.
	sigCtx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	// Periodic background maintenance: expire stale caches, retry pending
	// webhooks, and prune old request_logs beyond log_retention_days (default 30).
	go s.runMaintenanceLoop(sigCtx)

	errCh := make(chan error, 1)
	go func() {
		if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			errCh <- err
			return
		}
		errCh <- nil
	}()

	select {
	case err := <-errCh:
		return err
	case <-sigCtx.Done():
		fmt.Fprintln(os.Stderr, "Shutting down Lintasan gracefully...")
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		if err := srv.Shutdown(shutdownCtx); err != nil {
			fmt.Fprintf(os.Stderr, "HTTP server shutdown error: %v\n", err)
		}
		if s.mitmProxy != nil {
			_ = s.mitmProxy.Stop()
		}
		if s.loginLimiter != nil {
			s.loginLimiter.Shutdown()
		}
		if s.proxy != nil && s.proxy.rl != nil {
			s.proxy.rl.Shutdown()
		}
		if s.otelExporter != nil {
			s.otelExporter.Shutdown(shutdownCtx)
		}
		return <-errCh
	}
}

// runMaintenanceLoop runs hourly DB/cache retention cleanup and retries pending
// webhook deliveries until ctx is cancelled during graceful shutdown.
func (s *Server) runMaintenanceLoop(ctx context.Context) {
	ticker := time.NewTicker(1 * time.Hour)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if s.db == nil {
				continue
			}
			conn := s.db.Conn()
			_, _ = cache.ClearExpiredExact(conn)
			_, _ = cache.ClearExpiredStream(conn)
			_, _ = cache.ClearExpiredSemantic(conn)
			if s.proxy != nil && s.proxy.wm != nil {
				s.proxy.wm.RetryPending()
			}
			retentionDays := 30
			if v, err := s.db.GetSetting("log_retention_days"); err == nil && strings.TrimSpace(v) != "" {
				var parsed int
				if _, serr := fmt.Sscanf(strings.TrimSpace(v), "%d", &parsed); serr == nil && parsed >= 0 {
					retentionDays = parsed
				}
			}
			if retentionDays > 0 {
				cutoff := fmt.Sprintf("-%d days", retentionDays)
				// request_logs.created_at is UTC (see internal/db schema note).
				_, _ = conn.Exec("DELETE FROM request_logs WHERE created_at < datetime('now', ?)", cutoff)
				// webhook_deliveries.created_at is still written in wall-clock
				// WIB, so its window must stay on 'localtime' until that table
				// is migrated too.
				_, _ = conn.Exec("DELETE FROM webhook_deliveries WHERE created_at < datetime('now', 'localtime', ?)", cutoff)
			}
		}
	}
}

func (s *Server) routes() {
	// Register Node.js feature-parity management routes
	s.registerParityRoutes()

	// Register RESTful resource routes (DELETE/PATCH /{id} endpoints the
	// SvelteKit dashboard calls — previously unregistered, causing silent 405s)
	s.registerRESTRoutes()

	// Register OAuth routes
	s.registerOAuthRoutes()

	// Register Experimental Provider API (P2)
	s.registerExperimentalRoutes()

	// Register Credential Management API (V1)
	s.registerCredentialRoutes()

	// Register competitor-router migration API (9router import, OmniRouter next)
	s.registerMigrateRoutes()

	// Register persistent chat conversations (dashboard Chat surface)
	s.registerConversationRoutes()

	// Register Auth routes (JWT-based dashboard login)
	s.mux.HandleFunc("POST /api/auth/login", s.authHandler.HandleLogin())
	s.mux.HandleFunc("GET /api/auth/me", s.authHandler.HandleMe())
	s.mux.HandleFunc("POST /api/auth/logout", s.authHandler.HandleLogout())
	s.mux.HandleFunc("POST /api/auth/change-password", s.authHandler.HandleChangePassword())
	s.mux.HandleFunc("GET /api/auth/users", s.authHandler.HandleListUsers())
	s.mux.HandleFunc("POST /api/auth/users", s.authHandler.HandleCreateUser())

	// First-run setup (bootstrap/active state machine)
	s.mux.HandleFunc("GET /api/setup/status", s.handleSetupStatus)
	s.mux.HandleFunc("POST /api/setup", s.handleSetupComplete)

	// Health
	s.mux.HandleFunc("GET /health", s.handleHealth)

	// Prometheus metrics (read-only counters/gauges; gated by
	// LINTASAN_METRICS_ENABLED, default on). No secrets, bounded labels.
	s.mux.HandleFunc("GET /metrics", s.HandleMetrics)

	// OpenAI-compatible API
	s.mux.HandleFunc("GET /v1/models", s.handleModels)
	s.mux.HandleFunc("GET /api/models/catalog", s.handleModelsCatalog)

	// Capability diagnostics (F2.2 — read-only observability). Renders declared
	// vs catalog-derived capabilities per official provider. Does NOT influence
	// routing/selection/eligibility (capability-based routing is a later phase).
	s.mux.HandleFunc("GET /api/capabilities", s.handleCapabilities)
	s.mux.HandleFunc("GET /api/capabilities/shadow", s.handleShadowStats)
	s.mux.HandleFunc("POST /v1/chat/completions", s.handleChatCompletions)
	s.mux.HandleFunc("POST /v1/embeddings", s.proxy.HandleEmbeddings)

	// Native Claude/Gemini ingresses — both default OFF and read their DB gate
	// per request. They inherit the same fail-closed auth boundary as all /v1/*
	// API surfaces; Gemini's /v1beta path is covered by the generic active-state
	// middleware too (no public-prefix bypass exists).
	s.mux.HandleFunc("POST /v1/messages", s.proxy.HandleClaudeMessages)
	s.mux.HandleFunc("POST /v1beta/models/", s.proxy.HandleGeminiGenerateContent)

	// Codex Official Layer ingress (POST /v1/responses) — M0 scaffolding,
	// flag-gated by responses_api_enabled (default OFF → 404). Inherits the
	// /v1/* fail-closed 401 auth middleware. No streaming / tool loop yet
	// (M2/M3). See handlers_responses.go + proposals/codex-build-plan.md.
	s.mux.HandleFunc("POST /v1/responses", s.proxy.HandleResponses)

	// Free Provider Scanner (P10c)
	s.mux.HandleFunc("GET /api/providers/discover", s.handleProviderDiscover)

	// Web Search (P10c)
	s.mux.HandleFunc("POST /v1/web/search", s.handleWebSearch)

	// Vector Memory API
	s.mux.HandleFunc("GET /v1/memory/search", s.memHandler.HandleMemorySearch)
	s.mux.HandleFunc("POST /v1/memory", s.memHandler.HandleMemoryStore)
	s.mux.HandleFunc("GET /v1/memory/stats", s.memHandler.HandleMemoryStats)
	s.mux.HandleFunc("DELETE /v1/memory/{key}", s.memHandler.HandleMemoryDelete)
	s.mux.HandleFunc("GET /v1/memory", s.memHandler.HandleMemoryList)

	// MCP Protocol (JSON-RPC 2.0 + 2025-03-26 Streamable HTTP + Federation)
	s.mux.HandleFunc("POST /mcp", s.mcpServer.HandleHTTP)
	s.mux.HandleFunc("DELETE /mcp", s.mcpServer.HandleHTTP)
	s.mux.HandleFunc("GET /mcp/sse", s.mcpServer.HandleSSE)
	s.mux.HandleFunc("GET /api/mcp/tools", s.handleMCPTools)
	s.mux.HandleFunc("GET /api/mcp/upstreams", s.handleMCPUpstreamsList)
	s.mux.HandleFunc("POST /api/mcp/upstreams", s.handleMCPUpstreamsCreate)
	s.mux.HandleFunc("DELETE /api/mcp/upstreams/{id}", s.handleMCPUpstreamsDelete)

	// Cost Savings API
	s.mux.HandleFunc("GET /api/savings/summary", s.handleSavingsSummary)
	s.mux.HandleFunc("GET /api/savings/history", s.handleSavingsHistory)

	// Shadow Traffic / A-B Comparison API
	s.mux.HandleFunc("GET /api/shadow/comparisons", s.handleShadowComparisons)
	s.mux.HandleFunc("GET /api/shadow/summary", s.handleShadowSummary)

	// Translator API
	s.mux.HandleFunc("POST /api/translate", s.handleTranslate)
	s.mux.HandleFunc("GET /api/translate/formats", s.handleTranslateFormats)

	// OpenAI-compatible media endpoints (Node.js exposes these through API routes; Go exposes root /v1 too)
	s.mux.HandleFunc("POST /v1/images/generations", s.proxy.HandleImages)
	s.mux.HandleFunc("POST /v1/audio/speech", s.proxy.HandleAudioSpeech)
	s.mux.HandleFunc("POST /v1/audio/transcriptions", s.proxy.HandleAudioTranscriptions)

	// Management API
	s.mux.HandleFunc("GET /api/connections", s.handleGetConnections)
	s.mux.HandleFunc("POST /api/connections", s.handleCreateConnection)
	s.mux.HandleFunc("PATCH /api/connections", s.handlePatchConnection)
	s.mux.HandleFunc("DELETE /api/connections", s.handleDeleteConnection)
	s.mux.HandleFunc("DELETE /api/connections/{id}", s.handleDeleteConnection)
	s.mux.HandleFunc("GET /api/connections/pools", s.handleGetConnectionPools)
	s.mux.HandleFunc("GET /api/connections/balances", s.handleGetAllBalances)
	s.mux.HandleFunc("GET /api/connections/{id}/balance", s.handleGetConnectionBalance)
	// Per-connection model selection (Task 7). GET lists every discovered model
	// with liveness + rank and reports drift; PUT full-replaces the enabled set,
	// where an empty set means "back to every active model". Auth is the same
	// /api/connections boundary as the routes above; PUT is admin-only via
	// isAdminOnlyRoute's mutating-prefix rule.
	s.mux.HandleFunc("GET /api/connections/{id}/model-prefs", s.handleGetModelPrefs)
	s.mux.HandleFunc("PUT /api/connections/{id}/model-prefs", s.handlePutModelPrefs)
	s.mux.HandleFunc("POST /api/connections/import-curl", s.handleCurlImport)
	s.mux.HandleFunc("POST /api/connections/bulk-test", s.handleBulkTestConnections)
	s.mux.HandleFunc("POST /api/connections/bulk-delete", s.handleBulkDeleteConnections)
	s.mux.HandleFunc("POST /api/connections/bulk-disable", s.handleBulkDisableConnections)
	s.mux.HandleFunc("POST /api/connections/bulk-enable", s.handleBulkEnableConnections)
	s.mux.HandleFunc("GET /api/connections/watchdog", s.handleWatchdogStatus)
	s.mux.HandleFunc("POST /api/connections/watchdog/run", s.handleWatchdogRun)

	// Provider Preset Management (CRUD)
	s.mux.HandleFunc("GET /api/presets", s.handleGetPresets)
	s.mux.HandleFunc("POST /api/presets", s.handleCreatePreset)
	s.mux.HandleFunc("PUT /api/presets/{id}", s.handleUpdatePreset)
	s.mux.HandleFunc("DELETE /api/presets/{id}", s.handleDeletePreset)
	s.mux.HandleFunc("POST /api/presets/seed", s.handleSeedBuiltinPresets)

	// Muse sidecar (muse2api) admin proxy — allowlisted paths only, admin-only.
	s.mux.HandleFunc("GET /api/muse/status", s.handleMuseStatus)
	s.mux.HandleFunc("GET /api/muse/accounts", s.handleMuseAccountsList)
	s.mux.HandleFunc("POST /api/muse/accounts", s.handleMuseAccountCreate)
	s.mux.HandleFunc("POST /api/muse/accounts/import", s.handleMuseAccountsImport)
	s.mux.HandleFunc("PATCH /api/muse/accounts/{id}", s.handleMuseAccountUpdate)
	s.mux.HandleFunc("DELETE /api/muse/accounts/{id}", s.handleMuseAccountDelete)
	s.mux.HandleFunc("POST /api/muse/accounts/{id}/renew", s.handleMuseAccountRenew)
	s.mux.HandleFunc("POST /api/muse/accounts/{id}/reset", s.handleMuseAccountReset)
	s.mux.HandleFunc("GET /api/muse/accounts/{id}/quota", s.handleMuseAccountQuota)

	// One-time token for the browser extension. The extension cannot hold a
	// dashboard JWT or the muse2api admin key, so an admin mints a short-lived
	// token scoped to POST /muse/import.
	s.mux.HandleFunc("POST /api/muse/import-token", s.handleMuseImportToken)
	s.mux.HandleFunc("POST /muse/import", s.handleMuseBrowserImport)

	// Remote muse.ai login through an isolated CDP browser context.
	s.mux.HandleFunc("POST /api/muse/browser/sessions", s.handleMuseBrowserStart)
	s.mux.HandleFunc("GET /api/muse/browser/sessions/{id}/stream", s.handleMuseBrowserStream)
	s.mux.HandleFunc("POST /api/muse/browser/sessions/{id}/input", s.handleMuseBrowserInput)
	s.mux.HandleFunc("DELETE /api/muse/browser/sessions/{id}", s.handleMuseBrowserCancel)

	// Preset Category Management (CRUD)
	s.mux.HandleFunc("GET /api/preset-categories", s.handleGetPresetCategories)
	s.mux.HandleFunc("POST /api/preset-categories", s.handleCreatePresetCategory)
	s.mux.HandleFunc("PUT /api/preset-categories/{key}", s.handleUpdatePresetCategory)
	s.mux.HandleFunc("DELETE /api/preset-categories/{key}", s.handleDeletePresetCategory)
	s.mux.HandleFunc("POST /api/preset-categories/seed", s.handleSeedBuiltinCategories)
	// Destructive: wipes the install back to a baseline. Admin-only, requires a
	// typed confirmation phrase, and takes a full DB backup before touching
	// anything (see handlers_system_reset.go).
	s.mux.HandleFunc("POST /api/system/reset", s.handleSystemReset)
	s.mux.HandleFunc("GET /api/combos", s.handleGetCombos)
	s.mux.HandleFunc("POST /api/combos", s.handleCreateCombo)
	s.mux.HandleFunc("PUT /api/combos", s.handleUpdateCombo)
	s.mux.HandleFunc("DELETE /api/combos", s.handleDeleteCombo)
	s.mux.HandleFunc("DELETE /api/combos/{id}", s.handleDeleteCombo)
	s.mux.HandleFunc("GET /api/stats", s.handleStats)
	s.mux.HandleFunc("GET /api/logs", s.handleLogs)
	s.mux.HandleFunc("GET /api/analytics", s.handleAnalytics)
	s.mux.HandleFunc("GET /api/telemetry", s.handleTelemetry)
	s.mux.HandleFunc("GET /api/usage", s.handleUsage)
	s.mux.HandleFunc("GET /api/usage/{connection_id}", s.handleConnectionUsage)
	s.mux.HandleFunc("GET /api/quota/providers", s.handleQuotaProviders)
	s.mux.HandleFunc("GET /api/backup", s.handleBackup)
	s.mux.HandleFunc("POST /api/backup", s.handleBackupAction)
	s.mux.HandleFunc("GET /api/fallback", s.handleFallback)
	s.mux.HandleFunc("POST /api/fallback", s.handleFallbackAction)
	s.mux.HandleFunc("DELETE /api/fallback", s.handleFallbackDelete)
	s.mux.HandleFunc("GET /api/keys", s.handleKeys)
	s.mux.HandleFunc("POST /api/keys", s.handleKeysAction)
	s.mux.HandleFunc("GET /api/load-balancer", s.handleLoadBalancer)
	s.mux.HandleFunc("POST /api/load-balancer", s.handleLoadBalancerAction)
	s.mux.HandleFunc("GET /api/aliases", s.handleAliases)
	s.mux.HandleFunc("POST /api/aliases", s.handleAliasesAction)
	s.mux.HandleFunc("DELETE /api/aliases", s.handleAliasesDelete)
	s.mux.HandleFunc("GET /api/smart-routing", s.handleSmartRouting)
	s.mux.HandleFunc("POST /api/smart-routing", s.handleSmartRoutingAction)
	s.mux.HandleFunc("GET /api/plugins", s.handlePlugins)
	s.mux.HandleFunc("POST /api/plugins", s.handlePluginsAction)
	s.mux.HandleFunc("GET /api/plugins/store", s.handlePluginStore)
	s.mux.HandleFunc("POST /api/plugins/store", s.handlePluginStoreAction)
	s.mux.HandleFunc("POST /api/plugins/generate", s.handlePluginGenerate)
	s.mux.HandleFunc("GET /api/teams", s.handleTeams)
	s.mux.HandleFunc("POST /api/teams", s.handleTeamsAction)
	s.mux.HandleFunc("GET /api/users", s.handleUsers)
	s.mux.HandleFunc("POST /api/users", s.handleUsersAction)
	s.mux.HandleFunc("GET /api/webhooks", s.handleWebhooks)
	s.mux.HandleFunc("POST /api/webhooks", s.handleWebhooksAction)
	s.mux.HandleFunc("GET /api/settings", s.handleGetSettings)
	s.mux.HandleFunc("PUT /api/settings", s.handleUpdateSettings)

	// Access Logs (in-memory ring buffer)
	s.mux.HandleFunc("GET /api/access-logs", s.handleAccessLogs)
	s.mux.HandleFunc("GET /api/access-logs/stats", s.handleAccessLogStats)

	// Guard — content safety check
	s.mux.HandleFunc("POST /api/guard/check", s.handleGuardCheck)

	// Free Provider Discovery
	s.mux.HandleFunc("GET /api/discover/free-providers", s.handleDiscoverFreeProviders)
	s.mux.HandleFunc("GET /api/discover/free-providers/{id}/models", s.handleDiscoverProviderModels)

	// Dashboard API + root redirect
	s.registerDashboardRoutes()
}

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	catalog := models.Catalog()
	catalogModels := 0
	for _, provider := range catalog {
		catalogModels += len(provider.Models)
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]any{
		"status":  "ok",
		"version": version.Version,
		"uptime":  time.Since(s.startTime).String(),
		"catalog": map[string]int{"providers": len(catalog), "models": catalogModels},
	})
}

func (s *Server) corsMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ensureTraceHeaders(w, r)
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("X-Frame-Options", "DENY")
		w.Header().Set("Referrer-Policy", "strict-origin-when-cross-origin")
		w.Header().Set("Access-Control-Allow-Origin", "*")
		w.Header().Set("Access-Control-Allow-Methods", "GET, POST, PUT, PATCH, DELETE, OPTIONS")
		w.Header().Set("Access-Control-Allow-Headers", "Content-Type, Authorization, X-Request-ID, traceparent, X-Lintasan-MITM, X-Lintasan-Thread-Id, X-Lintasan-Agent-Id, X-Agent-Id, X-Lintasan-Session-Id, X-Session-Id, X-Lintasan-Reset-Session")
		w.Header().Set("Access-Control-Expose-Headers", "X-Request-ID, traceparent, X-Lintasan-TTFT-Ms, X-Lintasan-Key-ID, X-Lintasan-Thread-Id, X-Lintasan-Agent-Id, X-Lintasan-Continuation-Mode")
		if r.Method == "OPTIONS" {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// requestUser resolves the authenticated user from a request, checking the
// JWT cookie first then the Authorization: Bearer *** Returns nil if no
// valid user token is present. Does NOT consult master key / dashboard API keys.
func (s *Server) requestUser(r *http.Request) *auth.User {
	if s.userMgr == nil {
		return nil
	}
	if cookie, err := r.Cookie("lintasan_token"); err == nil && cookie.Value != "" {
		if user, err := s.userMgr.ValidateToken(cookie.Value); err == nil {
			return user
		}
	}
	if authHeader := r.Header.Get("Authorization"); strings.HasPrefix(authHeader, "Bearer ") {
		if user, err := s.userMgr.ValidateToken(strings.TrimPrefix(authHeader, "Bearer ")); err == nil {
			return user
		}
	}
	return nil
}

// authMiddleware enforces the bootstrap/active state machine and fail-CLOSED auth.
//
// Invariants (asserted by security_boundary_test.go):
//   - BOOTSTRAP: only setup-path endpoints are reachable; everything else → 503.
//   - ACTIVE:    no request reaches a management/proxy endpoint without a valid
//     JWT, master key, or dashboard API key. There is NO fail-open.
//   - There is no path-prefix whitelist (e.g. /api/dashboard/*) that bypasses auth.
//   - The MITM bypass requires a per-boot random secret, never a static value.
func (s *Server) authMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path := r.URL.Path

		// Health and root are always open (no secrets, no mutation). setup-status must
		// be readable in BOTH states so the login UI can render first-run vs normal login.
		// /metrics is intentionally not public: operational telemetry is protected by
		// the same fail-closed JWT/master-key/API-key boundary as other management APIs.
		if path == "/health" || path == "/" || path == "/api/setup/status" {
			next.ServeHTTP(w, r)
			return
		}

		// Static dashboard UI (embedded SPA) is public: the shell HTML, hashed
		// JS/CSS assets, favicon, and client-side routes (/dashboard, /login,
		// /change-password) carry no secrets. All data + mutation endpoints
		// (/api/*, /v1/*, /mcp) remain gated below. The dashboard's auth guard
		// runs in the browser (validates the token via /api/auth/me) and
		// redirects to /login when unauthenticated. This must be allowed in
		// BOTH bootstrap and active states so the first-run setup UI can load.
		if isPublicUIPath(r.Method, path) {
			next.ServeHTTP(w, r)
			return
		}

		// --- BOOTSTRAP state: only setup endpoints are reachable. ---
		if !s.isActive() {
			if isSetupPath(path, r.Method) {
				// Attach user if a token is present (setup-complete needs admin).
				if user := s.requestUser(r); user != nil {
					next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), auth.UserContextKey, user)))
					return
				}
				next.ServeHTTP(w, r)
				return
			}
			// Everything else is locked until setup completes. No fail-open.
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusServiceUnavailable)
			json.NewEncoder(w).Encode(map[string]string{
				"error": "setup_required",
				"hint":  "complete first-run setup: log in as admin, rotate the password, and set a master key via POST /api/setup",
			})
			return
		}

		// --- ACTIVE state: fail-CLOSED. ---

		// Browser-extension cookie import. This is the ONLY non-JWT entry point:
		// it is path-limited to POST /muse/import and authenticated by a
		// one-time admin-issued token, never by a general bypass.
		if path == "/muse/import" {
			setMuseImportCORS(w)
			switch {
			case r.Method == http.MethodOptions:
				w.WriteHeader(http.StatusNoContent)
				return
			case r.Method == http.MethodPost && s.museImportTokenValid(bearerFromHeader(r)):
				next.ServeHTTP(w, r)
				return
			default:
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusUnauthorized)
				json.NewEncoder(w).Encode(map[string]string{"error": "invalid or missing import token"})
				return
			}
		}

		// Login is always reachable so users can obtain a token, throttled per IP
		// to mitigate password brute-force attacks.
		if path == "/api/auth/login" && r.Method == http.MethodPost {
			if s.loginLimiter != nil {
				ip := netutil.ClientIP(r)
				if !s.loginLimiter.AllowIP(ip) {
					w.Header().Set("Content-Type", "application/json")
					w.Header().Set("Retry-After", "60")
					w.WriteHeader(http.StatusTooManyRequests)
					json.NewEncoder(w).Encode(map[string]string{"error": "too many login attempts, please try again later"})
					return
				}
			}
			next.ServeHTTP(w, r)
			return
		}

		// Experimental IDE OAuth: provider redirect (no browser JWT).
		if s.oauthIdeEnabled() && isOAuthIdeCallback(r.Method, path) {
			next.ServeHTTP(w, r)
			return
		}

		// MITM bridge bypass: ONLY with the per-boot random secret. Never a
		// static, source-guessable value. Disabled entirely if no secret set.
		if s.mitmSecret != "" {
			if hdr := r.Header.Get("X-Lintasan-MITM"); hdr != "" &&
				subtle.ConstantTimeCompare([]byte(hdr), []byte(s.mitmSecret)) == 1 {
				s.audit("mitm.bypass", "ide-bridge", path, map[string]any{"method": r.Method, "remote": r.RemoteAddr})
				next.ServeHTTP(w, r)
				return
			}
		}

		// 1) JWT (cookie or Bearer) — highest priority, carries user identity.
		if user := s.requestUser(r); user != nil {
			// Enforce password rotation: a user flagged must_change_password may
			// only reach the change-password endpoint until they rotate.
			if user.MustChangePassword &&
				!(path == "/api/auth/change-password" && r.Method == http.MethodPost) &&
				path != "/api/auth/me" && path != "/api/auth/logout" {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusForbidden)
				json.NewEncoder(w).Encode(map[string]string{
					"error": "password_change_required",
					"hint":  "rotate your password via POST /api/auth/change-password",
				})
				return
			}
			// Enforce RBAC: non-admin dashboard users cannot access admin-only
			// endpoints (backups, settings, credentials, mutations, etc.).
			if user.Role != "admin" && isAdminOnlyRoute(r.Method, path) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusForbidden)
				json.NewEncoder(w).Encode(map[string]string{"error": "admin access required"})
				return
			}
			next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), auth.UserContextKey, user)))
			return
		}

		// 2) Master key (DB setting or config) via Bearer.
		authHeader := r.Header.Get("Authorization")
		if strings.HasPrefix(authHeader, "Bearer ") {
			token := strings.TrimPrefix(authHeader, "Bearer ")
			if dbKey, _ := s.db.GetSetting("master_key"); dbKey != "" &&
				subtle.ConstantTimeCompare([]byte(token), []byte(dbKey)) == 1 {
				next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), authPrincipalCtxKey{}, authPrincipalMasterKey)))
				return
			}
			if s.cfg.MasterKey != "" &&
				subtle.ConstantTimeCompare([]byte(token), []byte(s.cfg.MasterKey)) == 1 {
				next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), authPrincipalCtxKey{}, authPrincipalMasterKey)))
				return
			}
			// 3) Dashboard-issued API keys — strictly scoped to proxy data-plane
			// endpoints (/v1/*, /v1beta/*, /mcp*). They must never reach /api/*
			// management or /metrics endpoints.
			if keyPolicy, ok := s.lookupDashboardAPIKey(token); ok {
				if !isProxyDataPlanePath(path) {
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusForbidden)
					json.NewEncoder(w).Encode(map[string]string{"error": "api key is scoped to proxy endpoints only"})
					return
				}
				ctx := context.WithValue(r.Context(), authPrincipalCtxKey{}, authPrincipalAPIKey)
				ctx = withVirtualKeyPolicy(ctx, keyPolicy)
				next.ServeHTTP(w, r.WithContext(ctx))
				return
			}
		}

		// Fail closed.
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnauthorized)
		json.NewEncoder(w).Encode(map[string]string{"error": "Invalid API key"})
	})
}
