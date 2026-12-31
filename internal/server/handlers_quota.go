package server

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/sanhaji182/lintasan-go/internal/antigravity"
	"github.com/sanhaji182/lintasan-go/internal/auth"
)

type cachedProviderQuota struct {
	data      map[string]any
	fetchedAt time.Time
}

var providerQuotaCache = struct {
	sync.RWMutex
	data map[string]cachedProviderQuota
}{data: make(map[string]cachedProviderQuota)}

const providerQuotaCacheTTL = 3 * time.Minute

// buildConnectionQuota compiles normalized quota/usage data for any supported connection with in-memory caching.
func (s *Server) buildConnectionQuota(ctx context.Context, id, name, format, oauthProv, apiKey, baseURL string, force bool) map[string]any {
	if strings.EqualFold(oauthProv, "xai") {
		return s.buildXAIAccountQuotas(ctx, id, name, force)
	}
	if !force && id != "" {
		providerQuotaCache.RLock()
		if c, ok := providerQuotaCache.data[id]; ok && time.Since(c.fetchedAt) < providerQuotaCacheTTL {
			providerQuotaCache.RUnlock()
			return c.data
		}
		providerQuotaCache.RUnlock()
	}

	result := s.doBuildConnectionQuota(ctx, id, name, format, oauthProv, apiKey, baseURL, force)
	if result != nil && id != "" && result["error"] == nil {
		providerQuotaCache.Lock()
		providerQuotaCache.data[id] = cachedProviderQuota{data: result, fetchedAt: time.Now()}
		providerQuotaCache.Unlock()
	}
	return result
}

func (s *Server) buildXAIAccountQuotas(ctx context.Context, connectionID, connectionName string, force bool) map[string]any {
	return s.buildXAIAccountQuotasWithFetcher(ctx, connectionID, connectionName, force, fetchXAIQuota)
}

func (s *Server) buildXAIAccountQuotasWithFetcher(ctx context.Context, connectionID, connectionName string, force bool, fetch func(context.Context, string, string, string) map[string]any) map[string]any {
	base := map[string]any{"connection_id": connectionID, "provider": "xai"}
	if s.oauthMgr == nil {
		base["name"] = connectionName
		base["error"] = "x.ai OAuth session manager is unavailable"
		return base
	}
	sessions, err := s.oauthMgr.ListActiveSessions("xai")
	if err != nil {
		base["name"] = connectionName
		base["error"] = "failed to load active x.ai OAuth accounts"
		return base
	}
	if len(sessions) == 0 {
		base["name"] = connectionName
		base["error"] = "no active x.ai OAuth accounts"
		return base
	}

	results := make([]map[string]any, len(sessions))
	var wg sync.WaitGroup
	sem := make(chan struct{}, 10)
	for i, session := range sessions {
		wg.Add(1)
		go func(idx int, account auth.OAuthSession) {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
				defer func() { <-sem }()
			case <-ctx.Done():
				results[idx] = map[string]any{
					"connection_id": connectionID,
					"account_id":    account.ID,
					"name":          oauthAccountLabel("xai", account.FlowMeta),
					"provider":      "xai",
					"error":         "quota request timed out",
				}
				return
			}
			quotaID := connectionID + ":" + account.ID
			accountName := oauthAccountLabel("xai", account.FlowMeta)
			if accountName == "" {
				accountName = connectionName + " · " + account.ID
			}
			if !force {
				providerQuotaCache.RLock()
				cached, ok := providerQuotaCache.data[quotaID]
				providerQuotaCache.RUnlock()
				if ok && time.Since(cached.fetchedAt) < providerQuotaCacheTTL {
					result := make(map[string]any, len(cached.data)+1)
					for key, value := range cached.data {
						result[key] = value
					}
					result["account_id"] = account.ID
					results[idx] = result
					return
				}
			}
			result := fetch(ctx, connectionID, accountName, account.AccessToken)
			result["account_id"] = account.ID
			if result["error"] == nil {
				providerQuotaCache.Lock()
				providerQuotaCache.data[quotaID] = cachedProviderQuota{data: result, fetchedAt: time.Now()}
				providerQuotaCache.Unlock()
			}
			results[idx] = result
		}(i, session)
	}
	wg.Wait()

	providers := make([]map[string]any, 0, len(results))
	for _, result := range results {
		if result != nil {
			providers = append(providers, result)
		}
	}
	return map[string]any{"connection_id": connectionID, "name": connectionName, "provider": "xai", "accounts": providers, "groups": nil}
}

