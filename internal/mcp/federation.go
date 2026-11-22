package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/sanhaji182/lintasan-go/internal/netutil"
)

// UpstreamServer describes a remote HTTP JSON-RPC MCP server federated behind
// Lintasan's single /mcp gateway endpoint.
type UpstreamServer struct {
	ID           string   `json:"id"`
	Name         string   `json:"name"`
	URL          string   `json:"url"`
	AuthHeader   string   `json:"auth_header,omitempty"` // e.g. "Authorization"
	AuthValue    string   `json:"auth_value,omitempty"`  // e.g. "Bearer ..."
	AllowedTools []string `json:"allowed_tools,omitempty"`
	Enabled      bool     `json:"enabled"`
	TimeoutSec   int      `json:"timeout_sec,omitempty"`
}

type cachedUpstreamTools struct {
	tools     []Tool
	fetchedAt time.Time
}

// UpstreamRegistry manages federated remote MCP servers, caches discovered tool
// catalogs with a 60s TTL, enforces per-upstream tool RBAC allowlists, and
// proxies tools/call JSON-RPC requests safely.
type UpstreamRegistry struct {
	mu       sync.RWMutex
	servers  map[string]UpstreamServer // keyed by ID
	byName   map[string]string         // normalized Name -> ID
	cache    map[string]cachedUpstreamTools
	cacheTTL time.Duration
	client   *http.Client
}

// NewUpstreamRegistry builds a federated registry using an SSRF-safe HTTP client.
func NewUpstreamRegistry() *UpstreamRegistry {
	return &UpstreamRegistry{
		servers:  make(map[string]UpstreamServer),
		byName:   make(map[string]string),
		cache:    make(map[string]cachedUpstreamTools),
		cacheTTL: 60 * time.Second,
		client:   netutil.NewSafeHTTPClient(15 * time.Second),
	}
}

// SetHTTPClient overrides the HTTP client (intended for tests with httptest).
func (r *UpstreamRegistry) SetHTTPClient(c *http.Client) {
	r.mu.Lock()
	r.client = c
	r.mu.Unlock()
}

// Register adds or updates an upstream MCP server.
func (r *UpstreamRegistry) Register(u UpstreamServer) error {
	u.ID = strings.TrimSpace(u.ID)
	u.Name = strings.ToLower(strings.TrimSpace(u.Name))
	u.URL = strings.TrimSpace(u.URL)
	if u.ID == "" || u.Name == "" || u.URL == "" {
		return fmt.Errorf("id, name, and url are required")
	}
	if strings.ContainsAny(u.Name, ". /") {
		return fmt.Errorf("upstream name %q must not contain dots, slashes, or spaces", u.Name)
	}
	if u.TimeoutSec <= 0 {
		u.TimeoutSec = 15
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if prev, ok := r.servers[u.ID]; ok && prev.Name != u.Name {
		delete(r.byName, prev.Name)
	}
	r.servers[u.ID] = u
	r.byName[u.Name] = u.ID
	delete(r.cache, u.ID)
	return nil
}

// Remove deletes an upstream MCP server by ID.
func (r *UpstreamRegistry) Remove(id string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	u, ok := r.servers[id]
	if !ok {
		return false
	}
	delete(r.servers, id)
	delete(r.byName, u.Name)
	delete(r.cache, id)
	return true
}

// List returns all registered upstreams with auth values redacted.
func (r *UpstreamRegistry) List() []UpstreamServer {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]UpstreamServer, 0, len(r.servers))
	for _, u := range r.servers {
		if u.AuthValue != "" {
			u.AuthValue = "***"
		}
		out = append(out, u)
	}
	return out
}

func allowsUpstreamTool(allowed []string, toolName string) bool {
	if len(allowed) == 0 {
		return true
	}
	for _, a := range allowed {
		a = strings.TrimSpace(a)
		if a == "*" || a == toolName {
			return true
		}
		if strings.HasSuffix(a, "*") && strings.HasPrefix(toolName, strings.TrimSuffix(a, "*")) {
			return true
		}
	}
	return false
}

