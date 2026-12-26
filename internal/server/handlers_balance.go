package server

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/sanhaji182/lintasan-go/internal/provider"
)

// RateWindow represents a usage window (5h, weekly, daily, etc.)
type RateWindow struct {
	Name     string  `json:"name"`               // e.g., "5-hour", "weekly", "daily"
	Used     float64 `json:"used"`               // Requests used in window
	Cap      float64 `json:"cap"`                // Max requests in window
	Exceeded bool    `json:"exceeded"`           // Whether window limit was hit
	ResetAt  string  `json:"reset_at,omitempty"` // RFC3339 formatted reset timestamp
}

// UsageStats represents request-level usage statistics.
type UsageStats struct {
	TotalRequests int     `json:"total_requests"`
	TotalTokens   int64   `json:"total_tokens"`
	TotalCredits  float64 `json:"total_credits"` // Dollar amount used
	SuccessRate   float64 `json:"success_rate"`  // 0-100
}

// BalanceInfo represents the credit/usage information from a provider.
type BalanceInfo struct {
	Balance      string       `json:"balance"`         // Current balance (e.g., "$95.20" or "9520 credits")
	TotalUsed    string       `json:"total_used"`      // Total amount used
	Currency     string       `json:"currency"`        // USD, credits, etc.
	PlanType     string       `json:"plan_type"`       // prepaid, subscription, free, etc.
	RateInfo     string       `json:"rate_info"`       // Legacy: flat rate info string (for non-CC providers)
	ProviderType string       `json:"provider_type"`   // deepseek, openai, commandcode, etc.
	UpdatedAt    string       `json:"updated_at"`      // When this info was fetched
	Error        string       `json:"error,omitempty"` // Error message if fetch failed
	RateWindows  []RateWindow `json:"rate_windows,omitempty"`
	Usage        *UsageStats  `json:"usage,omitempty"`
	BillingReset string       `json:"billing_reset,omitempty"` // RFC3339 or short date
	// SubscriptionEndsAt is the provider's own currentPeriodEnd (RFC3339). Set
	// here so the connection-level caller can persist it for spend-expiring-first
	// rotation; BillingReset stays the human-formatted string the UI shows.
	SubscriptionEndsAt string  `json:"subscription_ends_at,omitempty"`
	ExpiresAt          string  `json:"expires_at,omitempty"`
	DaysRemaining      int     `json:"days_remaining,omitempty"`
	RemainingNum       float64 `json:"remaining_num,omitempty"`
	CapNum             float64 `json:"cap_num,omitempty"`
	UsedNum            float64 `json:"used_num,omitempty"`
}

var commandCodePlanCaps = map[string]float64{
	"individual-go":       10.0,
	"individual-go-v1":    10.0,
	"individual-goat":     70.0,
	"individual-pro":      30.0,
	"individual-pro-v1":   80.0,
	"individual-provider": 15.0,
	"individual-max":      150.0,
	"individual-ultra":    300.0,
	"teams-pro":           40.0,
}

var commandCodePlanNames = map[string]string{
	"individual-go":       "Go",
	"individual-go-v1":    "Go",
	"individual-goat":     "GOAT",
	"individual-pro":      "Pro",
	"individual-pro-v1":   "Pro",
	"individual-provider": "Provider",
	"individual-max":      "Max",
	"individual-ultra":    "Ultra",
	"teams-pro":           "Teams Pro",
}

// balanceCache caches balance info per connection ID to avoid spamming providers.
var balanceCache = struct {
	sync.RWMutex
	data map[string]cachedBalance
}{data: make(map[string]cachedBalance)}

type cachedBalance struct {
	info      BalanceInfo
	fetchedAt time.Time
}

const balanceCacheTTL = 5 * time.Minute

