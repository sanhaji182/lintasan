package server

import "testing"

func TestShouldSampleShadow(t *testing.T) {
	cfg := shadowMirrorConfig{
		Enabled:     true,
		TargetModel: "gpt-4o-mini",
		SourceModel: "gpt-4o",
		SampleRate:  0.25,
	}
	if !shouldSampleShadow(cfg, "gpt-4o", 0.10) {
		t.Fatal("expected roll 0.10 < 0.25 to sample")
	}
	if shouldSampleShadow(cfg, "gpt-4o", 0.50) {
		t.Fatal("expected roll 0.50 >= 0.25 not to sample")
	}
	if shouldSampleShadow(cfg, "claude-sonnet-4-5", 0.01) {
		t.Fatal("expected non-matching source model not to sample")
	}
	// Never mirror target onto itself even if SourceModel is empty
	cfgAll := shadowMirrorConfig{Enabled: true, TargetModel: "gpt-4o-mini", SampleRate: 1.0}
	if shouldSampleShadow(cfgAll, "gpt-4o-mini", 0.0) {
		t.Fatal("must never mirror a model onto itself")
	}
	if !shouldSampleShadow(cfgAll, "gpt-5", 0.5) {
		t.Fatal("expected wildcard source model to sample other models")
	}
}