// DiscoverTools aggregates tools from all enabled upstreams, prefixing each
// tool name as "<upstream_name>.<tool_name>" and applying per-upstream RBAC.
func (r *UpstreamRegistry) DiscoverTools(ctx context.Context) []Tool {
	r.mu.RLock()
	enabled := make([]UpstreamServer, 0, len(r.servers))
	for _, u := range r.servers {
		if u.Enabled {
			enabled = append(enabled, u)
		}
	}
	client := r.client
	ttl := r.cacheTTL
	r.mu.RUnlock()

	var aggregated []Tool
	for _, u := range enabled {
		r.mu.RLock()
		cached, ok := r.cache[u.ID]
		r.mu.RUnlock()
		if ok && time.Since(cached.fetchedAt) < ttl {
			aggregated = append(aggregated, cached.tools...)
			continue
		}

		tools, err := fetchUpstreamTools(ctx, client, u)
		if err != nil {
			continue
		}
		filtered := make([]Tool, 0, len(tools))
		for _, t := range tools {
			if !allowsUpstreamTool(u.AllowedTools, t.Name) {
				continue
			}
			t.Name = u.Name + "." + t.Name
			if t.Description != "" {
				t.Description = "[" + u.Name + "] " + t.Description
			}
			filtered = append(filtered, t)
		}

		r.mu.Lock()
		r.cache[u.ID] = cachedUpstreamTools{tools: filtered, fetchedAt: time.Now()}
		r.mu.Unlock()
		aggregated = append(aggregated, filtered...)
	}
	return aggregated
}

// CallTool proxies a namespaced tool call ("<upstream>.<tool>") to its owning
// upstream MCP server after verifying it is enabled and permitted by RBAC.
// Returns (result, handled, err).
func (r *UpstreamRegistry) CallTool(ctx context.Context, namespacedName string, args map[string]any) (any, bool, error) {
	prefix, remoteTool, ok := strings.Cut(namespacedName, ".")
	if !ok || prefix == "" || remoteTool == "" {
		return nil, false, nil
	}

	r.mu.RLock()
	id, exists := r.byName[strings.ToLower(prefix)]
	var upstream UpstreamServer
	if exists {
		upstream = r.servers[id]
	}
	client := r.client
	r.mu.RUnlock()

	if !exists || !upstream.Enabled {
		return nil, false, nil
	}
	if !allowsUpstreamTool(upstream.AllowedTools, remoteTool) {
		return nil, true, fmt.Errorf("tool %q is not allowed on upstream %q", remoteTool, upstream.Name)
	}

	reqBody, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "tools/call",
		"params": map[string]any{
			"name":      remoteTool,
			"arguments": args,
		},
	})
	resp, err := doUpstreamJSONRPC(ctx, client, upstream, reqBody)
	if err != nil {
		return nil, true, err
	}
	if resp.Error != nil {
		return nil, true, fmt.Errorf("upstream mcp error (%d): %s", resp.Error.Code, resp.Error.Message)
	}
	return resp.Result, true, nil
}

func fetchUpstreamTools(ctx context.Context, client *http.Client, u UpstreamServer) ([]Tool, error) {
	reqBody, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "tools/list",
	})
	resp, err := doUpstreamJSONRPC(ctx, client, u, reqBody)
	if err != nil {
		return nil, err
	}
	if resp.Error != nil {
		return nil, fmt.Errorf("upstream tools/list error: %s", resp.Error.Message)
	}
	raw, _ := json.Marshal(resp.Result)
	var parsed struct {
		Tools []Tool `json:"tools"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return nil, err
	}
	return parsed.Tools, nil
}

func doUpstreamJSONRPC(ctx context.Context, client *http.Client, u UpstreamServer, body []byte) (*Response, error) {
	timeout := time.Duration(u.TimeoutSec) * time.Second
	if timeout <= 0 {
		timeout = 15 * time.Second
	}
	reqCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, u.URL, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	if u.AuthHeader != "" && u.AuthValue != "" {
		req.Header.Set(u.AuthHeader, u.AuthValue)
	}

	httpResp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer httpResp.Body.Close()

	respBytes, err := io.ReadAll(io.LimitReader(httpResp.Body, 4<<20))
	if err != nil {
		return nil, err
	}
	if httpResp.StatusCode >= 400 {
		return nil, fmt.Errorf("upstream HTTP %d: %s", httpResp.StatusCode, strings.TrimSpace(string(respBytes)))
	}
	var rpcResp Response
	if err := json.Unmarshal(respBytes, &rpcResp); err != nil {
		return nil, fmt.Errorf("invalid upstream JSON-RPC response: %w", err)
	}
	return &rpcResp, nil
}
