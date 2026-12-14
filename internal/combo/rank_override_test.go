package combo

import (
	"testing"
)

// ─────────────────────────────────────────────────────────────────────────────
// Locked decision #1 (2026-12-13) — per-model quality_override.
//
// The rule, verbatim from the decision: the "smart" score is the model-NAME
// heuristic PLUS an optional quality_override slot; when quality_override is
// NOT NULL it wins OUTRIGHT over the heuristic (used as-is, 0..1).
//
// This file tests the part of that decision the router was not honouring. The
// column existed, the store read it, the API displayed it — and combo.ExplainRank
// scored purely from the model name, so modelQualityOverride had zero callers.
//
// THREE THINGS THE OVERRIDE MUST NOT DO, because "menang mutlak" is scoped to
// one axis and locked decision #2 gives no exemption:
//
//	1. It must not bypass the uncensored penalty.
//	2. It must not bypass the dead penalty.
//	3. It must not flatten the other axes (health/latency/context/cost/boost) —
//	   otherwise a hand-tuned smartness score makes rank_boost and health inert.
//
// And one thing it MUST do that a float64 field could not express: 0.0 has to
// mean "score zero", not "unset".
// ─────────────────────────────────────────────────────────────────────────────

// f64 is the pointer helper every test below uses. Taking the address of a
// literal inline is not possible in Go, and a shared package-level pointer would
// invite mutation between tests.
func f64(v float64) *float64 { return &v }

// TestRankModels_QualityOverrideBeatsNameHeuristic is the headline case: the
// override must beat the NAME, not merely move the score a bit.
//
// TWO PARTS, because the arithmetic has a ceiling worth writing down.
//
// PART 1 (pure axis, everything else neutral and identical): "tiny" scores 0.144
// by name and 0.95 by override; "claude-opus-4" scores 0.92 by name. Nothing but
// the smartness axis differs, so this passes ONLY if the override actually
// replaced the heuristic.
//
// PART 2 (the decision's own example, "opus-9"): SmartnessScore clamps to 1.0,
// and opus+version 9 computes 0.72+0.45 = 1.17 — so an override of 0.95 CANNOT
// exceed an opus-9 name score on the smartness axis alone. That is a real
// property of the heuristic, not a bug in the override, and pretending otherwise
// would be a test that passes for the wrong reason. The honest scenario is the
// realistic one: opus-9 is cold (unmeasured), 8x the price and 4000ms slow, while
// the operator's 0.95 verdict on the tiny model is backed by 20 clean samples at
// 0.5x price and 200ms.
//
// PART 2 is written as a RED-GREEN PAIR over the SAME two candidates: without the
// override the tiny model loses badly, with it the tiny model wins. Same health,
// same price, same latency, same context in both runs — the only difference is
// whether QualityOverride is set, which isolates it as the cause.
func TestRankModels_QualityOverrideBeatsNameHeuristic(t *testing.T) {
	w := DefaultRankWeights()

	// ── PART 1: pure smartness axis, all other axes neutral ──────────────────
	neutral := ModelHealthInfo{Alive: true, Attempts: 0} // cold 0.8 for both
	tinyPure := ModelCandidate{
		ConnectionID: "conn-tiny", ModelID: "tiny",
		QualityOverride: f64(0.95), Health: neutral,
	}
	opusPure := ModelCandidate{
		ConnectionID: "conn-opus", ModelID: "claude-opus-4",
		Health: neutral,
	}
	// Precondition: by name the opus model is far ahead, so the flip below cannot
	// be an accident of the other axes (which are identical).
	if SmartnessScore("claude-opus-4")-SmartnessScore("tiny") < 0.70 {
		t.Fatalf("precondition broken: name gap is only %.4f",
			SmartnessScore("claude-opus-4")-SmartnessScore("tiny"))
	}
	rankedPure := RankModels([]ModelCandidate{opusPure, tinyPure}, w)
	if rankedPure[0].ModelID != "tiny" {
		t.Fatalf("PART 1: winner = %q, want tiny — with every other axis identical the override must "+
			"win on smartness alone (tiny 0.95 override vs opus-4 %.3f by name)\\n  order: %v",
			rankedPure[0].ModelID, SmartnessScore("claude-opus-4"), rankIDs([]ModelCandidate{opusPure, tinyPure}, w))
	}

	// ── PART 2: the "opus-9" case, as a red-green pair ───────────────────────
	// Health/price/latency/context are IDENTICAL between the two runs below.
	tinyHealth := ModelHealthInfo{Alive: true, SuccessRate: 1.0, LatencyMS: 200, Attempts: 20}
	opusHealth := ModelHealthInfo{Alive: true, Attempts: 0} // cold: no evidence
	base := func(override *float64) []ModelCandidate {
		return []ModelCandidate{
			{
				ConnectionID: "conn-tiny", ModelID: "tiny",
				QualityOverride: override,
				PriceFactor:     0.5, ContextWindow: 128000, Health: tinyHealth,
			},
			{
				ConnectionID: "conn-opus", ModelID: "claude-opus-9",
				PriceFactor: 8.0, ContextWindow: 128000, Health: opusHealth,
			},
		}
	}

	without := RankModels(base(nil), w)
	if without[0].ModelID != "claude-opus-9" {
		t.Fatalf("PART 2 precondition: without the override the winner is %q, expected the opus name to "+
			"lead — if this changes, the red-green pair below proves nothing",
			without[0].ModelID)
	}

	with := RankModels(base(f64(0.95)), w)
	if with[0].ModelID != "tiny" {
		t.Fatalf("PART 2: with a 0.95 override the winner is %q, want tiny — the operator's verdict must "+
			"be able to beat an opus-class NAME\n%s", with[0].ModelID, rankTrace(base(f64(0.95)), w))
	}

	// The axis is REPLACED, so Smartness must equal the override exactly — not a
	// blend of override and heuristic, and not the override minus a penalty.
	b := ExplainRank(ModelCandidate{ModelID: "tiny", QualityOverride: f64(0.95), Health: tinyHealth}, w)
	if !almostEqual(b.Smartness, 0.95) {
		t.Fatalf("Smartness = %.6f, want the override 0.95 verbatim (no blending, no penalty)",
			b.Smartness)
	}
	if b.SmartnessSource != SmartnessSourceOverride {
		t.Fatalf("SmartnessSource = %q, want %q", b.SmartnessSource, SmartnessSourceOverride)
	}

	// And the same candidate WITHOUT the override must still score by name —
	// otherwise the comparison above would be measuring something else.
	bName := ExplainRank(ModelCandidate{ModelID: "tiny", Health: tinyHealth}, w)
	if !almostEqual(bName.Smartness, SmartnessScore("tiny")) {
		t.Fatalf("no-override smartness = %.6f, want the heuristic %.6f",
			bName.Smartness, SmartnessScore("tiny"))
	}
	if bName.SmartnessSource != SmartnessSourceName {
		t.Fatalf("no-override SmartnessSource = %q, want %q", bName.SmartnessSource, SmartnessSourceName)
	}
}

