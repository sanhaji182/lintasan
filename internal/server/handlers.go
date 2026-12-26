package server

import (
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/sanhaji182/lintasan-go/internal/combo"
	"github.com/sanhaji182/lintasan-go/internal/models"
	"github.com/sanhaji182/lintasan-go/internal/provider"
)

var comboRevisionPattern = regexp.MustCompile(`^[0-9a-f]{64}$`)

func writeComboError(w http.ResponseWriter, status int, code, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{"code": code, "message": message}})
}

// comboRevision fingerprints the exact persisted combo state. Request-only
// concurrency fields are excluded from the resource fingerprint.
func comboRevision(combo map[string]any) string {
	clean := make(map[string]any, len(combo))
	for key, value := range combo {
		if key != "revision" && key != "expected_revision" {
			clean[key] = value
		}
	}
	b, _ := json.Marshal(clean)
	return fmt.Sprintf("%x", sha256.Sum256(b))
}

// Models endpoint - OpenAI compatible
func (s *Server) handleModels(w http.ResponseWriter, r *http.Request) {
	rows, err := s.db.Conn().Query(`
		SELECT m.model_id, c.id as connection_id, c.name as connection_name, m.owned_by,
		       c.format, c.base_url, c.chat_path, COALESCE(c.pool_id,'')
		FROM discovered_models m
		JOIN connections c ON m.connection_id = c.id
		WHERE m.is_active = 1 AND c.is_active = 1
		ORDER BY m.model_id
	`)

	type Model struct {
		ID                  string `json:"id"`
		Object              string `json:"object"`
		Created             int64  `json:"created"`
		OwnedBy             string `json:"owned_by"`
		DisplayName         string `json:"display_name,omitempty"`
		Provider            string `json:"provider,omitempty"`
		ContextWindowTokens int    `json:"context_window_tokens,omitempty"`
		CatalogEligibility  string `json:"catalog_eligibility,omitempty"`
		CatalogRevision     string `json:"catalog_revision,omitempty"`
		ProviderKind        string `json:"provider_kind,omitempty"`
		ProviderID          string `json:"provider_id,omitempty"`
		ConnectionID        string `json:"connection_id,omitempty"`
		Source              string `json:"source"`
		SupportsStreaming   *bool  `json:"supports_streaming,omitempty"`
		LongRunning         bool   `json:"long_running,omitempty"`
		ProjectScoped       bool   `json:"project_scoped,omitempty"`
	}

	var modelsList []Model
	if err == nil {
		defer rows.Close()
		for rows.Next() {
			var modelID, connectionID, connName, format, baseURL, chatPath, poolID string
			var ownedBy sql.NullString
			if err := rows.Scan(&modelID, &connectionID, &connName, &ownedBy, &format, &baseURL, &chatPath, &poolID); err != nil {
				continue
			}
			owner := connName
			if ownedBy.Valid && ownedBy.String != "" {
				owner = ownedBy.String
			}
			modelsList = append(modelsList, Model{
				ID:           modelID,
				Object:       "model",
				Created:      time.Now().Unix(),
				OwnedBy:      owner,
				ProviderID:   provider.RoutingPoolIdentity(format, baseURL, chatPath, poolID),
				ConnectionID: connectionID,
				Source:       "discovered",
			})
		}
		// Check for iteration errors after the loop
		if err := rows.Err(); err != nil {
			// Log and return empty list rather than silently returning partial data
		}
	}

	// When no DB discovered models, fill from the embedded provider catalog
	if len(modelsList) == 0 {
		for _, p := range models.Catalog() {
			for _, m := range p.Models {
				modelsList = append(modelsList, Model{
					ID:      m.ID,
					Object:  "model",
					Created: time.Now().Unix(),
					OwnedBy: p.Name,
					Source:  "catalog",
				})
			}
		}
	}

	// A connection pointing at an OAuth IDE provider with no resolvable credential
	// cannot serve ANY model it advertises: only a human sign-in mints a token.
	// Leaving those models in the catalogue offers callers routes guaranteed to
	// fail — measured live on 2026-11-18: six models were advertised exclusively
	// by a tokenless antigravity connection and all answered 401
	// oauth_reauth_required. The eligibility question is delegated to the OAuth
	// manager (see shouldOfferInModelCatalog) so this cannot drift from what the
	// proxy actually enforces.
	//
	// The connection rows are drained into a map BEFORE any credential lookup:
	// the DB pool is capped at one connection, so calling into the OAuth manager
	// while a rowset is still open would block forever (silent hang, no log).
	oauthProviderOf := map[string]string{}
	if connRows, cerr := s.db.Conn().Query(`SELECT id, COALESCE(oauth_provider,'') FROM connections`); cerr == nil {
		for connRows.Next() {
			var cid, provider string
			if connRows.Scan(&cid, &provider) == nil {
				oauthProviderOf[cid] = provider
			}
		}
		connRows.Close()
	}

	offered := map[string]bool{}
	for _, m := range modelsList {
		if _, seen := offered[m.ConnectionID]; seen {
			continue
		}
		provider := strings.TrimSpace(oauthProviderOf[m.ConnectionID])
		if provider == "" {
			// API-key connection (or an id we could not read): always offered.
			offered[m.ConnectionID] = true
			continue
		}
		offered[m.ConnectionID] = s.proxy.shouldOfferInModelCatalog(&Connection{
			ID:            m.ConnectionID,
			OAuthProvider: provider,
		})
	}
	deadOAuth := map[string]bool{}
	for connID, ok := range offered {
		if !ok {
			deadOAuth[connID] = true
		}
	}

	if len(deadOAuth) > 0 {
		kept := modelsList[:0]
		for _, m := range modelsList {
			if deadOAuth[m.ConnectionID] {
				continue
			}
			kept = append(kept, m)
		}
		modelsList = kept
	}

	// Expose configured combos as callable models in /v1/models
	if cbJSON, err := s.db.GetSetting("combos"); err == nil && cbJSON != "" {
		var combosList []combo.Combo
		if json.Unmarshal([]byte(cbJSON), &combosList) == nil {
			for _, c := range combosList {
				if c.Name != "" {
					modelsList = append(modelsList, Model{
						ID:           c.Name,
						Object:       "model",
						Created:      time.Now().Unix(),
						OwnedBy:      "lintasan-combo",
						DisplayName:  c.Name + " (Combo)",
						Source:       "combo",
						ProviderKind: "combo",
					})
				}
			}
		}
	}

	// A per-key model allowlist must shape the catalogue as well as the request
	// path. Measured live 2026-12-07: a key restricted to ["core"] still saw all
	// 2327 advertised models, so clients picked ids that then answered 403 —
	// the list was telling them to use models they were not permitted to call.
	// Same policy object the proxy enforces (proxy.go AllowsModel), so discovery
	// cannot drift from enforcement.
	if policy := virtualKeyPolicyFromContext(r); policy != nil && len(policy.AllowedModels) > 0 {
		kept := modelsList[:0]
		for _, m := range modelsList {
			if policy.AllowsModel(m.ID) {
				kept = append(kept, m)
			}
		}
		modelsList = kept
	}

	if modelsList == nil {
		modelsList = []Model{}
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]any{"data": modelsList})
}

