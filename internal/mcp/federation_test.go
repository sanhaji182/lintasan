package mcp

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestMCPFederation_DiscoverRBACAndProxyCall(t *testing.T) {
	// Fake remote upstream MCP server
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Upstream-Key") != "secret-123" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		var req Request
		_ = json.NewDecoder(r.Body).Decode(&req)
		w.Header().Set("Content-Type", "application/json")
		switch req.Method {
		case "tools/list":
			_ = json.NewEncoder(w).Encode(Response{
				JSONRPC: "2.0",
				ID:      req.ID,
				Result: map[string]any{
					"tools": []Tool{
						{Name: "search_issues", Description: "Search GitHub issues"},
						{Name: "delete_repo", Description: "Dangerous delete"},
					},
				},
			})
		case "tools/call":
			var p struct {
				Name      string         `json:"name"`
				Arguments map[string]any `json:"arguments"`
			}
			_ = json.Unmarshal(req.Params, &p)
			_ = json.NewEncoder(w).Encode(Response{
				JSONRPC: "2.0",
				ID:      req.ID,
				Result:  map[string]any{"tool": p.Name, "q": p.Arguments["q"]},
			})
		}
	}))
	defer upstream.Close()

	srv := NewServer("lintasan", "test")
	srv.Upstreams().SetHTTPClient(upstream.Client())
	if err := srv.Upstreams().Register(UpstreamServer{
		ID:           "gh-1",
		Name:         "github",
		URL:          upstream.URL,
		AuthHeader:   "X-Upstream-Key",
		AuthValue:    "secret-123",
		AllowedTools: []string{"search_*"},
		Enabled:      true,
	}); err != nil {
		t.Fatalf("register upstream: %v", err)
	}

	// 1. tools/list should expose github.search_issues and hide github.delete_repo
	listResp := srv.HandleJSONRPC(&Request{JSONRPC: "2.0", ID: 1, Method: "tools/list"})
	resMap := listResp.Result.(map[string]any)
	tools := resMap["tools"].([]Tool)
	foundAllowed := false
	for _, tool := range tools {
		if tool.Name == "github.search_issues" {
			foundAllowed = true
		}
		if tool.Name == "github.delete_repo" {
			t.Fatal("RBAC violation: delete_repo should have been filtered out")
		}
	}
	if !foundAllowed {
		t.Fatalf("expected github.search_issues in federated tools list, got %+v", tools)
	}

	// 2. Calling allowed federated tool proxies to upstream
	callParams, _ := json.Marshal(map[string]any{
		"name":      "github.search_issues",
		"arguments": map[string]any{"q": "bug"},
	})
	callResp := srv.HandleJSONRPC(&Request{JSONRPC: "2.0", ID: 2, Method: "tools/call", Params: callParams})
	if callResp.Error != nil {
		t.Fatalf("unexpected RPC error: %+v", callResp.Error)
	}

	// 3. Calling disallowed federated tool is blocked by RBAC
	blockedParams, _ := json.Marshal(map[string]any{
		"name":      "github.delete_repo",
		"arguments": map[string]any{},
	})
	blockedResp := srv.HandleJSONRPC(&Request{JSONRPC: "2.0", ID: 3, Method: "tools/call", Params: blockedParams})
	resObj, _ := blockedResp.Result.(map[string]any)
	if resObj["isError"] != true {
		t.Fatalf("expected isError=true for RBAC-blocked tool, got %+v", blockedResp)
	}

	// 4. Protocol 2025-03-26 negotiation
	initParams, _ := json.Marshal(map[string]any{"protocolVersion": "2025-03-26"})
	initResp := srv.HandleJSONRPC(&Request{JSONRPC: "2.0", ID: 4, Method: "initialize", Params: initParams})
	if initResp.Result.(map[string]any)["protocolVersion"] != "2025-03-26" {
		t.Fatalf("expected 2025-03-26 protocol negotiation, got %+v", initResp.Result)
	}
}