// TestRankModels_QualityOverrideDoesNotBypassUncensorPenalty pins the boundary
// of "menang mutlak": it replaces the smartness axis and nothing else.
//
// Two models identical in every respect except the uncensored variant marker,
// with the SAME override on both. If the override were allowed to suppress the
// penalty the scores would tie; locked decision #2 gives no such exemption, so
// the clean model must win by exactly the uncensor weight.
func TestRankModels_QualityOverrideDoesNotBypassUncensorPenalty(t *testing.T) {
	w := DefaultRankWeights()

	cands := []ModelCandidate{
		{ConnectionID: "c-dirty", ModelID: "glm-5.4-uncencored", QualityOverride: f64(0.90)},
		{ConnectionID: "c-clean", ModelID: "glm-5.4", QualityOverride: f64(0.90)},
	}

	got := rankIDs(cands, w)
	if got[0] != "glm-5.4" {
		t.Fatalf("order = %v, want the clean variant first — an override replaces the smartness "+
			"axis only and must not exempt a model from the uncensored penalty", got)
	}
	if len(got) != 2 {
		t.Fatalf("RankModels returned %d candidates for 2 inputs — the penalised one must stay "+
			"selectable", len(got))
	}

	dirty := ExplainRank(cands[0], w)
	clean := ExplainRank(cands[1], w)
	if !almostEqual(dirty.UncensorPenalty, w.Uncensor) {
		t.Fatalf("UncensorPenalty = %v, want the weight %v despite the override",
			dirty.UncensorPenalty, w.Uncensor)
	}
	if diff := clean.Score - dirty.Score; !almostEqual(diff, w.Uncensor) {
		t.Fatalf("score gap = %.17f, want exactly the uncensor weight %.17f — the override is "+
			"suppressing part of the penalty", diff, w.Uncensor)
	}
}

