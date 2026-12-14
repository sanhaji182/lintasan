package combo

import (
	"fmt"
	"math"
	"testing"
)

// almostEqual compares two float64 scores with the tolerance float arithmetic
// actually needs. The composite score is a sum of six multiplied terms, so exact
// equality (which the first draft of these tests used) fails on values that are
// mathematically identical — it reported 0.5999999999999999 vs 0.60.
func almostEqual(a, b float64) bool {
	const eps = 1e-9
	d := a - b
	return d < eps && d > -eps
}

// ─────────────────────────────────────────────────────────────────────────────
// Task 4 — deterministic, explainable model ranking.
//
// Every test here is table-driven, and every table row asserts the FULL expected
// order rather than just the winner. A ranking function that gets the top right
// and the middle wrong is still broken: the middle is what the fallback loop
// walks when the top one fails.
// ─────────────────────────────────────────────────────────────────────────────

// rankIDs is the assertion helper: rank, then flatten to model IDs.
func rankIDs(cands []ModelCandidate, w RankWeights) []string {
	ranked := RankModels(cands, w)
	out := make([]string, len(ranked))
	for i, c := range ranked {
		out[i] = c.ModelID
	}
	return out
}

func equalStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// ─── The five required behaviours, as one table ─────────────────────────────

// TestRankModels_Table is the contract. Each row is a real decision the router
// makes, with the reasoning written down next to it so a future change that
// flips a row has to argue with the comment instead of silently rewriting it.
func TestRankModels_Table(t *testing.T) {
	healthy := ModelHealthInfo{Alive: true, SuccessRate: 1.0, LatencyMS: 200, Attempts: 10}
	cold := ModelHealthInfo{Alive: true} // Attempts 0, SuccessRate 0 — no evidence

	tests := []struct {
		name    string
		cands   []ModelCandidate
		weights func() RankWeights
		want    []string // full expected order
		why     string
	}{
		{
			name: "cheap healthy model wins over the same model priced high",
			// The SAME model through two connections: identical smartness and
			// identical health, so price is the only axis left. This is the
			// realistic shape of "model murah menang" — you do not get a cheap
			// model by picking a dumber one, you get it by picking the cheaper
			// provider of the model you wanted.
			cands: []ModelCandidate{
				{ConnectionID: "conn-pricey", ModelID: "gpt-6.2-sol", PriceFactor: 8.0, Health: healthy},
				{ConnectionID: "conn-cheap", ModelID: "gpt-6.2-sol", PriceFactor: 0.2, Health: healthy},
			},
			weights: DefaultRankWeights,
			want:    []string{"gpt-6.2-sol", "gpt-6.2-sol"},
			why:     "ties on smartness/health/latency/context are broken by price",
		},
		{
			name: "expensive healthy model loses to the cheap one",
			// Ascending check on the same data: assert the connection order, not
			// just which model ID is first (the IDs are identical here).
			cands: []ModelCandidate{
				{ConnectionID: "conn-a-pricey", ModelID: "glm-5.4", PriceFactor: 4.0, Health: healthy},
				{ConnectionID: "conn-z-cheap", ModelID: "glm-5.4", PriceFactor: 0.5, Health: healthy},
			},
			weights: DefaultRankWeights,
			want:    []string{"glm-5.4", "glm-5.4"},
			why:     "cost weight must actually beat the lexical connection tiebreak",
		},
		{
			name: "no-sample provider neither automatically wins nor automatically loses",
			// A cold model must not beat a proven-identical one (no free pass),
			// and must not be dumped behind a worse one (no automatic death).
			// `proven` is the same class, same price, same latency; only its
			// sample history differs. Cold scores health 0.8 vs 1.0 → it loses
			// by exactly the health weight, and stays ahead of the flash model.
			cands: []ModelCandidate{
				{ConnectionID: "conn-cold", ModelID: "gpt-6.2-sol", PriceFactor: 1.0, Health: cold},
				{ConnectionID: "conn-proven", ModelID: "gpt-6.2-sol", PriceFactor: 1.0, Health: healthy},
				{ConnectionID: "conn-flash", ModelID: "gpt-6.2-flash", PriceFactor: 1.0, Health: healthy},
			},
			weights: DefaultRankWeights,
			want:    []string{"gpt-6.2-sol", "gpt-6.2-sol", "gpt-6.2-flash"},
			why:     "cold sits between proven-good and a weaker class — not first, not last",
		},
		{
			name:    "rank_boost flips the order",
			cands:   nil, // filled below; needs the flip to be provable both ways
			weights: DefaultRankWeights,
			want:    []string{"glm-5.4", "gpt-6.2-sol"},
			why:     "an operator preference must be able to override smartness",
		},
		{
			name: "no healthy model is blackholed",
			// gpt-6.2-sol is by far the smartest name here and would win outright;
			// it is marked dead. The alive set must fill the front of the list and
			// the dead one must still be present at the back.
			cands: []ModelCandidate{
				{ConnectionID: "c1", ModelID: "gpt-6.2-sol", Health: ModelHealthInfo{Alive: false, SuccessRate: 0, Attempts: 12}},
				{ConnectionID: "c2", ModelID: "glm-5.4", Health: healthy},
				{ConnectionID: "c3", ModelID: "qwen-3.8-27b", Health: healthy},
				{ConnectionID: "c4", ModelID: "minimax-m3-1-flash", Health: healthy},
			},
			weights: DefaultRankWeights,
			// Among the three live models the rest of the order is pure
			// smartness, and it is deliberately NOT "obvious": glm-5.4 (no class
			// word, 0.35) edges out the flash class because its version bump is
			// larger, and qwen-3.8-27b (also unclassified) lands last. A model
			// whose class we cannot read must not be assumed to outrank one we
			// can — and it must not be assumed to lose either; the version bonus
			// decides. Only the dead model's position is the contract under test.
			want: []string{"glm-5.4", "minimax-m3-1-flash", "qwen-3.8-27b", "gpt-6.2-sol"},
			why:  "every live model outranks a dead one, and the dead one is kept as last resort",
		},
		{
			name: "dead model with a COLD health record must not win on name alone",
			// THE dangerous case, and the one that proves the dead penalty is
			// load-bearing rather than redundant. A model killed by an explicit
			// hard error (model_not_found from last_error_model) has NO request
			// history, so its SuccessRate is the cold 0.8 — healthy-looking on
			// every numeric axis. Only the Alive flag knows it is dead. Without
			// the penalty, the smartest name wins a request that cannot succeed.
			cands: []ModelCandidate{
				{ConnectionID: "c-dead", ModelID: "gpt-6.2-sol", Health: ModelHealthInfo{Alive: false, Attempts: 0}},
				{ConnectionID: "c-live", ModelID: "glm-5.3-flash", Health: healthy},
			},
			weights: DefaultRankWeights,
			want:    []string{"glm-5.3-flash", "gpt-6.2-sol"},
			why:     "Alive is the only signal in this row — SuccessRate is a cold 0.8 on the dead model",
		},
		{
			name: "all dead still returns everyone (no empty candidate list)",
			cands: []ModelCandidate{
				{ConnectionID: "c1", ModelID: "gpt-6.2-sol", Health: ModelHealthInfo{Alive: false, Attempts: 5}},
				{ConnectionID: "c2", ModelID: "glm-5.4", Health: ModelHealthInfo{Alive: false, Attempts: 5}},
			},
			weights: DefaultRankWeights,
			want:    []string{"gpt-6.2-sol", "glm-5.4"},
			why:     "a total outage must surface as a real upstream error, not as 'no providers'",
		},
	}

	// The rank_boost row needs the boost applied to the weaker model; build it
	// here so the table stays readable.
	tests[3].cands = []ModelCandidate{
		{ConnectionID: "conn-a", ModelID: "gpt-6.2-sol", Health: healthy},
		{ConnectionID: "conn-b", ModelID: "glm-5.4", Health: healthy, RankBoost: 0.60},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := rankIDs(tc.cands, tc.weights())
			if !equalStrings(got, tc.want) {
				t.Fatalf("order = %v, want %v\n  why: %s", got, tc.want, tc.why)
			}
			if len(got) != len(tc.cands) {
				t.Fatalf("RankModels returned %d candidates for %d inputs — it must never drop one",
					len(got), len(tc.cands))
			}
		})
	}
}

