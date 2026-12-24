package server

import (
	"archive/zip"
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/csv"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/sanhaji182/lintasan-go/internal/netutil"
	"github.com/sanhaji182/lintasan-go/internal/webhook"
)

func (s *Server) getJSONSetting(key string, fallback any) any {
	v, _ := s.db.GetSetting(key)
	if v == "" {
		return fallback
	}
	var out any
	if err := json.Unmarshal([]byte(v), &out); err != nil {
		return fallback
	}
	return out
}
func (s *Server) setJSONSetting(key string, v any) {
	b, _ := json.Marshal(v)
	s.db.SetSetting(key, string(b))
}
func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(v)
}
func writeData(w http.ResponseWriter, v any) { writeJSON(w, map[string]any{"data": v}) }

func (s *Server) validDashboardAPIKey(key string) bool {
	_, ok := s.lookupDashboardAPIKey(key)
	return ok
}

// lookupDashboardAPIKey validates a dashboard-issued API key using constant-time
// comparison (supporting both key_hash and legacy plaintext key fields), rejects
// disabled or expired keys, and returns its scoped VirtualKeyPolicy.
func (s *Server) lookupDashboardAPIKey(key string) (*VirtualKeyPolicy, bool) {
	if key == "" {
		return nil, false
	}
	arr, ok := s.getJSONSetting("api_keys", []any{}).([]any)
	if !ok {
		return nil, false
	}
	keyBytes := []byte(key)
	keyDigestBytes := []byte(hashAPIKey(key))
	now := time.Now().UTC()
	for _, item := range arr {
		m, _ := item.(map[string]any)
		if m == nil || m["disabled"] == true {
			continue
		}
		matched := false
		if digest, _ := m["key_hash"].(string); digest != "" && subtle.ConstantTimeCompare([]byte(digest), keyDigestBytes) == 1 {
			matched = true
		} else if stored, _ := m["key"].(string); stored != "" && subtle.ConstantTimeCompare([]byte(stored), keyBytes) == 1 {
			matched = true
		}
		if matched {
			policy := parseVirtualKeyPolicy(m)
			if policy.IsExpired(now) {
				return nil, false
			}
			return policy, true
		}
	}
	return nil, false
}

func (s *Server) audit(action, actor, resource string, details any) {
	b, _ := json.Marshal(details)
	s.db.Conn().Exec("INSERT INTO audit_events(id, action, actor, resource, details, created_at) VALUES(?,?,?,?,?,datetime('now', 'localtime'))", uuid.New().String(), action, actor, resource, string(b))
}

func (s *Server) handleAnalytics(w http.ResponseWriter, r *http.Request) {
	var total, cached, input, output int
	var avg float64
	if err := s.db.Conn().QueryRow("SELECT COUNT(*), COALESCE(SUM(cached),0), COALESCE(SUM(input_tokens),0), COALESCE(SUM(output_tokens),0), COALESCE(AVG(latency_ms),0) FROM request_logs").Scan(&total, &cached, &input, &output, &avg); err != nil {
		total, cached, input, output = 0, 0, 0, 0
	}
	// Provider-native cost. Only providers that report their own unit populate
	// `credits` (Qoder today), and the column is NULL elsewhere — so this reports
	// both the sum and how many requests it came from. A bare total would read as
	// the cost of ALL traffic when it is the cost of a subset.
	var credits float64
	var creditsRows int
	s.db.Conn().QueryRow("SELECT COALESCE(SUM(credits),0), COUNT(credits) FROM request_logs WHERE credits IS NOT NULL").Scan(&credits, &creditsRows)
	var cachedTokens int
	s.db.Conn().QueryRow("SELECT COALESCE(SUM(cached_tokens),0) FROM request_logs WHERE cached_tokens IS NOT NULL").Scan(&cachedTokens)
	cacheRate := 0.0
	if total > 0 {
		cacheRate = float64(cached) / float64(total) * 100
	}
	daily := []map[string]any{}
	dayExpr := sqlDateInDashboardTZ("created_at")
	rows, _ := s.db.Conn().Query("SELECT " + dayExpr + ", COUNT(*), COALESCE(SUM(input_tokens),0), COALESCE(SUM(output_tokens),0), COALESCE(SUM(credits),0) FROM request_logs GROUP BY " + dayExpr + " ORDER BY " + dayExpr + " DESC LIMIT 30")
	if rows != nil {
		defer rows.Close()
		for rows.Next() {
			var d string
			var c, i, o int
			var cr float64
			if err := rows.Scan(&d, &c, &i, &o, &cr); err != nil {
				continue
			}
			daily = append(daily, map[string]any{"date": d, "requests": c, "input_tokens": i, "output_tokens": o, "credits": cr})
		}
		rows.Err() // discard iteration errors silently
	}
	writeJSON(w, map[string]any{"tokensSavedToday": cached * 1000, "cacheHitRate": fmt.Sprintf("%.1f", cacheRate), "totalTokensUsed": input + output, "costSaved": float64(cached) * 0.002, "avgLatency": avg, "totalRequests": total, "daily": daily, "breakdown": map[string]any{"cached": cached, "direct": total - cached},
		// `providerCredits` is the sum of upstream-reported charges (Qoder Credits
		// measured 2026-09-23: ~4.6 for a cold 13 K-token prompt, ~0.45 once the
		// prompt prefix is cached). `providerCreditRows` scopes it, and
		// `cachedTokens` is carried because it is the dominant cost variable.
		"providerCredits": credits, "providerCreditRows": creditsRows, "cachedTokens": cachedTokens})
}

