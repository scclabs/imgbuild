/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

// Package netguard blocks server-side request forgery from builds. Every
// outbound connection is checked at the resolved IP layer right before it is
// dialed, so DNS rebinding and redirects to internal addresses are caught too.
package netguard

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"slices"
	"strings"
	"time"
)

const (
	schemeHTTP  = "http"
	schemeHTTPS = "https"
)

// MaxRedirects bounds the redirects an HTTP client of a Policy follows.
const MaxRedirects = 5

// DefaultMaxResponseBytes caps a bounded HTTP response read when callers pass <= 0.
const DefaultMaxResponseBytes int64 = 1 << 20

// ErrBlocked is wrapped by every error returned for a blocked destination.
var ErrBlocked = errors.New("destination blocked by network policy")

// ErrResponseTooLarge is returned by ReadLimited when a response body exceeds its limit.
var ErrResponseTooLarge = errors.New("http response body exceeds limit")

// RefuseRedirect stops every HTTP redirect chain so credentials or internal requests
// are never forwarded to another origin.
func RefuseRedirect(*http.Request, []*http.Request) error {
	return http.ErrUseLastResponse
}

// ReadLimited reads at most limit bytes from r. If the stream exceeds limit, it
// returns the first limit bytes together with ErrResponseTooLarge.
func ReadLimited(r io.Reader, limit int64) ([]byte, error) {
	if r == nil {
		return nil, errors.New("nil response body")
	}
	if limit <= 0 {
		limit = DefaultMaxResponseBytes
	}
	data, err := io.ReadAll(io.LimitReader(r, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return data[:limit], ErrResponseTooLarge
	}
	return data, nil
}

// SanitizeSourceURL removes embedded userinfo, query parameters, and fragments
// from a source URL so presigned tokens or credentials never leak into OCI metadata.
func SanitizeSourceURL(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	u, err := url.Parse(s)
	if err != nil {
		return ""
	}
	u.User = nil
	u.RawQuery = ""
	u.ForceQuery = false
	u.Fragment = ""
	return u.String()
}

// blockedNames are host names that always point at the node, the cluster API
// or a cloud metadata service.
var blockedNames = []string{
	"localhost",
	"metadata",
	"metadata.google.internal",
	"metadata.goog",
	"metadata.azure.com",
	"instance-data",
	"kubernetes",
	"kubernetes.default",
	"kubernetes.default.svc",
	"kubernetes.default.svc.cluster.local",
}

func isBlockedName(h string) bool {
	return slices.Contains(blockedNames, h) ||
		strings.HasSuffix(h, ".localhost") ||
		strings.HasPrefix(h, "metadata.") ||
		strings.HasSuffix(h, ".kubernetes.default.svc") ||
		strings.HasSuffix(h, ".kubernetes.default.svc.cluster.local")
}

// privatePrefixes are internal ranges blocked unless a host or CIDR is allowed.
var privatePrefixes = []netip.Prefix{
	netip.MustParsePrefix("10.0.0.0/8"),
	netip.MustParsePrefix("172.16.0.0/12"),
	netip.MustParsePrefix("192.168.0.0/16"),
	netip.MustParsePrefix("100.64.0.0/10"),
	netip.MustParsePrefix("198.18.0.0/15"),
	netip.MustParsePrefix("fc00::/7"),
}

// Policy decides which destinations builds may reach.
//
// Loopback, link-local (including cloud metadata at 169.254.169.254),
// unspecified, multicast and broadcast addresses are always blocked unless an
// AllowedCIDRs entry covers them. Private ranges (RFC 1918, CGNAT, ULA) are
// blocked unless the host is in AllowedHosts or the IP is in AllowedCIDRs.
type Policy struct {
	// AllowedHosts are host names (without port) allowed to resolve to private
	// addresses, such as the in-cluster registry and its mirrors.
	AllowedHosts []string
	// AllowedCIDRs are address ranges that are always allowed.
	AllowedCIDRs []netip.Prefix
	// AllowLoopback permits loopback addresses. Only tests set it.
	AllowLoopback bool
	// Resolver resolves host names; nil uses net.DefaultResolver.
	Resolver *net.Resolver
	// RootCAs optionally overrides TLS trust roots (typically system roots + custom CA).
	RootCAs *x509.CertPool
	// HTTPProxy optionally routes plain HTTP requests through an operator-configured proxy.
	HTTPProxy string
	// HTTPSProxy optionally routes HTTPS requests through an operator-configured proxy.
	HTTPSProxy string
	// NoProxy is a comma-separated list of hosts, domains, or CIDRs bypassing proxy.
	NoProxy string
	// StrictProxyDNS causes proxy routing to fail closed when the target hostname
	// cannot be resolved locally before forwarding to an upstream HTTP/HTTPS proxy.
	StrictProxyDNS bool

	// allowedEndpoints permits exact host:port proxy endpoints at private IPs
	// without opening unrelated ports on the proxy host when NO_PROXY matches.
	allowedEndpoints map[string]bool
}

// LoadRootCAs loads PEM certificates from caFile and appends them to a copy of the
// system certificate pool. If caFile is empty, nil is returned.
func LoadRootCAs(caFile string) (*x509.CertPool, error) {
	caFile = strings.TrimSpace(caFile)
	if caFile == "" {
		return nil, nil
	}
	pemBytes, err := os.ReadFile(caFile)
	if err != nil {
		return nil, fmt.Errorf("read custom CA bundle %q: %w", caFile, err)
	}
	pool, err := x509.SystemCertPool()
	if err != nil || pool == nil {
		pool = x509.NewCertPool()
	}
	if !pool.AppendCertsFromPEM(pemBytes) {
		return nil, fmt.Errorf("custom CA bundle %q contains no valid PEM certificates", caFile)
	}
	return pool, nil
}

// ParseCIDRs parses CIDR strings, accepting bare IPs as single-address prefixes.
func ParseCIDRs(raw []string) ([]netip.Prefix, error) {
	out := make([]netip.Prefix, 0, len(raw))
	for _, s := range raw {
		s = strings.TrimSpace(s)
		if s == "" {
			continue
		}
		if !strings.Contains(s, "/") {
			addr, err := netip.ParseAddr(s)
			if err != nil {
				return nil, fmt.Errorf("invalid CIDR %q: %w", s, err)
			}
			out = append(out, netip.PrefixFrom(addr.Unmap(), addr.Unmap().BitLen()))
			continue
		}
		p, err := netip.ParsePrefix(s)
		if err != nil {
			return nil, fmt.Errorf("invalid CIDR %q: %w", s, err)
		}
		out = append(out, p.Masked())
	}
	return out, nil
}

// NormalizeHost lower-cases host, strips a port, brackets and a trailing dot.
func NormalizeHost(host string) string {
	h := strings.TrimSpace(host)
	if hh, _, err := net.SplitHostPort(h); err == nil {
		h = hh
	}
	h = strings.TrimSuffix(strings.TrimPrefix(h, "["), "]")
	return strings.ToLower(strings.TrimSuffix(h, "."))
}

// IsBlockedHostname reports whether host names a node-local, cluster API or
// metadata endpoint, or is an IP literal that is always blocked.
func IsBlockedHostname(host string) bool {
	h := NormalizeHost(host)
	if h == "" {
		return true
	}
	if isBlockedName(h) {
		return true
	}
	if addr, err := netip.ParseAddr(h); err == nil {
		return alwaysBlocked(addr.Unmap())
	}
	return false
}

func alwaysBlocked(addr netip.Addr) bool {
	return addr.IsLoopback() || addr.IsLinkLocalUnicast() || addr.IsLinkLocalMulticast() ||
		addr.IsInterfaceLocalMulticast() || addr.IsMulticast() || addr.IsUnspecified() ||
		addr == netip.AddrFrom4([4]byte{255, 255, 255, 255}) ||
		(addr.Is4() && addr.As4()[0] == 0)
}

func isPrivate(addr netip.Addr) bool {
	for _, p := range privatePrefixes {
		if p.Contains(addr) {
			return true
		}
	}
	return addr.IsPrivate()
}

func (p *Policy) hostAllowed(host string) bool {
	h := NormalizeHost(host)
	for _, a := range p.AllowedHosts {
		if NormalizeHost(a) == h {
			return true
		}
	}
	return false
}

func (p *Policy) endpointAllowed(host, port string) bool {
	if len(p.allowedEndpoints) == 0 {
		return false
	}
	h := NormalizeHost(host)
	if h == "" || port == "" {
		return false
	}
	return p.allowedEndpoints[net.JoinHostPort(h, port)]
}

func (p *Policy) checkIPForEndpoint(host, port string, ip netip.Addr) error {
	ip = ip.Unmap()
	if ip.IsLoopback() && p.AllowLoopback {
		return nil
	}
	if alwaysBlocked(ip) {
		return fmt.Errorf("%w: %s resolves to %s", ErrBlocked, host, ip)
	}
	for _, c := range p.AllowedCIDRs {
		if c.Contains(ip) {
			return nil
		}
	}
	if isPrivate(ip) && !p.hostAllowed(host) && !p.endpointAllowed(host, port) {
		return fmt.Errorf("%w: %s resolves to private address %s", ErrBlocked, host, ip)
	}
	return nil
}

// CheckIP reports whether host may be reached at ip.
// Loopback, link-local (including cloud metadata), unspecified, multicast and
// broadcast addresses are always blocked and cannot be bypassed by AllowedCIDRs
// or AllowedHosts (except loopback in tests via AllowLoopback).
func (p *Policy) CheckIP(host string, ip netip.Addr) error {
	return p.checkIPForEndpoint(host, "", ip)
}

// CheckHost rejects host names that are always blocked, unless allowed.
func (p *Policy) CheckHost(host string) error {
	h := NormalizeHost(host)
	if addr, err := netip.ParseAddr(h); err == nil {
		return p.CheckIP(h, addr)
	}
	if isBlockedName(h) {
		if h == "localhost" && p.AllowLoopback {
			return nil
		}
		return fmt.Errorf("%w: host %s", ErrBlocked, h)
	}
	return nil
}

func (p *Policy) resolver() *net.Resolver {
	if p.Resolver != nil {
		return p.Resolver
	}
	return net.DefaultResolver
}

// Resolve resolves host and returns its first allowed address. Callers that
// hand the address to another program (git) pin it so DNS cannot rebind.
func (p *Policy) Resolve(ctx context.Context, host string) (netip.Addr, error) {
	h := NormalizeHost(host)
	if err := p.CheckHost(h); err != nil {
		return netip.Addr{}, err
	}
	if addr, err := netip.ParseAddr(h); err == nil {
		if err := p.CheckIP(h, addr); err != nil {
			return netip.Addr{}, err
		}
		return addr.Unmap(), nil
	}
	addrs, err := p.resolver().LookupNetIP(ctx, "ip", h)
	if err != nil {
		return netip.Addr{}, fmt.Errorf("resolve %s: %w", h, err)
	}
	var firstErr error
	for _, a := range addrs {
		if cerr := p.CheckIP(h, a); cerr != nil {
			if firstErr == nil {
				firstErr = cerr
			}
			continue
		}
		return a.Unmap(), nil
	}
	if firstErr == nil {
		firstErr = fmt.Errorf("resolve %s: no addresses", h)
	}
	return netip.Addr{}, firstErr
}

// DialContext returns a dial function that resolves the host, checks every
// candidate address and dials only an allowed one.
func (p *Policy) DialContext(d *net.Dialer) func(ctx context.Context, network, addr string) (net.Conn, error) {
	if d == nil {
		d = &net.Dialer{Timeout: 30 * time.Second, KeepAlive: 30 * time.Second}
	}
	return func(ctx context.Context, network, address string) (net.Conn, error) {
		host, port, err := net.SplitHostPort(address)
		if err != nil {
			return nil, err
		}
		if err := p.CheckHost(host); err != nil {
			return nil, err
		}
		var addrs []netip.Addr
		if ip, perr := netip.ParseAddr(NormalizeHost(host)); perr == nil {
			addrs = []netip.Addr{ip}
		} else {
			addrs, err = p.resolver().LookupNetIP(ctx, "ip", host)
			if err != nil {
				return nil, err
			}
		}
		var lastErr error
		for _, a := range addrs {
			if cerr := p.checkIPForEndpoint(host, port, a); cerr != nil {
				lastErr = cerr
				continue
			}
			conn, derr := d.DialContext(ctx, network, net.JoinHostPort(a.Unmap().String(), port))
			if derr == nil {
				return conn, nil
			}
			lastErr = derr
		}
		if lastErr == nil {
			lastErr = fmt.Errorf("dial %s: no addresses", host)
		}
		return nil, lastErr
	}
}

// Transport returns an HTTP transport that dials through the policy. When
// insecureTLS is true the transport skips certificate verification; callers
// must only use such a transport for explicitly configured insecure hosts.
func (p *Policy) Transport(insecureTLS bool) *http.Transport {
	dialPolicy := p
	var proxyFn func(*http.Request) (*url.URL, error)
	if strings.TrimSpace(p.HTTPProxy) != "" || strings.TrimSpace(p.HTTPSProxy) != "" {
		cp := *p
		cp.AllowedHosts = slices.Clone(p.AllowedHosts)
		cp.allowedEndpoints = make(map[string]bool, 2)
		for _, raw := range []string{p.HTTPProxy, p.HTTPSProxy} {
			if u, err := parseProxyURL(raw); err == nil && u != nil && u.Hostname() != "" {
				port := u.Port()
				if port == "" {
					if u.Scheme == schemeHTTPS {
						port = "443"
					} else {
						port = "80"
					}
				}
				cp.allowedEndpoints[net.JoinHostPort(NormalizeHost(u.Hostname()), port)] = true
			}
		}
		dialPolicy = &cp
		proxyFn = p.proxyFunc()
	}
	tlsCfg := &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: p.RootCAs}
	if insecureTLS {
		tlsCfg.InsecureSkipVerify = true //nolint:gosec // only for configured insecure registries
	}
	return &http.Transport{
		Proxy:                 proxyFn,
		DialContext:           dialPolicy.DialContext(nil),
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          100,
		MaxIdleConnsPerHost:   16,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ExpectContinueTimeout: time.Second,
		ResponseHeaderTimeout: 2 * time.Minute,
		TLSClientConfig:       tlsCfg,
	}
}