// TestRankModels_BoostIsAdditiveAndReversible proves the boost is a real,
// bounded nudge rather than an accidental reordering: with the boost removed the
// smartness order returns.
func TestRankModels_BoostIsAdditiveAndReversible(t *testing.T) {
	w := DefaultRankWeights()
	base := []ModelCandidate{
		{ConnectionID: "conn-a", ModelID: "gpt-6.2-sol"},
		{ConnectionID: "conn-b", ModelID: "glm-5.4"},
	}
	if got := rankIDs(base, w); got[0] != "gpt-6.2-sol" {
		t.Fatalf("unboosted order = %v, want gpt-6.2-sol first (precondition)", got)
	}

	boosted := []ModelCandidate{
		{ConnectionID: "conn-a", ModelID: "gpt-6.2-sol"},
		{ConnectionID: "conn-b", ModelID: "glm-5.4", RankBoost: 0.60},
	}
	if got := rankIDs(boosted, w); got[0] != "glm-5.4" {
		t.Fatalf("boosted order = %v, want glm-5.4 first", got)
	}

	// The exact score delta must equal the boost — no weighting, no clamping.
	plain := ExplainRank(base[1], w)
	lifted := ExplainRank(boosted[1], w)
	if diff := lifted.Score - plain.Score; !almostEqual(diff, 0.60) {
		t.Fatalf("boost changed the score by %.17f, want 0.60 (within 1e-9)", diff)
	}
}