func (s *Server) handleUsage(w http.ResponseWriter, r *http.Request) {
	providers := []map[string]any{}
	models := []map[string]any{}
	daily := []map[string]any{}
	rows, _ := s.db.Conn().Query("SELECT provider, COUNT(*), COALESCE(SUM(input_tokens+output_tokens),0) FROM request_logs GROUP BY provider ORDER BY 3 DESC")
	if rows != nil {
		defer rows.Close()
		for rows.Next() {
			var p string
			var req, t int
			if err := rows.Scan(&p, &req, &t); err != nil {
				continue
			}
			providers = append(providers, map[string]any{"provider": p, "requests": req, "tokens": t})
		}
		rows.Err()
	}
	rows, _ = s.db.Conn().Query("SELECT model, COUNT(*), COALESCE(SUM(input_tokens+output_tokens),0) FROM request_logs GROUP BY model ORDER BY 3 DESC LIMIT 20")
	if rows != nil {
		defer rows.Close()
		for rows.Next() {
			var m string
			var req, t int
			if err := rows.Scan(&m, &req, &t); err != nil {
				continue
			}
			models = append(models, map[string]any{"model": m, "requests": req, "tokens": t})
		}
		rows.Err()
	}
	usageDayExpr := sqlDateInDashboardTZ("created_at")
	rows, _ = s.db.Conn().Query("SELECT " + usageDayExpr + ", COUNT(*), COALESCE(SUM(input_tokens+output_tokens),0) FROM request_logs GROUP BY " + usageDayExpr + " ORDER BY " + usageDayExpr + " DESC LIMIT 30")
	if rows != nil {
		defer rows.Close()
		for rows.Next() {
			var d string
			var req, t int
			if err := rows.Scan(&d, &req, &t); err != nil {
				continue
			}
			daily = append(daily, map[string]any{"date": d, "requests": req, "tokens": t})
		}
		rows.Err()
	}
	writeJSON(w, map[string]any{"providers": providers, "models": models, "daily": daily})
}

func (s *Server) handleBackup(w http.ResponseWriter, r *http.Request) {
	dir := filepath.Join(s.cfg.DataDir, "backups")
	os.MkdirAll(dir, 0755)
	files := []map[string]any{}
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		if info, err := e.Info(); err == nil {
			files = append(files, map[string]any{"filename": e.Name(), "size": info.Size(), "created_at": info.ModTime().Format(time.RFC3339)})
		}
	}
	writeData(w, map[string]any{"backups": files})
}
func (s *Server) handleBackupAction(w http.ResponseWriter, r *http.Request) {
	var in map[string]any
	json.NewDecoder(r.Body).Decode(&in)
	action, _ := in["action"].(string)
	dir := filepath.Join(s.cfg.DataDir, "backups")
	os.MkdirAll(dir, 0755)
	switch action {
	case "create":
		name := fmt.Sprintf("lintasan-%s.db", time.Now().Format("20060102-150405"))
		dst := filepath.Join(dir, name)
		// Use SQLite VACUUM INTO for a consistent WAL-safe snapshot with 0600 permissions.
		if _, err := s.db.Conn().Exec("VACUUM INTO ?", dst); err != nil {
			writeJSONStatus(w, http.StatusInternalServerError, map[string]any{"error": "failed to create database backup"})
			return
		}
		_ = os.Chmod(dst, 0600)
		writeJSON(w, map[string]any{"status": "created", "filename": name})
	case "export":
		typ, _ := in["type"].(string)
		if typ == "analytics" {
			var b bytes.Buffer
			cw := csv.NewWriter(&b)
			cw.Write([]string{"date", "requests", "tokens"})
			cw.Flush()
			w.Header().Set("Content-Disposition", "attachment; filename=analytics.csv")
			w.Write(b.Bytes())
			return
		}
		writeJSON(w, map[string]any{"settings": s.getJSONSetting("settings", map[string]any{}), "connections": "masked", "exported_at": time.Now()})
	case "delete":
		name, _ := in["filename"].(string)
		os.Remove(filepath.Join(dir, filepath.Base(name)))
		writeJSON(w, map[string]any{"status": "deleted"})
	case "restore":
		writeJSON(w, map[string]any{"status": "restore_not_implemented_yet"})
	default:
		writeJSON(w, map[string]any{"error": "unknown action"})
	}
}

