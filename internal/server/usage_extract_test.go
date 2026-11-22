package server

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestExtractUsageFromJSON_OpenAIAnthropicGemini(t *testing.T) {
	// OpenAI with cached tokens
	in, out, cached := extractUsageFromJSON([]byte(`{
		"usage": {
			"prompt_tokens": 1200,
			"completion_tokens": 350,
			"prompt_tokens_details": {"cached_tokens": 800}
		}
	}`))
	if in != 1200 || out != 350 || cached != 800 {
		t.Fatalf("OpenAI usage: got (%d,%d,%d), want (1200,350,800)", in, out, cached)
	}

	// Anthropic with cache_read_input_tokens
	in, out, cached = extractUsageFromJSON([]byte(`{
		"usage": {
			"input_tokens": 500,
			"output_tokens": 125,
			"cache_read_input_tokens": 400
		}
	}`))
	if in != 500 || out != 125 || cached != 400 {
		t.Fatalf("Anthropic usage: got (%d,%d,%d), want (500,125,400)", in, out, cached)
	}

	// Gemini usageMetadata
	in, out, cached = extractUsageFromJSON([]byte(`{
		"usageMetadata": {
			"promptTokenCount": 900,
			"candidatesTokenCount": 200,
			"cachedContentTokenCount": 600
		}
	}`))
	if in != 900 || out != 200 || cached != 600 {
		t.Fatalf("Gemini usage: got (%d,%d,%d), want (900,200,600)", in, out, cached)
	}
}

func TestExtractUsageFromSSE(t *testing.T) {
	sse := strings.Join([]string{
		`data: {"id":"1","choices":[{"delta":{"content":"Hi"}}]}`,
		``,
		`data: {"id":"1","choices":[],"usage":{"prompt_tokens":42,"completion_tokens":17,"prompt_tokens_details":{"cached_tokens":10}}}`,
		``,
		`data: [DONE]`,
		``,
	}, "\n")

	in, out, cached := extractUsageFromSSE([]byte(sse))
	if in != 42 || out != 17 || cached != 10 {
		t.Fatalf("SSE usage: got (%d,%d,%d), want (42,17,10)", in, out, cached)
	}

	chunksJSON, n := extractSSEDataChunksJSON([]byte(sse))
	if n != 2 {
		t.Fatalf("expected 2 SSE data chunks, got %d (%s)", n, chunksJSON)
	}
	var parsed []string
	if err := json.Unmarshal([]byte(chunksJSON), &parsed); err != nil || len(parsed) != 2 {
		t.Fatalf("invalid chunks JSON: %v (%s)", err, chunksJSON)
	}
}

func TestCompletionJSONToSSEFrames(t *testing.T) {
	nonStream := []byte(`{"id":"chatcmpl-123","model":"gpt-4o","choices":[{"index":0,"message":{"role":"assistant","content":"Hello cached"},"finish_reason":"stop"}]}`)
	frames := string(completionJSONToSSEFrames("gpt-4o", nonStream))
	if !strings.Contains(frames, `"object":"chat.completion.chunk"`) {
		t.Fatalf("expected chat.completion.chunk object, got: %s", frames)
	}
	if !strings.Contains(frames, `"content":"Hello cached"`) {
		t.Fatalf("expected delta content, got: %s", frames)
	}
	if !strings.HasSuffix(frames, "data: [DONE]\n\n") {
		t.Fatalf("expected trailing [DONE], got: %s", frames)
	}
}