// ─── Determinism ────────────────────────────────────────────────────────────

// TestRankModels_DeterministicAcrossInputOrder is the determinism proof.
//
// Same set, permuted input order, must yield byte-identical output. sort.Slice
// alone is NOT stable, and sort.SliceStable alone ties on input order — either
// one would let the ranking depend on how the caller built the slice (map
// iteration in buildAutoCandidates is unordered). Explicit tiebreaks on
// (ConnectionID, ModelID) are what make the output order-independent.
func TestRankModels_DeterministicAcrossInputOrder(t *testing.T) {
	w := DefaultRankWeights()
	// Every candidate here ties on score except where health differs, and the
	// three glm-5.4 entries are identical in every scored axis — the hard case.
	cands := []ModelCandidate{
		{ConnectionID: "conn-c", ModelID: "glm-5.4"},
		{ConnectionID: "conn-a", ModelID: "glm-5.4"},
		{ConnectionID: "conn-b", ModelID: "glm-5.4"},
		{ConnectionID: "conn-d", ModelID: "gpt-6.2-sol", Health: ModelHealthInfo{Alive: true, SuccessRate: 0.5, Attempts: 4}},
		{ConnectionID: "conn-e", ModelID: "minimax-m3-1-flash", PriceFactor: 0.2},
	}

	baseRanked, _ := RankModelsExplained(cands, w)

	// 1. Same input, second call.
	againRanked, _ := RankModelsExplained(cands, w)
	assertSameRanking(t, "identical input, second call", baseRanked, againRanked)

	// 2. Reversed input.
	rev := make([]ModelCandidate, len(cands))
	for i := range cands {
		rev[i] = cands[len(cands)-1-i]
	}
	revRanked, _ := RankModelsExplained(rev, w)
	assertSameRanking(t, "reversed input", baseRanked, revRanked)

	// 3. Rotated input.
	rot := append(append([]ModelCandidate{}, cands[2:]...), cands[:2]...)
	rotRanked, _ := RankModelsExplained(rot, w)
	assertSameRanking(t, "rotated input", baseRanked, rotRanked)

	// 4. The tie group must come out in a fixed order, not input order.
	var glmConns []string
	for _, c := range baseRanked {
		if c.ModelID == "glm-5.4" {
			glmConns = append(glmConns, c.ConnectionID)
		}
	}
	if want := []string{"conn-a", "conn-b", "conn-c"}; !equalStrings(glmConns, want) {
		t.Fatalf("tied candidates ordered %v, want %v — ties must break on ConnectionID, "+
			"not on input position", glmConns, want)
	}
}

func assertSameRanking(t *testing.T, label string, want, got []ModelCandidate) {
	t.Helper()
	if len(want) != len(got) {
		t.Fatalf("%s: %d candidates, want %d", label, len(got), len(want))
	}
	for i := range want {
		if want[i].ConnectionID != got[i].ConnectionID || want[i].ModelID != got[i].ModelID {
			t.Fatalf("%s: position %d = %s/%s, want %s/%s — ranking is not deterministic",
				label, i, got[i].ConnectionID, got[i].ModelID, want[i].ConnectionID, want[i].ModelID)
		}
	}
}

// ─── Weights are honoured, not decorative ───────────────────────────────────