func (s *Server) handleFallback(w http.ResponseWriter, r *http.Request) {
	writeData(w, s.getJSONSetting("fallback_chains", map[string]any{"model_chains": []any{}, "connection_chains": []any{}, "stats": map[string]any{"total_used": 0, "success_rate": 100}}))
}
func (s *Server) handleFallbackAction(w http.ResponseWriter, r *http.Request) {
	var in map[string]any
	json.NewDecoder(r.Body).Decode(&in)
	data := s.getJSONSetting("fallback_chains", map[string]any{"model_chains": []any{}, "connection_chains": []any{}}).(map[string]any)
	typ, _ := in["type"].(string)
	key := "model_chains"
	if typ == "connection" {
		key = "connection_chains"
	}
	arr := data[key].([]any)
	in["id"] = uuid.New().String()
	in["usage_count"] = 0
	data[key] = append(arr, in)
	s.setJSONSetting("fallback_chains", data)
	writeJSON(w, map[string]any{"status": "created"})
}
func (s *Server) handleFallbackDelete(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, map[string]any{"status": "deleted"})
}

func (s *Server) handleKeys(w http.ResponseWriter, r *http.Request) {
	raw := s.getJSONSetting("api_keys", []any{})
	items, _ := raw.([]any)
	// Per-key traffic, keyed by key id. A key that never served a request has no
	// row here and reports zero — that is a fact about the key, not a gap. Rows
	// written before key_id existed carry '' and cannot be attributed back to a
	// key, so they are excluded rather than spread across keys.
	usage := map[string]map[string]any{}
	if rows, err := s.db.Conn().Query(`
		SELECT key_id, COUNT(*), COALESCE(SUM(input_tokens),0), COALESCE(SUM(output_tokens),0),
		       MAX(created_at), COALESCE(SUM(CASE WHEN status >= 400 THEN 1 ELSE 0 END),0)
		FROM request_logs
		WHERE COALESCE(key_id,'') <> ''
		GROUP BY key_id
	`); err == nil {
		defer rows.Close()
		for rows.Next() {
			var kid string
			var requests, tokIn, tokOut, errors int
			var lastUsed sql.NullString
			if err := rows.Scan(&kid, &requests, &tokIn, &tokOut, &lastUsed, &errors); err != nil {
				continue
			}
			usage[kid] = map[string]any{
				"requests":      requests,
				"input_tokens":  tokIn,
				"output_tokens": tokOut,
				"errors":        errors,
				"last_used":     lastUsed.String,
			}
		}
		rows.Err() // discard iteration errors: an unreadable counter must not fail the key list
	}
	masked := make([]any, 0, len(items))
	for _, item := range items {
		key, ok := item.(map[string]any)
		if !ok {
			continue
		}
		copy := make(map[string]any, len(key))
		for field, value := range key {
			if field != "key" {
				copy[field] = value
			}
		}
		if secret, _ := key["key"].(string); secret != "" {
			if len(secret) > 8 {
				copy["prefix"] = secret[:4] + "…" + secret[len(secret)-4:]
			} else {
				copy["prefix"] = "Configured"
			}
		}
		// Always present, even at zero, so the UI never has to guess whether a
		// missing counter means "no traffic" or "not loaded".
		if id, _ := key["id"].(string); id != "" {
			if u, ok := usage[id]; ok {
				copy["usage"] = u
			} else {
				copy["usage"] = map[string]any{
					"requests": 0, "input_tokens": 0, "output_tokens": 0, "errors": 0, "last_used": "",
				}
			}
		}
		masked = append(masked, copy)
	}
	writeData(w, masked)
}
func (s *Server) handleKeysAction(w http.ResponseWriter, r *http.Request) {
	var in map[string]any
	json.NewDecoder(r.Body).Decode(&in)
	action, _ := in["action"].(string)
	arr := s.getJSONSetting("api_keys", []any{}).([]any)
	if action == "create" {
		// A key created with a malformed allowed_models would be unenforceable:
		// parseVirtualKeyPolicy only reads []any of strings, so a bad shape
		// silently means "all models permitted". Reject it at the door instead.
		if raw, present := in["allowed_models"]; present && raw != nil {
			cleaned, err := normalizeAllowedModels(raw)
			if err != nil {
				writeJSONStatus(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
				return
			}
			in["allowed_models"] = cleaned
		}
		rawKey := "sk-lintasan-" + strings.ReplaceAll(uuid.New().String(), "-", "")
		in["id"] = uuid.New().String()
		in["key"] = rawKey
		in["key_hash"] = hashAPIKey(rawKey)
		in["created_at"] = time.Now().Format(time.RFC3339)
		arr = append(arr, in)
		s.setJSONSetting("api_keys", arr)
		writeJSON(w, in)
		return
	}
	writeJSON(w, map[string]any{"status": "ok"})
}

func (s *Server) handleLoadBalancer(w http.ResponseWriter, r *http.Request) {
	v, _ := s.db.GetSetting("lb_strategy")
	if v == "" {
		v = "priority"
	}
	writeData(w, map[string]any{"strategy": v})
}
func (s *Server) handleLoadBalancerAction(w http.ResponseWriter, r *http.Request) {
	var in map[string]string
	json.NewDecoder(r.Body).Decode(&in)
	if in["strategy"] == "" {
		writeJSON(w, map[string]any{"error": "strategy required"})
		return
	}
	s.db.SetSetting("lb_strategy", in["strategy"])
	writeJSON(w, map[string]any{"status": "updated"})
}
func (s *Server) handleAliases(w http.ResponseWriter, r *http.Request) {
	writeData(w, s.getJSONSetting("aliases", map[string]any{}))
}
func (s *Server) handleAliasesDelete(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.URL.Query().Get("id"))
	if id == "" {
		http.Error(w, `{"error":"id required"}`, http.StatusBadRequest)
		return
	}
	data := s.getJSONSetting("aliases", []any{})

	switch v := data.(type) {
	case []any:
		out := make([]any, 0, len(v))
		for _, item := range v {
			m, _ := item.(map[string]any)
			if m == nil {
				out = append(out, item)
				continue
			}
			matchID := fmt.Sprint(m["id"]) == id
			matchName := fmt.Sprint(m["name"]) == id || fmt.Sprint(m["alias"]) == id
			if matchID || matchName {
				continue
			}
			out = append(out, item)
		}
		s.setJSONSetting("aliases", out)

	case map[string]any:
		// support alias-as-key and alias-as-name
		if _, ok := v[id]; ok {
			delete(v, id)
		} else {
			for key, item := range v {
				m, _ := item.(map[string]any)
				if m != nil && (fmt.Sprint(m["name"]) == id || fmt.Sprint(m["alias"]) == id) {
					delete(v, key)
				}
			}
		}
		s.setJSONSetting("aliases", v)
	default:
		http.Error(w, `{"error":"aliases unsupported shape"}`, http.StatusBadRequest)
		return
	}
	s.audit("aliases.delete", "dashboard", id, map[string]any{})
	writeJSON(w, map[string]any{"id": id, "status": "deleted"})
}
func (s *Server) handleAliasesAction(w http.ResponseWriter, r *http.Request) {
	var in map[string]any
	json.NewDecoder(r.Body).Decode(&in)
	// Node dashboard posts the whole alias map: {alias: {model: "..."}}
	if _, hasAction := in["action"]; !hasAction {
		if name, _ := in["name"].(string); name != "" {
			existing := s.getJSONSetting("aliases", map[string]any{})
			switch v := existing.(type) {
			case []any:
				found := false
				for i, item := range v {
					m, _ := item.(map[string]any)
					if m != nil && (fmt.Sprint(m["name"]) == name || fmt.Sprint(m["id"]) == name) {
						for k, val := range in {
							m[k] = val
						}
						v[i] = m
						found = true
						break
					}
				}
				if !found {
					v = append(v, in)
				}
				s.setJSONSetting("aliases", v)
				s.audit("aliases.upsert", "dashboard", name, in)
				writeData(w, v)
				return
			case map[string]any:
				if _, ok := v[name]; !ok {
					v[name] = map[string]any{"model": fmt.Sprint(in["target"])}
				}
				s.setJSONSetting("aliases", v)
				s.audit("aliases.upsert", "dashboard", name, in)
				writeData(w, v)
				return
			default:
				s.setJSONSetting("aliases", []any{in})
				s.audit("aliases.upsert", "dashboard", name, in)
				writeData(w, []any{in})
				return
			}
		}
		s.setJSONSetting("aliases", in)
		s.audit("aliases.update", "dashboard", "aliases", in)
		writeData(w, in)
		return
	}
	aliases, _ := s.getJSONSetting("aliases", map[string]any{}).(map[string]any)
	action, _ := in["action"].(string)
	alias, _ := in["alias"].(string)
	if action == "delete" && alias != "" {
		delete(aliases, alias)
		s.setJSONSetting("aliases", aliases)
		s.audit("aliases.delete", "dashboard", alias, map[string]any{})
		writeJSON(w, map[string]any{"success": true})
		return
	}
	model, _ := in["model"].(string)
	if alias != "" && model != "" {
		aliases[alias] = map[string]any{"model": model}
		s.setJSONSetting("aliases", aliases)
		s.audit("aliases.create", "dashboard", alias, map[string]any{"model": model})
		writeData(w, aliases)
		return
	}
	writeJSON(w, map[string]any{"error": "alias and model required"})
}