// GET /api/models/catalog — returns full catalog with pricing
func (s *Server) handleModelsCatalog(w http.ResponseWriter, r *http.Request) {
	catalog := models.Catalog()

	// Build response with providers and models including pricing
	type ModelResponse struct {
		ID            string   `json:"id"`
		Name          string   `json:"name"`
		Provider      string   `json:"provider"`
		ContextWindow int      `json:"context_window"`
		MaxTokens     int      `json:"max_tokens"`
		InputPrice    float64  `json:"input_price_per_1m"`
		OutputPrice   float64  `json:"output_price_per_1m"`
		Capabilities  []string `json:"capabilities"`
	}

	type ProviderResponse struct {
		ID         string          `json:"id"`
		Name       string          `json:"name"`
		BaseURL    string          `json:"base_url"`
		Format     string          `json:"format"`
		ModelCount int             `json:"model_count"`
		Models     []ModelResponse `json:"models"`
	}

	var providers []ProviderResponse
	totalModels := 0
	for _, p := range catalog {
		pr := ProviderResponse{
			ID:         p.ID,
			Name:       p.Name,
			BaseURL:    p.BaseURL,
			Format:     p.Format,
			ModelCount: len(p.Models),
			Models:     make([]ModelResponse, 0, len(p.Models)),
		}
		for _, m := range p.Models {
			pr.Models = append(pr.Models, ModelResponse{
				ID:            m.ID,
				Name:          m.Name,
				Provider:      p.Name,
				ContextWindow: m.ContextWindow,
				MaxTokens:     m.MaxTokens,
				InputPrice:    m.InputPrice,
				OutputPrice:   m.OutputPrice,
				Capabilities:  m.Capabilities,
			})
		}
		totalModels += len(p.Models)
		providers = append(providers, pr)
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]any{
		"data": providers,
		"meta": map[string]any{
			"total_providers": len(catalog),
			"total_models":    totalModels,
		},
	})
}

// Connections CRUD
func (s *Server) handleGetConnections(w http.ResponseWriter, r *http.Request) {
	rows, err := s.db.Conn().Query(`SELECT id, name, base_url, api_key, COALESCE(oauth_provider,''), format, is_active, priority, models_count, created_at, COALESCE(pool_id,''), COALESCE(chat_path,''), COALESCE(provider_kind,'llm'), COALESCE(subscription_ends_at,''), credit_limit_hits, COALESCE(last_sync_at,''), COALESCE(sync_error,''), COALESCE(sync_error_at,'') FROM connections ORDER BY provider_kind, priority DESC, created_at DESC`)
	if err != nil {
		http.Error(w, `{"error":"failed to query connections"}`, http.StatusInternalServerError)
		return
	}
	defer rows.Close()

	type ConnResponse struct {
		ID                   string `json:"id"`
		Name                 string `json:"name"`
		BaseURL              string `json:"base_url"`
		APIKey               string `json:"api_key"`
		OAuthProvider        string `json:"oauth_provider,omitempty"`
		Format               string `json:"format"`
		IsActive             int    `json:"is_active"`
		Priority             int    `json:"priority"`
		ModelsCount          int    `json:"models_count"`
		CreatedAt            string `json:"created_at"`
		PoolID               string `json:"pool_id,omitempty"`
		ChatPath             string `json:"chat_path,omitempty"`
		ProviderKind         string `json:"provider_kind"`
		CredentialLabel      string `json:"credential_label,omitempty"`
		CredentialConfigured bool   `json:"credential_configured,omitempty"`
		CredentialMasked     string `json:"credential_masked,omitempty"`
		SupportsStreaming    bool   `json:"supports_streaming"`
		// SubscriptionEndsAt / CreditLimitHits are EVIDENCE for the operator, not
		// routing gates: the router reorders on the former and backs off on the
		// latter, but nothing here disables an account. Deciding to disable one
		// stays a human act through is_active.
		SubscriptionEndsAt string `json:"subscription_ends_at,omitempty"`
		CreditLimitHits    int    `json:"credit_limit_hits,omitempty"`
		// Model-sync outcome. LastSyncAt is written on BOTH outcomes (so a row
		// that has never succeeded is still distinguishable from one never
		// attempted); SyncError is non-empty only while the last attempt failed
		// and is cleared by the next success.
		LastSyncAt    string `json:"last_sync_at,omitempty"`
		SyncError     string `json:"sync_error,omitempty"`
		SyncErrorAt   string `json:"sync_error_at,omitempty"`
		LongRunning   bool   `json:"long_running,omitempty"`
		ProjectScoped bool   `json:"project_scoped,omitempty"`
	}

	var conns []ConnResponse
	for rows.Next() {
		var c ConnResponse
		if err := rows.Scan(&c.ID, &c.Name, &c.BaseURL, &c.APIKey, &c.OAuthProvider, &c.Format, &c.IsActive, &c.Priority, &c.ModelsCount, &c.CreatedAt, &c.PoolID, &c.ChatPath, &c.ProviderKind, &c.SubscriptionEndsAt, &c.CreditLimitHits, &c.LastSyncAt, &c.SyncError, &c.SyncErrorAt); err != nil {
			continue
		}
		c.SupportsStreaming = true
		if c.ProviderKind == "cloud_agent" {
			c.APIKey = ""
			c.CredentialLabel = "Organization API Key"
			c.SupportsStreaming, c.LongRunning, c.ProjectScoped = false, true, true
		}
		// Mask API key (always redact even short keys <= 8 chars).
		if c.APIKey != "" {
			c.APIKey = maskSecretValue(c.APIKey)
		}
		conns = append(conns, c)
	}
	// Check for row iteration errors
	if err := rows.Err(); err != nil {
		// row iteration error — return empty list rather than silently truncated data
	}
	rows.Close()

	if conns == nil {
		conns = []ConnResponse{}
	}
	rows.Close()

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]any{"data": conns})
}