func (s *Server) doBuildConnectionQuota(ctx context.Context, id, name, format, oauthProv, apiKey, baseURL string, force bool) map[string]any {
	formatLower := strings.ToLower(format)
	oauthLower := strings.ToLower(oauthProv)
	baseLower := strings.ToLower(baseURL)

	// X.ai OAuth billing is served by the Grok CLI proxy, not api.x.ai.
	if oauthLower == "xai" {
		token := apiKey
		if s.oauthMgr != nil {
			if active, err := s.oauthMgr.GetActiveToken("xai"); err == nil && active != "" {
				token = active
			}
		}
		return fetchXAIQuota(ctx, id, name, token)
	}

	// Case 1: Antigravity
	if oauthLower == "antigravity" || formatLower == "antigravity" {
		token := apiKey
		if s.oauthMgr != nil {
			tok, errTok := s.oauthMgr.GetActiveToken("antigravity")
			if errTok == nil && tok != "" {
				token = tok
			}
		}

		if token == "" {
			return map[string]any{
				"connection_id": id,
				"name":          name,
				"provider":      "antigravity",
				"error":         "Antigravity access token expired or not configured",
			}
		}

		client := &http.Client{Timeout: 12 * time.Second}
		res, err := antigravity.FetchQuota(ctx, client, token, force)
		if err != nil {
			return map[string]any{
				"connection_id": id,
				"name":          name,
				"provider":      "antigravity",
				"error":         err.Error(),
			}
		}

		return map[string]any{
			"connection_id": id,
			"name":          name,
			"provider":      "antigravity",
			"plan":          res.Plan,
			"quotas":        res.Quotas,
			"groups":        res.Groups,
			"fetched_at":    res.FetchedAt,
		}
	}

	// Case 2: CommandCode
	if formatLower == "commandcode" || strings.Contains(baseLower, "commandcode") {
		if apiKey == "" {
			return map[string]any{
				"connection_id": id,
				"name":          name,
				"provider":      "commandcode",
				"error":         "No API key provided for Command Code",
			}
		}

		info := fetchCommandCodeBalance(apiKey)
		if info.Error != "" {
			return map[string]any{
				"connection_id": id,
				"name":          name,
				"provider":      "commandcode",
				"error":         info.Error,
			}
		}

		quotas := make(map[string]any)
		var limits []map[string]any

		// 1. Primary Credits Balance Row
		capVal := info.CapNum
		usedVal := info.UsedNum
		remVal := info.RemainingNum
		remPct := 100.0
		if capVal > 0 {
			remPct = (remVal / capVal) * 100.0
			if remPct > 100.0 {
				remPct = 100.0
			}
			if remPct < 0.0 {
				remPct = 0.0
			}
		} else if remVal > 0 {
			remPct = 100.0
		}

		credItem := map[string]any{
			"displayName":         fmt.Sprintf("Credits Balance (%s)", info.Currency),
			"window":              "credits",
			"used":                usedVal,
			"total":               capVal,
			"remaining":           remVal,
			"remainingPercentage": remPct,
			"isCreditBalance":     true,
			"currency":            info.Currency,
			"description":         fmt.Sprintf("$%.2f remaining of $%.2f (used $%.2f)", remVal, capVal, usedVal),
		}
		if info.BillingReset != "" {
			credItem["resetAt"] = info.BillingReset
		}
		limits = append(limits, credItem)
		quotas["credits"] = credItem

		// 2. Rolling Rate Windows (5-hour, weekly)
		for _, win := range info.RateWindows {
			remPct := 100.0
			if win.Cap > 0 {
				remPct = (win.Cap - win.Used) / win.Cap * 100.0
				if remPct < 0 {
					remPct = 0
				}
			}
			dispName := fmt.Sprintf("%s Limit", strings.Title(win.Name))
			limitItem := map[string]any{
				"displayName":         dispName,
				"window":              win.Name,
				"used":                win.Used,
				"total":               win.Cap,
				"remainingPercentage": remPct,
				"exceeded":            win.Exceeded,
				"description":         fmt.Sprintf("Window: %s (used %.1f of %.0f)", win.Name, win.Used, win.Cap),
			}
			if win.ResetAt != "" {
				limitItem["resetAt"] = win.ResetAt
			} else if info.BillingReset != "" {
				limitItem["resetAt"] = info.BillingReset
			}
			limits = append(limits, limitItem)
			quotas[win.Name] = limitItem
		}

		planName := info.PlanType
		if name, ok := commandCodePlanNames[strings.ToLower(planName)]; ok {
			planName = name
		} else if planName == "" {
			planName = "Command Code"
		}

		group := map[string]any{
			"name":        "Command Code Rate Windows & Credits",
			"description": fmt.Sprintf("Plan: %s · Period ends: %s", planName, info.BillingReset),
			"limits":      limits,
		}

		return map[string]any{
			"connection_id": id,
			"name":          name,
			"provider":      "commandcode",
			"plan":          planName,
			"quotas":        quotas,
			"groups":        []map[string]any{group},
			"fetched_at":    info.UpdatedAt,
		}
	}

	// Case 3: Qoder
	if formatLower == "qoder" {
		if s.proxy.qoderProvider == nil {
			return map[string]any{
				"connection_id": id,
				"name":          name,
				"provider":      "qoder",
				"error":         "Qoder provider not active",
			}
		}

		if force {
			quotaCache.Invalidate(apiKey)
		}

		q, ok := quotaCache.Get(apiKey)
		if !ok {
			sessions := s.proxy.qoderProvider.Sessions()
			qFetch, ferr := sessions.FetchQuota(ctx, apiKey)
			if ferr != nil {
				return map[string]any{
					"connection_id": id,
					"name":          name,
					"provider":      "qoder",
					"error":         ferr.Error(),
				}
			}
			q = qFetch
			quotaCache.Put(apiKey, q)
		}

		var limits []map[string]any
		quotas := make(map[string]any)

		if q.UserQuota != nil {
			remPct := 100.0
			if q.UserQuota.Total > 0 {
				remPct = (q.UserQuota.Total - q.UserQuota.Used) / q.UserQuota.Total * 100.0
				if remPct < 0 {
					remPct = 0
				}
			}
			lim := map[string]any{
				"displayName":         "Personal Credits",
				"window":              "credits",
				"used":                q.UserQuota.Used,
				"total":               q.UserQuota.Total,
				"remainingPercentage": remPct,
				"resetAt":             q.UserQuota.ResetTime,
				"description":         fmt.Sprintf("%.1f / %.0f credits used", q.UserQuota.Used, q.UserQuota.Total),
			}
			limits = append(limits, lim)
			quotas["user"] = lim
		}

		if q.AddonQuota != nil && q.AddonQuota.Total > 0 {
			remPct := 100.0
			if q.AddonQuota.Total > 0 {
				remPct = (q.AddonQuota.Total - q.AddonQuota.Used) / q.AddonQuota.Total * 100.0
				if remPct < 0 {
					remPct = 0
				}
			}
			lim := map[string]any{
				"displayName":         "Add-on Promo Credits",
				"window":              "addon",
				"used":                q.AddonQuota.Used,
				"total":               q.AddonQuota.Total,
				"remainingPercentage": remPct,
				"resetAt":             q.AddonQuota.ResetTime,
				"description":         fmt.Sprintf("%.1f / %.0f promo credits used", q.AddonQuota.Used, q.AddonQuota.Total),
			}
			limits = append(limits, lim)
			quotas["addon"] = lim
		}

		group := map[string]any{
			"name":        "Qoder Account Credits",
			"description": fmt.Sprintf("Plan: %s · Exceeded: %v", q.Plan, q.IsQuotaExceeded),
			"limits":      limits,
		}

		planName := q.Plan
		if planName == "" {
			planName = "Qoder"
		}

		return map[string]any{
			"connection_id": id,
			"name":          name,
			"provider":      "qoder",
			"plan":          planName,
			"quotas":        quotas,
			"groups":        []map[string]any{group},
			"fetched_at":    time.Now().UTC().Format(time.RFC3339),
		}
	}

	// Case 4: Other known providers (OpenRouter, DeepSeek, Groq, Kilo, etc.)
	if strings.Contains(baseLower, "openrouter") ||
		strings.Contains(baseLower, "deepseek") ||
		strings.Contains(baseLower, "kilo") ||
		strings.Contains(baseLower, "groq") ||
		strings.Contains(baseLower, "openai") {

		info := fetchProviderBalance(baseURL, apiKey, format)
		if info.Error != "" {
			return map[string]any{
				"connection_id": id,
				"name":          name,
				"provider":      info.ProviderType,
				"error":         info.Error,
			}
		}

		var limits []map[string]any
		if info.Balance != "" || info.RateInfo != "" || info.TotalUsed != "" {
			limits = append(limits, map[string]any{
				"displayName":         fmt.Sprintf("Balance (%s)", info.Currency),
				"window":              "balance",
				"used":                0,
				"total":               0,
				"remainingPercentage": 100.0,
				"description":         fmt.Sprintf("Current: %s · Used: %s · %s", info.Balance, info.TotalUsed, info.RateInfo),
			})
		}

		for _, win := range info.RateWindows {
			remPct := 100.0
			if win.Cap > 0 {
				remPct = (win.Cap - win.Used) / win.Cap * 100.0
				if remPct < 0 {
					remPct = 0
				}
			}
			limits = append(limits, map[string]any{
				"displayName":         fmt.Sprintf("%s Limit", win.Name),
				"window":              win.Name,
				"used":                win.Used,
				"total":               win.Cap,
				"remainingPercentage": remPct,
				"description":         fmt.Sprintf("Window %s: %.0f/%.0f used", win.Name, win.Used, win.Cap),
			})
		}

		group := map[string]any{
			"name":        fmt.Sprintf("%s Balance & Limits", strings.ToUpper(info.ProviderType)),
			"description": info.RateInfo,
			"limits":      limits,
		}

		planName := info.PlanType
		if planName == "" {
			planName = info.ProviderType
		}

		return map[string]any{
			"connection_id": id,
			"name":          name,
			"provider":      info.ProviderType,
			"plan":          planName,
			"quotas":        map[string]any{},
			"groups":        []map[string]any{group},
			"fetched_at":    info.UpdatedAt,
		}
	}

	return map[string]any{
		"connection_id": id,
		"name":          name,
		"provider":      format,
		"message":       "Usage/quota tracking not supported for this provider",
	}
}

