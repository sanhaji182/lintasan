package discover

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/sanhaji182/lintasan-go/internal/db"
	"github.com/sanhaji182/lintasan-go/internal/provider"
)

// ModelInfo is a lightweight model descriptor returned by provider /v1/models.
type ModelInfo struct {
	ID      string `json:"id"`
	Name    string `json:"name"`
	OwnedBy string `json:"owned_by"`
	// PriceFactor is the upstream relative cost multiplier where the provider reports
	// one (Qoder does: "Qwen3.8-Max 0.5x"). Zero means "not reported", and is stored
	// as NULL rather than 0 so a UI cannot render it as free.
	PriceFactor float64 `json:"price_factor,omitempty"`
	// MaxInputTokens / MaxOutputTokens are the context limits where the provider states
	// them (Qoder: 180000 input for Qwen3.8-Max). Zero means "not stated" — Qoder sends
	// max_output_tokens as 0 for models that plainly do produce output — and is stored
	// NULL so a UI shows "not reported" rather than a literal zero.
	MaxInputTokens  int `json:"max_input_tokens,omitempty"`
	MaxOutputTokens int `json:"max_output_tokens,omitempty"`
}

// priceFactorOrNil maps "not reported" to SQL NULL.
//
// A zero factor must not be stored as 0: upstream has been observed sending no factor
// (or an explicit 0) for models that are plainly not free (Qwen3.8-Flash is 0.1x per
// the vendor table), and a stored 0 would render as "free" in any cost comparison.
func priceFactorOrNil(f float64) any {
	if f <= 0 {
		return nil
	}
	return f
}

// positiveOrNil maps "not stated" to SQL NULL for the context limits.
//
// Same reasoning as priceFactorOrNil: Qoder reports max_output_tokens as 0 for models
// that produce output, so a stored 0 would be a claim the model cannot answer, not a
// missing measurement.
func positiveOrNil(n int) any {
	if n <= 0 {
		return nil
	}
	return n
}

// SyncResult reports the outcome of syncing models for a single connection.
type SyncResult struct {
	ConnectionID string `json:"connection_id"`
	Name         string `json:"name"`
	Status       string `json:"status"` // "ok" or "error"
	ModelsCount  int    `json:"models_count"`
	Error        string `json:"error,omitempty"`
}

// OAuthCredential is the bearer a connection should use when its provider is
// backed by an OAuth session rather than a static API key.
type OAuthCredential struct {
	Token      string
	AuthHeader string
	AuthPrefix string
}

// Discoverer fetches models from provider /v1/models and persists them.
type Discoverer struct {
	db              *db.DB
	httpClient      *http.Client
	knownModels     map[string][]ModelInfo
	oauthCredential func(provider string) (*OAuthCredential, error)
}

// NewDiscoverer creates a Discoverer wired to the Lintasan database.
func NewDiscoverer(database *db.DB) *Discoverer {
	return &Discoverer{
		db: database,
		httpClient: &http.Client{
			Timeout: 20 * time.Second,
		},
		knownModels: knownModels(),
	}
}

// SetOAuthCredentialResolver lets the server attach an active OAuth session to
// model discovery. Without it, /models is called with the (usually empty)
// static api_key on OAuth-wired connections and fails with 401.
func (d *Discoverer) SetOAuthCredentialResolver(fn func(provider string) (*OAuthCredential, error)) {
	d.oauthCredential = fn
}

// SyncConnection fetches models from a single active connection, persists them,
// and updates the connection row metadata.
func (d *Discoverer) SyncConnection(connID string) (*SyncResult, error) {
	conn, err := d.loadConnection(connID)
	if err != nil {
		return nil, fmt.Errorf("load connection %s: %w", connID, err)
	}
	return d.syncOne(conn)
}

// SyncAll fetches models from every active connection.
func (d *Discoverer) SyncAll() ([]*SyncResult, error) {
	conns, err := d.loadActiveConnections()
	if err != nil {
		return nil, fmt.Errorf("load active connections: %w", err)
	}

	results := make([]*SyncResult, 0, len(conns))
	for _, conn := range conns {
		res, err := d.syncOne(conn)
		if err != nil {
			// Per-connection failure shouldn't abort the entire batch;
			// record it and continue.
			name, _ := conn["name"].(string)
			cid, _ := conn["id"].(string)
			results = append(results, &SyncResult{
				ConnectionID: cid,
				Name:         name,
				Status:       "error",
				Error:        err.Error(),
			})
			continue
		}
		results = append(results, res)
	}
	return results, nil
}

