package netutil

import (
	"context"
	"net"
	"net/http"
	"testing"
)

func TestIsPrivateOrReservedIP(t *testing.T) {
	blocked := []string{
		"127.0.0.1",
		"10.0.0.1",
		"172.16.0.1",
		"192.168.1.1",
		"169.254.169.254",
		"100.64.0.1",
		"0.0.0.0",
		"::1",
		"fe80::1",
		"fc00::1",
		"::ffff:127.0.0.1",
		"::ffff:169.254.169.254",
	}
	for _, raw := range blocked {
		if !IsPrivateOrReservedIP(net.ParseIP(raw)) {
			t.Errorf("expected %s to be blocked as private/reserved", raw)
		}
	}

	allowed := []string{
		"1.1.1.1",
		"8.8.8.8",
		"93.184.216.34",
		"2606:2800:220:1:248:1893:25c8:1946",
	}
	for _, raw := range allowed {
		if IsPrivateOrReservedIP(net.ParseIP(raw)) {
			t.Errorf("expected %s to be allowed as public", raw)
		}
	}
}

func TestValidatePublicHTTPURL(t *testing.T) {
	bad := []string{
		"",
		"file:///etc/passwd",
		"gopher://127.0.0.1:6379/",
		"http://localhost:20180/health",
		"http://127.0.0.1:19210/json",
		"http://169.254.169.254/latest/meta-data/",
		"http://[::1]:8080/",
		"http://[::ffff:127.0.0.1]/",
		"http://metadata.google.internal/computeMetadata/v1/",
		"https://foo.local/api",
	}
	for _, raw := range bad {
		if _, err := ValidatePublicHTTPURL(raw); err == nil {
			t.Errorf("expected %q to be rejected", raw)
		}
	}

	good := []string{
		"https://example.com/webhook",
		"http://api.openai.com/v1/models",
	}
	for _, raw := range good {
		if _, err := ValidatePublicHTTPURL(raw); err != nil {
			t.Errorf("expected %q to be allowed, got: %v", raw, err)
		}
	}
}

func TestSafeDialContextBlocksLoopback(t *testing.T) {
	dial := SafeDialContext(nil)
	if _, err := dial(context.Background(), "tcp", "127.0.0.1:80"); err == nil {
		t.Fatal("expected SafeDialContext to block 127.0.0.1")
	}
	if _, err := dial(context.Background(), "tcp", "[::ffff:127.0.0.1]:80"); err == nil {
		t.Fatal("expected SafeDialContext to block ::ffff:127.0.0.1")
	}
}

func TestClientIP(t *testing.T) {
	// Direct public peer: strip port, ignore spoofed X-Forwarded-For
	r1, _ := http.NewRequest("GET", "/", nil)
	r1.RemoteAddr = "203.0.113.5:54321"
	r1.Header.Set("X-Forwarded-For", "1.2.3.4")
	if got := ClientIP(r1); got != "203.0.113.5" {
		t.Fatalf("direct public peer: got %q, want 203.0.113.5", got)
	}

	// Local nginx proxy peer: trust first X-Forwarded-For IP
	r2, _ := http.NewRequest("GET", "/", nil)
	r2.RemoteAddr = "127.0.0.1:41234"
	r2.Header.Set("X-Forwarded-For", "198.51.100.7, 127.0.0.1")
	if got := ClientIP(r2); got != "198.51.100.7" {
		t.Fatalf("proxied peer: got %q, want 198.51.100.7", got)
	}
}