// TestRankModels_QualityOverrideZeroIsHonoured is the reason the field is a
// *float64 rather than a float64.
//
// An operator writing 0.0 means "this model is worthless to me". A plain float64
// with `if override != 0` would read that as "unset" and fall back to the name —
// so a model the operator explicitly buried would rank by its name instead. The
// assertion is deliberately the harsh one: at 0.0 the model must LOSE to a model
// that only scores 0.40 by name.
func TestRankModels_QualityOverrideZeroIsHonoured(t *testing.T) {
	w := DefaultRankWeights()

	// By name, "glm-5.4" is 0.522 and would beat "mini" (0.40 class, no version
	// → 0.288). The override must invert that.
	if SmartnessScore("glm-5.4") <= SmartnessScore("mini") {
		t.Fatalf("precondition broken: the name heuristic already ranks mini above glm-5.4")
	}

	buried := ModelCandidate{ConnectionID: "c-buried", ModelID: "glm-5.4", QualityOverride: f64(0)}
	byName := ModelCandidate{ConnectionID: "c-name", ModelID: "mini"}

	b := ExplainRank(buried, w)
	if b.Smartness != 0 {
		t.Fatalf("Smartness = %v, want exactly 0 — an override of 0.0 is a score, not 'unset'", b.Smartness)
	}
	if b.SmartnessSource != SmartnessSourceOverride {
		t.Fatalf("SmartnessSource = %q, want %q (0.0 is a real override)",
			b.SmartnessSource, SmartnessSourceOverride)
	}

	got := rankIDs([]ModelCandidate{buried, byName}, w)
	if got[0] != "mini" {
		t.Fatalf("order = %v, want mini first — an override of 0.0 must be honoured, not treated "+
			"as absent and silently replaced by the name heuristic", got)
	}
}

// TestRankModels_OverrideOnlyReplacesSmartnessAxis proves the composite is still
// a composite for overridden models.
//
// Two candidates with the SAME override: smartness, context and price are then
// identical, so only health can decide. If wiring the override had short-circuited
// the rest of ExplainRank, these two would tie and fall through to the
// ConnectionID tiebreak ("c-a" wins) — the test asserts the opposite.
func TestRankModels_OverrideOnlyReplacesSmartnessAxis(t *testing.T) {
	w := DefaultRankWeights()

	// Connection IDs are chosen so the DETERMINISTIC TIEBREAK would pick the
	// sick model: c-a < c-z. That makes a tie indistinguishable from a failure.
	sick := ModelCandidate{
		ConnectionID: "c-a", ModelID: "glm-5.4", QualityOverride: f64(0.60),
		PriceFactor: 1.0, ContextWindow: 128000,
		Health: ModelHealthInfo{Alive: true, SuccessRate: 0.10, LatencyMS: 500, Attempts: 20},
	}
	healthy := ModelCandidate{
		ConnectionID: "c-z", ModelID: "glm-5.4", QualityOverride: f64(0.60),
		PriceFactor: 1.0, ContextWindow: 128000,
		Health: ModelHealthInfo{Alive: true, SuccessRate: 1.00, LatencyMS: 500, Attempts: 20},
	}

	got := rankIDs([]ModelCandidate{sick, healthy}, w)
	if got[0] != "glm-5.4" {
		t.Fatalf("order = %v", got)
	}
	ranked := RankModels([]ModelCandidate{sick, healthy}, w)
	if ranked[0].ConnectionID != "c-z" {
		t.Fatalf("winner connection = %q, want c-z (the healthy one) — with equal overrides the "+
			"health axis must still decide, otherwise rank_boost and health are dead weight for "+
			"every overridden model", ranked[0].ConnectionID)
	}

	bs, bh := ExplainRank(sick, w), ExplainRank(healthy, w)
	if !almostEqual(bs.Smartness, bh.Smartness) {
		t.Fatalf("smartness %.6f vs %.6f, want equal (same override)", bs.Smartness, bh.Smartness)
	}
	if bh.Score-bs.Score <= 0 {
		t.Fatalf("healthy score %.6f is not above sick %.6f — the override is flattening the "+
			"composite instead of replacing one axis", bh.Score, bs.Score)
	}
}

// TestRankModels_QualityOverrideDoesNotBypassDeadPenalty: the dead penalty is
// the other hard gate. A hand-tuned smartness score must not resurrect a model
// the health probe has marked dead.
func TestRankModels_QualityOverrideDoesNotBypassDeadPenalty(t *testing.T) {
	w := DefaultRankWeights()

	dead := ModelCandidate{
		ConnectionID: "c-dead", ModelID: "glm-5.4", QualityOverride: f64(1.0),
		Health: ModelHealthInfo{Alive: false, Attempts: 15},
	}
	live := ModelCandidate{
		ConnectionID: "c-live", ModelID: "tiny", QualityOverride: f64(0.0),
		Health: ModelHealthInfo{Alive: true, SuccessRate: 1.0, Attempts: 10},
	}

	got := rankIDs([]ModelCandidate{dead, live}, w)
	if got[0] != "tiny" {
		t.Fatalf("order = %v, want the max-override DEAD model last — an override replaces the "+
			"smartness axis, it does not declare the model alive", got)
	}
	if b := ExplainRank(dead, w); !almostEqual(b.DeadPenalty, 1.0) {
		t.Fatalf("DeadPenalty = %v on an overridden dead model, want 1.0", b.DeadPenalty)
	}
}

