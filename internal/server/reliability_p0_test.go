package server

import (
	"errors"
	"io"
	"testing"
)

func TestDedupMessages_PreservesToolCallsAndMultimodal(t *testing.T) {
	msgs := []any{
		map[string]any{"role": "assistant", "content": nil, "tool_calls": []any{map[string]any{"id": "call_1"}}},
		map[string]any{"role": "assistant", "content": nil, "tool_calls": []any{map[string]any{"id": "call_2"}}},
		map[string]any{"role": "tool", "tool_call_id": "call_1", "content": "ok"},
		map[string]any{"role": "tool", "tool_call_id": "call_2", "content": "ok"},
		map[string]any{"role": "user", "content": []any{map[string]any{"type": "image_url"}}},
		map[string]any{"role": "user", "content": []any{map[string]any{"type": "image_url"}}},
		// Genuine consecutive duplicate plain text should still be deduped.
		map[string]any{"role": "user", "content": "hello world"},
		map[string]any{"role": "user", "content": "hello   world"},
	}

	out, removed := dedupMessages(msgs)
	if removed != 1 {
		t.Fatalf("expected exactly 1 duplicate removed, got %d (out len=%d)", removed, len(out))
	}
	if len(out) != 7 {
		t.Fatalf("expected 7 messages preserved, got %d", len(out))
	}
}

func TestIndexDoubleNewline_SupportsLFAndCRLF(t *testing.T) {
	if idx, sep := indexDoubleNewline([]byte("data: a\n\ndata: b")); idx != 7 || sep != 2 {
		t.Fatalf("LF boundary: got (%d, %d), want (7, 2)", idx, sep)
	}
	if idx, sep := indexDoubleNewline([]byte("data: a\r\n\r\ndata: b")); idx != 7 || sep != 4 {
		t.Fatalf("CRLF boundary: got (%d, %d), want (7, 4)", idx, sep)
	}
	if idx, sep := indexDoubleNewline([]byte("data: partial")); idx != -1 || sep != 0 {
		t.Fatalf("partial: got (%d, %d), want (-1, 0)", idx, sep)
	}
}

func TestClassifyStreamFailure_GenericErrorIsRetryable(t *testing.T) {
	retryable, kind, _ := classifyStreamFailure(io.ErrUnexpectedEOF)
	if !retryable || kind != "stream_error" {
		t.Fatalf("expected generic stream error to be retryable stream_error, got retryable=%v kind=%q", retryable, kind)
	}
	retryable, kind, _ = classifyStreamFailure(errors.New("connection reset by peer"))
	if !retryable || kind != "stream_error" {
		t.Fatalf("expected connection reset to be retryable stream_error, got retryable=%v kind=%q", retryable, kind)
	}
}
