package server

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"

	"github.com/google/uuid"
	"github.com/sanhaji182/lintasan-go/internal/mcp"
	"github.com/sanhaji182/lintasan-go/internal/netutil"
	"github.com/sanhaji182/lintasan-go/internal/translator"
)

// handleMCPTools returns the live list of tools registered on s.mcpServer.
func (s *Server) handleMCPTools(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	if s.mcpServer == nil {
		json.NewEncoder(w).Encode(map[string]any{"tools": []any{}, "total": 0})
		return
	}
	registered := s.mcpServer.RegisteredTools()
	tools := make([]map[string]any, 0, len(registered))
	for _, t := range registered {
		tools = append(tools, map[string]any{
			"name":        t.Name,
			"description": t.Description,
			"inputSchema": t.InputSchema,
		})
	}
	json.NewEncoder(w).Encode(map[string]any{
		"tools": tools,
		"total": len(tools),
	})
}

// hydrateMCPUpstreams loads persisted federated MCP upstreams from settings on boot.
func (s *Server) hydrateMCPUpstreams() {
	if s.mcpServer == nil || s.db == nil {
		return
	}
	raw, err := s.db.GetSetting("mcp_upstreams")
	if err != nil || strings.TrimSpace(raw) == "" {
		return
	}
	var list []mcp.UpstreamServer
	if json.Unmarshal([]byte(raw), &list) != nil {
		return
	}
	for _, u := range list {
		_ = s.mcpServer.Upstreams().Register(u)
	}
}

func (s *Server) handleMCPUpstreamsList(w http.ResponseWriter, r *http.Request) {
	if s.mcpServer == nil {
		writeData(w, []any{})
		return
	}
	writeData(w, s.mcpServer.Upstreams().List())
}

func (s *Server) handleMCPUpstreamsCreate(w http.ResponseWriter, r *http.Request) {
	if s.mcpServer == nil {
		writeJSONStatus(w, http.StatusServiceUnavailable, map[string]any{"error": "mcp server unavailable"})
		return
	}
	var in mcp.UpstreamServer
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		writeJSONStatus(w, http.StatusBadRequest, map[string]any{"error": "invalid JSON"})
		return
	}
	if _, err := netutil.ValidatePublicHTTPURL(in.URL); err != nil {
		writeJSONStatus(w, http.StatusBadRequest, map[string]any{"error": "invalid upstream url: " + err.Error()})
		return
	}
	if strings.TrimSpace(in.ID) == "" {
		in.ID = uuid.New().String()
	}
	if !in.Enabled {
		in.Enabled = true
	}
	if err := s.mcpServer.Upstreams().Register(in); err != nil {
		writeJSONStatus(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}

	// Persist full list (including auth values) in settings["mcp_upstreams"].
	var list []mcp.UpstreamServer
	if raw, err := s.db.GetSetting("mcp_upstreams"); err == nil && raw != "" {
		_ = json.Unmarshal([]byte(raw), &list)
	}
	replaced := false
	for i := range list {
		if list[i].ID == in.ID {
			list[i] = in
			replaced = true
			break
		}
	}
	if !replaced {
		list = append(list, in)
	}
	s.setJSONSetting("mcp_upstreams", list)
	s.audit("mcp.upstream.upsert", "dashboard", in.ID, map[string]any{"name": in.Name, "url": in.URL})

	if in.AuthValue != "" {
		in.AuthValue = "***"
	}
	writeData(w, in)
}

func (s *Server) handleMCPUpstreamsDelete(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if s.mcpServer == nil || id == "" {
		writeJSONStatus(w, http.StatusBadRequest, map[string]any{"error": "id is required"})
		return
	}
	removed := s.mcpServer.Upstreams().Remove(id)
	var list []mcp.UpstreamServer
	if raw, err := s.db.GetSetting("mcp_upstreams"); err == nil && raw != "" {
		_ = json.Unmarshal([]byte(raw), &list)
	}
	out := make([]mcp.UpstreamServer, 0, len(list))
	for _, u := range list {
		if u.ID == id {
			removed = true
			continue
		}
		out = append(out, u)
	}
	if !removed {
		writeJSONStatus(w, http.StatusNotFound, map[string]any{"error": "upstream not found"})
		return
	}
	s.setJSONSetting("mcp_upstreams", out)
	s.audit("mcp.upstream.delete", "dashboard", id, nil)
	writeJSON(w, map[string]any{"id": id, "status": "deleted"})
}

