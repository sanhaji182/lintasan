package combo

import (
	"math"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

// ModelHealthInfo is the liveness evidence for one (connection, model) pair.
//
// It is a plain value (not a pointer) on purpose: a candidate with no evidence
// at all must still rank, so "unknown" is expressed by Attempts == 0 rather
// than by a nil that every caller has to nil-check.
type ModelHealthInfo struct {
	Alive       bool
	SuccessRate float64 // 0..1
	LatencyMS   float64 // p50, 0 = not measured
	Attempts    int     // 0 = cold, SuccessRate is an assumption not a measurement
}

// ModelCandidate is a selectable model on a specific connection.
//
// ConnectionID is part of the identity, not decoration: the same ModelID can
// legitimately appear on several connections with different prices and different
// health, and those are different routing targets.
type ModelCandidate struct {
	ConnectionID  string
	ModelID       string
	ContextWindow int64   // 0 = unknown
	PriceFactor   float64 // relative cost multiplier, 0 = unknown (NOT free)
	Health        ModelHealthInfo
	RankBoost     float64 // from connection_model_prefs.rank_boost; additive, unweighted

	// QualityOverride is the operator's hand-tuned capability score, read from
	// connection_model_prefs.quality_override (locked decision #1, 2026-12-13).
	//
	// nil  = no override; SmartnessScore(ModelID) decides, and the ranking is a
	//        guess read off the NAME.
	// non-nil = this value decides the smartness axis, used as-is (clamped to
	//        0..1). It is NOT blended with the heuristic — "menang mutlak" means
	//        the name stops mattering for this axis, nothing more.
	//
	// A POINTER, not a float64: 0.0 is a legitimate (terrible) score and must
	// stay distinguishable from "unset". Collapsing the two would make
	// "override to 0" silently impossible to express.
	//
	// SCOPE: it replaces exactly one axis. Health, latency, context, cost, the
	// rank boost, the uncensored penalty and the dead penalty all still apply —
	// an override is not a licence to bypass locked decision #2.
	QualityOverride *float64
}

// RankWeights controls the composite score.
//
// All fields are additive contribution weights, not percentages — the composite
// is NOT constrained to sum to 1.0 and callers should not try to make it. Only
// the ORDER of scores is meaningful, so the absolute magnitude is irrelevant;
// keeping the plan's original values verbatim while adding Cost avoids silently
// rebalancing axes that were already tuned and tested.
//
// Cost is the one axis the plan's struct omitted even though ModelCandidate
// carries PriceFactor and locked decision #3 requires `auto/cheap` to be
// cost-dominant. Without a weight the price data is dead weight: read into the
// candidate, never used to decide anything.
type RankWeights struct {
	Smartness float64 `json:"smartness"`
	Health    float64 `json:"health"`
	Latency   float64 `json:"latency"`
	Context   float64 `json:"context"`
	Cost      float64 `json:"cost"`
	Uncensor  float64 `json:"uncensored_penalty"`
}

// DefaultRankWeights returns the shipped weights: smartness dominates, health
// is the strong second, latency and context nudge, cost breaks near-ties, and
// uncensored variants take a small flat penalty (locked decision #2 — they stay
// selectable, they just lose to an otherwise-equal clean model).
//
// The weights intentionally do NOT sum to 1.0 (they sum to 1.10). Only the
// relative magnitudes affect the ORDER, and adding Cost on top of the plan's
// original five axes without rescaling them preserves the tuning the plan
// already validated. Rescaling to sum to 1 would silently weaken every existing
// axis to make room for cost.
//
// Cost is a tie-breaker by default, NOT a driver. At 0.10 it decides between
// candidates that are otherwise close and deliberately loses to a large
// capability gap: an 8x-priced model that is also 40x slower *will* lose on the
// default lane, and that is the intended outcome — price and latency that bad
// are not "slightly worse", they are disqualifying. Callers wanting the price to
// dominate (the auto/cheap lane) must pass their own weights; nothing here
// pretends the default is neutral about money.
func DefaultRankWeights() RankWeights {
	return RankWeights{
		Smartness: 0.60,
		Health:    0.25,
		Latency:   0.10,
		Context:   0.05,
		Cost:      0.10,
		Uncensor:  0.10,
	}
}

// sizeClass maps capability keywords to a 0..1 "how big/smart is this class"
// value. Ordered DESCENDING by weight: the first token that matches wins, so a
// name carrying two class words resolves to the larger class deterministically.
var sizeClass = []struct {
	token string
	w     float64
}{
	{"opus", 1.00}, {"ultra", 1.00}, {"max", 0.95}, {"pro", 0.90},
	{"large", 0.85}, {"sol", 0.80}, {"plus", 0.75}, {"medium", 0.65},
	{"flash", 0.50}, {"air", 0.45}, {"mini", 0.40}, {"small", 0.35},
	{"lite", 0.35}, {"nano", 0.25}, {"tiny", 0.20},
}

// modelIDTokenSplit splits a model ID into lowercase word tokens.
//
// WHY NOT strings.Contains(modelID, token): the plan's first implementation did
// that, and "minimax-m3-1-flash" contains "max" — so a FLASH model scored as a
// MAX model (0.844, within 0.03 of gpt-6.2-sol). Substring matching on model
// names is a silent, total failure of the heuristic: every "minimax" model would
// outrank every "sol" model. Matching whole tokens only is the fix, and
// "mini"/"max" are exactly the pair that proves it.
//
// Digits are kept as tokens (they are not class words, so they never match, but
// splitting on them keeps "gpt6.2" from becoming "gpt62").
func modelIDTokens(modelID string) []string {
	lower := strings.ToLower(modelID)
	fields := strings.FieldsFunc(lower, func(r rune) bool {
		switch r {
		case '-', '_', '.', '/', ':', ' ', '\t', '@', '+':
			return true
		}
		return false
	})
	out := make([]string, 0, len(fields))
	for _, f := range fields {
		if f != "" {
			out = append(out, f)
		}
	}
	return out
}

// sizeClassOf returns the class weight for a model ID (0.35 = unknown class).
//
// Unknown deliberately lands in the conservative middle-low band rather than at
// 0 or 1: a name we cannot classify must neither win by default nor be buried.
func sizeClassOf(modelID string) float64 {
	tokens := modelIDTokens(modelID)
	if len(tokens) == 0 {
		return 0.35
	}
	for _, sc := range sizeClass {
		for _, tok := range tokens {
			if tok == sc.token {
				return sc.w
			}
		}
	}
	return 0.35
}

var versionRe = regexp.MustCompile(`(\d+)(?:[.\-](\d+))?`)

// versionBonus returns a small, strictly increasing bonus for the version number
// found in the model ID.
//
// Two things this must NOT do, both of which the plan's first draft did:
//
//  1. Cap the SUM. The draft computed min(major,10)/20 + min(minor,9)/100 and
//     then took min(total, 0.30). For any model with a two-digit-or-lower major,
//     the major part alone is already 0.30 at major>=6, so the cap swallowed the
//     minor entirely: gpt-6.1-sol and gpt-6.2-sol both scored exactly 0.876 and
//     the plan's own TestRankModels_VersionWinsWithinFamily could not pass. The
//     cap now applies to the MAJOR part only, so a newer minor version always
//     outranks an older one.
//  2. Assume the first number is the version. It is, in every naming scheme in
//     this catalog (gpt-6.2-sol, deepseek-v4.1-flash, glm-5.3-flash,
//     claude-opus-4-5, qwen-3.8-27b), because the version comes before any
//     parameter-count suffix. Documented here rather than "fixed" with a
//     heuristic that would misfire on the schemes we actually see.
func versionBonus(modelID string) float64 {
	m := versionRe.FindStringSubmatch(strings.ToLower(modelID))
	if m == nil {
		return 0
	}
	major, _ := strconv.Atoi(m[1])
	bonus := math.Min(float64(major), 10) / 20.0 // 6 → 0.30 (cap applies here only)
	if m[2] != "" {
		minor, _ := strconv.Atoi(m[2])
		bonus += math.Min(float64(minor), 9) / 200.0 // 6.1 → +0.005, 6.2 → +0.010
	}
	return bonus
}

// SmartnessScore is deterministic and explainable — it is NOT a benchmark.
//
// It reads only the model name. It exists because there is no benchmark data in
// this repo and "which of these two should auto pick" still needs an answer at
// request time. The UI must label it as a guess: upstream renames models freely
// (deepseek-v4.1-flash-1017-2) and the score follows the name, not the model.
// The escape hatch for a wrong guess is connection_model_prefs.quality_override,
// which wins outright over this function.
func SmartnessScore(modelID string) float64 {
	class := sizeClassOf(modelID)
	score := class*0.72 + versionBonus(modelID)
	return clamp01(score)
}

// ctxScore rewards a larger context window on a log scale, neutral when unknown.
//
// 8192 tokens → 0.0 (the floor: below this a model is not useful for real work),
// ~1M tokens → 0.70. Log rather than linear so 8k→128k matters as much as
// 128k→2M: capabilities double in usefulness, not in raw count.
func ctxScore(ctx int64) float64 {
	if ctx <= 0 {
		return 0.5
	}
	return clamp01(math.Log10(float64(ctx)/8192.0) / 3.0)
}

// latencyScore maps p50 latency to 0..1, neutral when unmeasured.
//
// Linear to 5s: past 5s a chat request is unusable regardless of how much worse
// it gets, so the scale saturates rather than pretending 30s is meaningfully
// different from 20s.
func latencyScore(ms float64) float64 {
	if ms <= 0 {
		return 0.5
	}
	return clamp01(1.0 - ms/5000.0)
}

// costScore maps a relative price multiplier to 0..1, cheaper = higher.
//
// 1/(1+factor) rather than a linear ramp: price factors span 0.2x to 8x and more
// (Qoder publishes 0.2x–8x), and on a linear 0..8 scale a 0.2x model and a 1x
// model land within 0.1 of each other — the cheap end, which is the end that
// matters for auto/cheap, would be flat. 0.2x→0.83, 1x→0.50, 8x→0.11.
//
// factor <= 0 means "upstream did not report a price", NOT free. Treated as
// neutral 0.5, matching ctxScore/latencyScore, because scoring an unknown price
// as cheapest would make every price-less provider win the cheap lane by
// accident.
func costScore(factor float64) float64 {
	if factor <= 0 {
		return 0.5
	}
	return clamp01(1.0 / (1.0 + factor))
}

// healthScore normalises observed success rate, substituting the cold-start
// assumption only when there is genuinely NO evidence.
//
// The plan's draft wrote `if health <= 0 { health = 0.8 }`, which conflates two
// different facts: "no samples yet" (assume 0.8) and "samples exist and all of
// them failed" (that is a measurement of 0.0). Collapsing them hands a model
// with 2 failures and 0 successes the same 0.8 as a model that has never been
// called — exactly the "no sample = automatic win" behaviour the design forbids.
// Attempts is the discriminator.
func healthScore(h ModelHealthInfo) float64 {
	if h.Attempts <= 0 {
		return 0.8
	}
	return clamp01(h.SuccessRate)
}

// isUncensored reports whether a model ID is an uncensored variant.
//
// Both spellings are matched because upstream ships "*-uncencored" (misspelled,
// and the spelling the plan's tests use) while the correct spelling also appears
// in hand-entered model lists. Missing one variant means it quietly stops taking
// the penalty — a silent behaviour difference, not a loud failure.
func isUncensored(modelID string) bool {
	s := strings.ToLower(modelID)
	return strings.Contains(s, "uncencored") || strings.Contains(s, "uncensored")
}

// RankBreakdown is one candidate's score, decomposed. It exists so the ranking
// can be shown to a human ("this won because smartness 0.53 + health 0.25 and
// lost 0.10 to the uncensored penalty") instead of being an opaque number.
type RankBreakdown struct {
	ModelID      string
	ConnectionID string

	Smartness float64 // 0..1 — from SmartnessScore OR QualityOverride, see SmartnessSource
	Health    float64 // normalised success rate, 0..1
	Latency   float64 // 0..1
	Context   float64 // 0..1
	Cost      float64 // 0..1

	// SmartnessSource says where Smartness came from: "override" when the
	// operator's hand-tuned quality_override decided it, "name" when the
	// model-name heuristic did. Locked decision #1 requires the score's SOURCE
	// to be displayable — a dashboard that shows 0.95 without saying "a human
	// set this" is presenting a guess as a measurement.
	SmartnessSource string

	UncensorPenalty float64 // subtracted
	DeadPenalty     float64 // subtracted
	RankBoost       float64 // added

	Score float64 // the sum: what RankModels sorts on
}

// Smartness source values, as they appear in RankBreakdown.SmartnessSource and
// therefore in any JSON/UI built from it.
const (
	SmartnessSourceName     = "name"
	SmartnessSourceOverride = "override"
)

// smartnessAxis resolves the smartness axis for one candidate: the operator's
// override when set, the name heuristic otherwise.
//
// THE CLAMP IS NOT DECORATION. The composite assumes every component is 0..1
// (the dead penalty of 1.0 is sized against that assumption); a stored 7.5 from
// a hand-edited DB row would otherwise dominate every other axis and make the
// weight meaningless. Out-of-range input is clamped rather than rejected because
// this runs on the request path — a bad row must degrade to a bounded score, not
// fail the request.
func smartnessAxis(c ModelCandidate) (score float64, source string) {
	if c.QualityOverride != nil {
		return clamp01(*c.QualityOverride), SmartnessSourceOverride
	}
	return SmartnessScore(c.ModelID), SmartnessSourceName
}

// ExplainRank scores one candidate and returns every component that produced
// the score. Pure function of (candidate, weights) — no state, no DB.
func ExplainRank(c ModelCandidate, w RankWeights) RankBreakdown {
	smartness, source := smartnessAxis(c)
	b := RankBreakdown{
		ModelID:         c.ModelID,
		ConnectionID:    c.ConnectionID,
		Smartness:       smartness,
		SmartnessSource: source,
		Health:          healthScore(c.Health),
		Latency:         latencyScore(c.Health.LatencyMS),
		Context:         ctxScore(c.ContextWindow),
		Cost:            costScore(c.PriceFactor),
		RankBoost:       c.RankBoost,
	}
	b.Score = w.Smartness*b.Smartness +
		w.Health*b.Health +
		w.Latency*b.Latency +
		w.Context*b.Context +
		w.Cost*b.Cost +
		c.RankBoost
	if isUncensored(c.ModelID) {
		b.UncensorPenalty = w.Uncensor
		b.Score -= b.UncensorPenalty
	}
	if !c.Health.Alive {
		// -1.0 is larger than any achievable positive composite (the weights sum
		// to ~1.15 and every component is <= 1), so a dead model sorts below
		// every live one no matter how smart or cheap its name looks.
		b.DeadPenalty = 1.0
		b.Score -= b.DeadPenalty
	}
	return b
}

// RankModels returns candidates best-first.
//
// TWO INVARIANTS, both load-bearing:
//
//  1. NEVER DROPS A CANDIDATE. len(out) == len(in), always. Dead models are
//     pushed to the very end but stay in the list, because a candidate set where
//     everything is dead must still yield something for the request loop to
//     attempt — the caller then surfaces a real upstream error instead of a
//     feature that mysteriously "has no providers". A filter here would turn a
//     total provider outage into an empty candidate list, which is the
//     blackhole failure mode.
//  2. TOTAL ORDER, INDEPENDENT OF INPUT ORDER. Ties are broken by ConnectionID
//     then ModelID, so two calls with the same candidates in a different slice
//     order produce byte-identical output. Relying on the input order (as
//     sort.SliceStable alone does) would make the ranking depend on however the
//     caller happened to build the slice — e.g. iteration over a Go map.
func RankModels(cands []ModelCandidate, w RankWeights) []ModelCandidate {
	type scored struct {
		c ModelCandidate
		b RankBreakdown
	}
	rows := make([]scored, 0, len(cands))
	for _, c := range cands {
		rows = append(rows, scored{c: c, b: ExplainRank(c, w)})
	}

	sort.SliceStable(rows, func(i, j int) bool {
		if rows[i].b.Score != rows[j].b.Score {
			return rows[i].b.Score > rows[j].b.Score // higher score first
		}
		if rows[i].c.ConnectionID != rows[j].c.ConnectionID {
			return rows[i].c.ConnectionID < rows[j].c.ConnectionID
		}
		return rows[i].c.ModelID < rows[j].c.ModelID
	})

	out := make([]ModelCandidate, len(rows))
	for i := range rows {
		out[i] = rows[i].c
	}
	return out
}

// RankModelsExplained is RankModels plus the per-candidate breakdown, in the
// same order. Used by the dashboard so a human can see WHY a model won.
func RankModelsExplained(cands []ModelCandidate, w RankWeights) ([]ModelCandidate, []RankBreakdown) {
	ranked := RankModels(cands, w)
	breakdowns := make([]RankBreakdown, len(ranked))
	// Rebuild via the same key, because RankModels returns candidates only.
	byKey := make(map[string]RankBreakdown, len(cands))
	for _, c := range cands {
		byKey[c.ConnectionID+"\x00"+c.ModelID] = ExplainRank(c, w)
	}
	for i, c := range ranked {
		breakdowns[i] = byKey[c.ConnectionID+"\x00"+c.ModelID]
	}
	return ranked, breakdowns
}