// TestExplainRank_ReportsSmartnessSource is the display contract from locked
// decision #1: the SOURCE of the score must be reportable, not just its value.
//
// A dashboard showing "0.95" without "override" presents a human's opinion as a
// measurement, which is the failure this field exists to prevent.
func TestExplainRank_ReportsSmartnessSource(t *testing.T) {
	w := DefaultRankWeights()

	tests := []struct {
		name string
		cand ModelCandidate
		want string
	}{
		{"no override → name", ModelCandidate{ModelID: "glm-5.4"}, SmartnessSourceName},
		{"override 0.95 → override", ModelCandidate{ModelID: "glm-5.4", QualityOverride: f64(0.95)}, SmartnessSourceOverride},
		{"override 1.0 → override", ModelCandidate{ModelID: "glm-5.4", QualityOverride: f64(1.0)}, SmartnessSourceOverride},
		{"override 0.0 → override", ModelCandidate{ModelID: "glm-5.4", QualityOverride: f64(0.0)}, SmartnessSourceOverride},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := ExplainRank(tc.cand, w).SmartnessSource; got != tc.want {
				t.Fatalf("SmartnessSource = %q, want %q", got, tc.want)
			}
		})
	}

	// The source strings are part of the API surface (the dashboard switches on
	// them), so pin the exact literals rather than trusting the constants.
	if SmartnessSourceName != "name" || SmartnessSourceOverride != "override" {
		t.Fatalf("source constants = %q/%q, want \"name\"/\"override\"",
			SmartnessSourceName, SmartnessSourceOverride)
	}
}

// TestRankModels_QualityOverrideIsClamped keeps a bad stored value from
// dominating the composite.
//
// Every other component is 0..1 and the dead penalty is sized against that
// assumption. A hand-edited DB row holding 7.5 would otherwise beat every model
// in the fleet no matter what the weights said, making the weights decorative.
func TestRankModels_QualityOverrideIsClamped(t *testing.T) {
	w := DefaultRankWeights()

	tests := []struct {
		name     string
		override float64
		want     float64
	}{
		{"above range clamps to 1", 7.5, 1.0},
		{"below range clamps to 0", -3.0, 0.0},
		{"in range is untouched", 0.42, 0.42},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			b := ExplainRank(ModelCandidate{ModelID: "glm-5.4", QualityOverride: f64(tc.override)}, w)
			if !almostEqual(b.Smartness, tc.want) {
				t.Fatalf("Smartness = %v for override %v, want %v", b.Smartness, tc.override, tc.want)
			}
			// Still reported as an override: clamping is not a rejection.
			if b.SmartnessSource != SmartnessSourceOverride {
				t.Fatalf("SmartnessSource = %q, want %q", b.SmartnessSource, SmartnessSourceOverride)
			}
		})
	}
}

// TestRankModels_QualityOverrideKeepsRankBoostLive: rank_boost is an additive
// nudge on top of the composite, so it must still be able to flip two models
// whose smartness axis is set by the operator.
func TestRankModels_QualityOverrideKeepsRankBoostLive(t *testing.T) {
	w := DefaultRankWeights()

	// Identical overrides, so smartness cannot decide. The boost must.
	loser := ModelCandidate{ConnectionID: "c-a", ModelID: "glm-5.4", QualityOverride: f64(0.70)}
	boosted := ModelCandidate{ConnectionID: "c-z", ModelID: "glm-5.4", QualityOverride: f64(0.70), RankBoost: 0.20}

	ranked := RankModels([]ModelCandidate{loser, boosted}, w)
	if ranked[0].ConnectionID != "c-z" {
		t.Fatalf("winner = %q, want c-z — rank_boost must stay live for overridden models "+
			"(without it the c-a tiebreak wins)", ranked[0].ConnectionID)
	}
}

// TestRankModels_OverrideDoesNotChangeUnoverriddenModels is the "no collateral
// damage" check: models without an override must score exactly as they did
// before this feature existed.
//
// It compares against SmartnessScore directly rather than a magic number, so a
// future change to the heuristic does not make this test lie.
func TestRankModels_OverrideDoesNotChangeUnoverriddenModels(t *testing.T) {
	w := DefaultRankWeights()
	for _, id := range []string{"gpt-6.2-sol", "minimax-m3-1-flash", "glm-5.4", "some-tiny-model", ""} {
		b := ExplainRank(ModelCandidate{ModelID: id}, w)
		if want := SmartnessScore(id); !almostEqual(b.Smartness, want) {
			t.Fatalf("%q: Smartness = %.6f, want the heuristic %.6f — a nil override must be a "+
				"pure pass-through", id, b.Smartness, want)
		}
		if b.SmartnessSource != SmartnessSourceName {
			t.Fatalf("%q: SmartnessSource = %q, want %q", id, b.SmartnessSource, SmartnessSourceName)
		}
	}
}
