package metrics

import (
	"bytes"
	"strings"
	"testing"
)

func TestTTFTCollector(t *testing.T) {
	ObserveTTFT(0.18)
	ObserveTTFT(1.4)

	var buf bytes.Buffer
	TTFTCollector(&buf)
	out := buf.String()
	if !strings.Contains(out, "# TYPE lintasan_llm_ttft_seconds histogram") {
		t.Fatalf("missing histogram TYPE header: %s", out)
	}
	if !strings.Contains(out, "lintasan_llm_ttft_seconds_count") {
		t.Fatalf("missing count metric: %s", out)
	}
}
