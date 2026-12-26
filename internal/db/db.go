package db

import (
	"database/sql"
	"fmt"
	"os"
	"strconv"
	"strings"

	_ "github.com/mattn/go-sqlite3"
)

type DB struct {
	conn *sql.DB
}

func Open(path string) (*DB, error) {
	conn, err := sql.Open("sqlite3", path+"?_journal_mode=WAL&_busy_timeout=5000&_synchronous=NORMAL&_foreign_keys=ON")
	if err != nil {
		return nil, fmt.Errorf("open db: %w", err)
	}

	// Connection pool ceiling. Default 1 (legacy serialized behaviour).
	// Override with LINTASAN_DB_MAX_CONNS for benchmarking / tuning. WAL mode
	// supports concurrent readers + a single writer, so >1 helps read-heavy load.
	maxConns := 1
	if v := os.Getenv("LINTASAN_DB_MAX_CONNS"); v != "" {
		if n, perr := strconv.Atoi(v); perr == nil && n > 0 {
			maxConns = n
		}
	}
	conn.SetMaxOpenConns(maxConns)

	db := &DB{conn: conn}
	if err := db.migrate(); err != nil {
		return nil, fmt.Errorf("migrate: %w", err)
	}

	return db, nil
}

func (d *DB) Close() error {
	return d.conn.Close()
}

func (d *DB) Conn() *sql.DB {
	return d.conn
}