// handleConnectionUsage returns live quota/usage for a single connection (9router parity).
// GET /api/usage/{connection_id}
func (s *Server) handleConnectionUsage(w http.ResponseWriter, r *http.Request) {
	connID := strings.TrimSpace(r.PathValue("connection_id"))
	if connID == "" {
		writeJSONStatus(w, http.StatusBadRequest, map[string]any{"error": "connection_id is required"})
		return
	}

	force := r.URL.Query().Get("force") == "1" || r.URL.Query().Get("refresh") == "1"

	var name, format, oauthProv, apiKey, baseURL string
	var isActive int
	err := s.db.Conn().QueryRow(`
		SELECT name, format, COALESCE(oauth_provider, ''), COALESCE(api_key, ''), COALESCE(base_url, ''), is_active
		FROM connections WHERE id = ?`, connID).Scan(&name, &format, &oauthProv, &apiKey, &baseURL, &isActive)
	if err != nil {
		writeJSONStatus(w, http.StatusNotFound, map[string]any{"error": "Connection not found"})
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 18*time.Second)
	defer cancel()

	result := s.buildConnectionQuota(ctx, connID, name, format, oauthProv, apiKey, baseURL, force)
	writeJSON(w, result)
}

// handleQuotaProviders returns list of all connections supporting live quota tracking.
// GET /api/quota/providers
func (s *Server) handleQuotaProviders(w http.ResponseWriter, r *http.Request) {
	force := r.URL.Query().Get("force") == "1" || r.URL.Query().Get("refresh") == "1"

	rows, err := s.db.Conn().Query(`
		SELECT id, name, format, COALESCE(oauth_provider, ''), COALESCE(api_key, ''), COALESCE(base_url, ''), is_active
		FROM connections
		WHERE is_active = 1 AND (
			LOWER(COALESCE(oauth_provider, '')) IN ('antigravity', 'xai') OR
			LOWER(format) IN ('antigravity', 'commandcode', 'qoder') OR
			LOWER(base_url) LIKE '%commandcode%' OR
			LOWER(base_url) LIKE '%openrouter%' OR
			LOWER(base_url) LIKE '%deepseek%' OR
			LOWER(base_url) LIKE '%groq%' OR
			LOWER(base_url) LIKE '%kilo%'
		)
		ORDER BY priority DESC, name ASC`)
	if err != nil {
		writeJSONStatus(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
		return
	}

	type connTarget struct {
		id, name, format, oauthProv, apiKey, baseURL string
	}
	var targets []connTarget
	for rows.Next() {
		var it connTarget
		var isActive int
		if err := rows.Scan(&it.id, &it.name, &it.format, &it.oauthProv, &it.apiKey, &it.baseURL, &isActive); err == nil {
			targets = append(targets, it)
		}
	}
	rows.Close()

	results := make([]map[string]any, len(targets))
	var wg sync.WaitGroup
	// Concurrency pool to execute upstream quota checks in parallel
	sem := make(chan struct{}, 10)

	for i, it := range targets {
		wg.Add(1)
		go func(idx int, target connTarget) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()

			ctx, cancel := context.WithTimeout(r.Context(), 8*time.Second)
			defer cancel()

			quotaData := s.buildConnectionQuota(ctx, target.id, target.name, target.format, target.oauthProv, target.apiKey, target.baseURL, force)
			if quotaData != nil {
				results[idx] = quotaData
			}
		}(i, it)
	}
	wg.Wait()

	var providers []map[string]any
	for _, res := range results {
		if res == nil {
			continue
		}
		if accounts, ok := res["accounts"].([]map[string]any); ok {
			providers = append(providers, accounts...)
			continue
		}
		providers = append(providers, res)
	}

	writeJSON(w, map[string]any{
		"success":   true,
		"providers": providers,
	})
}