func (s *Server) handlePlugins(w http.ResponseWriter, r *http.Request) {
	writeData(w, s.getJSONSetting("plugins", []any{}))
}
func (s *Server) handlePluginsAction(w http.ResponseWriter, r *http.Request) {
	var in map[string]any
	json.NewDecoder(r.Body).Decode(&in)
	arr := s.getJSONSetting("plugins", []any{}).([]any)
	action, _ := in["action"].(string)
	if action == "create" || action == "install" {
		in["id"] = uuid.New().String()
		in["enabled"] = true
		arr = append(arr, in)
		s.setJSONSetting("plugins", arr)
		writeJSON(w, map[string]any{"status": "created"})
		return
	}
	writeJSON(w, map[string]any{"status": "ok"})
}
func (s *Server) handlePluginStore(w http.ResponseWriter, r *http.Request) {
	writeData(w, []map[string]any{{"name": "Request Logger", "category": "observability", "author": "Lintasan", "version": "1.0.0", "description": "Log request metadata", "tags": []string{"logs", "debug"}}, {"name": "Rate Limiter", "category": "security", "author": "Lintasan", "version": "1.0.0", "description": "Basic per-key rate limits", "tags": []string{"rate-limit"}}, {"name": "Cost Guard", "category": "cost", "author": "Lintasan", "version": "1.0.0", "description": "Block expensive requests", "tags": []string{"cost"}}})
}
func (s *Server) handlePluginStoreAction(w http.ResponseWriter, r *http.Request) {
	s.handlePluginsAction(w, r)
}
func (s *Server) handlePluginGenerate(w http.ResponseWriter, r *http.Request) {
	var in map[string]any
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		writeJSONStatus(w, http.StatusBadRequest, map[string]any{"error": "invalid JSON"})
		return
	}
	prompt, _ := in["prompt"].(string)
	name, _ := in["name"].(string)
	if prompt == "" {
		writeJSONStatus(w, http.StatusBadRequest, map[string]any{"error": "prompt required"})
		return
	}
	if name == "" {
		// Derive a default name from the first line of the prompt so the
		// generated plugin isn't literally called "generated-plugin".
		name = "lintasan-plugin"
		if i := strings.IndexAny(prompt, "\n."); i > 0 && i < 60 {
			name = sanitizeName(prompt[:i])
		}
	}
	// Honest failure mode: if no model is configured, refuse to return a
	// fake template (the prior behavior) and tell the operator exactly
	// which setting to flip. The setting holds a combo or model alias
	// the operator picks (e.g. "gpt-4o-mini", "claude-haiku").
	modelAlias, _ := s.db.GetSetting("plugin_generator_model")
	if modelAlias == "" {
		writeJSONStatus(w, http.StatusServiceUnavailable, map[string]any{
			"error": "plugin generator not configured",
			"hint":  "set the `plugin_generator_model` setting to a combo or model alias (e.g. `gpt-4o-mini`, `claude-haiku`) and retry",
		})
		return
	}
	// Self-call the proxy on localhost with the master key. Reusing the
	// existing /v1/chat/completions endpoint keeps codegen symmetric with
	// how every other Lintasan client calls the gateway.
	host := "http://127.0.0.1:" + fmt.Sprint(s.cfg.Port)
	if s.cfg.Port == 0 {
		// Test mode (httptest): no bindable port, can't self-call.
		writeJSONStatus(w, http.StatusServiceUnavailable, map[string]any{
			"error": "plugin generator unavailable in test mode (no bindable port)",
		})
		return
	}
	masterKey, _ := s.db.GetSetting("master_key")
	if masterKey == "" {
		masterKey = s.cfg.MasterKey
	}
	if masterKey == "" {
		writeJSONStatus(w, http.StatusServiceUnavailable, map[string]any{
			"error": "plugin generator unavailable: no master key configured",
		})
		return
	}
	systemPrompt := "You generate Lintasan gateway plugins. A plugin is a JavaScript module with the shape: export default async function plugin(ctx) { ... return ctx.next(); }. Return ONLY the JavaScript source code, no markdown fences, no prose."
	body, _ := json.Marshal(map[string]any{
		"model": modelAlias, "stream": false, "max_tokens": 2000,
		"messages": []map[string]string{{"role": "system", "content": systemPrompt}, {"role": "user", "content": prompt}},
	})
	req, _ := http.NewRequest("POST", host+"/v1/chat/completions", strings.NewReader(string(body)))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+masterKey)
	client := &http.Client{Timeout: 30 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		writeJSONStatus(w, http.StatusBadGateway, map[string]any{"error": "upstream call failed: " + err.Error()})
		return
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode >= 400 {
		writeJSONStatus(w, resp.StatusCode, map[string]any{"error": "upstream returned " + resp.Status, "body": string(raw)})
		return
	}
	var parsed struct {
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
		Model string `json:"model"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		writeJSONStatus(w, http.StatusBadGateway, map[string]any{"error": "upstream response not parseable: " + err.Error()})
		return
	}
	if len(parsed.Choices) == 0 {
		writeJSONStatus(w, http.StatusBadGateway, map[string]any{"error": "upstream returned no choices"})
		return
	}
	code := stripCodeFences(strings.TrimSpace(parsed.Choices[0].Message.Content))
	s.audit("plugin.generate", "dashboard", name, map[string]any{"model": parsed.Model, "bytes": len(code)})
	writeJSON(w, map[string]any{"name": name, "code": code, "model": parsed.Model})
}

// stripCodeFences removes leading/trailing ``` fences if a model returns
// them despite the system prompt telling it not to.
func stripCodeFences(s string) string {
	s = strings.TrimSpace(s)
	if strings.HasPrefix(s, "```") {
		if i := strings.Index(s, "\n"); i >= 0 {
			s = s[i+1:]
		}
		if strings.HasSuffix(s, "```") {
			s = s[:len(s)-3]
		}
	}
	return strings.TrimSpace(s)
}

// sanitizeName produces a short identifier-safe plugin name from arbitrary
// text: lowercased, non-[a-z0-9-_] replaced with '-', capped at 40 chars.
func sanitizeName(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	out := make([]byte, 0, len(s))
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c >= 'a' && c <= 'z', c >= '0' && c <= '9', c == '-', c == '_':
			out = append(out, c)
		default:
			out = append(out, '-')
		}
		if len(out) >= 40 {
			break
		}
	}
	n := strings.Trim(string(out), "-")
	if n == "" {
		return "lintasan-plugin"
	}
	return n
}

