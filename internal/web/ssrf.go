package web

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
)

const maxRedirectHops = 5

// ValidateURL parses and validates rawURL against SSRF rules.
// Only http and https schemes are allowed. Private/reserved hostnames (.local, .internal,
// .localhost unless allowLoopback), obfuscated numeric IPs, and blocked IP literals are rejected.
func ValidateURL(rawURL string, allowLoopback bool) (*url.URL, error) {
	rawURL = strings.TrimSpace(rawURL)
	if rawURL == "" {
		return nil, errors.New("ssrf: empty URL")
	}
	u, err := url.Parse(rawURL)
	if err != nil {
		return nil, fmt.Errorf("ssrf: invalid URL: %w", err)
	}

	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return nil, fmt.Errorf("ssrf: unsupported scheme %q (only http and https allowed)", u.Scheme)
	}
	u.Scheme = scheme

	rawHost := u.Hostname()
	if rawHost == "" {
		return nil, errors.New("ssrf: missing host")
	}

	// Validate explicit port if present.
	if p := u.Port(); p != "" {
		portNum, err := strconv.Atoi(p)
		if err != nil || portNum < 1 || portNum > 65535 {
			return nil, fmt.Errorf("ssrf: invalid port %q", p)
		}
	}

	// Strip trailing FQDN dot and normalize case to prevent trailing-dot bypasses.
	host := strings.ToLower(strings.TrimSuffix(rawHost, "."))
	if host == "" {
		return nil, errors.New("ssrf: empty hostname")
	}

	// Reject reserved internal domains unconditionally.
	if host == "local" || strings.HasSuffix(host, ".local") ||
		host == "internal" || strings.HasSuffix(host, ".internal") ||
		host == "metadata.goog" {
		return nil, fmt.Errorf("ssrf: blocked internal hostname %q", host)
	}

	// Reject localhost domains unless loopback is explicitly permitted.
	if host == "localhost" || strings.HasSuffix(host, ".localhost") {
		if !allowLoopback {
			return nil, fmt.Errorf("ssrf: loopback hostname %q blocked", host)
		}
		return u, nil
	}

	// Strip IPv6 zone identifier (e.g. fe80::1%eth0) before parsing.
	hostNoZone := host
	if idx := strings.IndexByte(hostNoZone, '%'); idx >= 0 {
		hostNoZone = hostNoZone[:idx]
	}

	// Canonical IPv4 or IPv6 literal check.
	if ip := net.ParseIP(hostNoZone); ip != nil {
		if IsBlockedIP(ip, allowLoopback) {
			return nil, fmt.Errorf("ssrf: blocked IP address %s", ip.String())
		}
		return u, nil
	}

	// Block obfuscated numeric/octal/hex/shorthand IPv4 literals (e.g. 2130706433, 0x7f000001, 0177.0.0.1, 127.1).
	if ip, ok := parseObfuscatedIPv4(hostNoZone); ok {
		if IsBlockedIP(ip, allowLoopback) {
			return nil, fmt.Errorf("ssrf: blocked obfuscated IP %q (%s)", host, ip.String())
		}
		return nil, fmt.Errorf("ssrf: non-canonical numeric IP literal %q rejected", host)
	}

	return u, nil
}