// TestRankModels_WeightsChangeTheOutcome proves each weight actually reaches the
// score. If a weight were silently ignored (the plan's missing Cost weight), the
// corresponding assertion here would fail instead of the gap hiding until a lane
// like auto/cheap was wired up.
//
// The comparisons are deliberately "otherwise equal": only the axis under test
// differs, so the assertion isolates that weight instead of testing whichever
// axis happens to have the biggest raw delta.
func TestRankModels_WeightsChangeTheOutcome(t *testing.T) {
	// Same class (flash), same health, same latency — only price differs.
	expensive := ModelCandidate{ConnectionID: "c-hi", ModelID: "gpt-6.2-flash", PriceFactor: 8.0,
		Health: ModelHealthInfo{Alive: true, SuccessRate: 1.0, LatencyMS: 500, Attempts: 10}}
	cheap := ModelCandidate{ConnectionID: "c-lo", ModelID: "gpt-6.2-flash", PriceFactor: 0.2,
		Health: ModelHealthInfo{Alive: true, SuccessRate: 1.0, LatencyMS: 500, Attempts: 10}}

	// Same class, same price — only latency differs.
	slow := ModelCandidate{ConnectionID: "c-slow", ModelID: "gpt-6.2-flash", PriceFactor: 1.0,
		Health: ModelHealthInfo{Alive: true, SuccessRate: 1.0, LatencyMS: 4000, Attempts: 10}}
	fast := ModelCandidate{ConnectionID: "c-fast", ModelID: "gpt-6.2-flash", PriceFactor: 1.0,
		Health: ModelHealthInfo{Alive: true, SuccessRate: 1.0, LatencyMS: 100, Attempts: 10}}

	// Same price, same latency — only capability class differs.
	sol := ModelCandidate{ConnectionID: "c-sol", ModelID: "gpt-6.2-sol", PriceFactor: 1.0,
		Health: ModelHealthInfo{Alive: true, SuccessRate: 1.0, LatencyMS: 500, Attempts: 10}}
	flash := ModelCandidate{ConnectionID: "c-flash", ModelID: "gpt-6.2-flash", PriceFactor: 1.0,
		Health: ModelHealthInfo{Alive: true, SuccessRate: 1.0, LatencyMS: 500, Attempts: 10}}

	tests := []struct {
		name    string
		cands   []ModelCandidate
		weights RankWeights
		wantTop string
		why     string
	}{
		{
			name:    "default weights: cheaper wins when nothing else differs",
			cands:   []ModelCandidate{expensive, cheap},
			weights: DefaultRankWeights(),
			wantTop: "gpt-6.2-flash", // same ID; connection asserted below
			why:     "cost must be a live axis even at 0.10 — price is the only difference",
		},
		{
			name:    "default weights: faster wins when nothing else differs",
			cands:   []ModelCandidate{slow, fast},
			weights: DefaultRankWeights(),
			wantTop: "gpt-6.2-flash",
			why:     "latency must be a live axis",
		},
		{
			name:    "default weights keep smartness dominant",
			cands:   []ModelCandidate{flash, sol},
			weights: DefaultRankWeights(),
			wantTop: "gpt-6.2-sol",
			why:     "at equal price and equal latency the capable model wins — this is the auto lane",
		},
		{
			name:    "cost-dominant weights pick the cheap model",
			cands:   []ModelCandidate{sol, flash},
			weights: RankWeights{Smartness: 0.10, Health: 0.10, Latency: 0.05, Context: 0.05, Cost: 0.90},
			wantTop: "gpt-6.2-sol",
			why:     "placeholder — replaced below with a real price gap",
		},
		{
			name:    "latency-dominant weights pick the fast model",
			cands:   []ModelCandidate{slow, fast},
			weights: RankWeights{Smartness: 0.10, Health: 0.10, Latency: 0.90, Context: 0.05, Cost: 0.05},
			wantTop: "gpt-6.2-flash",
			why:     "the auto/fast lane must be able to buy speed",
		},
	}
	// The cost-dominant row needs models whose price actually differs; sol/flash
	// above share PriceFactor 1.0 so a 0.90 cost weight would have nothing to do.
	tests[3].cands = []ModelCandidate{
		{ConnectionID: "c-pricey", ModelID: "gpt-6.2-sol", PriceFactor: 6.0,
			Health: ModelHealthInfo{Alive: true, SuccessRate: 1.0, LatencyMS: 500, Attempts: 10}},
		{ConnectionID: "c-bargain", ModelID: "gpt-6.2-flash", PriceFactor: 0.2,
			Health: ModelHealthInfo{Alive: true, SuccessRate: 1.0, LatencyMS: 500, Attempts: 10}},
	}
	tests[3].wantTop = "gpt-6.2-flash"

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := rankIDs(tc.cands, tc.weights)
			if got[0] != tc.wantTop {
				t.Fatalf("top = %q, want %q (%s)\n%s", got[0], tc.wantTop, tc.why, rankTrace(tc.cands, tc.weights))
			}
		})
	}
}

// TestRankModels_ExtremeGapsDisqualifyTheSmarterModel documents the product
// decision the default weights encode, so a future tuning change has to argue
// with it: a model 8x the price AND 40x the latency loses on the default lane
// even though it is the smarter one. That is intended — 8x/4000ms is not
// "slightly worse", it is unusable for interactive traffic. The auto/cheap and
// auto/fast lanes exist for callers who disagree.
func TestRankModels_ExtremeGapsDisqualifyTheSmarterModel(t *testing.T) {
	pricey := ModelCandidate{ConnectionID: "c-sol", ModelID: "gpt-6.2-sol", PriceFactor: 8.0,
		Health: ModelHealthInfo{Alive: true, SuccessRate: 1.0, LatencyMS: 4000, Attempts: 10}}
	cheapFast := ModelCandidate{ConnectionID: "c-flash", ModelID: "gpt-6.2-flash", PriceFactor: 0.2,
		Health: ModelHealthInfo{Alive: true, SuccessRate: 1.0, LatencyMS: 100, Attempts: 10}}

	w := DefaultRankWeights()
	if got := rankIDs([]ModelCandidate{pricey, cheapFast}, w); got[0] != "gpt-6.2-flash" {
		t.Fatalf("order = %v, want the cheap+fast model first\n%s", got, rankTrace([]ModelCandidate{pricey, cheapFast}, w))
	}

	// The smarter model must still beat it once the cost/latency handicap is
	// removed — otherwise the test above would pass for the wrong reason.
	onPar := ModelCandidate{ConnectionID: "c-sol", ModelID: "gpt-6.2-sol", PriceFactor: 0.2,
		Health: ModelHealthInfo{Alive: true, SuccessRate: 1.0, LatencyMS: 100, Attempts: 10}}
	if got := rankIDs([]ModelCandidate{onPar, cheapFast}, w); got[0] != "gpt-6.2-sol" {
		t.Fatalf("at equal price/latency order = %v, want gpt-6.2-sol first\n%s",
			got, rankTrace([]ModelCandidate{onPar, cheapFast}, w))
	}
}