func (s *Server) handleTeams(w http.ResponseWriter, r *http.Request) {
	writeData(w, s.getJSONSetting("teams", []any{}))
}
func (s *Server) handleTeamsAction(w http.ResponseWriter, r *http.Request) {
	var in map[string]any
	json.NewDecoder(r.Body).Decode(&in)
	arr := s.getJSONSetting("teams", []any{}).([]any)
	if in["action"] == "create" || in["name"] != nil {
		in["id"] = uuid.New().String()
		in["members"] = []any{}
		arr = append(arr, in)
		s.setJSONSetting("teams", arr)
		writeJSON(w, map[string]any{"status": "created"})
		return
	}
	writeJSON(w, map[string]any{"status": "ok"})
}
func (s *Server) handleUsers(w http.ResponseWriter, r *http.Request) {
	// Delegate to auth handler (JWT-based)
	if s.authHandler != nil {
		s.authHandler.HandleListUsers()(w, r)
	} else {
		writeData(w, s.getJSONSetting("users", []any{}))
	}
}

func (s *Server) handleUsersAction(w http.ResponseWriter, r *http.Request) {
	// Delegate to auth handler (JWT-based)
	if s.authHandler != nil {
		s.authHandler.HandleCreateUser()(w, r)
	} else {
		var in map[string]any
		json.NewDecoder(r.Body).Decode(&in)
		writeJSON(w, map[string]any{"status": "ok"})
	}
}
func (s *Server) handleWebhooks(w http.ResponseWriter, r *http.Request) {
	raw, _ := s.getJSONSetting("webhooks", map[string]any{"webhooks": []any{}, "history": []any{}}).(map[string]any)
	// Mask webhook signing secrets in GET responses so they are never leaked in cleartext.
	out := make(map[string]any, len(raw))
	for k, v := range raw {
		out[k] = v
	}
	if list, ok := raw["webhooks"].([]any); ok {
		maskedList := make([]any, 0, len(list))
		for _, item := range list {
			m, ok := item.(map[string]any)
			if !ok {
				maskedList = append(maskedList, item)
				continue
			}
			cp := make(map[string]any, len(m))
			for mk, mv := range m {
				cp[mk] = mv
			}
			if sec, _ := cp["secret"].(string); sec != "" {
				cp["secret"] = maskSecretValue(sec)
			}
			maskedList = append(maskedList, cp)
		}
		out["webhooks"] = maskedList
	}
	writeData(w, out)
}
func (s *Server) handleWebhooksAction(w http.ResponseWriter, r *http.Request) {
	var in map[string]any
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		writeJSONStatus(w, http.StatusBadRequest, map[string]any{"error": "invalid JSON"})
		return
	}
	data := s.getJSONSetting("webhooks", map[string]any{"webhooks": []any{}, "history": []any{}}).(map[string]any)
	arr := data["webhooks"].([]any)
	if in["action"] == "test" {
		s.deliverWebhooks("test", map[string]any{"message": "Lintasan test webhook", "time": time.Now()})
		writeJSON(w, map[string]any{"status": "test_sent"})
		return
	}
	// Create when the dashboard posts a webhook payload. The SvelteKit form
	// sends {url, events, secret} with no explicit action/name, so we treat the
	// presence of a url (or action=create / name) as a create intent.
	if in["action"] == "create" || in["name"] != nil || in["url"] != nil {
		if targetURL, _ := in["url"].(string); targetURL != "" {
			if _, err := netutil.ValidatePublicHTTPURL(targetURL); err != nil {
				writeJSONStatus(w, http.StatusBadRequest, map[string]any{"error": "invalid webhook url: " + err.Error()})
				return
			}
		}
		in["id"] = uuid.New().String()
		in["active"] = true
		arr = append(arr, in)
		data["webhooks"] = arr
		s.setJSONSetting("webhooks", data)
		s.syncWebhookToSQL(in)
		s.audit("webhook.create", "dashboard", fmt.Sprint(in["id"]), map[string]any{"url": in["url"]})
		writeData(w, in)
		return
	}
	writeJSON(w, map[string]any{"status": "ok"})
}