func parseProxyURL(raw string) (*url.URL, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return nil, nil
	}
	u, err := url.Parse(s)
	if err != nil {
		return nil, fmt.Errorf("invalid proxy URL %q: %w", s, err)
	}
	if (u.Scheme != schemeHTTP && u.Scheme != schemeHTTPS) || u.Host == "" {
		return nil, fmt.Errorf("proxy URL %q must use http or https with a host", s)
	}
	if u.User != nil {
		return nil, fmt.Errorf("proxy URL must not embed credentials")
	}
	return u, nil
}

// ValidateProxyURL validates an operator-supplied HTTP/HTTPS proxy URL.
// It refuses embedded credentials and always-blocked destinations (loopback,
// link-local/metadata, cluster API hostnames).
func ValidateProxyURL(raw string) error {
	u, err := parseProxyURL(raw)
	if err != nil || u == nil {
		return err
	}
	if IsBlockedHostname(u.Hostname()) {
		return fmt.Errorf("%w: proxy host %q is not allowed", ErrBlocked, u.Hostname())
	}
	return nil
}

// proxyFunc returns a Transport.Proxy callback that enforces SSRF target host
// checks BEFORE routing a request through an upstream proxy, preventing builds
// from using the corporate proxy to reach metadata/loopback/cluster-internal targets.
func (p *Policy) proxyFunc() func(*http.Request) (*url.URL, error) {
	httpU, httpErr := parseProxyURL(p.HTTPProxy)
	httpsU, httpsErr := parseProxyURL(p.HTTPSProxy)
	return func(req *http.Request) (*url.URL, error) {
		if req == nil || req.URL == nil {
			return nil, nil
		}
		targetHost := req.URL.Hostname()
		if err := p.CheckHost(targetHost); err != nil {
			return nil, err
		}
		if noProxyMatches(req.URL, p.NoProxy) {
			return nil, nil
		}
		if _, err := p.Resolve(req.Context(), targetHost); err != nil {
			if p.StrictProxyDNS || errors.Is(err, ErrBlocked) {
				return nil, err
			}
		}
		switch strings.ToLower(req.URL.Scheme) {
		case schemeHTTP:
			return httpU, httpErr
		case schemeHTTPS:
			if httpsU != nil || httpsErr != nil {
				return httpsU, httpsErr
			}
			return httpU, httpErr
		default:
			return nil, nil
		}
	}
}