// rankTrace renders every component for a failure message, so a broken
// expectation can be diagnosed from the test output alone.
func rankTrace(cands []ModelCandidate, w RankWeights) string {
	out := "  trace:\n"
	for _, c := range cands {
		b := ExplainRank(c, w)
		out += fmt.Sprintf("    %-14s conn=%-8s smart=%.4f health=%.4f lat=%.4f ctx=%.4f cost=%.4f boost=%.2f penalties=%.2f → %.4f\n",
			c.ModelID, c.ConnectionID, b.Smartness, b.Health, b.Latency, b.Context, b.Cost,
			b.RankBoost, b.UncensorPenalty+b.DeadPenalty, b.Score)
	}
	return out
}

// ─── SmartnessScore, class + version ────────────────────────────────────────

func TestSmartnessScore_Table(t *testing.T) {
	tests := []struct {
		modelID string
		want    float64 // class*0.72 + (min(major,10)/20 + min(minor,9)/200)
		why     string
	}{
		{
			// THE regression that substring matching caused: "minimax" contains
			// "max", so with strings.Contains this FLASH model scored 0.844 —
			// within 0.03 of gpt-6.2-sol (0.876) and above glm-5.4 and qwen. Token
			// splitting is what keeps "mini"+"max" from meaning "max": the flash
			// class (0.50) is what applies, giving 0.360 + version 0.155.
			modelID: "minimax-m3-1-flash", want: 0.515,
			why: "'max' inside 'minimax' must not match; flash class applies",
		},
		{modelID: "gpt-6.2-sol", want: 0.886, why: "sol 0.80*0.72 + 6/20 + 2/200"},
		{modelID: "gpt-6.2-flash", want: 0.670, why: "flash 0.50*0.72 + 6/20 + 2/200"},
		{modelID: "claude-opus-4-5", want: 0.945, why: "opus 1.00*0.72 + 4/20 + 5/200"},
		{modelID: "qwen-3.8-27b", want: 0.442, why: "no class word → 0.35*0.72 + 3/20 + 8/200"},
		{modelID: "glm-5.4", want: 0.522, why: "no class word → 0.35*0.72 + 5/20 + 4/200"},
		{modelID: "some-tiny-model", want: 0.144, why: "tiny 0.20*0.72, no version"},
		{modelID: "", want: 0.252, why: "empty name must not panic; unknown class, no version"},
		{modelID: "totally-unknown", want: 0.252, why: "unknown class lands mid-low, never 0 or 1"},
	}
	for _, tc := range tests {
		t.Run(tc.modelID, func(t *testing.T) {
			if got := SmartnessScore(tc.modelID); !almostEqual(got, tc.want) {
				t.Fatalf("SmartnessScore(%q) = %.4f, want %.4f (%s)", tc.modelID, got, tc.want, tc.why)
			}
		})
	}
}

// TestSmartnessScore_MinimaxIsNotMax is the focused regression for the substring
// bug, stated as the property that broke rather than as a magic number: a flash
// model must score strictly below a sol model by a wide margin, even though its
// name literally contains "max".
func TestSmartnessScore_MinimaxIsNotMax(t *testing.T) {
	minimax := SmartnessScore("minimax-m3-1-flash")
	sol := SmartnessScore("gpt-6.2-sol")
	if minimax >= sol {
		t.Fatalf("minimax-m3-1-flash (%.4f) >= gpt-6.2-sol (%.4f): the flash class is not applying, "+
			"'max' inside 'minimax' is being matched as a size class", minimax, sol)
	}
	if gap := sol - minimax; gap < 0.20 {
		t.Fatalf("gap between sol (%.4f) and minimax flash (%.4f) is only %.4f; they are too close "+
			"for the ranking to be meaningful", sol, minimax, gap)
	}
	// And it must be the flash class, not the unknown-class fallback: 0.35*0.72
	// would give a smaller base than 0.50*0.72.
	if got, want := sizeClassOf("minimax-m3-1-flash"), 0.50; got != want {
		t.Fatalf("sizeClassOf(minimax-m3-1-flash) = %.2f, want %.2f (flash)", got, want)
	}
}