// syncWebhookToSQL reconciles dashboard settings["webhooks"] entries with the
// SQL webhooks table that s.proxy.wm reads on proxy request events.
func (s *Server) syncWebhookToSQL(wh map[string]any) {
	if s.proxy == nil || s.proxy.wm == nil || wh == nil {
		return
	}
	id := fmt.Sprint(wh["id"])
	endpoint, _ := wh["url"].(string)
	if id == "" || endpoint == "" {
		return
	}
	secret, _ := wh["secret"].(string)
	active := wh["active"] != false
	events := "request.success,request.error"
	switch ev := wh["events"].(type) {
	case string:
		if strings.TrimSpace(ev) != "" {
			events = ev
		}
	case []any:
		parts := make([]string, 0, len(ev))
		for _, e := range ev {
			if str := strings.TrimSpace(fmt.Sprint(e)); str != "" {
				parts = append(parts, str)
			}
		}
		if len(parts) > 0 {
			events = strings.Join(parts, ",")
		}
	}
	_ = s.proxy.wm.Register(webhook.Webhook{
		ID:       id,
		Endpoint: endpoint,
		Secret:   secret,
		Events:   events,
		Active:   active,
	})
}

func (s *Server) deleteWebhookFromSQL(id string) {
	if s.db == nil || id == "" {
		return
	}
	_, _ = s.db.Conn().Exec("DELETE FROM webhooks WHERE id = ?", id)
}