func noProxyMatches(u *url.URL, noProxy string) bool {
	if strings.TrimSpace(noProxy) == "" || u == nil {
		return false
	}
	host := NormalizeHost(u.Hostname())
	port := u.Port()
	if port == "" {
		switch strings.ToLower(u.Scheme) {
		case schemeHTTP:
			port = "80"
		case schemeHTTPS:
			port = "443"
		}
	}
	ip, ipErr := netip.ParseAddr(host)
	for entry := range strings.SplitSeq(noProxy, ",") {
		e := strings.TrimSpace(strings.ToLower(entry))
		if e == "" {
			continue
		}
		if e == "*" {
			return true
		}
		if prefix, err := netip.ParsePrefix(e); err == nil {
			if ipErr == nil && prefix.Contains(ip.Unmap()) {
				return true
			}
			continue
		}
		eHost, ePort, hasPort := splitHostOptionalPort(e)
		if hasPort && ePort != port {
			continue
		}
		if suffix, ok := strings.CutPrefix(eHost, "."); ok {
			if host == suffix || strings.HasSuffix(host, eHost) {
				return true
			}
			continue
		}
		if host == eHost || strings.HasSuffix(host, "."+eHost) {
			return true
		}
	}
	return false
}

func splitHostOptionalPort(s string) (string, string, bool) {
	if h, p, err := net.SplitHostPort(s); err == nil {
		return NormalizeHost(h), p, true
	}
	return strings.TrimSuffix(strings.TrimPrefix(s, "["), "]"), "", false
}

