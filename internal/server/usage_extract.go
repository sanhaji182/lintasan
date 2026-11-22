package server

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
	"time"
)

// extractUsageFromJSON parses real upstream token usage from an OpenAI,
// Anthropic, or Gemini non-streaming JSON response body.
// Returns (tokensIn, tokensOut, cachedTokens). Zero values mean the upstream
// did not include that field.
func extractUsageFromJSON(body []byte) (tokensIn, tokensOut, cachedTokens int) {
	if len(body) == 0 {
		return 0, 0, 0
	}
	var obj map[string]any
	if err := json.Unmarshal(body, &obj); err != nil {
		return 0, 0, 0
	}
	return extractUsageFromMap(obj)
}

func extractUsageFromMap(obj map[string]any) (tokensIn, tokensOut, cachedTokens int) {
	if u, ok := obj["usage"].(map[string]any); ok {
		// OpenAI format
		tokensIn = jsonInt(u["prompt_tokens"])
		tokensOut = jsonInt(u["completion_tokens"])
		if details, ok := u["prompt_tokens_details"].(map[string]any); ok {
			cachedTokens = jsonInt(details["cached_tokens"])
		}
		// Anthropic format fallback
		if tokensIn == 0 {
			tokensIn = jsonInt(u["input_tokens"])
		}
		if tokensOut == 0 {
			tokensOut = jsonInt(u["output_tokens"])
		}
		if cachedTokens == 0 {
			cachedTokens = jsonInt(u["cache_read_input_tokens"])
		}
		return tokensIn, tokensOut, cachedTokens
	}
	// Gemini usageMetadata format
	if u, ok := obj["usageMetadata"].(map[string]any); ok {
		tokensIn = jsonInt(u["promptTokenCount"])
		tokensOut = jsonInt(u["candidatesTokenCount"])
		cachedTokens = jsonInt(u["cachedContentTokenCount"])
		return tokensIn, tokensOut, cachedTokens
	}
	return 0, 0, 0
}

// extractUsageFromSSE scans an accumulated SSE stream buffer for provider
// usage objects (OpenAI final usage chunk, Anthropic message_start/message_delta,
// or Gemini usageMetadata).
func extractUsageFromSSE(streamBytes []byte) (tokensIn, tokensOut, cachedTokens int) {
	if len(streamBytes) == 0 {
		return 0, 0, 0
	}
	lines := bytes.Split(streamBytes, []byte("\n"))
	for _, rawLine := range lines {
		line := strings.TrimSpace(string(rawLine))
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		payload := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if payload == "" || payload == "[DONE]" {
			continue
		}
		var obj map[string]any
		if err := json.Unmarshal([]byte(payload), &obj); err != nil {
			continue
		}
		in, out, cached := extractUsageFromMap(obj)
		// Anthropic message_start wraps usage under obj["message"]["usage"]
		if in == 0 && out == 0 {
			if msg, ok := obj["message"].(map[string]any); ok {
				in, out, cached = extractUsageFromMap(msg)
			}
		}
		if in > 0 {
			tokensIn = in
		}
		if out > 0 {
			tokensOut = out
		}
		if cached > 0 {
			cachedTokens = cached
		}
	}
	return tokensIn, tokensOut, cachedTokens
}

// extractSSEDataChunksJSON extracts the JSON data lines from an SSE stream
// (excluding [DONE]) and encodes them as a JSON array string for cache.SaveStreamMatch.
func extractSSEDataChunksJSON(streamBytes []byte) (string, int) {
	if len(streamBytes) == 0 {
		return "", 0
	}
	var chunks []string
	lines := bytes.Split(streamBytes, []byte("\n"))
	for _, rawLine := range lines {
		line := strings.TrimSpace(string(rawLine))
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		payload := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if payload == "" || payload == "[DONE]" {
			continue
		}
		chunks = append(chunks, payload)
	}
	if len(chunks) == 0 {
		return "", 0
	}
	b, err := json.Marshal(chunks)
	if err != nil {
		return "", 0
	}
	return string(b), len(chunks)
}

// completionJSONToSSEFrames converts a cached non-streaming OpenAI chat
// completion JSON response into valid OpenAI SSE delta frames + [DONE] so
// streaming clients receive spec-compliant chunks on semantic cache hits.
func completionJSONToSSEFrames(fallbackModel string, respBody []byte) []byte {
	var parsed map[string]any
	if err := json.Unmarshal(respBody, &parsed); err != nil {
		return []byte("data: " + string(respBody) + "\n\ndata: [DONE]\n\n")
	}
	id, _ := parsed["id"].(string)
	if id == "" {
		id = fmt.Sprintf("chatcmpl-cache-%d", time.Now().UnixNano())
	}
	model, _ := parsed["model"].(string)
	if model == "" {
		model = fallbackModel
	}
	created := time.Now().Unix()

	var content string
	finishReason := "stop"
	if choices, ok := parsed["choices"].([]any); ok && len(choices) > 0 {
		if c0, ok := choices[0].(map[string]any); ok {
			if msg, ok := c0["message"].(map[string]any); ok {
				content, _ = msg["content"].(string)
			}
			if fr, ok := c0["finish_reason"].(string); ok && fr != "" {
				finishReason = fr
			}
		}
	}

	chunk1, _ := json.Marshal(map[string]any{
		"id":      id,
		"object":  "chat.completion.chunk",
		"created": created,
		"model":   model,
		"choices": []map[string]any{{
			"index":         0,
			"delta":         map[string]any{"role": "assistant", "content": content},
			"finish_reason": nil,
		}},
	})
	chunk2, _ := json.Marshal(map[string]any{
		"id":      id,
		"object":  "chat.completion.chunk",
		"created": created,
		"model":   model,
		"choices": []map[string]any{{
			"index":         0,
			"delta":         map[string]any{},
			"finish_reason": finishReason,
		}},
	})

	var out bytes.Buffer
	out.WriteString("data: ")
	out.Write(chunk1)
	out.WriteString("\n\ndata: ")
	out.Write(chunk2)
	out.WriteString("\n\ndata: [DONE]\n\n")
	return out.Bytes()
}

func jsonInt(v any) int {
	switch n := v.(type) {
	case float64:
		return int(n)
	case int:
		return n
	case int64:
		return int(n)
	default:
		return 0
	}
}
