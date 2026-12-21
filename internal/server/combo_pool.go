package server

import (
	"fmt"
	"os"

	"github.com/sanhaji182/lintasan-go/internal/combo"
	"github.com/sanhaji182/lintasan-go/internal/provider"
)

// combo_pool.go — the "*" (pool) entry in a combo.
//
// WHY. Combo entries pin a model NAME. Upstream providers rename and retire
// models on their own schedule (Baruna served 28 different model ids in one day
// and has since dropped 12 of them), so a combo that lists
// deepseek-v4-1-flash-1017 keeps resolving to a name that no longer exists and
// the operator has to hand-edit the routing every time the catalogue turns
// over. A pool entry says "whatever this provider is currently serving":
//
//	{"model": "*", "provider_id": "provider:openai:https://baruna.dev/v1/chat/completions"}
//
// EXPANSION RULES
//
//   - The candidate set is the connection's SELECTED models (see
//     selectedModelsFor), so connection_model_prefs.enabled is the allowlist.
//     Only models the operator enabled are ever expanded; an upstream model
//     that appears later is NOT picked up automatically while an explicit
//     selection exists. That is the whole point: a provider advertising 20
//     models of mixed quality contributes only the chosen ones.
//   - No explicit selection → every active model on the connection, same as
//     the auto lanes.
//   - Candidates are ranked with the same combo.RankModels used by auto/*
//     (per-model health, latency, context, cost, rank_boost, quality_override),
//     so a model that was retired upstream is ranked last instead of being sent
//     a guaranteed 404.
//   - The entry must be scoped: provider_id or connection_id. An unscoped "*"
//     would silently widen a combo to the entire fleet, which is a blast radius
//     nobody asked for; such an entry is skipped with a stderr diagnostic.
func (p *ProxyHandler) expandPoolEntry(connID, providerID string, connectionIDs []string) []autoCandidate {
	scoped := connID != "" || providerID != "" || len(connectionIDs) > 0
	if !scoped {
		fmt.Fprintf(os.Stderr,
			"[combo-pool] skipping unscoped \"*\" entry: set provider_id or connection_id so the pool cannot widen beyond one upstream\n")
		return nil
	}

	conns := p.poolConnections(connID, providerID, connectionIDs)
	if len(conns) == 0 {
		return nil
	}

	out := make([]autoCandidate, 0, len(conns)*4)
	for _, c := range conns {
		models := p.selectedModelsFor(c.ID)
		if len(models) == 0 {
			// Same safety valve as buildAutoCandidates: an explicit selection
			// that resolves to nothing must not blackhole a live provider.
			models = p.allActiveModelsFor(c.ID)
		}
		for _, m := range models {
			cc := c
			p.applyConnectionAuth(&cc)
			cc.TargetModel = m.ModelID

			boost, override := p.modelRankTuning(c.ID, m.ModelID)
			out = append(out, autoCandidate{
				conn:    &cc,
				model:   m.ModelID,
				health:  p.autoModelHealth(c.ID, m.ModelID),
				ctx:     m.ContextWindow,
				price:   m.PriceFactor,
				boost:   boost,
				quality: override,
			})
		}
	}
	if len(out) == 0 {
		return nil
	}

	ranked := combo.RankModels(toRankCandidates(out), p.rankWeights())
	byKey := make(map[string]autoCandidate, len(out))
	for _, ac := range out {
		byKey[ac.key()] = ac
	}
	ordered := make([]autoCandidate, 0, len(ranked))
	for _, mc := range ranked {
		if ac, ok := byKey[autoCandidateKey(mc.ConnectionID, mc.ModelID)]; ok {
			ordered = append(ordered, ac)
		}
	}
	// RankModels returns every input, but never depend on that for a
	// fail-closed path: keep anything it dropped at the end rather than lose a
	// live candidate.
	if len(ordered) != len(out) {
		seen := make(map[string]bool, len(ordered))
		for _, ac := range ordered {
			seen[ac.key()] = true
		}
		for _, ac := range out {
			if !seen[ac.key()] {
				ordered = append(ordered, ac)
			}
		}
	}
	return ordered
}

// poolConnections resolves the entry's scope to active connections. A pinned
// connection id wins over provider_id, matching the precedence resolveCombo
// already uses for model entries.
func (p *ProxyHandler) poolConnections(connID, providerID string, connectionIDs []string) []Connection {
	rows, err := p.db.Conn().Query(`SELECT id, name, base_url, api_key, COALESCE(oauth_provider,''),
	       format, chat_path, auth_header, auth_prefix, is_active, priority, COALESCE(pool_id,'')
	  FROM connections
	 WHERE is_active = 1
	 ORDER BY priority DESC, id`)
	if err != nil {
		fmt.Fprintf(os.Stderr, "[combo-pool] query connections: %v\n", err)
		return nil
	}
	var all []Connection
	for rows.Next() {
		var c Connection
		if rows.Scan(&c.ID, &c.Name, &c.BaseURL, &c.APIKey, &c.OAuthProvider, &c.Format,
			&c.ChatPath, &c.AuthHeader, &c.AuthPrefix, &c.IsActive, &c.Priority, &c.PoolID) != nil {
			continue
		}
		all = append(all, c)
	}
	rows.Close() // before any per-connection query: SQLite runs MaxOpenConns(1)

	var pinned map[string]bool
	switch {
	case connID != "":
		pinned = map[string]bool{connID: true}
	case len(connectionIDs) > 0:
		pinned = make(map[string]bool, len(connectionIDs))
		for _, id := range connectionIDs {
			pinned[id] = true
		}
	}

	var out []Connection
	for _, c := range all {
		if pinned != nil {
			if pinned[c.ID] {
				out = append(out, c)
			}
			continue
		}
		if providerID != "" &&
			provider.RoutingPoolIdentity(c.Format, c.BaseURL, c.ChatPath, c.PoolID) != providerID {
			continue
		}
		out = append(out, c)
	}
	return out
}