// handleSavingsSummary returns real cost savings summary from cost_savings and request_logs.
func (s *Server) handleSavingsSummary(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")

	var totalRequests, cachedRequests int
	var totalTokens int64
	_ = s.db.Conn().QueryRow(
		"SELECT COUNT(*), COALESCE(SUM(cached), 0), COALESCE(SUM(input_tokens + output_tokens), 0) FROM request_logs",
	).Scan(&totalRequests, &cachedRequests, &totalTokens)

	breakdown := map[string]float64{
		"compression": 0,
		"routing":     0,
		"cache":       0,
		"free_tier":   0,
	}
	var totalSavings float64
	if rows, err := s.db.Conn().Query(
		"SELECT category, COALESCE(SUM(savings_usd), 0) FROM cost_savings GROUP BY category",
	); err == nil {
		defer rows.Close()
		for rows.Next() {
			var cat string
			var usd float64
			if rows.Scan(&cat, &usd) == nil {
				if cat == "free" {
					cat = "free_tier"
				}
				breakdown[cat] += usd
				totalSavings += usd
			}
		}
	}

	json.NewEncoder(w).Encode(map[string]any{
		"total_savings":   totalSavings,
		"total_requests":  totalRequests,
		"cached_requests": cachedRequests,
		"total_tokens":    totalTokens,
		"breakdown":       breakdown,
	})
}

// handleSavingsHistory returns daily cost savings history from cost_savings (with request_logs volume).
func (s *Server) handleSavingsHistory(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")

	byDate := map[string]map[string]any{}
	savingsDayExpr := sqlDateInDashboardTZ("created_at")
	if rows, err := s.db.Conn().Query(`
		SELECT ` + savingsDayExpr + ` as d, COUNT(*) as requests, COALESCE(SUM(input_tokens + output_tokens), 0) as tokens
		FROM request_logs
		GROUP BY ` + savingsDayExpr + `
		ORDER BY d DESC
		LIMIT 30
	`); err == nil {
		for rows.Next() {
			var date string
			var requests int
			var tokens int64
			if rows.Scan(&date, &requests, &tokens) == nil && date != "" {
				byDate[date] = map[string]any{
					"date":     date,
					"requests": requests,
					"tokens":   tokens,
					"savings":  0.0,
				}
			}
		}
		rows.Close()
	}

	if rows, err := s.db.Conn().Query(`
		SELECT date(timestamp) as d, COALESCE(SUM(savings_usd), 0)
		FROM cost_savings
		GROUP BY date(timestamp)
		ORDER BY d DESC
		LIMIT 30
	`); err == nil {
		for rows.Next() {
			var date string
			var savings float64
			if rows.Scan(&date, &savings) == nil && date != "" {
				if entry, ok := byDate[date]; ok {
					entry["savings"] = savings
				} else {
					byDate[date] = map[string]any{
						"date":     date,
						"requests": 0,
						"tokens":   0,
						"savings":  savings,
					}
				}
			}
		}
		rows.Close()
	}

	history := make([]map[string]any, 0, len(byDate))
	for _, entry := range byDate {
		history = append(history, entry)
	}
	// Sort descending by date string (YYYY-MM-DD)
	for i := 0; i < len(history); i++ {
		for j := i + 1; j < len(history); j++ {
			if history[i]["date"].(string) < history[j]["date"].(string) {
				history[i], history[j] = history[j], history[i]
			}
		}
	}

	json.NewEncoder(w).Encode(map[string]any{"history": history})
}

// handleTranslate translates between API formats
func (s *Server) handleTranslate(w http.ResponseWriter, r *http.Request) {
	if r.Method != "POST" {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	body, err := io.ReadAll(r.Body)
	if err != nil {
		http.Error(w, "Bad request", http.StatusBadRequest)
		return
	}

	// Get target format from query
	targetFormat := r.URL.Query().Get("to")
	if targetFormat == "" {
		targetFormat = "openai"
	}

	// Detect source format
	srcFormat := translator.DetectFormat(body)

	// Translate
	result, err := translator.Translate(body, srcFormat, translator.Format(targetFormat), false)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	w.Write(result)
}

// handleTranslateFormats returns supported formats
func (s *Server) handleTranslateFormats(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]any{
		"formats":     []string{"openai", "anthropic", "gemini", "cohere", "mistral"},
		"auto_detect": true,
	})
}
