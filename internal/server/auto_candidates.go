package server

import (
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/sanhaji182/lintasan-go/internal/combo"
)

// auto_candidates.go — the connection × model candidate set behind the `auto*`
// aliases.
//
// THE DEFECT THIS FILE EXISTS TO REMOVE. buildAutoProviders used to select a
// model with
//
//	(SELECT m.model_id FROM discovered_models m
//	  WHERE m.connection_id = c.id AND m.is_active = 1
//	  ORDER BY m.model_id LIMIT 1)
//
// so a provider advertising 28 models (Baruna in production) contributed exactly
// ONE model to auto-routing — and it was the alphabetically first one, not the
// best, not the healthiest, not the one the user selected. `auto` could therefore
// only ever send "deepseek-…" upstream no matter what else the provider served.
//
// TWO INDEPENDENT AXES ARE BEING FIXED, and they must not be confused:
//
//  1. WIDTH (Task 5) — every selected model on every active connection becomes
//     its own candidate, so the request loop can actually reach it.
//  2. ATTRIBUTION (Task 6) — each candidate carries ITS OWN model id, and the
//     request loop overrides the outbound model per attempt. Without this,
//     widening the candidate list would send connection A's model name to
//     connection B: a silent wrong-model regression, worse than the original bug.
//
// INVARIANTS THAT ARE LOAD-BEARING HERE:
//
//   - Never drop every candidate of a healthy connection. If a connection is
//     active but its selection resolves to nothing (all pref rows disabled by a
//     bad write, a stale row pointing at renamed models), we fall back to its
//     full active set and say so on stderr. An empty candidate list is a
//     blackhole: the request loop has nothing to try and the operator sees a 404
//     "no route" for a provider that is demonstrably alive.
//   - Never blackhole a model on the strength of health. Dead models are ranked
//     LAST by combo.RankModels but never removed, so a total outage still
//     produces a real upstream error instead of "no providers".
//   - Rank order is deterministic and independent of input order (combo.RankModels
//     breaks ties by connection then model id).

// autoCandidateKeySep separates the connection id from the model id when a
// candidate needs a single string identity (combo.Provider.ID, dedupe sets).
// \x00 cannot appear in either field, so the key is unambiguous.
const autoCandidateKeySep = "\x00"

// autoCandidateKey builds the composite identity for one (connection, model) pair.
func autoCandidateKey(connID, modelID string) string {
	return connID + autoCandidateKeySep + modelID
}

// autoCandidate is one connection × model pair, ready for ranking and for the
// request loop.
//
// conn is a COPY owned by this candidate, with TargetModel set to model. That is
// the whole Task 6 mechanism: proxy.go already rewrites the outbound body from
// conn.TargetModel when it differs from the resolved model, so carrying the model
// on the candidate makes each attempt use its own model without changing any
// function signature in the retry loop.
type autoCandidate struct {
	conn   *Connection
	model  string
	health ModelHealth
	ctx    int64
	price  float64
	boost  float64
	// quality is the operator's hand-tuned smartness score, nil when unset.
	// Carried as a pointer all the way into combo.ModelCandidate so 0.0 stays
	// distinguishable from "no override".
	quality *float64
}

// key returns the composite identity of the candidate.
func (ac autoCandidate) key() string { return autoCandidateKey(ac.conn.ID, ac.model) }

// ─── per-(connection, model) health, memoised ───────────────────────────────

// cachedModelHealth is one memoised liveness result.
type cachedModelHealth struct {
	health  ModelHealth
	fetched time.Time
}

// autoHealthCacheTTL is deliberately short. It exists to collapse the N queries
// ONE request makes for one connection's N models into N queries per TTL window,
// not to hide a model that just started failing. Five seconds is shorter than a
// human notices and longer than a burst of requests.
const autoHealthCacheTTL = 5 * time.Second

