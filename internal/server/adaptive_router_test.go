package server

import (
	"testing"

	"github.com/sanhaji182/lintasan-go/internal/cost"
)

func TestRankCandidatesAdaptive_FastestCheapestAndSLA(t *testing.T) {
	p := &ProxyHandler{
		costCalc: cost.NewCalculator(),
		qualityScores: map[string]connQualityScore{
			"fast-exp": {SuccessEWMA: 0.95, LatencyEWMA: 300},
			"slow-chp": {SuccessEWMA: 0.95, LatencyEWMA: 4500},
			"flaky":    {SuccessEWMA: 0.20, LatencyEWMA: 250},
		},
	}

	cands := []*Connection{
		{ID: "slow-chp", Name: "cheap-provider", TargetModel: "gpt-4o-mini"},
		{ID: "fast-exp", Name: "fast-provider", TargetModel: "gpt-4o"},
		{ID: "flaky", Name: "flaky-provider", TargetModel: "gpt-4o-mini"},
	}

	// Fastest goal should promote fast-exp over slow-chp & flaky
	fastest := p.rankCandidatesAdaptive(cands, adaptiveSLA{Goal: goalFastest}, "gpt-4o")
	if fastest[0].ID != "fast-exp" {
		t.Fatalf("fastest goal: got %s first, want fast-exp", fastest[0].ID)
	}

	// Cheapest goal should promote slow-chp (gpt-4o-mini, reliable) over fast-exp (gpt-4o)
	cheapest := p.rankCandidatesAdaptive(cands, adaptiveSLA{Goal: goalCheapest}, "gpt-4o")
	if cheapest[0].ID != "slow-chp" {
		t.Fatalf("cheapest goal: got %s first, want slow-chp", cheapest[0].ID)
	}

	// MaxLatencyMs=1000 SLA penalizes slow-chp (4500ms) even under cheapest goal
	withSLA := p.rankCandidatesAdaptive(cands, adaptiveSLA{Goal: goalCheapest, MaxLatencyMs: 1000}, "gpt-4o")
	if withSLA[0].ID != "fast-exp" {
		t.Fatalf("cheapest+SLA(1000ms): got %s first, want fast-exp", withSLA[0].ID)
	}
}