// IsBlockedIP reports whether ip must be blocked under SSRF protection.
// It unwraps IPv4-mapped IPv6 addresses (::ffff:...) and blocks IMDS/link-local (169.254.0.0/16),
// RFC1918 (10/8, 172.16/12, 192.168/16), CGNAT (100.64/10), unspecified, multicast, reserved,
// IPv6 ULA (fc00::/7), IPv6 link-local (fe80::/10), and loopback unless allowLoopback is true.
func IsBlockedIP(ip net.IP, allowLoopback bool) bool {
	if ip == nil {
		return true
	}

	// To4() automatically unwraps IPv4-mapped IPv6 (::ffff:a.b.c.d) as well as native IPv4.
	if ip4 := ip.To4(); ip4 != nil {
		b0, b1 := ip4[0], ip4[1]

		// Loopback 127.0.0.0/8.
		if b0 == 127 {
			return !allowLoopback
		}
		// Unspecified / "this network" 0.0.0.0/8.
		if b0 == 0 {
			return true
		}
		// Link-local & Cloud IMDS 169.254.0.0/16 (includes 169.254.169.254).
		if b0 == 169 && b1 == 254 {
			return true
		}
		// RFC1918 private networks: 10.0.0.0/8, 172.16.0.0/12, 192.168.0.0/16.
		if b0 == 10 {
			return true
		}
		if b0 == 172 && b1 >= 16 && b1 <= 31 {
			return true
		}
		if b0 == 192 && b1 == 168 {
			return true
		}
		// CGNAT / Shared Address Space 100.64.0.0/10.
		if b0 == 100 && b1 >= 64 && b1 <= 127 {
			return true
		}
		// Benchmarking 198.18.0.0/15.
		if b0 == 198 && (b1 == 18 || b1 == 19) {
			return true
		}
		// Multicast 224.0.0.0/4 & Reserved/Broadcast 240.0.0.0/4.
		if b0 >= 224 {
			return true
		}
		return false
	}

	ip16 := ip.To16()
	if ip16 == nil {
		return true
	}

	// Loopback ::1.
	if ip16.IsLoopback() {
		return !allowLoopback
	}
	// Unspecified ::.
	if ip16.IsUnspecified() {
		return true
	}
	// Multicast ff00::/8.
	if ip16.IsMulticast() {
		return true
	}
	// Link-local fe80::/10.
	if ip16[0] == 0xfe && (ip16[1]&0xc0) == 0x80 {
		return true
	}
	// Deprecated site-local fec0::/10.
	if ip16[0] == 0xfe && (ip16[1]&0xc0) == 0xc0 {
		return true
	}
	// Unique Local Address (ULA) fc00::/7.
	if (ip16[0] & 0xfe) == 0xfc {
		return true
	}
	// NAT64 well-known prefix 64:ff9b::/96 -> unwrap embedded IPv4.
	if ip16[0] == 0x00 && ip16[1] == 0x64 && ip16[2] == 0xff && ip16[3] == 0x9b &&
		allZero(ip16[4:12]) {
		return IsBlockedIP(net.IP(ip16[12:16]), allowLoopback)
	}
	// Deprecated IPv4-compatible ::a.b.c.d -> unwrap embedded IPv4.
	if allZero(ip16[:12]) {
		return IsBlockedIP(net.IP(ip16[12:16]), allowLoopback)
	}

	return false
}

func allZero(b []byte) bool {
	for _, v := range b {
		if v != 0 {
			return false
		}
	}
	return true
}

// parseObfuscatedIPv4 parses POSIX inet_aton style numeric IPv4 literals
// (decimal integer, hex 0x..., octal 0..., or 1-4 dotted shorthand parts).
func parseObfuscatedIPv4(host string) (net.IP, bool) {
	if host == "" || strings.ContainsRune(host, ':') {
		return nil, false
	}
	parts := strings.Split(host, ".")
	if len(parts) < 1 || len(parts) > 4 {
		return nil, false
	}
	vals := make([]uint64, len(parts))
	for i, p := range parts {
		if p == "" {
			return nil, false
		}
		v, ok := parseInetAtonPart(p)
		if !ok {
			return nil, false
		}
		vals[i] = v
	}

	var addr uint32
	switch len(vals) {
	case 1:
		if vals[0] > 0xFFFFFFFF {
			return nil, false
		}
		addr = uint32(vals[0])
	case 2:
		if vals[0] > 0xFF || vals[1] > 0xFFFFFF {
			return nil, false
		}
		addr = uint32(vals[0]<<24 | vals[1])
	case 3:
		if vals[0] > 0xFF || vals[1] > 0xFF || vals[2] > 0xFFFF {
			return nil, false
		}
		addr = uint32(vals[0]<<24 | vals[1]<<16 | vals[2])
	case 4:
		if vals[0] > 0xFF || vals[1] > 0xFF || vals[2] > 0xFF || vals[3] > 0xFF {
			return nil, false
		}
		addr = uint32(vals[0]<<24 | vals[1]<<16 | vals[2]<<8 | vals[3])
	}
	ip := net.IPv4(byte(addr>>24), byte(addr>>16), byte(addr>>8), byte(addr))
	return ip, true
}

func parseInetAtonPart(p string) (uint64, bool) {
	if len(p) > 2 && p[0] == '0' && (p[1] == 'x' || p[1] == 'X') {
		v, err := strconv.ParseUint(p[2:], 16, 64)
		return v, err == nil
	}
	if len(p) > 1 && p[0] == '0' {
		v, err := strconv.ParseUint(p[1:], 8, 64)
		return v, err == nil
	}
	v, err := strconv.ParseUint(p, 10, 64)
	return v, err == nil
}

func effectivePort(u *url.URL) string {
	if p := u.Port(); p != "" {
		return p
	}
	if strings.EqualFold(u.Scheme, "https") {
		return "443"
	}
	return "80"
}

