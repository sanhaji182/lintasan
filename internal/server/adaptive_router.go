package server

import (
	"math"
	"net/http"
	"sort"
	"strconv"
	"strings"
)

// adaptiveGoal controls how telemetry-backed candidate ranking weights
// reliability, latency, and cost.
type adaptiveGoal string

const (
	goalBalanced adaptiveGoal = "balanced"
	goalFastest  adaptiveGoal = "fastest"
	goalCheapest adaptiveGoal = "cheapest"
	goalReliable adaptiveGoal = "reliable"
)

type adaptiveSLA struct {
	Goal         adaptiveGoal
	MaxLatencyMs float64
}

func parseAdaptiveSLA(r *http.Request, defaultEnabled bool) (adaptiveSLA, bool) {
	rawGoal := strings.ToLower(strings.TrimSpace(r.Header.Get("X-Lintasan-Route-Goal")))
	rawMaxLat := strings.TrimSpace(r.Header.Get("X-Lintasan-Max-Latency-Ms"))
	if rawGoal == "" && rawMaxLat == "" && !defaultEnabled {
		return adaptiveSLA{}, false
	}
	goal := goalBalanced
	switch adaptiveGoal(rawGoal) {
	case goalFastest, goalCheapest, goalReliable, goalBalanced:
		goal = adaptiveGoal(rawGoal)
	}
	var maxLat float64
	if rawMaxLat != "" {
		if v, err := strconv.ParseFloat(rawMaxLat, 64); err == nil && v > 0 {
			maxLat = v
		}
	}
	return adaptiveSLA{Goal: goal, MaxLatencyMs: maxLat}, true
}

// rankCandidatesAdaptive reorders candidates using live EWMA reliability,
// EWMA latency, and model cost while respecting optional MaxLatencyMs SLA.
// Always returns a new slice without dropping all candidates (fail-open).
func (p *ProxyHandler) rankCandidatesAdaptive(candidates []*Connection, sla adaptiveSLA, defaultModel string) []*Connection {
	if len(candidates) <= 1 {
		return candidates
	}

	type scored struct {
		conn    *Connection
		score   float64
		origIdx int
	}

	p.qualityMu.RLock()
	scoresSnapshot := make(map[string]connQualityScore, len(candidates))
	for _, c := range candidates {
		if q, ok := p.qualityScores[c.ID]; ok {
			scoresSnapshot[c.ID] = q
		}
	}
	p.qualityMu.RUnlock()

	var wRel, wLat, wCost float64
	switch sla.Goal {
	case goalFastest:
		wRel, wLat, wCost = 0.25, 0.65, 0.10
	case goalCheapest:
		wRel, wLat, wCost = 0.25, 0.15, 0.60
	case goalReliable:
		wRel, wLat, wCost = 0.70, 0.20, 0.10
	default: // balanced
		wRel, wLat, wCost = 0.45, 0.30, 0.25
	}

	items := make([]scored, 0, len(candidates))
	for i, c := range candidates {
		rel := 0.85
		latMs := 1200.0
		if q, ok := scoresSnapshot[c.ID]; ok {
			rel = q.SuccessEWMA
			if q.LatencyEWMA > 0 {
				latMs = q.LatencyEWMA
			}
		}

		// Latency score: 1.0 at <=200ms, smoothly decaying toward 0 at >=10000ms.
		latScore := 1.0 - math.Min(1.0, math.Max(0.0, (latMs-200.0)/9800.0))

		// Cheapness score: 1.0 for free/cheapest, 0.0 for expensive ($0.02+/2K tokens).
		costScore := 0.5
		if strings.Contains(strings.ToLower(c.Name), "free") {
			costScore = 1.0
		} else if p.costCalc != nil {
			m := c.TargetModel
			if m == "" {
				m = defaultModel
			}
			rc := p.costCalc.CalculateCost(m, 1000, 1000)
			if rc.TotalCostUSD <= 0 {
				costScore = 1.0
			} else {
				costScore = math.Max(0.0, 1.0-(rc.TotalCostUSD/0.02))
			}
		}

		total := wRel*rel + wLat*latScore + wCost*costScore
		// Reliability floor: a cheap-but-failing provider (SuccessEWMA < 0.50)
		// must never outrank a healthy provider, even under cheapest/fastest goals.
		if rel < 0.50 {
			total -= 0.75
		}
		// Apply a heavy penalty (without hard-dropping all candidates) if SLA exceeded.
		if sla.MaxLatencyMs > 0 && latMs > sla.MaxLatencyMs {
			total -= 1.0
		}
		items = append(items, scored{conn: c, score: total, origIdx: i})
	}

	sort.SliceStable(items, func(i, j int) bool {
		if items[i].score != items[j].score {
			return items[i].score > items[j].score
		}
		return items[i].origIdx < items[j].origIdx
	})

	out := make([]*Connection, len(items))
	for i, it := range items {
		out[i] = it.conn
	}
	return out
}