func (d *DB) migrate() error {
	// Compatible with Node.js Lintasan schema
	migrations := []string{
		`CREATE TABLE IF NOT EXISTS settings (
			key TEXT PRIMARY KEY,
			value TEXT NOT NULL
		)`,
		`CREATE TABLE IF NOT EXISTS connections (
			id TEXT PRIMARY KEY,
			name TEXT NOT NULL,
			base_url TEXT NOT NULL,
			api_key TEXT NOT NULL DEFAULT '',
			format TEXT NOT NULL DEFAULT 'openai',
			chat_path TEXT NOT NULL DEFAULT '/v1/chat/completions',
			models_path TEXT DEFAULT '/v1/models',
			auth_header TEXT DEFAULT 'Authorization',
			auth_prefix TEXT DEFAULT 'Bearer ',
			extra_headers TEXT DEFAULT '{}',
			is_active INTEGER DEFAULT 1,
			priority INTEGER DEFAULT 0,
			last_sync TEXT,
			models_count INTEGER DEFAULT 0,
			created_at TEXT DEFAULT (datetime('now', 'localtime')),
			updated_at TEXT DEFAULT (datetime('now', 'localtime'))
		)`,
		`CREATE TABLE IF NOT EXISTS provider_presets (
			id TEXT PRIMARY KEY,
			name TEXT NOT NULL,
			domain TEXT NOT NULL,
			base_url TEXT NOT NULL,
			format TEXT NOT NULL DEFAULT 'openai',
			key_label TEXT NOT NULL DEFAULT 'API Key',
			category TEXT NOT NULL DEFAULT 'foundation',
			is_builtin INTEGER DEFAULT 0,
			created_at TEXT DEFAULT (datetime('now', 'localtime')),
			updated_at TEXT DEFAULT (datetime('now', 'localtime'))
		)`,
		`CREATE TABLE IF NOT EXISTS preset_categories (
			key TEXT PRIMARY KEY,
			label TEXT NOT NULL,
			icon TEXT NOT NULL DEFAULT '📦',
			color TEXT NOT NULL DEFAULT '#8b5cf6',
			sort_order INTEGER DEFAULT 0,
			is_builtin INTEGER DEFAULT 0,
			created_at TEXT DEFAULT (datetime('now', 'localtime')),
			updated_at TEXT DEFAULT (datetime('now', 'localtime'))
		)`,
		`CREATE TABLE IF NOT EXISTS discovered_models (
			id TEXT PRIMARY KEY,
			connection_id TEXT NOT NULL,
			model_id TEXT NOT NULL,
			model_name TEXT,
			owned_by TEXT,
			discovered_at TEXT DEFAULT (datetime('now', 'localtime')),
			is_active INTEGER DEFAULT 1,
			FOREIGN KEY (connection_id) REFERENCES connections(id) ON DELETE CASCADE
		)`,
		`CREATE TABLE IF NOT EXISTS request_logs (
			id TEXT PRIMARY KEY,
			connection_id TEXT,
			provider TEXT,
			model TEXT,
			status INTEGER,
			input_tokens INTEGER DEFAULT 0,
			output_tokens INTEGER DEFAULT 0,
			latency_ms INTEGER DEFAULT 0,
			error TEXT,
			-- UTC. SQLite's datetime('now') is UTC unless 'localtime' is
			-- passed; every reader converts to the dashboard zone on render.
			-- Do not reintroduce 'localtime' here: it silently shifts the
			-- whole analytics surface by 7h (see lintasan-development
			-- references/timestamp-timezone-consistency.md).
			created_at TEXT DEFAULT (datetime('now')),
			combo_name TEXT,
			cached INTEGER DEFAULT 0
		)`,
		`CREATE TABLE IF NOT EXISTS embedding_cache (
			key TEXT PRIMARY KEY,
			value BLOB NOT NULL,
			model TEXT DEFAULT '',
			hits INTEGER DEFAULT 0,
			created_at TEXT DEFAULT (datetime('now', 'localtime')),
			expires_at TEXT
		)`,
		`CREATE TABLE IF NOT EXISTS semantic_cache (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			model TEXT NOT NULL,
			fingerprint TEXT NOT NULL,
			messages_hash TEXT NOT NULL,
			response TEXT NOT NULL,
			hits INTEGER DEFAULT 0,
			created_at TEXT DEFAULT (datetime('now', 'localtime')),
			expires_at DATETIME NOT NULL
		)`,
		`CREATE INDEX IF NOT EXISTS idx_semantic_cache_model_expires ON semantic_cache(model, expires_at)`,
		`CREATE TABLE IF NOT EXISTS response_cache (
			hash TEXT PRIMARY KEY,
			provider TEXT NOT NULL DEFAULT '',
			model TEXT NOT NULL,
			request_body TEXT NOT NULL,
			response_body TEXT NOT NULL,
			input_tokens INTEGER DEFAULT 0,
			output_tokens INTEGER DEFAULT 0,
			created_at DATETIME DEFAULT CURRENT_TIMESTAMP,
			expires_at DATETIME NOT NULL,
			hit_count INTEGER DEFAULT 0
		)`,
		`CREATE TABLE IF NOT EXISTS stream_response_cache (
			hash TEXT PRIMARY KEY,
			model TEXT NOT NULL,
			provider TEXT NOT NULL DEFAULT '',
			request_body TEXT NOT NULL,
			chunks TEXT NOT NULL,
			total_tokens INTEGER DEFAULT 0,
			created_at DATETIME DEFAULT CURRENT_TIMESTAMP,
			expires_at DATETIME NOT NULL,
			hit_count INTEGER DEFAULT 0
		)`,
		`CREATE TABLE IF NOT EXISTS users (
			id TEXT PRIMARY KEY,
			username TEXT NOT NULL UNIQUE,
			password_hash TEXT NOT NULL,
			role TEXT NOT NULL DEFAULT 'user',
			created_at TEXT DEFAULT (datetime('now', 'localtime')),
			updated_at TEXT DEFAULT (datetime('now', 'localtime'))
		)`,
		`CREATE TABLE IF NOT EXISTS oauth_sessions (
			id TEXT PRIMARY KEY,
			provider TEXT NOT NULL,
			access_token TEXT DEFAULT '',
			refresh_token TEXT DEFAULT '',
			expires_at TEXT,
			status TEXT DEFAULT 'pending',
			created_at TEXT DEFAULT (datetime('now', 'localtime'))
		)`,
		`CREATE TABLE IF NOT EXISTS plugins (
			id TEXT PRIMARY KEY,
			name TEXT NOT NULL UNIQUE,
			description TEXT,
			enabled INTEGER DEFAULT 1,
			priority INTEGER DEFAULT 100,
			code TEXT NOT NULL,
			created_at TEXT DEFAULT (datetime('now', 'localtime'))
		)`,
		`CREATE TABLE IF NOT EXISTS audit_events (
			id TEXT PRIMARY KEY,
			action TEXT NOT NULL,
			actor TEXT DEFAULT '',
			resource TEXT DEFAULT '',
			details TEXT DEFAULT '{}',
			created_at TEXT DEFAULT (datetime('now', 'localtime'))
		)`,
		`CREATE TABLE IF NOT EXISTS webhook_deliveries (
			id TEXT PRIMARY KEY,
			webhook_id TEXT,
			event TEXT,
			status INTEGER DEFAULT 0,
			response TEXT DEFAULT '',
			created_at TEXT DEFAULT (datetime('now', 'localtime'))
		)`,
		`CREATE INDEX IF NOT EXISTS idx_discovered_models_connection ON discovered_models(connection_id)`,
		`CREATE INDEX IF NOT EXISTS idx_discovered_models_model ON discovered_models(model_id)`,
		`CREATE INDEX IF NOT EXISTS idx_request_logs_created ON request_logs(created_at)`,
		// Perf (H1 root cause): /api/stats fired full-table scans for cache-rate and
		// avg-latency aggregates. Benchmark on 789k rows: cached=1 540ms->0ms (covering),
		// status=200 AVG 380ms->110ms (composite covering, skips row lookups).
		`CREATE INDEX IF NOT EXISTS idx_request_logs_cached ON request_logs(cached)`,
		`CREATE INDEX IF NOT EXISTS idx_request_logs_status_lat ON request_logs(status, latency_ms)`,
		// P0 security: column to force rotation of bootstrap/seeded admin credentials.
		// Idempotent — fails with "duplicate column" on re-run, which the loop ignores.
		`ALTER TABLE users ADD COLUMN must_change_password INTEGER NOT NULL DEFAULT 0`,
		`ALTER TABLE oauth_sessions ADD COLUMN pkce_verifier TEXT DEFAULT ''`,
		`ALTER TABLE oauth_sessions ADD COLUMN device_code TEXT DEFAULT ''`,
		`ALTER TABLE oauth_sessions ADD COLUMN flow_meta TEXT DEFAULT ''`,
		`ALTER TABLE connections ADD COLUMN oauth_provider TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE connections ADD COLUMN pool_id TEXT NOT NULL DEFAULT ''`,
		// Existing rows remain ordinary LLM providers. Cloud-agent adapters use
		// their dedicated encrypted credential store, never connections.api_key.
		`ALTER TABLE connections ADD COLUMN provider_kind TEXT NOT NULL DEFAULT 'llm'`,
		`CREATE INDEX IF NOT EXISTS idx_connections_pool_id ON connections(pool_id)`,
		// P1: Experimental Provider Registry Persistence — stores lifecycle state,
		// admission reports, validation evidence, and descriptor snapshots for the
		// Experimental provider ecosystem. Credentials are NEVER stored (Invariant 3).
		`CREATE TABLE IF NOT EXISTS experimental_providers (
			name TEXT PRIMARY KEY,
			track TEXT NOT NULL DEFAULT 'experimental',
			state TEXT NOT NULL DEFAULT 'proposed',
			descriptor_json TEXT NOT NULL DEFAULT '{}',
			admission_report_json TEXT DEFAULT NULL,
			admitted_at TEXT DEFAULT NULL,
			activated_at TEXT DEFAULT NULL,
			deactivated_at TEXT DEFAULT NULL,
			validation_evidence TEXT NOT NULL DEFAULT '',
			risk_badge TEXT NOT NULL DEFAULT 'experimental',
			created_at TEXT DEFAULT (datetime('now', 'localtime')),
			updated_at TEXT DEFAULT (datetime('now', 'localtime'))
		)`,
		// Credential Management V1: encrypted credential storage for Experimental
		// providers. Dashboard-managed credentials override environment variables.
		// Secrets are AES-256-GCM encrypted (key derived from master_key).
		`CREATE TABLE IF NOT EXISTS experimental_credentials (
			provider_name TEXT PRIMARY KEY,
			encrypted_value TEXT NOT NULL,
			source TEXT NOT NULL DEFAULT 'dashboard',
			created_at TEXT DEFAULT (datetime('now', 'localtime')),
			updated_at TEXT DEFAULT (datetime('now', 'localtime'))
		)`,
		// hoplite_accounts removed 2026-09-22 (Hoplite Cloud Agent retired — it was
		// never reachable as a routing provider and had no live connection). The CREATE
		// is gone so a fresh install never grows the table back; this DROP cleans it up
		// on a deployment that already carries it. Data was dumped to
		// ~/hoplite-removal-backup/hoplite_accounts-*.sql before removal.
		//
		// The migration loop ignores errors, so a repeat run is a harmless no-op.
		`DROP TABLE IF EXISTS hoplite_accounts`,
		// Qoder models carry a `price_factor` — a relative Credits-consumption
		// multiplier published by the vendor (docs.qoder.com "Model Usage Reference
		// Factor Adjustment Notice": Qwen3.8-Max 0.5x, Auto 0.5x, Ultimate 2x,
		// Sonus 8x). The provider layer parsed it and then dropped it, because there
		// was nowhere to put it. Stored per discovered model so the dashboard can show
		// it without an upstream call.
		//
		// NULL, not 0: upstream has been observed sending no factor at all (or 0) for
		// some models, and 0 would read as "free". NULL means "not reported".
		`ALTER TABLE discovered_models ADD COLUMN price_factor REAL DEFAULT NULL`,
		// Context limits. Qoder reports max_input_tokens (180000 for Qwen3.8-Max) and
		// frequently reports max_output_tokens as 0, meaning "not stated" rather than
		// "accepts no output" — so it is stored NULL in that case and the UI renders
		// "not reported" instead of a literal zero.
		`ALTER TABLE discovered_models ADD COLUMN max_input_tokens INTEGER DEFAULT NULL`,
		`ALTER TABLE discovered_models ADD COLUMN max_output_tokens INTEGER DEFAULT NULL`,
		// Upstream-reported charge, in the PROVIDER's own unit. Qoder reports
		// `usage.credits` per turn and it is the only authoritative cost signal the
		// API exposes — the vendor states consumption follows "task complexity"
		// rather than token count, so it cannot be derived from input_tokens /
		// output_tokens. Measured 2026-09-23: two turns on the SAME model with the
		// SAME prompt reported 4.617 and 0.449 credits, a ~10x spread explained by
		// prompt-prefix caching rather than by tokens or the published price_factor.
		// NULL means the provider reported no charge (every non-Qoder provider, and
		// any turn whose usage frame omitted the field) — never 0, which would read
		// as a free request.
		`ALTER TABLE request_logs ADD COLUMN credits REAL DEFAULT NULL`,
		// Per-account OAuth usage: the resolved session is attached to every
		// request log written by the proxy, so the OAuth accounts API can report
		// request/token totals per account instead of per connection.
		`ALTER TABLE request_logs ADD COLUMN oauth_session_id TEXT DEFAULT ''`,
		`CREATE INDEX IF NOT EXISTS idx_request_logs_oauth_session ON request_logs(oauth_session_id, created_at)`,
		// Cached portion of the prompt, the dominant cost variable for Qoder.
		`ALTER TABLE request_logs ADD COLUMN cached_tokens INTEGER DEFAULT NULL`,
		// Which dashboard-issued API key carried the request.
		//
		// Empty string, never guessed: the column stays '' for traffic that did not
		// arrive on a dashboard key (master key, or a dashboard JWT acting through
		// the playground). Readers must treat '' as "not a dashboard key" rather
		// than inferring a name, and there is no backfill — key identity was never
		// recorded before this column existed, so historical rows are unknowns, not
		// anonymous traffic.
		//
		// The id is the stable half of settings["api_keys"]; `name` is a label the
		// operator can edit, so it is resolved at read time, not copied here.
		`ALTER TABLE request_logs ADD COLUMN key_id TEXT DEFAULT ''`,
		`CREATE INDEX IF NOT EXISTS idx_request_logs_key_id ON request_logs(key_id, created_at)`,
		// Diagnosed account state, for the dashboard to surface next to the
		// enable/disable control. `last_error_code`/`last_error_at`/`last_error_model`
		// record the most recent UPSTREAM-CODE refusal, and `credit_limit_hits` counts
		// code-112 refusals so a one-off cannot look like a pattern.
		//
		// These are INFORMATIONAL. Nothing reads them to route, skip, or disable an
		// account: a credit-limited account still serves basic models (measured
		// 2026-09-23), so auto-skipping on this flag would remove working capacity.
		// Disabling stays a human act through the existing is_active control.
		`ALTER TABLE connections ADD COLUMN last_error_code TEXT DEFAULT NULL`,
		`ALTER TABLE connections ADD COLUMN last_error_at TEXT DEFAULT NULL`,
		`ALTER TABLE connections ADD COLUMN last_error_model TEXT DEFAULT NULL`,
		`ALTER TABLE connections ADD COLUMN credit_limit_hits INTEGER NOT NULL DEFAULT 0`,
		// Subscription period end, as reported by the provider's own billing
		// endpoint (CommandCode: /alpha/billing/subscriptions →
		// data.currentPeriodEnd). Stored so routing can spend an account whose
		// allowance expires FIRST before an account that keeps its allowance for
		// another three weeks — unused quota on an expiring account is lost
		// quota. NULL means "provider does not report a period" and the rotation
		// policy leaves that account in its normal priority order.
		`ALTER TABLE connections ADD COLUMN subscription_ends_at TEXT DEFAULT NULL`,
		`ALTER TABLE connections ADD COLUMN subscription_checked_at TEXT DEFAULT NULL`,
		// Model-sync outcome, kept separate from last_error_code ON PURPOSE.
		//
		// last_error_code/at/model above record the most recent UPSTREAM-CODE
		// refusal of a truncated/expired account and are written by three other
		// code paths (proxy_advantage, antigravity_wiring, qoder_quota). Discovery
		// failures are a different kind of fact: "the catalogue could not be
		// fetched". Folding them into last_error_code would make one column mean
		// two things and would also break model_health.go's documented invariant
		// that the request path never writes it.
		//
		// Before these columns, a failed sync left NO trace at all: last_sync was
		// only written on success, so a connection that failed every sync looked
		// byte-identical to one that had never been synced (measured 2026-12-26 on
		// a 402-insufficient_credit connection: sync returned HTTP 502 with a clear
		// error while the row stayed NULL|NULL|NULL|0).
		//
		// last_sync_at is written on BOTH outcomes so "when did we last try" is
		// answerable even for a connection that has never succeeded; last_sync
		// keeps its original success-only meaning for backward compatibility.
		// sync_error is cleared by the next SUCCESSFUL sync (a stale message must
		// not outlive the condition that caused it), while sync_error_at is KEPT
		// as history: "is it broken now" and "when did it last break" are
		// different questions and a flapping upstream needs both.
		`ALTER TABLE connections ADD COLUMN last_sync_at TEXT DEFAULT NULL`,
		`ALTER TABLE connections ADD COLUMN sync_error TEXT DEFAULT NULL`,
		`ALTER TABLE connections ADD COLUMN sync_error_at TEXT DEFAULT NULL`,
		// Performance indexes for analytics, usage, cache expiry, audit, and webhooks.
		`CREATE INDEX IF NOT EXISTS idx_request_logs_provider ON request_logs(provider)`,
		`CREATE INDEX IF NOT EXISTS idx_request_logs_model ON request_logs(model)`,
		`CREATE INDEX IF NOT EXISTS idx_request_logs_connection_id ON request_logs(connection_id)`,
		`CREATE INDEX IF NOT EXISTS idx_response_cache_expires ON response_cache(expires_at)`,
		`CREATE INDEX IF NOT EXISTS idx_audit_events_created ON audit_events(created_at)`,
		`CREATE INDEX IF NOT EXISTS idx_webhook_deliveries_wh ON webhook_deliveries(webhook_id, created_at)`,
		`CREATE TABLE IF NOT EXISTS shadow_comparisons (
			id TEXT PRIMARY KEY,
			primary_model TEXT NOT NULL,
			shadow_model TEXT NOT NULL,
			primary_latency_ms INTEGER DEFAULT 0,
			shadow_latency_ms INTEGER DEFAULT 0,
			primary_tokens INTEGER DEFAULT 0,
			shadow_tokens INTEGER DEFAULT 0,
			primary_cost_usd REAL DEFAULT 0,
			shadow_cost_usd REAL DEFAULT 0,
			shadow_status INTEGER DEFAULT 0,
			shadow_error TEXT DEFAULT '',
			created_at TEXT DEFAULT (datetime('now', 'localtime'))
		)`,
		`CREATE INDEX IF NOT EXISTS idx_shadow_comparisons_created ON shadow_comparisons(created_at)`,
	}

	// Per-(connection, model) user selection. DDL lives in
	// migrations_model_prefs.go next to its rationale; appended here rather than
	// inlined so the schema map in db.go stays readable.
	migrations = append(migrations, modelPrefsMigrations()...)

	for _, m := range migrations {
		if _, err := d.conn.Exec(m); err != nil {
			msg := strings.ToLower(err.Error())
			if strings.Contains(msg, "duplicate column name") || strings.Contains(msg, "already exists") {
				continue
			}
			fmt.Fprintf(os.Stderr, "Warning: migration statement error: %v\n", err)
		}
	}

	// One-time backfill: force any admin that existed BEFORE this security
	// migration (notably the legacy admin/admin123 seed) to rotate its password.
	// Guarded by a settings marker so it never re-flags an admin that has
	// already rotated. New admins are flagged at seed/create time, not here.
	if done, _ := d.GetSetting("migration_admin_pwd_rotation_v1"); done != "1" {
		d.conn.Exec("UPDATE users SET must_change_password = 1 WHERE role = 'admin'")
		d.SetSetting("migration_admin_pwd_rotation_v1", "1")
	}

	// One-time backfill: request_logs.created_at moved from wall-clock WIB
	// (datetime('now','localtime')) to UTC (datetime('now')). Rows written by
	// any older binary are still 7 hours ahead of the new contract, which the
	// dashboard would render as "in the future" and which would fall into the
	// wrong Jakarta day for the analytics buckets.
	//
	// Precondition, verified on the production DB before this shipped:
	//   SELECT SUM(created_at LIKE '%T%'), SUM(created_at LIKE '%Z'), COUNT(*)
	//     FROM request_logs;
	//   -> 0 | 0 | all rows
	// i.e. every row was written by the localtime writer, so shifting all of
	// them once is correct. A mixed column would need per-row classification
	// instead of this blanket sweep — do NOT run this against such a DB.
	//
	// The marker makes the sweep run exactly once even if the process is
	// restarted mid-deploy, so a second boot can never shift an already-UTC row.
	if done, _ := d.GetSetting("migration_request_logs_utc_v1"); done != "1" {
		if _, err := d.conn.Exec("UPDATE request_logs SET created_at = datetime(created_at, '-7 hours')"); err != nil {
			// Leave the marker unset so the sweep is retried on the next boot
			// rather than silently leaving the column half-migrated.
			fmt.Fprintf(os.Stderr, "Warning: request_logs UTC backfill failed: %v\n", err)
		} else {
			d.SetSetting("migration_request_logs_utc_v1", "1")
		}
	}

	return nil
}

// GetSetting retrieves a setting value by key
func (d *DB) GetSetting(key string) (string, error) {
	var value string
	err := d.conn.QueryRow("SELECT value FROM settings WHERE key = ?", key).Scan(&value)
	if err == sql.ErrNoRows {
		return "", nil
	}
	return value, err
}

// SetSetting upserts a setting
func (d *DB) SetSetting(key, value string) error {
	_, err := d.conn.Exec(
		"INSERT INTO settings (key, value) VALUES (?, ?) ON CONFLICT(key) DO UPDATE SET value = ?",
		key, value, value,
	)
	return err
}
