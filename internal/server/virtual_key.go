package server

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"strings"
	"time"
)

// VirtualKeyPolicy describes optional per-key governance attached to a
// dashboard-issued API key. All fields are optional so legacy keys keep
// working unchanged while new keys can restrict models, RPM, budget, or TTL.
type VirtualKeyPolicy struct {
	ID            string   `json:"id"`
	Name          string   `json:"name"`
	AllowedModels []string `json:"allowed_models,omitempty"`
	RPMLimit      int      `json:"rpm_limit,omitempty"`
	MaxBudgetUSD  float64  `json:"max_budget_usd,omitempty"`
	ExpiresAt     string   `json:"expires_at,omitempty"`
	TeamID        string   `json:"team_id,omitempty"`
}

type virtualKeyPolicyCtxKey struct{}

func withVirtualKeyPolicy(ctx context.Context, policy *VirtualKeyPolicy) context.Context {
	if policy == nil {
		return ctx
	}
	return context.WithValue(ctx, virtualKeyPolicyCtxKey{}, policy)
}

func virtualKeyPolicyFromContext(r *http.Request) *VirtualKeyPolicy {
	if r == nil {
		return nil
	}
	p, _ := r.Context().Value(virtualKeyPolicyCtxKey{}).(*VirtualKeyPolicy)
	return p
}

// apiKeyIDFromContext returns the id of the dashboard-issued API key that
// authenticated r, or "" when the request arrived on the master key or a
// dashboard JWT instead. It is the value persisted to request_logs.key_id.
func apiKeyIDFromContext(r *http.Request) string {
	if p := virtualKeyPolicyFromContext(r); p != nil {
		return p.ID
	}
	return ""
}

// hashAPIKey returns the SHA-256 hex digest of an API key.
func hashAPIKey(raw string) string {
	sum := sha256.Sum256([]byte(raw))
	return hex.EncodeToString(sum[:])
}

// AllowsModel reports whether the virtual key is permitted to call model.
// An empty AllowedModels list permits all models. Entries ending in "*" act as
// case-insensitive prefix patterns (e.g. "gpt-4*").
func (p *VirtualKeyPolicy) AllowsModel(model string) bool {
	if p == nil || len(p.AllowedModels) == 0 {
		return true
	}
	target := strings.ToLower(strings.TrimSpace(model))
	for _, allowed := range p.AllowedModels {
		pat := strings.ToLower(strings.TrimSpace(allowed))
		if pat == "" {
			continue
		}
		if pat == "*" || pat == target {
			return true
		}
		if strings.HasSuffix(pat, "*") && strings.HasPrefix(target, strings.TrimSuffix(pat, "*")) {
			return true
		}
	}
	return false
}

// IsExpired reports whether the key has passed its optional RFC3339 ExpiresAt.
func (p *VirtualKeyPolicy) IsExpired(now time.Time) bool {
	if p == nil || strings.TrimSpace(p.ExpiresAt) == "" {
		return false
	}
	exp, err := time.Parse(time.RFC3339, strings.TrimSpace(p.ExpiresAt))
	if err != nil {
		return false
	}
	return now.After(exp)
}

// parseVirtualKeyPolicy extracts a VirtualKeyPolicy from a settings["api_keys"] map.
func parseVirtualKeyPolicy(m map[string]any) *VirtualKeyPolicy {
	p := &VirtualKeyPolicy{
		ID:        fmt.Sprint(m["id"]),
		Name:      stringVal(m["name"]),
		ExpiresAt: stringVal(m["expires_at"]),
		TeamID:    stringVal(m["team_id"]),
	}
	if arr, ok := m["allowed_models"].([]any); ok {
		for _, item := range arr {
			if s, ok := item.(string); ok && strings.TrimSpace(s) != "" {
				p.AllowedModels = append(p.AllowedModels, strings.TrimSpace(s))
			}
		}
	}
	if rpm := jsonInt(m["rpm_limit"]); rpm > 0 {
		p.RPMLimit = rpm
	}
	if budget, ok := m["max_budget_usd"].(float64); ok && budget > 0 {
		p.MaxBudgetUSD = budget
	}
	return p
}

func stringVal(v any) string {
	s, _ := v.(string)
	return s
}

// ensureTraceHeaders propagates or mints X-Request-ID and W3C traceparent
// headers so every request carries a correlation ID across logs, responses,
// and upstream provider calls (OpenTelemetry-compatible trace format).
func ensureTraceHeaders(w http.ResponseWriter, r *http.Request) (reqID, traceparent string) {
	reqID = strings.TrimSpace(r.Header.Get("X-Request-ID"))
	if reqID == "" {
		b := make([]byte, 8)
		_, _ = rand.Read(b)
		reqID = "req_" + hex.EncodeToString(b)
		r.Header.Set("X-Request-ID", reqID)
	}
	traceparent = strings.TrimSpace(r.Header.Get("traceparent"))
	if traceparent == "" {
		var tb [16]byte
		var sb [8]byte
		_, _ = rand.Read(tb[:])
		_, _ = rand.Read(sb[:])
		traceparent = fmt.Sprintf("00-%s-%s-01", hex.EncodeToString(tb[:]), hex.EncodeToString(sb[:]))
		r.Header.Set("traceparent", traceparent)
	}
	w.Header().Set("X-Request-ID", reqID)
	w.Header().Set("traceparent", traceparent)
	return reqID, traceparent
}