func (s *Server) syncAllWebhooksToSQL() {
	data, _ := s.getJSONSetting("webhooks", map[string]any{"webhooks": []any{}}).(map[string]any)
	arr, _ := data["webhooks"].([]any)
	for _, item := range arr {
		if m, ok := item.(map[string]any); ok {
			s.syncWebhookToSQL(m)
		}
	}
}

var webhookSafeHTTPClient = netutil.NewSafeHTTPClient(10 * time.Second)

func (s *Server) deliverWebhooks(event string, payload map[string]any) {
	data, _ := s.getJSONSetting("webhooks", map[string]any{"webhooks": []any{}}).(map[string]any)
	arr, _ := data["webhooks"].([]any)
	for _, item := range arr {
		wh, _ := item.(map[string]any)
		if wh == nil || wh["active"] == false {
			continue
		}
		targetURL, _ := wh["url"].(string)
		if targetURL == "" {
			continue
		}
		id := fmt.Sprint(wh["id"])
		secret, _ := wh["secret"].(string)
		s.deliverWebhookWithSecret(id, targetURL, secret, event, payload)
	}
}

func (s *Server) deliverWebhookWithSecret(id, targetURL, secret, event string, payload map[string]any) {
	body, _ := json.Marshal(map[string]any{"event": event, "payload": payload, "timestamp": time.Now().Format(time.RFC3339)})
	go func(webhookID, target, sec string, b []byte) {
		status := 0
		text := ""
		if _, err := netutil.ValidatePublicHTTPURL(target); err != nil {
			text = "blocked webhook URL: " + err.Error()
			s.db.Conn().Exec("INSERT INTO webhook_deliveries(id, webhook_id, event, status, response, created_at) VALUES(?,?,?,?,?,datetime('now', 'localtime'))", uuid.New().String(), webhookID, event, status, text)
			return
		}
		req, err := http.NewRequest("POST", target, bytes.NewReader(b))
		if err != nil {
			text = "invalid webhook request: " + err.Error()
			s.db.Conn().Exec("INSERT INTO webhook_deliveries(id, webhook_id, event, status, response, created_at) VALUES(?,?,?,?,?,datetime('now', 'localtime'))", uuid.New().String(), webhookID, event, status, text)
			return
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Webhook-Event", event)
		if sec != "" {
			mac := hmac.New(sha256.New, []byte(sec))
			mac.Write(b)
			req.Header.Set("X-Webhook-Signature", "sha256="+hex.EncodeToString(mac.Sum(nil)))
		}
		resp, err := webhookSafeHTTPClient.Do(req)
		if err != nil {
			text = err.Error()
		} else {
			status = resp.StatusCode
			rb, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
			text = string(rb)
			resp.Body.Close()
		}
		s.db.Conn().Exec("INSERT INTO webhook_deliveries(id, webhook_id, event, status, response, created_at) VALUES(?,?,?,?,?,datetime('now', 'localtime'))", uuid.New().String(), webhookID, event, status, text)
	}(id, targetURL, secret, body)
}

func zipBytes(files map[string][]byte) []byte {
	var b bytes.Buffer
	z := zip.NewWriter(&b)
	for n, d := range files {
		f, _ := z.Create(n)
		f.Write(d)
	}
	z.Close()
	return b.Bytes()
}

// --- Smart Routing config (dashboard) ---
// GET  /api/smart-routing  → current ML-routing / cost / quota config
// POST /api/smart-routing  → save config, then live-reload proxy in-memory state

func (s *Server) handleSmartRouting(w http.ResponseWriter, r *http.Request) {
	get := func(k, def string) string {
		v, _ := s.db.GetSetting(k)
		if v == "" {
			return def
		}
		return v
	}
	var quotaLimits any = map[string]any{}
	if raw, _ := s.db.GetSetting("quota_limits"); raw != "" {
		json.Unmarshal([]byte(raw), &quotaLimits)
	}
	writeData(w, map[string]any{
		"ml_router_enabled":         get("ml_router_enabled", "false") == "true",
		"ml_router_cheap_model":     get("ml_router_cheap_model", "gpt-4o-mini"),
		"ml_router_expensive_model": get("ml_router_expensive_model", "gpt-4o"),
		"ml_router_threshold":       get("ml_router_threshold", "0.5"),
		"cost_quality_floor":        get("cost_quality_floor", "0.3"),
		"cost_expensive_anchor":     get("cost_expensive_anchor", "0.02"),
		"quota_limits":              quotaLimits,
	})
}

func (s *Server) handleSmartRoutingAction(w http.ResponseWriter, r *http.Request) {
	var in map[string]any
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		http.Error(w, `{"error":"invalid JSON"}`, http.StatusBadRequest)
		return
	}
	// String/bool/number scalar settings.
	setStr := func(k string) {
		if v, ok := in[k]; ok {
			switch t := v.(type) {
			case string:
				s.db.SetSetting(k, t)
			case bool:
				if t {
					s.db.SetSetting(k, "true")
				} else {
					s.db.SetSetting(k, "false")
				}
			case float64:
				s.db.SetSetting(k, strconv.FormatFloat(t, 'g', -1, 64))
			}
		}
	}
	setStr("ml_router_enabled")
	setStr("ml_router_cheap_model")
	setStr("ml_router_expensive_model")
	setStr("ml_router_threshold")
	setStr("cost_quality_floor")
	setStr("cost_expensive_anchor")
	// quota_limits is a JSON object stored verbatim.
	if v, ok := in["quota_limits"]; ok {
		if b, err := json.Marshal(v); err == nil {
			s.db.SetSetting("quota_limits", string(b))
		}
	}
	// Live-reload proxy in-memory state so changes apply without a restart.
	if s.proxy != nil {
		s.proxy.ReloadSmartRoutingConfig()
	}
	writeJSON(w, map[string]any{"status": "updated"})
}
