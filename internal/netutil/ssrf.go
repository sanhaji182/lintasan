package netutil

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"time"
)

var (
	cgnatPrefix = netip.MustParsePrefix("100.64.0.0/10")
	benchPrefix = netip.MustParsePrefix("198.18.0.0/15")
)

// IsPrivateOrReservedIP reports whether ip is loopback, private (RFC1918/ULA),
// link-local (including cloud metadata 169.254.169.254), CGNAT, multicast, or
// unspecified. IPv4-mapped IPv6 addresses (e.g. ::ffff:127.0.0.1) are unmapped
// before evaluation.
func IsPrivateOrReservedIP(ip net.IP) bool {
	if ip == nil {
		return true
	}
	addr, ok := netip.AddrFromSlice(ip)
	if !ok {
		return true
	}
	addr = addr.Unmap()
	if !addr.IsValid() {
		return true
	}
	if addr.IsLoopback() ||
		addr.IsPrivate() ||
		addr.IsLinkLocalUnicast() ||
		addr.IsLinkLocalMulticast() ||
		addr.IsInterfaceLocalMulticast() ||
		addr.IsMulticast() ||
		addr.IsUnspecified() {
		return true
	}
	if cgnatPrefix.Contains(addr) || benchPrefix.Contains(addr) {
		return true
	}
	return false
}

// ValidatePublicHTTPURL checks that rawURL is a valid http/https URL whose host
// is not an obvious local/internal/metadata target or literal private IP.
// Callers making outbound HTTP requests should also use SafeDialContext or
// NewSafeHTTPClient so DNS resolution and redirects are checked at dial time.
func ValidatePublicHTTPURL(rawURL string) (*url.URL, error) {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return nil, fmt.Errorf("invalid URL: %w", err)
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return nil, fmt.Errorf("unsupported URL scheme %q (only http and https allowed)", u.Scheme)
	}
	host := strings.ToLower(strings.TrimSpace(u.Hostname()))
	if host == "" {
		return nil, errors.New("URL host is required")
	}
	if host == "localhost" ||
		strings.HasSuffix(host, ".localhost") ||
		strings.HasSuffix(host, ".local") ||
		strings.HasSuffix(host, ".internal") ||
		host == "metadata.google.internal" ||
		host == "metadata" {
		return nil, fmt.Errorf("blocked internal host %q", host)
	}
	if ip := net.ParseIP(host); ip != nil && IsPrivateOrReservedIP(ip) {
		return nil, fmt.Errorf("blocked private or reserved IP %q", host)
	}
	return u, nil
}

// SafeDialContext returns a DialContext function that resolves hostnames and
// rejects any private, loopback, link-local, or reserved IP before connecting.
// Connecting directly to the validated IP also prevents DNS rebinding TOCTOU.
func SafeDialContext(dialer *net.Dialer) func(ctx context.Context, network, addr string) (net.Conn, error) {
	if dialer == nil {
		dialer = &net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}
	}
	return func(ctx context.Context, network, addr string) (net.Conn, error) {
		host, port, err := net.SplitHostPort(addr)
		if err != nil {
			return nil, fmt.Errorf("invalid dial address %q: %w", addr, err)
		}
		if ip := net.ParseIP(host); ip != nil {
			if IsPrivateOrReservedIP(ip) {
				return nil, fmt.Errorf("blocked connection to private/reserved IP %s", ip.String())
			}
			return dialer.DialContext(ctx, network, net.JoinHostPort(ip.String(), port))
		}
		ips, err := net.DefaultResolver.LookupIPAddr(ctx, host)
		if err != nil {
			return nil, fmt.Errorf("DNS lookup failed for %q: %w", host, err)
		}
		if len(ips) == 0 {
			return nil, fmt.Errorf("DNS lookup returned no addresses for %q", host)
		}
		for _, ipAddr := range ips {
			if IsPrivateOrReservedIP(ipAddr.IP) {
				return nil, fmt.Errorf("blocked connection: %q resolved to private/reserved IP %s", host, ipAddr.IP.String())
			}
		}
		var lastErr error
		for _, ipAddr := range ips {
			conn, dialErr := dialer.DialContext(ctx, network, net.JoinHostPort(ipAddr.IP.String(), port))
			if dialErr == nil {
				return conn, nil
			}
			lastErr = dialErr
		}
		return nil, lastErr
	}
}

// NewSafeHTTPClient builds an HTTP client hardened against SSRF:
//   - blocks connections to loopback/private/link-local/IMDS IPs at dial time
//   - validates redirect targets and caps redirects at 5
func NewSafeHTTPClient(timeout time.Duration) *http.Client {
	if timeout <= 0 {
		timeout = 15 * time.Second
	}
	transport := &http.Transport{
		DialContext:           SafeDialContext(&net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}),
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          32,
		IdleConnTimeout:       60 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ExpectContinueTimeout: 1 * time.Second,
	}
	return &http.Client{
		Timeout:   timeout,
		Transport: transport,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 5 {
				return errors.New("too many redirects")
			}
			if _, err := ValidatePublicHTTPURL(req.URL.String()); err != nil {
				return fmt.Errorf("redirect blocked: %w", err)
			}
			return nil
		},
	}
}

// ClientIP extracts the client IP address from r.RemoteAddr, stripping the
// ephemeral port so per-IP rate limiting is not bypassed on every new TCP
// connection. It does NOT blindly trust client-supplied X-Forwarded-For unless
// the direct peer is a loopback/private reverse proxy.
func ClientIP(r *http.Request) string {
	if r == nil {
		return ""
	}
	remoteHost := strings.TrimSpace(r.RemoteAddr)
	if host, _, err := net.SplitHostPort(remoteHost); err == nil {
		remoteHost = host
	}
	// Only honour X-Forwarded-For when the immediate peer is loopback/private
	// (e.g. local nginx reverse proxy). Direct internet clients cannot spoof it.
	if peerIP := net.ParseIP(remoteHost); peerIP != nil && IsPrivateOrReservedIP(peerIP) {
		if xff := strings.TrimSpace(r.Header.Get("X-Forwarded-For")); xff != "" {
			if first := strings.TrimSpace(strings.Split(xff, ",")[0]); first != "" {
				return first
			}
		}
		if xri := strings.TrimSpace(r.Header.Get("X-Real-IP")); xri != "" {
			return xri
		}
	}
	return remoteHost
}
