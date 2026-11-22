package metrics

import (
	"fmt"
	"io"
	"sync"
)

// ttftBuckets are cumulative upper bounds (seconds) for LLM time-to-first-token.
var ttftBuckets = []float64{0.05, 0.1, 0.25, 0.5, 1.0, 2.5, 5.0, 10.0, 30.0}

var (
	ttftMu      sync.Mutex
	ttftCount   uint64
	ttftSum     float64
	ttftCounts  = make([]uint64, len(ttftBuckets))
)

// ObserveTTFT records a streaming Time-To-First-Token sample in seconds.
func ObserveTTFT(seconds float64) {
	if seconds < 0 {
		seconds = 0
	}
	ttftMu.Lock()
	ttftCount++
	ttftSum += seconds
	for i, bound := range ttftBuckets {
		if seconds <= bound {
			ttftCounts[i]++
		}
	}
	ttftMu.Unlock()
}

// TTFTCollector emits lintasan_llm_ttft_seconds histogram samples for GET /metrics.
func TTFTCollector(w io.Writer) {
	ttftMu.Lock()
	count := ttftCount
	sum := ttftSum
	buckets := make([]uint64, len(ttftCounts))
	copy(buckets, ttftCounts)
	ttftMu.Unlock()

	fmt.Fprintln(w, "# HELP lintasan_llm_ttft_seconds Time to first content token for streaming LLM completions.")
	fmt.Fprintln(w, "# TYPE lintasan_llm_ttft_seconds histogram")
	for i, bound := range ttftBuckets {
		fmt.Fprintf(w, "lintasan_llm_ttft_seconds_bucket{le=\"%g\"} %d\n", bound, buckets[i])
	}
	fmt.Fprintf(w, "lintasan_llm_ttft_seconds_bucket{le=\"+Inf\"} %d\n", count)
	fmt.Fprintf(w, "lintasan_llm_ttft_seconds_sum %g\n", sum)
	fmt.Fprintf(w, "lintasan_llm_ttft_seconds_count %d\n", count)
}
