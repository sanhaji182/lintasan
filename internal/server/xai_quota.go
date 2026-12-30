package server

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"strings"
	"time"
)

const xaiWeeklyBillingURL = "https://cli-chat-proxy.grok.com/v1/billing?format=credits"

type xaiProductUsage struct {
	Product                 string   `json:"product"`
	UsagePercent            *float64 `json:"usagePercent"`
	UsagePercentSnake       *float64 `json:"usage_percent"`
	CreditUsagePercent      *float64 `json:"creditUsagePercent"`
	CreditUsagePercentSnake *float64 `json:"credit_usage_percent"`
}

// xaiWeeklyBilling is the verified weekly-credit response from Grok's CLI proxy.
type xaiWeeklyBilling struct {
	Config struct {
		CurrentPeriod struct {
			Type  string `json:"type"`
			Start string `json:"start"`
			End   string `json:"end"`
		} `json:"currentPeriod"`
		CurrentPeriodSnake struct {
			Type  string `json:"type"`
			Start string `json:"start"`
			End   string `json:"end"`
		} `json:"current_period"`
		CreditUsagePercent      *float64          `json:"creditUsagePercent"`
		CreditUsagePercentSnake *float64          `json:"credit_usage_percent"`
		ProductUsage            []xaiProductUsage `json:"productUsage"`
		ProductUsageSnake       []xaiProductUsage `json:"product_usage"`
		BillingPeriodEnd        string            `json:"billingPeriodEnd"`
		BillingPeriodEndSnake   string            `json:"billing_period_end"`
	} `json:"config"`
}

func xaiFirstPercent(values ...*float64) (float64, bool) {
	for _, v := range values {
		if v != nil && !math.IsNaN(*v) && !math.IsInf(*v, 0) {
			return math.Max(0, math.Min(100, *v)), true
		}
	}
	return 0, false
}

func xaiFirstString(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return value
		}
	}
	return ""
}

func parseXAIWeeklyBilling(payload []byte) (map[string]any, error) {
	var body xaiWeeklyBilling
	if err := json.Unmarshal(payload, &body); err != nil {
		return nil, fmt.Errorf("decode x.ai weekly billing: %w", err)
	}
	period := body.Config.CurrentPeriod
	if period.End == "" {
		period = body.Config.CurrentPeriodSnake
	}
	resetAt := xaiFirstString(period.End, body.Config.BillingPeriodEnd, body.Config.BillingPeriodEndSnake)
	used, ok := xaiFirstPercent(body.Config.CreditUsagePercent, body.Config.CreditUsagePercentSnake)
	if !ok {
		return nil, fmt.Errorf("x.ai weekly billing response has no credit usage percentage")
	}
	limits := make([]map[string]any, 0, len(body.Config.ProductUsage)+len(body.Config.ProductUsageSnake)+1)
	quotas := make(map[string]any)
	appendLimit := func(key, label string, pct float64) {
		item := map[string]any{
			"displayName":         label + " weekly usage",
			"window":              key,
			"used":                pct,
			"total":               100.0,
			"usedPercentage":      pct,
			"remainingPercentage": math.Max(0, 100-pct),
			"description":         fmt.Sprintf("%.1f%% used · %.1f%% remaining", pct, math.Max(0, 100-pct)),
		}
		if resetAt != "" {
			item["resetAt"] = resetAt
		}
		limits = append(limits, item)
		quotas[key] = item
	}
	appendLimit("weekly", "Weekly credits", used)
	products := append(body.Config.ProductUsage, body.Config.ProductUsageSnake...)
	for _, product := range products {
		pct, ok := xaiFirstPercent(product.UsagePercent, product.UsagePercentSnake, product.CreditUsagePercent, product.CreditUsagePercentSnake)
		if !ok {
			continue
		}
		label := strings.TrimSpace(product.Product)
		if label == "" {
			label = "Product"
		}
		appendLimit("product_"+strings.ToLower(strings.ReplaceAll(label, " ", "_")), label, pct)
	}
	group := map[string]any{
		"name":        "Grok weekly credits",
		"description": "Upstream weekly credit usage; reset time from the provider billing period.",
		"limits":      limits,
	}
	plan := period.Type
	if plan == "" {
		plan = "Grok weekly credits"
	}
	result := map[string]any{
		"provider":   "xai",
		"plan":       plan,
		"quotas":     quotas,
		"groups":     []map[string]any{group},
		"fetched_at": time.Now().UTC().Format(time.RFC3339),
	}
	return result, nil
}

func fetchXAIQuota(ctx context.Context, connectionID, name, token string) map[string]any {
	return fetchXAIQuotaFromURL(ctx, connectionID, name, token, xaiWeeklyBillingURL)
}

func fetchXAIQuotaFromURL(ctx context.Context, connectionID, name, token, endpoint string) map[string]any {
	base := map[string]any{"connection_id": connectionID, "name": name, "provider": "xai"}
	if strings.TrimSpace(token) == "" {
		base["error"] = "x.ai OAuth token is unavailable"
		return base
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		base["error"] = "failed to build x.ai billing request"
		return base
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/json")
	client := &http.Client{Timeout: 7 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		base["error"] = "x.ai billing request failed"
		return base
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		base["error"] = fmt.Sprintf("x.ai billing endpoint returned HTTP %d", resp.StatusCode)
		return base
	}
	payload, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		base["error"] = "failed to read x.ai billing response"
		return base
	}
	result, err := parseXAIWeeklyBilling(payload)
	if err != nil {
		base["error"] = err.Error()
		return base
	}
	result["connection_id"] = connectionID
	result["name"] = name
	return result
}