// handleGetConnectionBalance fetches credit/usage info from the provider for a specific connection.
// GET /api/connections/{id}/balance
func (s *Server) handleGetConnectionBalance(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if id == "" {
		writeBalanceJSON(w, http.StatusBadRequest, map[string]any{"error": "connection id required"})
		return
	}
	// Check cache first
	balanceCache.RLock()
	if cached, ok := balanceCache.data[id]; ok && time.Since(cached.fetchedAt) < balanceCacheTTL {
		balanceCache.RUnlock()
		writeBalanceJSON(w, http.StatusOK, map[string]any{"data": cached.info})
		return
	}
	balanceCache.RUnlock()

	// Load connection from DB
	var baseURL, apiKey, format, oauthProv string
	err := s.db.Conn().QueryRow(
		"SELECT base_url, api_key, format, COALESCE(oauth_provider,'') FROM connections WHERE id=?", id,
	).Scan(&baseURL, &apiKey, &format, &oauthProv)
	if err != nil {
		writeBalanceJSON(w, http.StatusNotFound, map[string]any{"error": "connection not found"})
		return
	}

	// Resolve OAuth token if needed
	if strings.TrimSpace(oauthProv) != "" {
		if tok, errTok := s.oauthMgr.GetActiveToken(oauthProv); errTok == nil {
			apiKey = tok
		}
	}

	if apiKey == "" {
		writeBalanceJSON(w, http.StatusBadRequest, map[string]any{"error": "no API key available for balance check"})
		return
	}

	// Detect provider and fetch balance
	info := fetchProviderBalance(baseURL, apiKey, format)
	info.UpdatedAt = time.Now().UTC().Format(time.RFC3339)

	// The single-connection endpoint must feed the rotation too. Persisting only in
	// the bulk endpoint meant an operator who checked one connection's balance saw
	// a period end that routing never learned — the dashboard and the router
	// disagreed, and rotation silently had nothing to sort on.
	if info.SubscriptionEndsAt != "" {
		s.persistSubscriptionEnd(id, info.SubscriptionEndsAt)
	}

	// Cache result
	balanceCache.Lock()
	balanceCache.data[id] = cachedBalance{info: info, fetchedAt: time.Now()}
	balanceCache.Unlock()

	writeBalanceJSON(w, http.StatusOK, map[string]any{"data": info})
}

// handleGetAllBalances fetches balance for all connections at once (parallel).
// GET /api/connections/balances
func (s *Server) handleGetAllBalances(w http.ResponseWriter, r *http.Request) {
	rows, err := s.db.Conn().Query("SELECT id, base_url, api_key, format, COALESCE(oauth_provider,'') FROM connections WHERE is_active=1")
	if err != nil {
		writeBalanceJSON(w, http.StatusInternalServerError, map[string]any{"error": "query failed"})
		return
	}
	defer rows.Close()

	type connInfo struct {
		ID        string
		BaseURL   string
		APIKey    string
		Format    string
		OAuthProv string
	}
	var conns []connInfo
	for rows.Next() {
		var c connInfo
		if err := rows.Scan(&c.ID, &c.BaseURL, &c.APIKey, &c.Format, &c.OAuthProv); err != nil {
			continue
		}
		conns = append(conns, c)
	}
	rows.Close()

	// Fetch balances in parallel
	type result struct {
		ID   string      `json:"id"`
		Data BalanceInfo `json:"balance"`
	}
	results := make([]result, len(conns))
	var wg sync.WaitGroup
	for i, c := range conns {
		wg.Add(1)
		go func(idx int, conn connInfo) {
			defer wg.Done()

			// Check cache
			balanceCache.RLock()
			if cached, ok := balanceCache.data[conn.ID]; ok && time.Since(cached.fetchedAt) < balanceCacheTTL {
				balanceCache.RUnlock()
				results[idx] = result{ID: conn.ID, Data: cached.info}
				return
			}
			balanceCache.RUnlock()

			key := conn.APIKey
			if strings.TrimSpace(conn.OAuthProv) != "" {
				if tok, errTok := s.oauthMgr.GetActiveToken(conn.OAuthProv); errTok == nil {
					key = tok
				}
			}
			if key == "" {
				results[idx] = result{ID: conn.ID, Data: BalanceInfo{Error: "no API key"}}
				return
			}

			info := fetchProviderBalance(conn.BaseURL, key, conn.Format)
			info.UpdatedAt = time.Now().UTC().Format(time.RFC3339)

			// Feed the spend-expiring-first rotation: this is the only place the
			// provider's real billing period is observed, so persisting it here
			// keeps routing data as fresh as the balance view the operator sees.
			if info.SubscriptionEndsAt != "" {
				s.persistSubscriptionEnd(conn.ID, info.SubscriptionEndsAt)
			}

			balanceCache.Lock()
			balanceCache.data[conn.ID] = cachedBalance{info: info, fetchedAt: time.Now()}
			balanceCache.Unlock()

			results[idx] = result{ID: conn.ID, Data: info}
		}(i, c)
	}
	wg.Wait()

	if results == nil {
		results = []result{}
	}
	writeBalanceJSON(w, http.StatusOK, map[string]any{"data": results})
}