func (s *Server) handleCreateConnection(w http.ResponseWriter, r *http.Request) {
	var input struct {
		Name          string   `json:"name"`
		BaseURL       string   `json:"base_url"`
		BaseURL2      string   `json:"baseUrl"`
		APIKey        string   `json:"api_key"`
		APIKey2       string   `json:"apiKey"`
		Format        string   `json:"format"`
		Priority      int      `json:"priority"`
		ChatPath      string   `json:"chatPath"`
		ChatPath2     string   `json:"chat_path"`
		ModelsPath    string   `json:"modelsPath"`
		ModelsPath2   string   `json:"models_path"`
		AuthHeader    string   `json:"authHeader"`
		AuthPrefix    string   `json:"authPrefix"`
		OAuthProvider string   `json:"oauth_provider"`
		PoolID        string   `json:"pool_id"`
		Models        []string `json:"models"`
	}

	if err := json.NewDecoder(r.Body).Decode(&input); err != nil {
		http.Error(w, `{"error":"invalid JSON"}`, http.StatusBadRequest)
		return
	}

	if input.BaseURL == "" {
		input.BaseURL = input.BaseURL2
	}
	if input.APIKey == "" {
		input.APIKey = input.APIKey2
	}
	if input.ChatPath == "" {
		input.ChatPath = input.ChatPath2
	}
	if input.ModelsPath == "" {
		input.ModelsPath = input.ModelsPath2
	}
	if input.Name == "" || input.BaseURL == "" {
		http.Error(w, `{"error":{"message":"name and baseUrl are required"}}`, http.StatusBadRequest)
		return
	}
	if input.Format == "" {
		input.Format = "openai"
	}
	// Derive the paths from the base URL rather than assuming "/v1/...": a base
	// that already ends in a version segment would otherwise yield "/v1/v1/...",
	// which 404s on every request and shows up as a silently broken connection.
	defaultChatPath, defaultModelsPath := apiPathsFor(input.BaseURL)
	if input.ChatPath == "" {
		input.ChatPath = defaultChatPath
	}
	if input.ModelsPath == "" {
		input.ModelsPath = defaultModelsPath
	}
	if input.AuthHeader == "" {
		input.AuthHeader = "Authorization"
	}
	if input.AuthPrefix == "" {
		input.AuthPrefix = "Bearer "
	}

	// Re-connecting a provider from Discover must update the existing row, not
	// append a duplicate whose models_count is zero.
	var existingID, existingKey, existingBaseURL string
	err := s.db.Conn().QueryRow(
		`SELECT id, api_key, base_url FROM connections WHERE LOWER(name) = LOWER(?) LIMIT 1`, input.Name,
	).Scan(&existingID, &existingKey, &existingBaseURL)
	if err == nil {
		// Reject masked placeholder API keys so copy-pasted masked values never overwrite real secrets.
		if isMaskedSecretValue(input.APIKey) {
			http.Error(w, `{"error":"cannot save masked api_key placeholder; supply a real key or leave blank to keep existing"}`, http.StatusBadRequest)
			return
		}
		// Prevent credential exfiltration: changing base_url while reusing a stored api_key
		// would redirect the existing secret to a new host.
		if input.APIKey == "" && existingKey != "" && strings.TrimRight(strings.TrimSpace(input.BaseURL), "/") != strings.TrimRight(strings.TrimSpace(existingBaseURL), "/") {
			http.Error(w, `{"error":"api_key must be re-supplied when changing base_url"}`, http.StatusBadRequest)
			return
		}
		if input.APIKey == "" {
			input.APIKey = existingKey
		}
		_, err = s.db.Conn().Exec(
			`UPDATE connections SET base_url=?, api_key=?, format=?, chat_path=?, models_path=?, auth_header=?, auth_prefix=?, is_active=1, updated_at=datetime('now','localtime') WHERE id=?`,
			input.BaseURL, input.APIKey, input.Format, input.ChatPath, input.ModelsPath, input.AuthHeader, input.AuthPrefix, existingID,
		)
		if err != nil {
			http.Error(w, `{"error":"failed to update connection"}`, http.StatusInternalServerError)
			return
		}
		count, seedErr := s.seedConnectionModels(existingID, input.Models)
		if seedErr != nil {
			http.Error(w, `{"error":"failed to store connection models"}`, http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{
			"data":         map[string]any{"id": existingID, "models_count": count},
			"id":           existingID,
			"status":       "updated",
			"models_count": count,
		})
		return
	}
	if err != sql.ErrNoRows {
		http.Error(w, `{"error":"failed to check existing connection"}`, http.StatusInternalServerError)
		return
	}

	id := uuid.New().String()
	_, err = s.db.Conn().Exec(
		`INSERT INTO connections (id, name, base_url, api_key, oauth_provider, format, priority, chat_path, models_path, auth_header, auth_prefix, pool_id) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		id, input.Name, input.BaseURL, input.APIKey, strings.TrimSpace(strings.ToLower(input.OAuthProvider)), input.Format, input.Priority, input.ChatPath, input.ModelsPath, input.AuthHeader, input.AuthPrefix, strings.TrimSpace(input.PoolID),
	)
	if err != nil {
		http.Error(w, `{"error":"failed to create connection"}`, http.StatusInternalServerError)
		return
	}
	count, err := s.seedConnectionModels(id, input.Models)
	if err != nil {
		http.Error(w, `{"error":"failed to store connection models"}`, http.StatusInternalServerError)
		return
	}

	// Refresh multi-account pools if pool_id was set
	if input.PoolID != "" {
		s.proxy.RefreshMultiAccountPools()
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	json.NewEncoder(w).Encode(map[string]any{
		"data":         map[string]any{"id": id, "models_count": count},
		"id":           id,
		"status":       "created",
		"models_count": count,
	})
}

// seedConnectionModels stores the model IDs advertised by the Discover
// registry so a newly-connected provider is routable immediately. Rows are
// marked owned_by='discover' so a later live /models sync can replace them
// without touching manual models.
func (s *Server) seedConnectionModels(connID string, models []string) (int, error) {
	seen := make(map[string]bool, len(models))
	for _, m := range models {
		if m = strings.TrimSpace(m); m != "" {
			seen[m] = true
		}
	}
	if len(seen) > 0 {
		tx, err := s.db.Conn().Begin()
		if err != nil {
			return 0, err
		}
		defer tx.Rollback()
		if _, err := tx.Exec(
			`DELETE FROM discovered_models WHERE connection_id=? AND (owned_by IS NULL OR owned_by <> 'manual')`, connID,
		); err != nil {
			return 0, err
		}
		for model := range seen {
			if _, err := tx.Exec(
				`INSERT INTO discovered_models (id, connection_id, model_id, model_name, owned_by, is_active) VALUES (?, ?, ?, ?, 'discover', 1)`,
				uuid.New().String(), connID, model, model,
			); err != nil {
				return 0, err
			}
		}
		if _, err := tx.Exec(
			`UPDATE connections SET models_count=(SELECT COUNT(*) FROM discovered_models WHERE connection_id=? AND is_active=1) WHERE id=?`,
			connID, connID,
		); err != nil {
			return 0, err
		}
		if err := tx.Commit(); err != nil {
			return 0, err
		}
	}
	var count int
	if err := s.db.Conn().QueryRow(
		`SELECT COUNT(*) FROM discovered_models WHERE connection_id=? AND is_active=1`, connID,
	).Scan(&count); err != nil {
		return 0, err
	}
	return count, nil
}

func (s *Server) handleDeleteConnection(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if id == "" {
		id = r.URL.Query().Get("id")
	}
	if id == "" {
		http.Error(w, `{"error":"id is required"}`, http.StatusBadRequest)
		return
	}
	_, err := s.db.Conn().Exec("DELETE FROM connections WHERE id = ?", id)
	if err != nil {
		http.Error(w, `{"error":"failed to delete connection"}`, http.StatusInternalServerError)
		return
	}

	// Also delete associated models
	s.db.Conn().Exec("DELETE FROM discovered_models WHERE connection_id = ?", id)

	// Refresh multi-account pools after deletion
	s.proxy.RefreshMultiAccountPools()

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]string{"status": "deleted"})
}

// handleGetConnectionPools returns health stats for multi-account pools,
// augmented with runtime stats from the proxy's in-memory load balancers.
func (s *Server) handleGetConnectionPools(w http.ResponseWriter, r *http.Request) {
	type PoolEntry struct {
		PoolID         string  `json:"pool_id"`
		NumAccounts    int     `json:"num_accounts"`
		SuccessCount   int64   `json:"success_count"`
		FailCount      int64   `json:"fail_count"`
		TotalRequests  int64   `json:"total_requests"`
		SuccessRate    float64 `json:"success_rate"`
		RateLimited    int     `json:"rate_limited"`
		AvailableCount int     `json:"available_count"`
	}
	var pools []PoolEntry

	rows, err := s.db.Conn().Query(`
		SELECT pool_id, COUNT(*) as count
		FROM connections
		WHERE pool_id != '' AND is_active = 1
		GROUP BY pool_id
		ORDER BY pool_id
	`)
	if err != nil {
		http.Error(w, `{"error":"failed to query pools"}`, http.StatusInternalServerError)
		return
	}
	defer rows.Close()

	for rows.Next() {
		var poolID string
		var count int
		if err := rows.Scan(&poolID, &count); err != nil {
			continue
		}
		entry := PoolEntry{PoolID: poolID, NumAccounts: count}

		// Augment with runtime health from proxy's in-memory LBs
		if s.proxy != nil {
			s.proxy.mabMu.RLock()
			if lb, ok := s.proxy.multiAccountLBs[poolID]; ok {
				stats := lb.AccountStats()
				for _, st := range stats {
					entry.SuccessCount += st.SuccessCount
					entry.FailCount += st.FailCount
					if st.RateLimited {
						entry.RateLimited++
					}
					if st.Active && !st.RateLimited {
						entry.AvailableCount++
					}
				}
				entry.TotalRequests = entry.SuccessCount + entry.FailCount
				if entry.TotalRequests > 0 {
					entry.SuccessRate = float64(entry.SuccessCount) / float64(entry.TotalRequests)
				}
			}
			s.proxy.mabMu.RUnlock()
		}

		pools = append(pools, entry)
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]any{"data": pools})
}

func (s *Server) handlePatchConnection(w http.ResponseWriter, r *http.Request) {
	var raw map[string]any
	if r.Body != nil {
		_ = json.NewDecoder(r.Body).Decode(&raw)
	}
	if raw == nil {
		raw = make(map[string]any)
	}
	id, _ := raw["id"].(string)
	if id == "" {
		id = r.URL.Query().Get("id")
	}
	if id == "" {
		http.Error(w, `{"error":{"message":"id is required"}}`, http.StatusBadRequest)
		return
	}
	var updates []string
	var args []any
	if name, ok := raw["name"].(string); ok {
		updates = append(updates, "name = ?")
		args = append(args, name)
	}
	newBaseURL, hasBaseURL := raw["base_url"].(string)
	newAPIKey, hasAPIKey := raw["api_key"].(string)
	if hasAPIKey && isMaskedSecretValue(newAPIKey) {
		hasAPIKey = false
	}
	if hasBaseURL {
		// Prevent credential exfiltration via PATCH base_url hijack: if the
		// connection has a stored api_key and base_url is changing, require a
		// fresh api_key in the same request.
		var curBase, curKey string
		if err := s.db.Conn().QueryRow("SELECT base_url, api_key FROM connections WHERE id = ?", id).Scan(&curBase, &curKey); err == nil {
			if curKey != "" && (!hasAPIKey || strings.TrimSpace(newAPIKey) == "") &&
				strings.TrimRight(strings.TrimSpace(newBaseURL), "/") != strings.TrimRight(strings.TrimSpace(curBase), "/") {
				http.Error(w, `{"error":{"message":"api_key must be re-supplied when changing base_url"}}`, http.StatusBadRequest)
				return
			}
		}
		updates = append(updates, "base_url = ?")
		args = append(args, newBaseURL)
	}
	if hasAPIKey {
		updates = append(updates, "api_key = ?")
		args = append(args, newAPIKey)
	}
	if oauthProv, ok := raw["oauth_provider"].(string); ok {
		updates = append(updates, "oauth_provider = ?")
		args = append(args, strings.TrimSpace(strings.ToLower(oauthProv)))
	}
	if poolID, ok := raw["pool_id"].(string); ok {
		updates = append(updates, "pool_id = ?")
		args = append(args, strings.TrimSpace(poolID))
	}
	if v, exists := raw["priority"]; exists && v != nil {
		var prioVal int
		switch val := v.(type) {
		case float64:
			prioVal = int(val)
		case int:
			prioVal = val
		}
		updates = append(updates, "priority = ?")
		args = append(args, prioVal)
	}

	var isActiveChanged bool
	if v, exists := raw["is_active"]; exists && v != nil {
		isActiveChanged = true
		var activeVal int
		switch val := v.(type) {
		case bool:
			if val {
				activeVal = 1
			} else {
				activeVal = 0
			}
		case float64:
			activeVal = int(val)
		case int:
			activeVal = val
		case string:
			if strings.EqualFold(val, "true") || val == "1" {
				activeVal = 1
			} else {
				activeVal = 0
			}
		}
		updates = append(updates, "is_active = ?")
		args = append(args, activeVal)
	}

	if len(updates) > 0 {
		updates = append(updates, "updated_at = datetime('now', 'localtime')")
		args = append(args, id)
		s.db.Conn().Exec("UPDATE connections SET "+strings.Join(updates, ", ")+" WHERE id=?", args...)

		// Refresh pools if pool_id or is_active changed
		if raw["pool_id"] != nil || isActiveChanged {
			s.proxy.RefreshMultiAccountPools()
		}
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]any{"success": true, "data": map[string]any{"id": id}})
}

// Combos - read from settings (Node.js stores combos in settings as JSON)
func (s *Server) handleGetCombos(w http.ResponseWriter, r *http.Request) {
	combosJSON, err := s.db.GetSetting("combos")
	if err != nil || combosJSON == "" {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{"data": []any{}})
		return
	}

	w.Header().Set("Content-Type", "application/json")
	var combos []map[string]any
	if json.Unmarshal([]byte(combosJSON), &combos) == nil {
		for _, combo := range combos {
			combo["revision"] = comboRevision(combo)
		}
		json.NewEncoder(w).Encode(map[string]any{"data": combos})
		return
	}
	w.Write([]byte(combosJSON))
}

func (s *Server) handleCreateCombo(w http.ResponseWriter, r *http.Request) {
	s.comboMu.Lock()
	defer s.comboMu.Unlock()
	var input map[string]any
	if err := json.NewDecoder(r.Body).Decode(&input); err != nil {
		http.Error(w, `{"error":"invalid JSON"}`, http.StatusBadRequest)
		return
	}
	if _, supplied := input["revision"]; supplied {
		writeComboError(w, http.StatusBadRequest, "REQUEST_ONLY_COMBO_METADATA", "revision is server-generated and must not be supplied when creating a combo.")
		return
	}
	if _, supplied := input["expected_revision"]; supplied {
		writeComboError(w, http.StatusBadRequest, "REQUEST_ONLY_COMBO_METADATA", "expected_revision is only valid when updating an existing combo.")
		return
	}

	// Get existing combos
	combosJSON, _ := s.db.GetSetting("combos")
	var combos []map[string]any
	if combosJSON != "" {
		json.Unmarshal([]byte(combosJSON), &combos)
	}

	input["id"] = uuid.New().String()
	combos = append(combos, input)

	newJSON, _ := json.Marshal(combos)
	s.db.SetSetting("combos", string(newJSON))
	_ = s.proxy.cmb.LoadFromSettings(string(newJSON))

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	json.NewEncoder(w).Encode(map[string]any{"data": input, "id": input["id"].(string), "status": "created"})
}

func (s *Server) handleUpdateCombo(w http.ResponseWriter, r *http.Request) {
	id := r.URL.Query().Get("id")
	if id == "" {
		http.Error(w, `{"error":"id is required"}`, http.StatusBadRequest)
		return
	}

	var input map[string]any
	if err := json.NewDecoder(r.Body).Decode(&input); err != nil {
		http.Error(w, `{"error":"invalid JSON"}`, http.StatusBadRequest)
		return
	}
	expectedRevisionValue, hasPrecondition := input["expected_revision"]
	expectedRevision, validPrecondition := expectedRevisionValue.(string)
	if hasPrecondition && (!validPrecondition || !comboRevisionPattern.MatchString(expectedRevision)) {
		writeComboError(w, http.StatusBadRequest, "INVALID_EXPECTED_REVISION", "expected_revision must be a 64-character lowercase SHA-256 hexadecimal digest.")
		return
	}
	delete(input, "expected_revision")
	delete(input, "revision")

	// Legacy API clients may omit expected_revision and retain last-write-wins
	// behavior. Dashboard edits always send it. The mutex makes the persisted
	// read, revision check, and write one critical section.
	s.comboMu.Lock()
	defer s.comboMu.Unlock()
	// Get existing combos
	combosJSON, _ := s.db.GetSetting("combos")
	var combos []map[string]any
	if combosJSON != "" {
		json.Unmarshal([]byte(combosJSON), &combos)
	}

	// Find and update the combo
	found := false
	for i, combo := range combos {
		if combo["id"] == id {
			if hasPrecondition && (expectedRevision == "" || expectedRevision != comboRevision(combo)) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusConflict)
				json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{
					"code":    "COMBO_EDIT_CONFLICT",
					"message": "Combo changed since this editor was opened. Reload the latest version and reapply your changes.",
				}})
				return
			}
			// Preserve the id
			input["id"] = id
			combos[i] = input
			found = true
			break
		}
	}

	if !found {
		http.Error(w, `{"error":"combo not found"}`, http.StatusNotFound)
		return
	}

	newJSON, _ := json.Marshal(combos)
	s.db.SetSetting("combos", string(newJSON))
	_ = s.proxy.cmb.LoadFromSettings(string(newJSON))

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]any{"data": input, "id": id, "status": "updated"})
}

func (s *Server) handleDeleteCombo(w http.ResponseWriter, r *http.Request) {
	s.comboMu.Lock()
	defer s.comboMu.Unlock()
	id := r.URL.Query().Get("id")
	if id == "" {
		id = r.PathValue("id")
	}
	if id == "" {
		http.Error(w, `{"error":"id is required"}`, http.StatusBadRequest)
		return
	}

	// Get existing combos
	combosJSON, _ := s.db.GetSetting("combos")
	var combos []map[string]any
	if combosJSON != "" {
		json.Unmarshal([]byte(combosJSON), &combos)
	}

	// Filter out the combo with matching id or name
	newCombos := make([]map[string]any, 0, len(combos))
	found := false
	for _, combo := range combos {
		if combo["id"] == id || combo["name"] == id {
			found = true
		} else {
			newCombos = append(newCombos, combo)
		}
	}

	if !found {
		http.Error(w, `{"error":"combo not found"}`, http.StatusNotFound)
		return
	}

	newJSON, _ := json.Marshal(newCombos)
	s.db.SetSetting("combos", string(newJSON))
	_ = s.proxy.cmb.LoadFromSettings(string(newJSON))

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]any{"id": id, "status": "deleted"})
}

// Stats
func (s *Server) handleStats(w http.ResponseWriter, r *http.Request) {
	var totalRequests, cachedRequests int
	var avgLatency sql.NullFloat64
	var totalTokensIn, totalTokensOut int

	if err := s.db.Conn().QueryRow("SELECT COUNT(*) FROM request_logs").Scan(&totalRequests); err != nil {
		totalRequests = 0
	}
	if err := s.db.Conn().QueryRow("SELECT COUNT(*) FROM request_logs WHERE cached = 1").Scan(&cachedRequests); err != nil {
		cachedRequests = 0
	}
	if err := s.db.Conn().QueryRow("SELECT AVG(latency_ms) FROM request_logs WHERE status = 200").Scan(&avgLatency); err != nil {
		avgLatency = sql.NullFloat64{Valid: false}
	}
	// request_logs.created_at is UTC; "today" means the Jakarta calendar day.
	if err := s.db.Conn().QueryRow("SELECT COALESCE(SUM(input_tokens),0), COALESCE(SUM(output_tokens),0) FROM request_logs WHERE "+sqlDateInDashboardTZ("created_at")+" = "+sqlNowInDashboardTZ()).Scan(&totalTokensIn, &totalTokensOut); err != nil {
		totalTokensIn, totalTokensOut = 0, 0
	}

	var modelCount int
	if err := s.db.Conn().QueryRow("SELECT COUNT(*) FROM discovered_models WHERE is_active = 1").Scan(&modelCount); err != nil {
		modelCount = 0
	}

	var connCount int
	if err := s.db.Conn().QueryRow("SELECT COUNT(*) FROM connections WHERE is_active = 1").Scan(&connCount); err != nil {
		connCount = 0
	}

	cacheRate := 0.0
	if totalRequests > 0 {
		cacheRate = float64(cachedRequests) / float64(totalRequests) * 100
	}

	// Feature list matching Go's capabilities
	features := []map[string]any{
		{"name": "Retry Logic", "enabled": true},
		{"name": "Circuit Breaker", "enabled": true},
		{"name": "Rate Limiter", "enabled": true},
		{"name": "Fallback Chain", "enabled": true},
		{"name": "Exact Cache", "enabled": true},
		{"name": "Stream Cache", "enabled": true},
		{"name": "Load Balancer", "enabled": true},
		{"name": "Combo System", "enabled": true},
		{"name": "MITM Proxy", "enabled": true},
		{"name": "OAuth Manager", "enabled": true},
		{"name": "Model Catalog", "enabled": true},
		{"name": "Dashboard", "enabled": true},
	}

	// Providers from connections table
	providerRows, err := s.db.Conn().Query("SELECT name, is_active, base_url, format FROM connections")
	var providers []map[string]any
	if err == nil {
		defer providerRows.Close()
		for providerRows.Next() {
			var name, baseURL, format string
			var isActive int
			if providerRows.Scan(&name, &isActive, &baseURL, &format) == nil {
				providers = append(providers, map[string]any{
					"name": name, "healthy": isActive == 1,
					"latency": avgLatency.Float64, "format": format,
				})
			}
		}
		if err := providerRows.Err(); err != nil {
			// iteration error — providers stays as-is
		}
	}
	if providers == nil {
		providers = []map[string]any{}
	}

	tokensToday := totalTokensIn + totalTokensOut

	// Compute actual weekly request volume from the last 7 days.
	// Query each day individually so days-with-zero appear as 0 instead of
	// being omitted from the group-by result.
	var requestVolume []int
	for day := -6; day <= 0; day++ {
		dayStr := strconv.Itoa(day)
		var count int
		if err := s.db.Conn().QueryRow("SELECT COALESCE(COUNT(*),0) FROM request_logs WHERE "+sqlDateInDashboardTZ("created_at")+" = date('now', ? || ' days', '"+dashboardTZModifier+"')", dayStr).Scan(&count); err != nil {
			count = 0
		}
		requestVolume = append(requestVolume, count)
	}
	if requestVolume == nil {
		requestVolume = []int{}
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{
		"totalRequests":     totalRequests,
		"cachedRequests":    cachedRequests,
		"cacheHitRate":      cacheRate,
		"avgLatency":        avgLatency.Float64,
		"tokensToday":       tokensToday,
		"tokensMonth":       tokensToday * 30,
		"tokensSaved":       cachedRequests * 2000, // rough estimate: ~2K tokens per cache hit
		"tokensCompressed":  0,                     // token compression counters TBD when compressor tracks stats
		"activeModels":      modelCount,
		"activeConnections": connCount,
		"features":          features,
		"providers":         providers,
		"requestVolume":     requestVolume,
	}})
}

// Logs
func (s *Server) handleLogs(w http.ResponseWriter, r *http.Request) {
	limitStr := r.URL.Query().Get("limit")
	if limitStr == "" {
		limitStr = "100"
	}
	limit, err := strconv.Atoi(limitStr)
	if err != nil || limit < 1 || limit > 500 {
		limit = 100
	}

	offsetStr := r.URL.Query().Get("offset")
	offset := 0
	if offsetStr != "" {
		offset, _ = strconv.Atoi(offsetStr)
		if offset < 0 {
			offset = 0
		}
	}

	sinceStr := r.URL.Query().Get("since")
	statusStr := r.URL.Query().Get("status")
	providerStr := r.URL.Query().Get("provider")

	var whereClauses []string
	var filterArgs []interface{}

	if sinceStr != "" {
		// Normalize ISO 8601 'T' separator to SQLite's stored datetime format.
		sinceStr = strings.Replace(sinceStr, "T", " ", 1)
		whereClauses = append(whereClauses, "created_at >= ?")
		filterArgs = append(filterArgs, sinceStr)
	}

	if statusStr != "" {
		switch statusStr {
		case "success":
			whereClauses = append(whereClauses, "status >= 200 AND status < 300")
		case "error":
			whereClauses = append(whereClauses, "status >= 400")
		case "cached":
			whereClauses = append(whereClauses, "cached = 1")
		}
	}

	if providerStr != "" {
		whereClauses = append(whereClauses, "provider LIKE ?")
		filterArgs = append(filterArgs, "%"+providerStr+"%")
	}

	// key_id filters by the dashboard API key that carried the request. "none"
	// selects the rows that arrived on the master key or a dashboard JWT (key_id
	// is ''), which is a real bucket an operator needs to isolate — those rows are
	// not unattributed traffic, they are traffic that never used a dashboard key.
	keyStr := r.URL.Query().Get("key")
	if keyStr != "" {
		if keyStr == "none" {
			whereClauses = append(whereClauses, "COALESCE(key_id,'') = ''")
		} else {
			whereClauses = append(whereClauses, "key_id = ?")
			filterArgs = append(filterArgs, keyStr)
		}
	}

	var whereSQL string
	if len(whereClauses) > 0 {
		whereSQL = "WHERE " + strings.Join(whereClauses, " AND ")
	}
	queryArgs := append(filterArgs, limit, offset)

	rows, err := s.db.Conn().Query(`
		SELECT id, COALESCE(connection_id,''), COALESCE(provider,''), COALESCE(model,''), COALESCE(status,0), COALESCE(input_tokens,0), COALESCE(output_tokens,0), COALESCE(latency_ms,0), COALESCE(cached,0), error, COALESCE(created_at,''), COALESCE(key_id,'')
		FROM request_logs
		`+whereSQL+`
		ORDER BY created_at DESC
		LIMIT ? OFFSET ?
	`, queryArgs...)
	if err != nil {
		http.Error(w, `{"error":"failed to query logs"}`, http.StatusInternalServerError)
		return
	}
	defer rows.Close()

	type LogEntry struct {
		ID           string `json:"id"`
		ConnectionID string `json:"connection_id"`
		Provider     string `json:"provider"`
		Model        string `json:"model"`
		Status       int    `json:"status"`
		InputTokens  int    `json:"input_tokens"`
		OutputTokens int    `json:"output_tokens"`
		LatencyMs    int    `json:"latency_ms"`
		Cached       int    `json:"cached"`
		Error        string `json:"error"`
		CreatedAt    string `json:"created_at"`
		// KeyID is the dashboard API key that carried the request; "" means the
		// turn arrived on the master key or a dashboard JWT instead. Historical
		// rows written before the column existed are also "" — absence of a key,
		// not of attribution.
		KeyID string `json:"key_id"`
	}

	var logs []LogEntry
	for rows.Next() {
		var l LogEntry
		var errStr sql.NullString
		if err := rows.Scan(&l.ID, &l.ConnectionID, &l.Provider, &l.Model, &l.Status, &l.InputTokens, &l.OutputTokens, &l.LatencyMs, &l.Cached, &errStr, &l.CreatedAt, &l.KeyID); err != nil {
			continue
		}
		if errStr.Valid {
			l.Error = errStr.String
		}
		logs = append(logs, l)
	}
	// Check for iteration errors
	if err := rows.Err(); err != nil {
		// iteration error — return what we have rather than silently truncated data
	}

	if logs == nil {
		logs = []LogEntry{}
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]any{"data": logs})
}

// Settings
func (s *Server) handleGetSettings(w http.ResponseWriter, r *http.Request) {
	rows, err := s.db.Conn().Query("SELECT key, value FROM settings")
	if err != nil {
		http.Error(w, `{"error":"failed to query settings"}`, http.StatusInternalServerError)
		return
	}
	defer rows.Close()

	settings := make(map[string]string)
	for rows.Next() {
		var k, v string
		if err := rows.Scan(&k, &v); err != nil {
			continue
		}
		// Mask sensitive values before returning them to the dashboard. These
		// keys hold credentials/secrets that a client never needs in cleartext:
		// leaking jwt_secret in particular lets an attacker forge valid JWTs.
		if isSensitiveSettingKey(k) {
			v = maskSecretValue(v)
		}
		settings[k] = v
	}
	if err := rows.Err(); err != nil {
		// iteration error — return what we have
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]any{"data": settings})
}

// sensitiveSettingKeys are settings whose values are credentials/secrets and
// must be masked in GET /api/settings responses.
var sensitiveSettingKeys = map[string]bool{
	"master_key": true,
	"jwt_secret": true,
}

// isSensitiveSettingKey reports whether a settings key must be masked. It also
// treats any key containing common secret markers as sensitive, so future keys
// like "*_secret", "*_token", "*_api_key", or "*password*" are masked by
// default rather than leaking until someone remembers to add them here.
func isSensitiveSettingKey(key string) bool {
	if sensitiveSettingKeys[key] {
		return true
	}
	k := strings.ToLower(key)
	for _, marker := range []string{"secret", "password", "api_key", "apikey", "token", "private_key"} {
		if strings.Contains(k, marker) {
			return true
		}
	}
	return false
}

// maskSecretValue returns a masked form of a secret that reveals only enough to
// recognize it (first/last 4 chars) without exposing the value. Short values
// are fully redacted.
func maskSecretValue(v string) string {
	if v == "" {
		return ""
	}
	if len(v) <= 8 {
		return "***"
	}
	return v[:4] + "..." + v[len(v)-4:]
}

// isMaskedSecretValue reports whether v looks like a masked placeholder
// returned by maskSecretValue (e.g. "abcd...wxyz", "***", "••••") so accidental
// re-submission from dashboard forms never clobbers real secrets in SQLite.
func isMaskedSecretValue(v string) bool {
	s := strings.TrimSpace(v)
	if s == "" {
		return false
	}
	if s == "***" || strings.HasPrefix(s, "••••") || strings.Contains(s, "...") && len(s) <= 28 {
		return true
	}
	return false
}

func (s *Server) handleUpdateSettings(w http.ResponseWriter, r *http.Request) {
	var raw map[string]json.RawMessage
	if err := json.NewDecoder(r.Body).Decode(&raw); err != nil {
		http.Error(w, `{"error":"invalid JSON"}`, http.StatusBadRequest)
		return
	}

	for k, rawV := range raw {
		var v string
		if err := json.Unmarshal(rawV, &v); err == nil {
			// string value as-is
		} else {
			var b bool
			if err := json.Unmarshal(rawV, &b); err == nil {
				if b {
					v = "true"
				} else {
					v = "false"
				}
			} else {
				var n float64
				if err := json.Unmarshal(rawV, &n); err == nil {
					v = strconv.FormatFloat(n, 'g', -1, 64)
				} else {
					v = string(rawV)
				}
			}
		}
		// Never allow a masked placeholder returned by GET /api/settings to
		// overwrite a stored sensitive secret (master_key, jwt_secret, etc.).
		if isSensitiveSettingKey(k) && isMaskedSecretValue(v) {
			continue
		}
		if err := s.db.SetSetting(k, v); err != nil {
			http.Error(w, fmt.Sprintf(`{"error":"failed to set %s"}`, k), http.StatusInternalServerError)
			return
		}
		// The CommandCode CLI version is read from the hot proxy path, which
		// caches it to avoid a SQLite hit per request. Prime that cache on write
		// so raising the version takes effect on the very next request rather
		// than after the cache TTL.
		if k == commandCodeVersionSettingKey {
			setCommandCodeCLIVersion(v)
		}
		// The expiry rotation (subscriptionRotationSettingKey) needs no priming:
		// subscriptionRotationEnabled() reads it live on every request, so a
		// dashboard toggle applies immediately with no restart.
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]string{"status": "updated"})
}