// autoModelHealth returns modelHealth(connID, modelID), memoised for
// autoHealthCacheTTL.
//
// WHY IT MATTERS: modelHealth runs two SQL statements. buildAutoCandidates calls
// it once per candidate, and a 28-model provider on a MaxOpenConns(1) SQLite
// handle means 56 serialised round-trips on the request path — per request. The
// cache is keyed on the pair, so a dead model stays dead for the window and a
// recovered one is re-measured on the next one.
func (p *ProxyHandler) autoModelHealth(connID, modelID string) ModelHealth {
	if p == nil {
		return ModelHealth{Alive: true, SuccessRate: modelHealthColdRate}
	}
	key := autoCandidateKey(connID, modelID)

	p.healthCacheMu.Lock()
	if p.healthCache != nil {
		if c, ok := p.healthCache[key]; ok && time.Since(c.fetched) < autoHealthCacheTTL {
			p.healthCacheMu.Unlock()
			return c.health
		}
	}
	p.healthCacheMu.Unlock()

	// Query OUTSIDE the lock: modelHealth touches the DB and must never run while
	// another goroutine is blocked waiting on this mutex.
	h := p.modelHealth(connID, modelID)

	p.healthCacheMu.Lock()
	if p.healthCache == nil {
		p.healthCache = make(map[string]cachedModelHealth)
	}
	// Opportunistic sweep: the map is small (connections × selected models) but
	// this runs forever in a long-lived process, so drop entries that can no
	// longer be served instead of growing without bound.
	if len(p.healthCache) > 512 {
		for k, v := range p.healthCache {
			if time.Since(v.fetched) >= autoHealthCacheTTL {
				delete(p.healthCache, k)
			}
		}
	}
	p.healthCache[key] = cachedModelHealth{health: h, fetched: time.Now()}
	p.healthCacheMu.Unlock()

	return h
}

// ─── ranking weights ────────────────────────────────────────────────────────

// autoRankWeightsSetting is the settings key holding a JSON combo.RankWeights.
// Read per request so the dashboard can retune the ranking without a rebuild.
const autoRankWeightsSetting = "auto_rank_weights"

// rankWeights reads the operator's ranking weights, falling back to the shipped
// defaults.
//
// Parse failures fall back rather than aborting: a malformed settings value must
// degrade to the tuned default, never to a zero-weighted (i.e. arbitrary) order.
func (p *ProxyHandler) rankWeights() combo.RankWeights {
	def := combo.DefaultRankWeights()
	if p == nil {
		return def
	}
	raw := strings.TrimSpace(p.getSetting(autoRankWeightsSetting, ""))
	if raw == "" {
		return def
	}
	var w combo.RankWeights
	if err := json.Unmarshal([]byte(raw), &w); err != nil {
		fmt.Fprintf(os.Stderr, "[auto-rank] ignoring malformed %s: %v\n", autoRankWeightsSetting, err)
		return def
	}
	// A field the operator omitted decodes as 0, which would silently delete that
	// axis. Only an explicitly complete object is honoured; anything less keeps
	// the default for the missing axes.
	if w.Smartness == 0 {
		w.Smartness = def.Smartness
	}
	if w.Health == 0 {
		w.Health = def.Health
	}
	if w.Latency == 0 {
		w.Latency = def.Latency
	}
	if w.Context == 0 {
		w.Context = def.Context
	}
	if w.Cost == 0 {
		w.Cost = def.Cost
	}
	if w.Uncensor == 0 {
		w.Uncensor = def.Uncensor
	}
	return w
}

// modeRankWeights adapts the base weights to an auto lane.
//
// The combo package already has mode weights for CONNECTION scoring
// (combo.ResolveAuto). Model ranking needs its own, because the axes are
// different: there is no quota or freshness per model. Each lane reallocates
// weight to the axis its name promises, using the operator's base weights for
// everything else so a dashboard retune still applies.
//
// Unknown modes (including bare "auto") get the base weights untouched.
func modeRankWeights(mode string, base combo.RankWeights) combo.RankWeights {
	switch combo.AutoMode(mode) {
	case combo.AutoModeFast:
		// Latency must be able to outrank smartness, otherwise "auto/fast"
		// silently behaves like "auto" — the exact kind of no-op alias the
		// existing combo lanes are tested against.
		base.Latency = 0.70
		base.Smartness = 0.30
	case combo.AutoModeCheap:
		// Same reasoning for price: cost-dominant or the lane is a lie.
		base.Cost = 0.60
		base.Smartness = 0.30
	case combo.AutoModeCoding:
		// Coding wants the model that actually serves; health dominates but
		// smartness stays a strong second (a healthy tiny model is not an answer).
		base.Health = 0.55
		base.Smartness = 0.40
	}
	return base
}