// fetchProviderBalance detects the provider from the base URL and fetches balance info.
func fetchProviderBalance(baseURL, apiKey, format string) BalanceInfo {
	host := extractHost(baseURL)

	// Route to provider-specific balance checker
	switch {
	case strings.Contains(host, "commandcode"):
		return fetchCommandCodeBalance(apiKey)
	case strings.Contains(host, "openrouter"):
		return fetchOpenRouterBalance(apiKey)
	case strings.Contains(host, "kilo"):
		return fetchKiloBalance(apiKey)
	case strings.Contains(host, "deepseek"):
		return fetchDeepseekBalance(apiKey)
	case strings.Contains(host, "openai"):
		return fetchOpenAIBalance(apiKey)
	case strings.Contains(host, "groq"):
		return fetchGroqBalance(apiKey, baseURL)
	case strings.Contains(host, "cerebras"):
		return fetchCerebrasBalance(apiKey, baseURL)
	case strings.Contains(host, "x.ai") || strings.Contains(host, "xai"):
		return fetchXAIBalance(apiKey, baseURL)
	default:
		// Generic OpenAI-compatible: try to extract rate limits from models endpoint
		return fetchGenericBalance(apiKey, baseURL, format)
	}
}

func fetchCommandCodeBalance(apiKey string) BalanceInfo {
	client := &http.Client{Timeout: 7 * time.Second}

	type ccResult struct {
		usage  []byte
		credit []byte
		sub    []byte
		err    error
	}

	base := "https://api.commandcode.ai"
	fetch := func(path string) []byte {
		req, _ := http.NewRequest("GET", base+path, nil)
		req.Header.Set("Authorization", "Bearer "+apiKey)
		resp, err := client.Do(req)
		if err != nil {
			return nil
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		if resp.StatusCode != 200 {
			return nil
		}
		return b
	}

	// Fetch all three in parallel
	ch := make(chan ccResult, 1)
	go func() {
		u := fetch("/alpha/usage/summary")
		c := fetch("/alpha/billing/credits")
		s := fetch("/alpha/billing/subscriptions")
		ch <- ccResult{usage: u, credit: c, sub: s}
	}()

	select {
	case r := <-ch:
		info := BalanceInfo{ProviderType: "commandcode", PlanType: "subscription"}

		// Parse subscription → billing reset
		if r.sub != nil {
			var sub struct {
				Data struct {
					PlanID           string `json:"planId"`
					Status           string `json:"status"`
					CurrentPeriodEnd string `json:"currentPeriodEnd"`
				} `json:"data"`
			}
			if json.Unmarshal(r.sub, &sub) == nil {
				info.PlanType = sub.Data.PlanID
				if sub.Data.CurrentPeriodEnd != "" {
					info.BillingReset = sub.Data.CurrentPeriodEnd
					if t, err := time.Parse(time.RFC3339, sub.Data.CurrentPeriodEnd); err == nil {
						info.RateInfo = "Resets " + t.Format("Jan 2")
						info.SubscriptionEndsAt = sub.Data.CurrentPeriodEnd
						info.DaysRemaining = int(time.Until(t).Hours() / 24)
					}
				}
			}
		}

		// Parse credits → balance + rate windows
		if r.credit != nil {
			var cred struct {
				Credits struct {
					MonthlyCredits   float64 `json:"monthlyCredits"`
					PurchasedCredits float64 `json:"purchasedCredits"`
					FreeCredits      float64 `json:"freeCredits"`
				} `json:"credits"`
				WindowLimits struct {
					Limited  bool `json:"limited"`
					FiveHour struct {
						Used     float64 `json:"used"`
						Cap      float64 `json:"cap"`
						Exceeded bool    `json:"exceeded"`
						ResetAt  int64   `json:"resetAt"`
					} `json:"fiveHour"`
					Weekly struct {
						Used     float64 `json:"used"`
						Cap      float64 `json:"cap"`
						Exceeded bool    `json:"exceeded"`
						ResetAt  int64   `json:"resetAt"`
					} `json:"weekly"`
				} `json:"windowLimits"`
			}
			if err := json.Unmarshal(r.credit, &cred); err == nil {
				rem := cred.Credits.MonthlyCredits + cred.Credits.PurchasedCredits + cred.Credits.FreeCredits
				info.RemainingNum = rem
				info.Balance = fmt.Sprintf("$%.2f", rem)
				info.Currency = "USD"

				planKey := strings.ToLower(strings.TrimSpace(info.PlanType))
				capVal := commandCodePlanCaps[planKey]
				if capVal > 0 {
					info.CapNum = capVal
					usedVal := capVal - rem
					if usedVal < 0 {
						usedVal = 0
					}
					info.UsedNum = usedVal
				} else {
					info.CapNum = rem
					info.UsedNum = 0
				}

				// Structured rate windows
				wl := cred.WindowLimits
				if wl.Limited {
					var reset5h, resetWeekly string
					if wl.FiveHour.ResetAt > 0 {
						if wl.FiveHour.ResetAt > 1e12 {
							reset5h = time.UnixMilli(wl.FiveHour.ResetAt).UTC().Format(time.RFC3339)
						} else {
							reset5h = time.Unix(wl.FiveHour.ResetAt, 0).UTC().Format(time.RFC3339)
						}
					}
					if wl.Weekly.ResetAt > 0 {
						if wl.Weekly.ResetAt > 1e12 {
							resetWeekly = time.UnixMilli(wl.Weekly.ResetAt).UTC().Format(time.RFC3339)
						} else {
							resetWeekly = time.Unix(wl.Weekly.ResetAt, 0).UTC().Format(time.RFC3339)
						}
					}
					info.RateWindows = []RateWindow{
						{Name: "5-hour", Used: wl.FiveHour.Used, Cap: wl.FiveHour.Cap, Exceeded: wl.FiveHour.Exceeded, ResetAt: reset5h},
						{Name: "weekly", Used: wl.Weekly.Used, Cap: wl.Weekly.Cap, Exceeded: wl.Weekly.Exceeded, ResetAt: resetWeekly},
					}
					// Legacy flat string (kept for backward compat)
					info.RateInfo += fmt.Sprintf(" · 5h: %d/%d · week: %d/%d",
						int(wl.FiveHour.Used), int(wl.FiveHour.Cap),
						int(wl.Weekly.Used), int(wl.Weekly.Cap))
					if wl.FiveHour.Exceeded || wl.Weekly.Exceeded {
						info.RateInfo += " ⚠️ limited"
					}
				}
			} else {
				info.Error = "credits parse error: " + err.Error()
			}
		}

		// Parse usage → structured stats
		if r.usage != nil {
			var usage struct {
				TotalCredits float64 `json:"totalCredits"`
				TotalCount   int     `json:"totalCount"`
				TotalTokens  int64   `json:"totalTokens"`
				SuccessRate  float64 `json:"successRate"`
			}
			if json.Unmarshal(r.usage, &usage) == nil {
				info.TotalUsed = fmt.Sprintf("$%.4f", usage.TotalCredits)
				if info.CapNum <= 0 || info.CapNum == info.RemainingNum {
					if usage.TotalCredits > 0 {
						info.UsedNum = usage.TotalCredits
						info.CapNum = info.RemainingNum + usage.TotalCredits
					}
				}
				info.Usage = &UsageStats{
					TotalRequests: usage.TotalCount,
					TotalTokens:   usage.TotalTokens,
					TotalCredits:  usage.TotalCredits,
					SuccessRate:   usage.SuccessRate,
				}
				if usage.TotalCount > 0 {
					tokensStr := fmt.Sprintf("%d", usage.TotalTokens)
					if usage.TotalTokens > 1e6 {
						tokensStr = fmt.Sprintf("%.1fM", float64(usage.TotalTokens)/1e6)
					}
					info.RateInfo += fmt.Sprintf(" · %d req · %s tok · %.0f%% ok",
						usage.TotalCount, tokensStr, usage.SuccessRate)
				}
			}
		}

		return info

	case <-time.After(7 * time.Second):
		return BalanceInfo{ProviderType: "commandcode", Error: "timeout"}
	}
}

func fetchOpenRouterBalance(apiKey string) BalanceInfo {
	req, _ := http.NewRequest("GET", "https://openrouter.ai/api/v1/auth/key", nil)
	req.Header.Set("Authorization", "Bearer "+apiKey)
	req.Header.Set("Accept", "application/json")

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return BalanceInfo{ProviderType: "openrouter", Error: err.Error()}
	}
	defer resp.Body.Close()

	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != 200 {
		return BalanceInfo{ProviderType: "openrouter", Error: fmt.Sprintf("HTTP %d: %s", resp.StatusCode, truncateStr(string(body), 200))}
	}
	return parseOpenRouterBalance(body)
}

