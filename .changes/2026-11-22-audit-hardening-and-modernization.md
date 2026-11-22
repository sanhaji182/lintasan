# 2026-11-22 — Full-Stack Audit Hardening & Gateway Modernization (Fase 0–2)

Branch: `agent/audit-p0-hardening` (worktree `.worktrees/audit-p0-hardening`)

## 1. Security Lockdown (P0)
- **RBAC & API Key Scoping (`internal/server/server.go`, `handlers_credentials.go`):**
  - Dashboard-issued API keys (`sk-lintasan-*`) are strictly scoped to proxy data-plane routes (`/v1/*`, `/v1beta/*`, `/mcp`, `/mcp/sse`). All `/api/*` management routes and `/metrics` return `403`.
  - Non-admin JWT users (`role != "admin"`) are denied (`403`) on `/api/backup*`, `/api/settings*`, `/api/keys*`, `/api/webhooks*`, `/api/experimental/credentials*`, `/api/system/*`, `/api/users*`, `/api/auth/users*`, `/api/migrate*`, `/api/muse*`, `/api/oauth*`, and all configuration mutations.
  - Added per-IP login rate limiter (`15 req/min`) on `POST /api/auth/login` and HTTP security headers (`X-Content-Type-Options`, `X-Frame-Options`, `Referrer-Policy`).
- **Closed Reflect RCE (`internal/server/proxy.go`):**
  - Moved `X-Lintasan-Reflect` after rate limiting and permanently disabled `pytest:` verify mode over HTTP (`403 Forbidden`), eliminating arbitrary host file write and unsandboxed subprocess execution.
- **Anti-Exfiltration & Masked-Secret Protection (`handlers.go`, `handlers_parity.go`, `settings/+page.svelte`, `connections/+page.svelte`):**
  - Server rejects/skips masked placeholders (`...`, `***`, `••••`) on `PUT /api/settings` and `POST/PATCH /api/connections`, requires re-supplying `api_key` whenever changing `base_url` on an existing connection, masks short keys (`<= 8` chars) and webhook `secret`, and blocks attaching live OAuth tokens to unsaved custom `base_url`s in `POST /api/connections/test`.
  - Dashboard `settings/+page.svelte` no longer pre-fills or re-submits masked secrets; `connections/+page.svelte` removes the misleading "Copy Full Key" action on masked values.
- **SSRF, Crypto, XSS & MITM (`internal/netutil/ssrf.go`, `auth/*`, `mitm/mitm.go`, `chat/+page.svelte`):**
  - Added centralized DNS-resolving SSRF guard (`netutil.SafeDialContext` / `netutil.NewSafeHTTPClient` / `netutil.ClientIP`) wired into webhooks, `toolFetchURL`, and `handleFaviconProxy` (also added `faviconCacheMu`, 256-entry cap, and request error checks).
  - Replaced timestamp-based fallback `jwt_secret` and OAuth `state` with `crypto/rand`; enabled `HttpOnly: true` + TLS-aware `Secure` auth cookies; added dummy-hash anti-enumeration in `Authenticate` and password/role validation in `HandleCreateUser`; escaped HTML in OAuth loopback callbacks and `"`/`'` in `chat/+page.svelte` markdown renderer; bound `internal/mitm` to `127.0.0.1`, fixed double query string, and reused `http.Client`.

## 2. Core Proxy Reliability, SQLite & Graceful Shutdown (P0)
- **SQLite Deadlocks & Data Integrity (`internal/db/db.go`, `proxy.go`, `proxy_advantage.go`, `handlers_extended.go`, `handlers_rest.go`):**
  - Closed `sql.Rows` before nested DB queries / HTTP calls in `prewarmConnectionPool`, `buildAutoProviders`, `connectionsForModelAndProvider`, and `connectionsForModelAndIDs` (also selecting `pool_id`).
  - Removed unconditional `DROP TABLE IF EXISTS semantic_cache` at boot, enabled `_foreign_keys=ON`, added 6 missing indexes, logged real migration errors, replaced live-WAL `os.ReadFile` backups with `VACUUM INTO ?` (`0600`), and added hourly background cache/log retention pruning.
- **Failover, Circuit Breaker, Hedging, Streaming & Concurrency:**
  - Unblocked unreachable 429/5xx failover and `Retry-After`/Qoder backoff handling in `HandleChatCompletions`; fixed in-loop `resp.Body.Close()`; capped proxy ingress bodies at 32 MiB; fixed `retryPoolAccounts` to pass `candidateBody` and check status `< 400`.
  - Added `Breaker.ReleaseHalfOpen()` so client-cancelled probes cannot permanently wedge `StateHalfOpen`.
  - Fixed `doHedgedUpstream` premature context cancellation and losing-body leak; fixed `dedupMessages` to preserve tool-call and multimodal turns; fixed `stream_commit.go` CRLF framing, 4 MiB buffer cap, and non-Qoder pre-commit failover; fixed `/mcp/sse` 100% CPU spin-loop; prevented `internal/reasoning` from overwriting substantive prose answers (`> 80` chars); fixed data races in `mlrMu`, `combo`, `lb`, and `metrics`; fixed `quota.go` monthly rollover/limit enforcement and `budget.go` `\b` regexes; added `SIGINT`/`SIGTERM` graceful shutdown in `Server.Start()`.