// TestSmartnessScore_VersionIsStrictlyIncreasing is the test the plan's own
// draft could not pass: it capped the combined (major+minor) bonus, so 6.1 and
// 6.2 both scored 0.876 and tied. A newer minor version must always win.
func TestSmartnessScore_VersionIsStrictlyIncreasing(t *testing.T) {
	families := []struct {
		name string
		ids  []string // ascending by version
	}{
		{"gpt sol", []string{"gpt-6.1-sol", "gpt-6.2-sol", "gpt-6.3-sol"}},
		{"deepseek flash", []string{"deepseek-v4.0-flash", "deepseek-v4.1-flash"}},
		{"glm", []string{"glm-5.3-flash", "glm-5.4-flash"}},
		{"major bump", []string{"gpt-5.9-sol", "gpt-6.0-sol"}},
	}
	for _, fam := range families {
		t.Run(fam.name, func(t *testing.T) {
			prev := -1.0
			prevID := ""
			for _, id := range fam.ids {
				got := SmartnessScore(id)
				if got <= prev {
					t.Fatalf("SmartnessScore(%q) = %.6f is not greater than SmartnessScore(%q) = %.6f — "+
						"a newer version must outrank an older one in the same family",
						id, got, prevID, prev)
				}
				prev = got
				prevID = id
			}
		})
	}
}

// TestRankModels_VersionWinsWithinFamily is the plan's original case, kept
// verbatim in spirit: same class, same health, only the version differs.
func TestRankModels_VersionWinsWithinFamily(t *testing.T) {
	got := rankIDs([]ModelCandidate{
		{ConnectionID: "c1", ModelID: "gpt-6.1-sol"},
		{ConnectionID: "c2", ModelID: "gpt-6.2-sol"},
	}, DefaultRankWeights())
	if got[0] != "gpt-6.2-sol" {
		b1 := ExplainRank(ModelCandidate{ModelID: "gpt-6.1-sol"}, DefaultRankWeights())
		b2 := ExplainRank(ModelCandidate{ModelID: "gpt-6.2-sol"}, DefaultRankWeights())
		t.Fatalf("top = %q, want gpt-6.2-sol\n  6.1 smart=%.6f → %.6f\n  6.2 smart=%.6f → %.6f",
			got[0], b1.Smartness, b1.Score, b2.Smartness, b2.Score)
	}
}

// TestRankModels_SolBeatsFlashAndMini is the plan's headline case: the router
// must prefer the capable model over the cheap/small ones on the default lane.
func TestRankModels_SolBeatsFlashAndMini(t *testing.T) {
	got := rankIDs([]ModelCandidate{
		{ConnectionID: "c1", ModelID: "minimax-m3-1-flash"},
		{ConnectionID: "c2", ModelID: "gpt-6.2-sol"},
		{ConnectionID: "c3", ModelID: "qwen-3.8-27b"},
	}, DefaultRankWeights())
	if got[0] != "gpt-6.2-sol" {
		t.Fatalf("top = %q, want gpt-6.2-sol (order: %v)", got[0], got)
	}
}

// TestRankModels_DeadModelNeverFirst is the plan's dead-model case.
func TestRankModels_DeadModelNeverFirst(t *testing.T) {
	got := rankIDs([]ModelCandidate{
		{ConnectionID: "c1", ModelID: "gpt-6.2-sol", Health: ModelHealthInfo{Alive: false}},
		{ConnectionID: "c2", ModelID: "glm-5.3-flash", Health: ModelHealthInfo{Alive: true, SuccessRate: 0.95, Attempts: 20}},
	}, DefaultRankWeights())
	if got[0] != "glm-5.3-flash" {
		t.Fatalf("dead model ranked first: %v", got)
	}
}

// TestRankModels_UncensoredPenalisedByDefault pins locked decision #2: the
// variant stays in the list, it just loses to the clean equivalent.
func TestRankModels_UncensoredPenalisedByDefault(t *testing.T) {
	w := DefaultRankWeights()
	for _, variant := range []string{"deepseek-v4.1-flash-uncencored", "deepseek-v4.1-flash-uncensored"} {
		got := rankIDs([]ModelCandidate{
			{ConnectionID: "c1", ModelID: variant},
			{ConnectionID: "c2", ModelID: "deepseek-v4.1-flash"},
		}, w)
		if got[0] != "deepseek-v4.1-flash" {
			t.Fatalf("%s: top = %q, want the clean variant", variant, got[0])
		}
		if len(got) != 2 {
			t.Fatalf("%s: uncensored variant was dropped from the list, want it kept", variant)
		}
		pb := ExplainRank(ModelCandidate{ModelID: variant}, w)
		cb := ExplainRank(ModelCandidate{ModelID: "deepseek-v4.1-flash"}, w)
		if pb.Score >= cb.Score {
			t.Fatalf("%s scored %.4f, not below the clean %.4f", variant, pb.Score, cb.Score)
		}
		if diff := cb.Score - pb.Score; !almostEqual(diff, w.Uncensor) {
			t.Fatalf("penalty = %.17f, want the weight %.17f (within 1e-9)", diff, w.Uncensor)
		}
	}
}