func sameOrigin(a, b *url.URL) bool {
	if a == nil || b == nil {
		return false
	}
	if !strings.EqualFold(a.Scheme, b.Scheme) {
		return false
	}
	ha := strings.ToLower(strings.TrimSuffix(a.Hostname(), "."))
	hb := strings.ToLower(strings.TrimSuffix(b.Hostname(), "."))
	if ha != hb {
		return false
	}
	return effectivePort(a) == effectivePort(b)
}

// newSafeHTTPClient builds a per-request SSRF-guarded HTTP client whose DialContext
// resolves DNS immediately before dialing, verifies EVERY resolved IP against IsBlockedIP,
// and dials the validated IP directly (blocking DNS rebinding). Cross-origin redirects
// permanently downgrade allowLoopback to false.
func newSafeHTTPClient(allowLoopback bool, timeout time.Duration) (*http.Client, *http.Transport) {
	var allow atomic.Bool
	allow.Store(allowLoopback)

	dialer := &net.Dialer{
		Timeout:   minDuration(timeout, 10*time.Second),
		KeepAlive: 30 * time.Second,
	}

	transport := &http.Transport{
		Proxy:                 nil, // Never bypass SSRF dial checks through ambient proxy vars.
		DisableKeepAlives:     true,
		TLSHandshakeTimeout:   minDuration(timeout, 10*time.Second),
		ResponseHeaderTimeout: timeout,
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			host, port, err := net.SplitHostPort(addr)
			if err != nil {
				return nil, fmt.Errorf("ssrf: invalid dial address %q: %w", addr, err)
			}
			curAllowLoopback := allow.Load()

			hostNoZone := host
			if idx := strings.IndexByte(hostNoZone, '%'); idx >= 0 {
				hostNoZone = hostNoZone[:idx]
			}

			var ips []net.IP
			isIPLiteral := false
			if parsed := net.ParseIP(hostNoZone); parsed != nil {
				isIPLiteral = true
				ips = []net.IP{parsed}
			} else {
				addrs, err := net.DefaultResolver.LookupIPAddr(ctx, host)
				if err != nil {
					return nil, err
				}
				if len(addrs) == 0 {
					return nil, fmt.Errorf("ssrf: DNS lookup returned no IPs for %q", host)
				}
				ips = make([]net.IP, 0, len(addrs))
				for _, a := range addrs {
					ips = append(ips, a.IP)
				}
			}

			// Verify EVERY resolved IP before connecting to any of them.
			// Allow RFC 2544 TUN fake-IP (198.18.0.0/15) ONLY when returned by DNS
			// for a validated public hostname (never for raw IP literals), so local
			// developer VPN/TUN stacks (e.g. Clash/Mihomo) work without weakening SSRF
			// against IMDS, RFC1918, CGNAT, link-local, or loopback targets.
			for _, ip := range ips {
				if !isIPLiteral && isTUNFakeIP(ip) {
					continue
				}
				if IsBlockedIP(ip, curAllowLoopback) {
					return nil, fmt.Errorf("ssrf: resolved IP %s for host %q is blocked", ip.String(), host)
				}
			}

			// Dial the verified IP directly so DNS cannot rebind between check and connect.
			var lastErr error
			for _, ip := range ips {
				conn, err := dialer.DialContext(ctx, network, net.JoinHostPort(ip.String(), port))
				if err == nil {
					return conn, nil
				}
				lastErr = err
			}
			return nil, lastErr
		},
	}

	client := &http.Client{
		Transport: transport,
		Timeout:   timeout,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) > maxRedirectHops {
				return fmt.Errorf("ssrf: stopped after %d redirects", maxRedirectHops)
			}
			if len(via) > 0 {
				if !sameOrigin(via[0].URL, req.URL) || !sameOrigin(via[len(via)-1].URL, req.URL) {
					// Cross-origin redirect: strictly downgrade allowLoopback to false!
					allow.Store(false)
				}
			}
			if _, err := ValidateURL(req.URL.String(), allow.Load()); err != nil {
				return fmt.Errorf("ssrf: redirect to %q blocked: %w", req.URL.String(), err)
			}
			return nil
		},
	}
	return client, transport
}

func isTUNFakeIP(ip net.IP) bool {
	if ip4 := ip.To4(); ip4 != nil {
		return ip4[0] == 198 && (ip4[1] == 18 || ip4[1] == 19)
	}
	return false
}

func minDuration(a, b time.Duration) time.Duration {
	if a <= 0 || a > b {
		return b
	}
	return a
}