// ---------------------------------------------------------------------------
// Internal helpers
// ---------------------------------------------------------------------------

// loadConnection reads a single active connection row as a map.
func (d *Discoverer) loadConnection(connID string) (map[string]any, error) {
	row := d.db.Conn().QueryRow(
		`SELECT id, name, base_url, api_key, format, models_path, auth_header, auth_prefix, extra_headers, COALESCE(oauth_provider, '')
		 FROM connections WHERE id = ? AND is_active = 1`, connID)

	conn, err := scanConnection(row)
	if err != nil {
		return nil, err
	}
	return conn, nil
}

// loadActiveConnections returns every active connection.
func (d *Discoverer) loadActiveConnections() ([]map[string]any, error) {
	rows, err := d.db.Conn().Query(
		`SELECT id, name, base_url, api_key, format, models_path, auth_header, auth_prefix, extra_headers, COALESCE(oauth_provider, '')
		 FROM connections WHERE is_active = 1`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var conns []map[string]any
	for rows.Next() {
		conn, err := scanConnection(rows)
		if err != nil {
			return nil, err
		}
		conns = append(conns, conn)
	}
	return conns, rows.Err()
}

// scanConnection scans a single row (sql.Row or sql.Rows) into a map.
func scanConnection(scanner interface {
	Scan(dest ...any) error
}) (map[string]any, error) {
	var id, name, baseURL, apiKey, format string
	var modelsPath, authHeader, authPrefix, extraHeaders, oauthProvider sql.NullString

	err := scanner.Scan(&id, &name, &baseURL, &apiKey, &format,
		&modelsPath, &authHeader, &authPrefix, &extraHeaders, &oauthProvider)
	if err != nil {
		return nil, err
	}

	conn := map[string]any{
		"id":             id,
		"name":           name,
		"base_url":       baseURL,
		"api_key":        apiKey,
		"format":         format,
		"oauth_provider": "",
	}
	if oauthProvider.Valid {
		conn["oauth_provider"] = oauthProvider.String
	}
	if modelsPath.Valid {
		conn["models_path"] = modelsPath.String
	}
	if authHeader.Valid {
		conn["auth_header"] = authHeader.String
	}
	if authPrefix.Valid {
		conn["auth_prefix"] = authPrefix.String
	}
	if extraHeaders.Valid {
		conn["extra_headers"] = extraHeaders.String
	}
	return conn, nil
}

// syncOne runs the full sync cycle for one connection map.
func (d *Discoverer) syncOne(conn map[string]any) (*SyncResult, error) {
	cid, _ := conn["id"].(string)
	cname, _ := conn["name"].(string)

	models, err := d.fetchModelsFromProvider(conn)
	if err != nil {
		// Persist the failure. Before this, a failing sync left the row
		// untouched, so "catalogue could not be fetched" was indistinguishable
		// from "never synced" in the dashboard, and the only evidence lived in
		// an HTTP response nobody kept. last_sync_at is written here as well so
		// "last attempt" is answerable for a connection that has never
		// succeeded. last_sync keeps its success-only meaning.
		msg := err.Error()
		if len(msg) > 500 {
			msg = msg[:500]
		}
		if _, uerr := d.db.Conn().Exec(
			`UPDATE connections
			    SET last_sync_at = datetime('now', 'localtime'),
			        sync_error = ?, sync_error_at = datetime('now', 'localtime')
			  WHERE id = ?`, msg, cid,
		); uerr != nil {
			return nil, fmt.Errorf("record sync failure for %s: %w", cid, uerr)
		}
		return &SyncResult{
			ConnectionID: cid,
			Name:         cname,
			Status:       "error",
			Error:        err.Error(),
		}, nil
	}

	// Persist: delete old auto-discovered rows for this connection, then insert.
	if _, err := d.db.Conn().Exec(
		`DELETE FROM discovered_models WHERE connection_id = ? AND owned_by != 'manual'`, cid,
	); err != nil {
		return nil, fmt.Errorf("delete old discovered_models: %w", err)
	}

	count := 0
	for _, m := range models {
		if m.ID == "" {
			continue
		}
		displayName := m.Name
		if displayName == "" {
			displayName = m.ID
		}
		_, err := d.db.Conn().Exec(
			`INSERT OR REPLACE INTO discovered_models
			 (id, connection_id, model_id, model_name, owned_by, is_active,
			  price_factor, max_input_tokens, max_output_tokens)
			 VALUES (?, ?, ?, ?, ?, 1, ?, ?, ?)`,
			uuid.New().String(), cid, m.ID, displayName, m.OwnedBy,
			priceFactorOrNil(m.PriceFactor),
			positiveOrNil(m.MaxInputTokens),
			positiveOrNil(m.MaxOutputTokens),
		)
		if err != nil {
			return nil, fmt.Errorf("insert discovered model %q: %w", m.ID, err)
		}
		count++
	}

	// Update connection metadata. sync_error is cleared here — a stale error
	// message must never outlive the condition that caused it. sync_error_at is
	// deliberately KEPT, because the two columns answer different questions:
	// sync_error says "is this account broken right now", sync_error_at says
	// "when did it last break". An operator debugging a flapping upstream wants
	// both; wiping the timestamp would erase the history of a connection that
	// fails every few hours just because one sync happened to succeed.
	if _, err := d.db.Conn().Exec(
		`UPDATE connections
		    SET models_count = ?, last_sync = datetime('now', 'localtime'),
		        last_sync_at = datetime('now', 'localtime'),
		        sync_error = NULL
		  WHERE id = ?`,
		count, cid,
	); err != nil {
		return nil, fmt.Errorf("update connection metadata: %w", err)
	}

	return &SyncResult{
		ConnectionID: cid,
		Name:         cname,
		Status:       "ok",
		ModelsCount:  count,
	}, nil
}

// fetchModelsFromProvider calls GET {base_url}{models_path}, parses the
// response, and falls back to known models when the API returns nothing.
func (d *Discoverer) fetchModelsFromProvider(conn map[string]any) ([]ModelInfo, error) {
	// Qoder does not expose an OpenAI-compatible /v1/models. Its catalogue is a
	// signed, envelope-encoded call, and the result is per-credential: accounts on
	// the same upstream carry different entitlements (observed: 2 models versus
	// 15). A generic GET here would return nothing usable, so the specialised
	// path is required rather than an optimisation.
	//
	// When Qoder is not enabled this falls through to the generic path, which
	// reports no models — the correct outcome for a deployment that has not opted
	// in, and it keeps discovery from claiming capabilities that are not wired.
	if format, _ := conn["format"].(string); strings.EqualFold(format, "qoder") {
		models, err := d.fetchQoderModels(conn)
		if err != nil {
			return nil, err
		}
		return models, nil
	}

	// Antigravity specialized path: Google Cloud Code does not serve /v1/models.
	// Ask the real entitlement endpoint (v1internal:fetchAvailableModels) with
	// the account's own token, because the catalogue is per-account AND moves:
	// the static list below once advertised 12 ids that Google no longer serves
	// (gemini-3.1-pro-high, gemini-3.7-flash-*, claude-*-5-5, gemini-pro-agent),
	// so every one of those 404'd at request time. Falling back to the static
	// list is still correct — it is what a token-less deployment can assert —
	// but it must never override a live answer.
	oauthProv, _ := conn["oauth_provider"].(string)
	cname, _ := conn["name"].(string)
	format, _ := conn["format"].(string)
	baseURL, _ := conn["base_url"].(string)
	if strings.EqualFold(oauthProv, "antigravity") ||
		strings.EqualFold(format, "antigravity") ||
		strings.Contains(strings.ToLower(baseURL), "cloudcode-pa.googleapis.com") ||
		strings.Contains(strings.ToLower(cname), "antigravity") {
		if models, err := d.fetchAntigravityModels(conn); err == nil && len(models) > 0 {
			return models, nil
		}
		return AntigravityModels(), nil
	}
	if baseURL == "" {
		return d.fallbackModels(conn)
	}

	modelsPath, _ := conn["models_path"].(string)
	if modelsPath == "" {
		modelsPath = "/v1/models"
	}

	// provider.JoinUpstreamPath, not naive concatenation: a base_url that already
	// carries the version segment (e.g. "https://api.x.ai/v1") would otherwise
	// produce "/v1/v1/models" and a 404 from the upstream.
	url := provider.JoinUpstreamPath(baseURL, modelsPath)

	req, err := http.NewRequest(http.MethodGet, url, nil)
	if err != nil {
		return nil, fmt.Errorf("build models request: %w", err)
	}
	req.Header.Set("User-Agent", "Lintasan/1.0")

	// Extra headers.
	if eh, ok := conn["extra_headers"].(string); ok && eh != "" {
		var extra map[string]string
		if json.Unmarshal([]byte(eh), &extra) == nil {
			for k, v := range extra {
				req.Header.Set(k, v)
			}
		}
	}

	// Auth. OAuth-wired connections carry an empty static key; use the active
	// session token so /models can actually authenticate.
	apiKey, _ := conn["api_key"].(string)
	authHeader, _ := conn["auth_header"].(string)
	if authHeader == "" {
		authHeader = "Authorization"
	}
	authPrefix, _ := conn["auth_prefix"].(string)
	if authPrefix == "" && strings.EqualFold(authHeader, "Authorization") {
		authPrefix = "Bearer "
	}
	if oauthProv != "" && d.oauthCredential != nil {
		if cred, err := d.oauthCredential(oauthProv); err == nil && cred != nil && cred.Token != "" {
			apiKey = cred.Token
			if cred.AuthHeader != "" {
				authHeader = cred.AuthHeader
			}
			if cred.AuthPrefix != "" {
				authPrefix = cred.AuthPrefix
			} else if cred.AuthHeader == "Authorization" {
				authPrefix = "Bearer "
			}
		}
	}
	if apiKey != "" {
		req.Header.Set(authHeader, authPrefix+apiKey)
	}

	resp, err := d.httpClient.Do(req)
	if err != nil {
		fallback, fallbackErr := d.fallbackModels(conn)
		if fallbackErr != nil || len(fallback) > 0 {
			return fallback, fallbackErr
		}
		return nil, fmt.Errorf("fetch models: %w", err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20)) // 1 MB max
	if err != nil {
		fallback, fallbackErr := d.fallbackModels(conn)
		if fallbackErr != nil || len(fallback) > 0 {
			return fallback, fallbackErr
		}
		return nil, fmt.Errorf("read models response: %w", err)
	}

	if resp.StatusCode >= 400 {
		fallback, fallbackErr := d.fallbackModels(conn)
		if fallbackErr != nil || len(fallback) > 0 {
			return fallback, fallbackErr
		}
		return nil, fmt.Errorf("models endpoint returned HTTP %d", resp.StatusCode)
	}

	models := parseModelsResponse(body)
	if len(models) == 0 {
		fallback, fallbackErr := d.fallbackModels(conn)
		if fallbackErr != nil || len(fallback) > 0 {
			return fallback, fallbackErr
		}
		return nil, fmt.Errorf("models endpoint returned no usable models")
	}

	return models, nil
}

// parseModelsResponse normalises common /v1/models shapes.
func parseModelsResponse(body []byte) []ModelInfo {
	var raw any
	if err := json.Unmarshal(body, &raw); err != nil {
		return nil
	}

	var items []any
	switch v := raw.(type) {
	case []any:
		items = v
	case map[string]any:
		if arr, ok := v["data"].([]any); ok {
			items = arr
		} else if arr, ok := v["models"].([]any); ok {
			items = arr
		}
	}

	var models []ModelInfo
	for _, it := range items {
		m, ok := it.(map[string]any)
		if !ok {
			continue
		}
		info := ModelInfo{}
		if id, _ := m["id"].(string); id != "" {
			info.ID = id
		} else if id, _ := m["model"].(string); id != "" {
			info.ID = id
		} else if id, _ := m["name"].(string); id != "" {
			info.ID = id
		}

		if name, _ := m["name"].(string); name != "" {
			info.Name = name
		} else {
			info.Name = info.ID
		}

		if ob, _ := m["owned_by"].(string); ob != "" {
			info.OwnedBy = ob
		} else if ob, _ := m["owner"].(string); ob != "" {
			info.OwnedBy = ob
		}

		if info.ID != "" {
			models = append(models, info)
		}
	}

	return models
}

// fallbackModels returns known models for the connection's format (or empty).
//
// The format alone is NOT enough to justify a fallback. "openai" here means
// "speaks the OpenAI wire protocol", which is true of dozens of unrelated
// providers — returning OpenAI's catalogue for all of them invents models the
// endpoint does not serve. That failure is worse than returning nothing: model
// sync reports success, the dashboard fills with plausible ids, and the first
// real request fails with "no route found" long after the cause is visible.
//
// So a fallback only applies when the endpoint really is the vendor whose
// catalogue we are about to claim.
func (d *Discoverer) fallbackModels(conn map[string]any) ([]ModelInfo, error) {
	format, _ := conn["format"].(string)
	known, ok := d.knownModels[format]
	if !ok {
		return nil, nil
	}
	baseURL, _ := conn["base_url"].(string)
	if !fallbackAppliesTo(format, baseURL) {
		return nil, nil
	}
	return known, nil
}

// fallbackAppliesTo reports whether a hardcoded catalogue may stand in for a
// live /models call, by checking the endpoint belongs to that vendor.
func fallbackAppliesTo(format, baseURL string) bool {
	host := strings.ToLower(strings.TrimSpace(baseURL))
	host = strings.TrimPrefix(strings.TrimPrefix(host, "https://"), "http://")
	if i := strings.IndexAny(host, "/:"); i > 0 {
		host = host[:i]
	}
	if host == "" {
		return false
	}
	// Hosts whose catalogue we are willing to assert without asking the
	// endpoint. Anything else must answer /models for itself.
	vendorHosts := map[string][]string{
		"openai":      {"api.openai.com"},
		"anthropic":   {"api.anthropic.com"},
		"commandcode": {"api.commandcode.ai"},
		"antigravity": {"cloudcode-pa.googleapis.com"},
	}
	for _, h := range vendorHosts[format] {
		if host == h || strings.HasSuffix(host, "."+h) {
			return true
		}
	}
	return false
}

// AntigravityModels returns the canonical static models supported by Google Antigravity.
func AntigravityModels() []ModelInfo {
	return []ModelInfo{
		{ID: "gemini-3.8-flash-high", Name: "Gemini 3.8 Flash (High)", OwnedBy: "google-antigravity", MaxInputTokens: 1048576, MaxOutputTokens: 8192},
		{ID: "gemini-3.8-flash-medium", Name: "Gemini 3.8 Flash (Medium) / Default", OwnedBy: "google-antigravity", MaxInputTokens: 1048576, MaxOutputTokens: 8192},
		{ID: "gemini-3.8-flash-low", Name: "Gemini 3.8 Flash (Low)", OwnedBy: "google-antigravity", MaxInputTokens: 1048576, MaxOutputTokens: 8192},
		{ID: "gemini-3.7-flash-high", Name: "Gemini 3.7 Flash (High)", OwnedBy: "google-antigravity", MaxInputTokens: 1048576, MaxOutputTokens: 8192},
		{ID: "gemini-3.7-flash-medium", Name: "Gemini 3.7 Flash (Medium)", OwnedBy: "google-antigravity", MaxInputTokens: 1048576, MaxOutputTokens: 8192},
		{ID: "gemini-3.7-flash-low", Name: "Gemini 3.7 Flash (Low)", OwnedBy: "google-antigravity", MaxInputTokens: 1048576, MaxOutputTokens: 8192},
		{ID: "gemini-3.6-flash-high", Name: "Gemini 3.6 Flash (High)", OwnedBy: "google-antigravity", MaxInputTokens: 1048576, MaxOutputTokens: 8192},
		{ID: "gemini-3.6-flash-medium", Name: "Gemini 3.6 Flash (Medium)", OwnedBy: "google-antigravity", MaxInputTokens: 1048576, MaxOutputTokens: 8192},
		{ID: "gemini-3.6-flash-low", Name: "Gemini 3.6 Flash (Low)", OwnedBy: "google-antigravity", MaxInputTokens: 1048576, MaxOutputTokens: 8192},
		{ID: "gemini-3.1-pro-high", Name: "Gemini 3.1 Pro (High)", OwnedBy: "google-antigravity", MaxInputTokens: 1048576, MaxOutputTokens: 8192},
		{ID: "gemini-3.1-pro-low", Name: "Gemini 3.1 Pro (Low)", OwnedBy: "google-antigravity", MaxInputTokens: 1048576, MaxOutputTokens: 8192},
		{ID: "gemini-pro-agent", Name: "Gemini 3.1 Pro (High) / Legacy", OwnedBy: "google-antigravity", MaxInputTokens: 1048576, MaxOutputTokens: 8192},
		{ID: "gemini-2.5-pro", Name: "Gemini 2.5 Pro", OwnedBy: "google-antigravity", MaxInputTokens: 1048576, MaxOutputTokens: 8192},
		{ID: "gemini-2.5-flash", Name: "Gemini 2.5 Flash", OwnedBy: "google-antigravity", MaxInputTokens: 1048576, MaxOutputTokens: 8192},
		{ID: "claude-sonnet-5-5", Name: "Claude Sonnet 5.5 (Thinking)", OwnedBy: "google-antigravity", MaxInputTokens: 200000, MaxOutputTokens: 8192},
		{ID: "claude-sonnet-5-5-high", Name: "Claude Sonnet 5.5 (High)", OwnedBy: "google-antigravity", MaxInputTokens: 200000, MaxOutputTokens: 8192},
		{ID: "claude-sonnet-5-5-medium", Name: "Claude Sonnet 5.5 (Medium)", OwnedBy: "google-antigravity", MaxInputTokens: 200000, MaxOutputTokens: 8192},
		{ID: "claude-sonnet-5-5-low", Name: "Claude Sonnet 5.5 (Low)", OwnedBy: "google-antigravity", MaxInputTokens: 200000, MaxOutputTokens: 8192},
		{ID: "claude-opus-5-5", Name: "Claude Opus 5.5 (Thinking)", OwnedBy: "google-antigravity", MaxInputTokens: 200000, MaxOutputTokens: 8192},
		{ID: "claude-opus-5-5-high", Name: "Claude Opus 5.5 (High)", OwnedBy: "google-antigravity", MaxInputTokens: 200000, MaxOutputTokens: 8192},
		{ID: "claude-opus-5-5-medium", Name: "Claude Opus 5.5 (Medium)", OwnedBy: "google-antigravity", MaxInputTokens: 200000, MaxOutputTokens: 8192},
		{ID: "claude-opus-5-5-low", Name: "Claude Opus 5.5 (Low)", OwnedBy: "google-antigravity", MaxInputTokens: 200000, MaxOutputTokens: 8192},
		{ID: "claude-sonnet-4-6", Name: "Claude Sonnet 4.6 (Thinking)", OwnedBy: "google-antigravity", MaxInputTokens: 200000, MaxOutputTokens: 8192},
		{ID: "claude-opus-4-6-thinking", Name: "Claude Opus 4.6 (Thinking)", OwnedBy: "google-antigravity", MaxInputTokens: 200000, MaxOutputTokens: 8192},
		{ID: "gpt-oss-120b-medium", Name: "GPT-OSS 120B (Medium)", OwnedBy: "google-antigravity", MaxInputTokens: 128000, MaxOutputTokens: 8192},
	}
}

// knownModels returns the hardcoded fallback map keyed by format.
func knownModels() map[string][]ModelInfo {
	return map[string][]ModelInfo{
		"antigravity": AntigravityModels(),
		"commandcode": {
			{ID: "deepseek/deepseek-v4-pro", Name: "DeepSeek V4 Pro", OwnedBy: "deepseek"},
			{ID: "deepseek/deepseek-v3", Name: "DeepSeek V3", OwnedBy: "deepseek"},
			{ID: "deepseek/deepseek-r1", Name: "DeepSeek R1", OwnedBy: "deepseek"},
			{ID: "kimi/kimi-k2.6", Name: "Kimi K2.6", OwnedBy: "moonshot"},
			{ID: "glm/glm-4.7", Name: "GLM 4.7", OwnedBy: "zhipu"},
			{ID: "minimax/minimax-m2.7", Name: "MiniMax M2.7", OwnedBy: "minimax"},
			{ID: "qwen/qwen3-coder", Name: "Qwen3 Coder", OwnedBy: "alibaba"},
		},
		"openai": {
			{ID: "gpt-4o", Name: "GPT-4o", OwnedBy: "openai"},
			{ID: "gpt-4o-mini", Name: "GPT-4o Mini", OwnedBy: "openai"},
			{ID: "o3-mini", Name: "o3-mini", OwnedBy: "openai"},
			{ID: "o1", Name: "o1", OwnedBy: "openai"},
			{ID: "o1-mini", Name: "o1-mini", OwnedBy: "openai"},
		},
		"anthropic": {
			{ID: "claude-sonnet-4-20250514", Name: "Claude Sonnet 4", OwnedBy: "anthropic"},
			{ID: "claude-opus-4-20250514", Name: "Claude Opus 4", OwnedBy: "anthropic"},
			{ID: "claude-haiku-3-5", Name: "Claude 3.5 Haiku", OwnedBy: "anthropic"},
		},
	}
}