## 3. Feature Integrity, Cost/Usage Accuracy & Gateway Parity (Fase 1–2)
- **Real Usage & Cost Accounting (`usage_extract.go`, `internal/cost/*`, `proxy.go`, `handlers_features.go`):**
  - Parsed real upstream `usage` JSON (OpenAI/Anthropic/Gemini non-stream & SSE, including prompt-cached tokens), expanded 2025–2026 pricing with prefix/date normalization and cached-input pricing, wired `cost.Tracker` into proxy, replaced broken `FROM access_logs` in `/api/savings/*` with real `cost_savings` + `request_logs` queries, wired `cache.SaveStreamMatch`, and emitted proper SSE delta chunks on semantic cache stream hits.
- **Reconciled Split-Brain Modules & Cross-Format Parity:**
  - Synced dashboard webhook CRUD into the SQL `webhooks` table read by `proxy.wm` (and fired `request.success` on streaming & hedged completions).
  - Wired opt-in `guardrails_enabled` (`shadow`/`block`/`redact` + `guard.RedactPII`), real `optimizer.OptimizeMessages` in `POST /api/prompt-optimizer` and `lintasan.compress`, real `guard.Check` in `lintasan.guardrails.check`, and live tool introspection in `GET /api/mcp/tools`.
  - Fixed `AuthPrefix` (only defaults empty prefix to `"Bearer "` for `Authorization`, fixing Anthropic `x-api-key` & Gemini `x-goog-api-key`), excluded OpenCode Zen/Go from `providerSDKEligible`, fixed CommandCode parallel tool-call index & `finish_reason` normalization, wired Qoder live streaming idle-timeout & non-stream tool-call delta merging, and fixed Gemini `topP` & Anthropic `partial_json`.
- **Virtual API Keys & Distributed Trace Propagation (`virtual_key.go`, `server.go`, `proxy.go`):**
  - Added scoped `VirtualKeyPolicy` (`allowed_models` with `*` wildcard, per-key `rpm_limit`, `expires_at`, `key_hash` SHA-256 constant-time matching) and automatic `X-Request-ID` + W3C `traceparent` generation/propagation.
- **Frontend Polish & Ops (`frontend/*`, `Makefile`, `Dockerfile`):**
  - Fixed `analytics` SSE auth via `api.raw()`, `Toast.svelte` `SvelteSet` + ARIA live region, `Sidebar.svelte` `Cloud` icon + `navigation.ts` double-active & `/dashboard/muse`, `api.ts` `AbortSignal`/204 support, `dashboard/+layout.ts` `403 password_change_required`, landing `/` stale-token behavior, `memory` error UI, `fallback` delete confirmation, `onDestroy` abort cleanup (`chat`/`playground`/`muse`), removed dead `stores/auth.ts` & `StatCard.svelte`, atomic `Makefile deploy` with 5-backup retention pruning, and non-root `Dockerfile` with `HEALTHCHECK`.

## 4. Lintasan-Native Differentiators (Fase 3)
- **Pure-Go OTLP/HTTP GenAI Span Exporter & TTFT Metrics (`internal/otel`, `internal/metrics/ttft.go`, `stream_commit.go`, `proxy.go`, `server.go`):**
  - Zero-dependency async batched OTLP/HTTP JSON exporter following `gen_ai.*` semantic conventions with W3C `traceparent` parent-span linking, configured via `OTEL_EXPORTER_OTLP_ENDPOINT` / `settings.otel_otlp_endpoint` (default OFF) and flushed cleanly during graceful shutdown.
  - Added streaming Time-To-First-Token (`X-Lintasan-TTFT-Ms` header + `lintasan_llm_ttft_seconds` Prometheus histogram).
- **Async Shadow Traffic / A-B Mirroring & Adaptive SLA Router (`shadow_mirror.go`, `adaptive_router.go`, `internal/db/db.go`):**
  - Opt-in asynchronous shadow mirroring (`shadow_mirror_enabled`, `shadow_mirror_target_model`, `shadow_mirror_sample_rate`) with bounded 8-worker concurrency, SQLite `shadow_comparisons` persistence, and `GET /api/shadow/comparisons` + `GET /api/shadow/summary`.
  - Telemetry-backed adaptive candidate ranker (`X-Lintasan-Route-Goal: cheapest|fastest|balanced|reliable`, `X-Lintasan-Max-Latency-Ms`, or `adaptive_routing_enabled="true"`) combining observed EWMA reliability (with 0.50 reliability floor), EWMA latency, and real model pricing.
- **Federated MCP Gateway & Protocol `2025-03-26` (`internal/mcp/federation.go`, `internal/mcp/server.go`, `handlers_features.go`):**
  - Added `2025-03-26` protocol negotiation, `DELETE /mcp`, `resources/list`, `prompts/list`, and SSRF-safe remote MCP upstream federation with 60s tool discovery cache, `<upstream>.<tool>` namespacing, per-upstream `allowed_tools` RBAC, and admin-only `GET/POST/DELETE /api/mcp/upstreams`.

## 5. Verification Status & Remaining Host Checks
- **Verified in sandbox (`CGO_ENABLED=0`):** `go build ./...`, `go vet ./...`, all 30 non-CGO Go packages (including `internal/otel`, `internal/mcp` federation, `internal/metrics` TTFT, `internal/netutil`, `internal/circuit`, `internal/provider`), plus all non-SQLite server & cost unit tests.
- **Must run on host (with `gcc` + `node`) before merging/deploying:**
  - `CGO_ENABLED=1 go test -race ./...`
  - `cd frontend && npm run check && npx vitest run && npm run build`