// HTTPClient returns a client that dials through the policy, follows at most
// MaxRedirects redirects, refuses HTTPS to HTTP downgrades and gives up after
// timeout (0 means no overall timeout).
func (p *Policy) HTTPClient(timeout time.Duration) *http.Client {
	return &http.Client{
		Transport:     p.Transport(false),
		Timeout:       timeout,
		CheckRedirect: CheckRedirect,
	}
}

// CheckRedirect limits redirects, refuses any HTTPS-to-HTTP scheme downgrade
// across hops, and strips authentication headers on host or port changes.
// The dialer still checks the resolved address of every hop.
func CheckRedirect(req *http.Request, via []*http.Request) error {
	if len(via) >= MaxRedirects {
		return fmt.Errorf("stopped after %d redirects", MaxRedirects)
	}
	if req.URL.Scheme != schemeHTTP && req.URL.Scheme != schemeHTTPS {
		return fmt.Errorf("%w: redirect to scheme %q", ErrBlocked, req.URL.Scheme)
	}
	if len(via) > 0 {
		prev := via[len(via)-1]
		if (via[0].URL.Scheme == schemeHTTPS || prev.URL.Scheme == schemeHTTPS) && req.URL.Scheme != schemeHTTPS {
			return fmt.Errorf("%w: redirect downgrades https to %s", ErrBlocked, req.URL.Scheme)
		}
		if !strings.EqualFold(req.URL.Host, prev.URL.Host) {
			req.Header.Del("Authorization")
			req.Header.Del("Proxy-Authorization")
			req.Header.Del("Cookie")
		}
	}
	return nil
}