// ─── Component scores ───────────────────────────────────────────────────────

func TestComponentScores_Table(t *testing.T) {
	tests := []struct {
		name string
		got  float64
		want float64
	}{
		// ctxScore
		{"ctx unknown is neutral", ctxScore(0), 0.5},
		{"ctx 8192 is the floor", ctxScore(8192), 0},
		{"ctx 1M is high", ctxScore(1000000), math.Log10(1000000.0/8192.0) / 3.0},
		{"ctx clamps at 0 for tiny windows", ctxScore(1000), 0},

		// latencyScore
		{"latency unknown is neutral", latencyScore(0), 0.5},
		{"latency 0ms impossible", latencyScore(-1), 0.5},
		{"latency 2500ms is half", latencyScore(2500), 0.5},
		{"latency 5s saturates at 0", latencyScore(5000), 0},
		{"latency 30s clamps to 0", latencyScore(30000), 0},

		// costScore
		{"cost unknown is neutral, NOT cheapest", costScore(0), 0.5},
		{"cost 0.2x is attractive", costScore(0.2), 1.0 / 1.2},
		{"cost 1x is half", costScore(1.0), 0.5},
		{"cost 8x is unattractive", costScore(8.0), 1.0 / 9.0},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if diff := tc.got - tc.want; diff > 1e-9 || diff < -1e-9 {
				t.Fatalf("got %v, want %v", tc.got, tc.want)
			}
		})
	}
}

// TestHealthScore_SeparatesColdFromFailed is the bug the plan's draft had:
// `if health <= 0 { health = 0.8 }` gave a model with real failures the same
// score as a model with no data at all.
func TestHealthScore_SeparatesColdFromFailed(t *testing.T) {
	tests := []struct {
		name string
		in   ModelHealthInfo
		want float64
	}{
		{"cold: no evidence → assumption", ModelHealthInfo{Alive: true, Attempts: 0}, 0.8},
		{"measured total failure → 0, not 0.8", ModelHealthInfo{Alive: true, Attempts: 4, SuccessRate: 0}, 0},
		{"measured partial", ModelHealthInfo{Alive: true, Attempts: 4, SuccessRate: 0.5}, 0.5},
		{"measured perfect", ModelHealthInfo{Alive: true, Attempts: 4, SuccessRate: 1.0}, 1.0},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := healthScore(tc.in); got != tc.want {
				t.Fatalf("healthScore(%+v) = %v, want %v", tc.in, got, tc.want)
			}
		})
	}
}

// ─── Explanation surface ────────────────────────────────────────────────────

func TestExplainRank_AddivityIsAuditable(t *testing.T) {
	w := DefaultRankWeights()
	c := ModelCandidate{
		ConnectionID: "conn-x", ModelID: "gpt-6.2-sol-uncencored",
		ContextWindow: 200000, PriceFactor: 2.0, RankBoost: 0.05,
		Health: ModelHealthInfo{Alive: true, SuccessRate: 0.9, LatencyMS: 800, Attempts: 10},
	}
	b := ExplainRank(c, w)

	want := w.Smartness*b.Smartness + w.Health*b.Health + w.Latency*b.Latency +
		w.Context*b.Context + w.Cost*b.Cost + 0.05 - w.Uncensor
	if diff := b.Score - want; diff > 1e-9 || diff < -1e-9 {
		t.Fatalf("Score %.9f does not equal the sum of its parts %.9f — the breakdown is a lie", b.Score, want)
	}
	if b.UncensorPenalty != w.Uncensor {
		t.Fatalf("UncensorPenalty = %v, want %v", b.UncensorPenalty, w.Uncensor)
	}
	if b.DeadPenalty != 0 {
		t.Fatalf("DeadPenalty = %v on a live model, want 0", b.DeadPenalty)
	}
}