// ─── candidate construction ─────────────────────────────────────────────────

// buildAutoCandidates enumerates every selected model on every active
// connection, enriches each with per-model liveness, and returns them ranked
// best-first.
//
// Returns nil when there is nothing to route. That is not the same as "all
// candidates are dead" — dead candidates are still returned (ranked last) so the
// request loop surfaces a real upstream error.
func (p *ProxyHandler) buildAutoCandidates() []autoCandidate {
	return p.buildAutoCandidatesForMode(string(combo.AutoModeDefault))
}

// buildAutoCandidatesForMode is buildAutoCandidates with lane-specific weights.
func (p *ProxyHandler) buildAutoCandidatesForMode(mode string) []autoCandidate {
	if p == nil || p.db == nil || p.db.Conn() == nil {
		return nil
	}

	// ONE query for all active connections. The per-connection model list is a
	// separate query per connection (selectedModelsFor), so the rows here MUST be
	// fully drained and closed first: SQLite runs with MaxOpenConns(1) and a
	// nested query while these rows are open deadlocks with no error and no
	// timeout.
	rows, err := p.db.Conn().Query(`
		SELECT id, name, base_url, api_key, COALESCE(oauth_provider,''), format, chat_path,
		       auth_header, auth_prefix, is_active, priority, COALESCE(pool_id,'')
		FROM connections
		WHERE is_active = 1
		ORDER BY priority DESC, id`)
	if err != nil {
		fmt.Fprintf(os.Stderr, "[auto-candidates] query connections: %v\n", err)
		return nil
	}

	var scanned []Connection
	for rows.Next() {
		var c Connection
		if rows.Scan(&c.ID, &c.Name, &c.BaseURL, &c.APIKey, &c.OAuthProvider, &c.Format,
			&c.ChatPath, &c.AuthHeader, &c.AuthPrefix, &c.IsActive, &c.Priority, &c.PoolID) != nil {
			continue
		}
		scanned = append(scanned, c)
	}
	rows.Close() // WAJIB sebelum query per-connection (MaxOpenConns(1))

	if len(scanned) == 0 {
		return nil
	}

	var out []autoCandidate
	for _, c := range scanned {
		models := p.selectedModelsFor(c.ID)
		if len(models) == 0 {
			// SAFETY VALVE. This connection is ACTIVE but its selection resolved
			// to zero models. Reaching here means every discovered model is
			// inactive, or preference rows exist and all of them are disabled —
			// states no supported API path can produce (an empty selection
			// restores the full set; see ReplaceEnabledModelPrefs). Either way the
			// provider is alive and must keep serving: fall back to its full
			// active set and complain loudly, rather than contributing nothing and
			// turning this connection into a blackhole.
			models = p.allActiveModelsFor(c.ID)
			if len(models) > 0 {
				fmt.Fprintf(os.Stderr,
					"[auto-candidates] connection %s (%s) resolved 0 selected models but advertises %d active; "+
						"falling back to all active models instead of emptying a healthy provider\n",
					c.ID, c.Name, len(models))
			}
		}
		if len(models) == 0 {
			continue // genuinely nothing to serve on this connection
		}

		for _, m := range models {
			// Per-candidate COPY: the request loop mutates the connection it uses
			// (multi-account key pick, OAuth resolution), so two models from one
			// connection must not share a struct. TargetModel is what makes the
			// attempt use THIS model (Task 6).
			cc := c
			p.applyConnectionAuth(&cc)
			cc.TargetModel = m.ModelID

			// Both per-model ranking knobs come from the same preference row, in
			// one query. Reading them separately doubles the DB round-trips on the
			// request path for no benefit.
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

	weights := modeRankWeights(mode, p.rankWeights())
	ranked := combo.RankModels(toRankCandidates(out), weights)

	// Map back to autoCandidate in the ranked order. Keyed by the composite
	// identity, so two connections serving the same model id stay distinct.
	byKey := make(map[string]autoCandidate, len(out))
	for _, ac := range out {
		byKey[ac.key()] = ac
	}
	res := make([]autoCandidate, 0, len(ranked))
	for _, rc := range ranked {
		if ac, ok := byKey[autoCandidateKey(rc.ConnectionID, rc.ModelID)]; ok {
			res = append(res, ac)
		}
	}
	// RankModels never drops a candidate, so a short result means a key mismatch
	// (duplicate connection/model rows). Falling back to the unranked set keeps
	// routing alive; the ranking is a preference, not a correctness requirement.
	if len(res) != len(out) {
		fmt.Fprintf(os.Stderr,
			"[auto-candidates] rank dropped candidates (%d in, %d ranked); using unranked order\n",
			len(out), len(res))
		return out
	}
	return res
}

// allActiveModelsFor returns every active discovered model on a connection,
// ignoring preferences. Used only as the safety-valve fallback above.
func (p *ProxyHandler) allActiveModelsFor(connID string) []SelectedModel {
	if connID == "" {
		return nil
	}
	rows, err := p.db.Conn().Query(
		`SELECT m.model_id, COALESCE(m.max_input_tokens,0), COALESCE(m.price_factor,0)
		 FROM discovered_models m
		 WHERE m.connection_id = ? AND m.is_active = 1
		 ORDER BY m.model_id`, connID)
	if err != nil {
		return nil
	}
	defer rows.Close()

	var out []SelectedModel
	for rows.Next() {
		var m SelectedModel
		if rows.Scan(&m.ModelID, &m.ContextWindow, &m.PriceFactor) != nil {
			continue
		}
		out = append(out, m)
	}
	return out
}

// toRankCandidates converts the server-side candidates into the combo ranker's
// input type. Pure mapping — no scoring logic duplicated here.
func toRankCandidates(in []autoCandidate) []combo.ModelCandidate {
	out := make([]combo.ModelCandidate, len(in))
	for i, ac := range in {
		out[i] = combo.ModelCandidate{
			ConnectionID:  ac.conn.ID,
			ModelID:       ac.model,
			ContextWindow: ac.ctx,
			PriceFactor:   ac.price,
			RankBoost:     ac.boost,
			// Locked decision #1: forwarded as a pointer so the ranker can tell
			// "override to 0.0" from "no override". Dropping this here is exactly
			// the gap this wiring closes — the column and the API existed while
			// the ranker never saw the value.
			QualityOverride: ac.quality,
			Health: combo.ModelHealthInfo{
				Alive:       ac.health.Alive,
				SuccessRate: ac.health.SuccessRate,
				LatencyMS:   ac.health.LatencyMS,
				Attempts:    ac.health.Attempts,
			},
		}
	}
	return out
}

// ─── connection-level live metrics (for the combo.Provider view) ────────────

// autoDebugSetting gates the per-request candidate line on stderr. Default OFF:
// this is an operator diagnostic, not steady-state logging, and a gateway that
// prints on every request is noise nobody reads.
const autoDebugSetting = "auto_router_debug"

// autoDebugf writes one diagnostic line when auto_router_debug is enabled.
func (p *ProxyHandler) autoDebugf(format string, args ...any) {
	if p == nil {
		return
	}
	if p.getSetting(autoDebugSetting, "false") != "true" {
		return
	}
	fmt.Fprintf(os.Stderr, "[auto-route] "+format+"\n", args...)
}

// connAutoMetrics reads the six connection-level factors combo.ResolveAuto and
// combo.AutoBuildCombo expect. Kept in one place so buildAutoProviders does not
// re-derive them per model.
func (p *ProxyHandler) connAutoMetrics(connID, connName string) (health int, quotaRemaining, costPerToken, latency, successRate float64, lastUsed time.Time) {
	health = 80
	successRate = 0.8
	latency = 500.0
	quotaRemaining = 1.0
	costPerToken = 1.0

	p.qualityMu.RLock()
	if q, ok := p.qualityScores[connID]; ok {
		successRate = q.SuccessEWMA
		health = int(q.SuccessEWMA * 100)
		if q.LatencyEWMA > 0 {
			latency = q.LatencyEWMA
		}
		lastUsed = q.UpdatedAt
	}
	p.qualityMu.RUnlock()

	quotaRemaining = p.quotaRemainingFraction(connID)
	if strings.Contains(strings.ToLower(connName), "free") {
		costPerToken = 0.0
	}
	return health, quotaRemaining, costPerToken, latency, successRate, lastUsed
}