// parseOpenRouterBalance decodes the /api/v1/auth/key response into a BalanceInfo.
func parseOpenRouterBalance(body []byte) BalanceInfo {
	var data struct {
		Data struct {
			Limit          float64 `json:"limit"`
			LimitRemaining float64 `json:"limit_remaining"`
			Usage          float64 `json:"usage"`
			IsFreeTier     bool    `json:"is_free_tier"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &data); err != nil {
		return BalanceInfo{ProviderType: "openrouter", Error: "parse error: " + err.Error()}
	}

	d := data.Data
	info := BalanceInfo{ProviderType: "openrouter", PlanType: "api"}
	if d.IsFreeTier {
		info.PlanType = "free_tier"
	}

	// A $limit means the key is capped (e.g. free tier $2/day); $0 = no cap.
	if d.Limit > 0 {
		info.TotalUsed = fmt.Sprintf("$%.4f", d.Usage)
		info.Currency = "USD"
		info.RateInfo = fmt.Sprintf("Limit $%.2f remaining of $%.2f · $%.4f used", d.LimitRemaining, d.Limit, d.Usage)
	} else {
		info.RateInfo = fmt.Sprintf("Unlimited · $%.4f used", d.Usage)
	}
	return info
}

// fetchKiloBalance reads the credit balance from Kilo's /api/user endpoint.
// Kilo (a reseller/proxy) reports lifetime credit totals in microdollars
// (1 USD = 1,000,000 µ$). Remaining = acquired − used.
func fetchKiloBalance(apiKey string) BalanceInfo {
	req, _ := http.NewRequest("GET", "https://api.kilo.ai/api/user", nil)
	req.Header.Set("Authorization", "Bearer "+apiKey)
	req.Header.Set("Accept", "application/json")

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return BalanceInfo{ProviderType: "kilo", Error: err.Error()}
	}
	defer resp.Body.Close()

	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != 200 {
		return BalanceInfo{ProviderType: "kilo", Error: fmt.Sprintf("HTTP %d: %s", resp.StatusCode, truncateStr(string(body), 200))}
	}
	return parseKiloBalance(body)
}

// parseKiloBalance decodes Kilo's /api/user response into a BalanceInfo.
func parseKiloBalance(body []byte) BalanceInfo {
	var u struct {
		MicrodollarsUsed     int64   `json:"microdollars_used"`
		TotalMicrodollarsAcq int64   `json:"total_microdollars_acquired"`
		NextCreditExpiration *string `json:"next_credit_expiration_at"`
	}
	if err := json.Unmarshal(body, &u); err != nil {
		return BalanceInfo{ProviderType: "kilo", Error: "parse error: " + err.Error()}
	}

	used := float64(u.MicrodollarsUsed) / 1e6
	acquired := float64(u.TotalMicrodollarsAcq) / 1e6
	remaining := acquired - used
	if remaining < 0 {
		remaining = 0
	}

	info := BalanceInfo{
		ProviderType: "kilo",
		PlanType:     "credits",
		Currency:     "USD",
		Balance:      fmt.Sprintf("$%.2f", remaining),
		TotalUsed:    fmt.Sprintf("$%.4f", used),
		RateInfo:     fmt.Sprintf("Credit $%.2f remaining · $%.4f used", remaining, used),
	}
	if u.NextCreditExpiration != nil && *u.NextCreditExpiration != "" {
		if t, err := time.Parse(time.RFC3339, *u.NextCreditExpiration); err == nil {
			info.BillingReset = t.Format("Jan 2")
		}
	}
	return info
}

func fetchDeepseekBalance(apiKey string) BalanceInfo {
	req, _ := http.NewRequest("GET", "https://api.deepseek.com/user/balance", nil)
	req.Header.Set("Authorization", "Bearer "+apiKey)
	req.Header.Set("Accept", "application/json")

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return BalanceInfo{ProviderType: "deepseek", Error: err.Error()}
	}
	defer resp.Body.Close()

	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != 200 {
		return BalanceInfo{ProviderType: "deepseek", Error: fmt.Sprintf("HTTP %d: %s", resp.StatusCode, truncateStr(string(body), 200))}
	}

	var data struct {
		Balance         string `json:"balance"`
		TotalUsed       string `json:"total_used"`
		GrantedBalance  string `json:"granted_balance"`
		ToppedUpBalance string `json:"topped_up_balance"`
		IsAvailable     bool   `json:"is_available"`
	}
	if err := json.Unmarshal(body, &data); err != nil {
		return BalanceInfo{ProviderType: "deepseek", Error: "parse error: " + err.Error()}
	}

	return BalanceInfo{
		Balance:      fmt.Sprintf("$%s", data.Balance),
		TotalUsed:    fmt.Sprintf("$%s", data.TotalUsed),
		Currency:     "USD",
		PlanType:     "prepaid",
		ProviderType: "deepseek",
	}
}

func fetchOpenAIBalance(apiKey string) BalanceInfo {
	// OpenAI doesn't have a simple balance API via API key.
	// Try to get usage from /v1/organization/usage (may not work with all keys)
	// Fall back to rate limit headers from a models request
	req, _ := http.NewRequest("GET", "https://api.openai.com/v1/models", nil)
	req.Header.Set("Authorization", "Bearer "+apiKey)

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return BalanceInfo{ProviderType: "openai", Error: err.Error()}
	}
	defer resp.Body.Close()
	resp.Body.Close()

	info := BalanceInfo{ProviderType: "openai", PlanType: "api"}

	// Extract rate limit headers
	if remaining := resp.Header.Get("x-ratelimit-remaining-requests"); remaining != "" {
		info.RateInfo = fmt.Sprintf("Requests remaining: %s", remaining)
	}
	if remaining := resp.Header.Get("x-ratelimit-remaining-tokens"); remaining != "" {
		if info.RateInfo != "" {
			info.RateInfo += " · "
		}
		info.RateInfo += fmt.Sprintf("Tokens remaining: %s", remaining)
	}

	if info.RateInfo == "" {
		info.RateInfo = "Rate limit info not available"
	}

	return info
}

func fetchGroqBalance(apiKey, baseURL string) BalanceInfo {
	base := strings.TrimRight(baseURL, "/")
	if !strings.HasSuffix(base, "/openai") {
		base += "/openai"
	}

	req, _ := http.NewRequest("GET", base+"/v1/models", nil)
	req.Header.Set("Authorization", "Bearer "+apiKey)

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return BalanceInfo{ProviderType: "groq", Error: err.Error()}
	}
	defer resp.Body.Close()
	resp.Body.Close()

	info := BalanceInfo{ProviderType: "groq", PlanType: "free_tier"}

	if remaining := resp.Header.Get("x-ratelimit-remaining-requests"); remaining != "" {
		info.RateInfo = fmt.Sprintf("Requests: %s remaining", remaining)
	}
	if remaining := resp.Header.Get("x-ratelimit-remaining-tokens"); remaining != "" {
		if info.RateInfo != "" {
			info.RateInfo += " · "
		}
		info.RateInfo += fmt.Sprintf("Tokens: %s remaining", remaining)
	}

	if info.RateInfo == "" {
		info.RateInfo = "Free tier (rate limits apply)"
	}

	return info
}

func fetchCerebrasBalance(apiKey, baseURL string) BalanceInfo {
	return fetchGenericRateLimits(apiKey, baseURL, "cerebras")
}

func fetchXAIBalance(apiKey, baseURL string) BalanceInfo {
	return fetchGenericRateLimits(apiKey, baseURL, "xai")
}

func fetchGenericBalance(apiKey, baseURL, format string) BalanceInfo {
	// For unknown providers, try the models endpoint and extract rate limit info
	return fetchGenericRateLimits(apiKey, baseURL, format)
}

func fetchGenericRateLimits(apiKey, baseURL, providerType string) BalanceInfo {
	base := strings.TrimRight(baseURL, "/")

	// Try /v1/models endpoint. JoinUpstreamPath keeps a versioned base
	// ("https://api.x.ai/v1") from producing "/v1/v1/models" — the same doubled
	// segment that returned 404 from upstream and made the connection look
	// disconnected in the balance/rate-limit probe. An already-complete
	// ".../models" URL is left alone.
	modelsURL := base
	if !strings.HasSuffix(base, "/v1/models") && !strings.HasSuffix(base, "/models") {
		modelsURL = provider.JoinUpstreamPath(base, "/v1/models")
	}

	req, _ := http.NewRequest("GET", modelsURL, nil)
	req.Header.Set("Authorization", "Bearer "+apiKey)
	req.Header.Set("Accept", "application/json")

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return BalanceInfo{ProviderType: providerType, Error: err.Error()}
	}
	defer resp.Body.Close()
	resp.Body.Close()

	info := BalanceInfo{ProviderType: providerType, PlanType: "api"}

	// Extract rate limit headers (standard across many OpenAI-compatible APIs)
	if remaining := resp.Header.Get("x-ratelimit-remaining-requests"); remaining != "" {
		info.RateInfo = fmt.Sprintf("Requests: %s remaining", remaining)
	}
	if remaining := resp.Header.Get("x-ratelimit-remaining-tokens"); remaining != "" {
		if info.RateInfo != "" {
			info.RateInfo += " · "
		}
		info.RateInfo += fmt.Sprintf("Tokens: %s remaining", remaining)
	}
	// Some providers use different header names
	if remaining := resp.Header.Get("x-ratelimit-remaining"); remaining != "" {
		info.RateInfo = fmt.Sprintf("Rate limit: %s remaining", remaining)
	}

	if resp.StatusCode == 200 && info.RateInfo == "" {
		info.RateInfo = "Connected · usage details not available from this provider"
	} else if resp.StatusCode != 200 {
		info.Error = fmt.Sprintf("HTTP %d", resp.StatusCode)
	}

	return info
}

func extractHost(rawURL string) string {
	rawURL = strings.TrimSpace(rawURL)
	if idx := strings.Index(rawURL, "://"); idx >= 0 {
		rawURL = rawURL[idx+3:]
	}
	if idx := strings.Index(rawURL, "/"); idx >= 0 {
		rawURL = rawURL[:idx]
	}
	if idx := strings.Index(rawURL, ":"); idx >= 0 {
		rawURL = rawURL[:idx]
	}
	return strings.ToLower(rawURL)
}

func truncateStr(s string, max int) string {
	if len(s) <= max {
		return s
	}
	return s[:max] + "..."
}

func writeBalanceJSON(w http.ResponseWriter, status int, data any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(data)
}