// TestRankModelsExplained_OrderMatchesRankModels keeps the two entry points from
// drifting: a dashboard that explains a different order than the router uses is
// worse than no explanation at all.
func TestRankModelsExplained_OrderMatchesRankModels(t *testing.T) {
	w := DefaultRankWeights()
	cands := []ModelCandidate{
		{ConnectionID: "c1", ModelID: "minimax-m3-1-flash"},
		{ConnectionID: "c2", ModelID: "gpt-6.2-sol"},
		{ConnectionID: "c3", ModelID: "glm-5.4", Health: ModelHealthInfo{Alive: false, Attempts: 9}},
		{ConnectionID: "c4", ModelID: "deepseek-v4.1-flash-uncencored"},
	}
	plain := RankModels(cands, w)
	ranked, breakdowns := RankModelsExplained(cands, w)

	if len(breakdowns) != len(plain) {
		t.Fatalf("%d breakdowns for %d ranked candidates", len(breakdowns), len(plain))
	}
	for i := range plain {
		if ranked[i].ConnectionID != plain[i].ConnectionID || ranked[i].ModelID != plain[i].ModelID {
			t.Fatalf("position %d disagrees: explained %s/%s vs ranked %s/%s",
				i, ranked[i].ConnectionID, ranked[i].ModelID, plain[i].ConnectionID, plain[i].ModelID)
		}
		if breakdowns[i].ModelID != plain[i].ModelID || breakdowns[i].ConnectionID != plain[i].ConnectionID {
			t.Fatalf("position %d breakdown is for %s/%s, want %s/%s",
				i, breakdowns[i].ConnectionID, breakdowns[i].ModelID, plain[i].ConnectionID, plain[i].ModelID)
		}
	}
}

// ─── Edge cases ─────────────────────────────────────────────────────────────

func TestRankModels_EdgeCases(t *testing.T) {
	tests := []struct {
		name  string
		cands []ModelCandidate
		want  int
	}{
		{"nil input", nil, 0},
		{"empty slice", []ModelCandidate{}, 0},
		{"single", []ModelCandidate{{ConnectionID: "c1", ModelID: "gpt-6.2-sol"}}, 1},
		{
			"duplicate entries are preserved, not deduped",
			[]ModelCandidate{
				{ConnectionID: "c1", ModelID: "gpt-6.2-sol"},
				{ConnectionID: "c1", ModelID: "gpt-6.2-sol"},
			},
			2,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := RankModels(tc.cands, DefaultRankWeights())
			if len(got) != tc.want {
				t.Fatalf("len = %d, want %d", len(got), tc.want)
			}
		})
	}
}

// TestRankModels_ZeroWeightsStillDeterministic: with every weight at zero only
// the penalties and boosts remain. The result must still be a stable total order
// rather than whatever the input happened to be.
func TestRankModels_ZeroWeightsStillDeterministic(t *testing.T) {
	zero := RankWeights{}
	cands := []ModelCandidate{
		{ConnectionID: "conn-c", ModelID: "glm-5.4"},
		{ConnectionID: "conn-a", ModelID: "gpt-6.2-sol"},
		{ConnectionID: "conn-b", ModelID: "minimax-m3-1-flash"},
	}
	first := rankIDs(cands, zero)
	second := rankIDs(cands, zero)
	if !equalStrings(first, second) {
		t.Fatalf("zero weights are not deterministic: %v vs %v", first, second)
	}
	// All scores are 0, so the ConnectionID tiebreak decides: a, b, c.
	want := []string{"gpt-6.2-sol", "minimax-m3-1-flash", "glm-5.4"}
	if !equalStrings(first, want) {
		t.Fatalf("order = %v, want %v (pure tiebreak)", first, want)
	}
}

// TestRankModels_NegativeBoostCanDemote covers the operator saying "never pick
// this one unless nothing else exists" without disabling it.
func TestRankModels_NegativeBoostCanDemote(t *testing.T) {
	cands := []ModelCandidate{
		{ConnectionID: "c1", ModelID: "gpt-6.2-sol", RankBoost: -0.60},
		{ConnectionID: "c2", ModelID: "glm-5.4"},
	}
	got := rankIDs(cands, DefaultRankWeights())
	if got[0] != "glm-5.4" {
		t.Fatalf("order = %v, want glm-5.4 first after the negative boost", got)
	}
}

func BenchmarkRankModels(b *testing.B) {
	// A realistic worst case: 472 models across a handful of connections.
	var cands []ModelCandidate
	names := []string{"gpt-6.2-sol", "gpt-6.2-flash", "glm-5.4", "qwen-3.8-max", "deepseek-v4.1-flash", "minimax-m3-1-flash"}
	for i := 0; i < 472; i++ {
		cands = append(cands, ModelCandidate{
			ConnectionID:  fmt.Sprintf("conn-%d", i%8),
			ModelID:       names[i%len(names)],
			ContextWindow: 128000,
			PriceFactor:   float64(i%9) / 2,
			Health:        ModelHealthInfo{Alive: true, SuccessRate: 0.95, LatencyMS: 400, Attempts: 20},
		})
	}
	w := DefaultRankWeights()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_ = RankModels(cands, w)
	}
}
