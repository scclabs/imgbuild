// Package httpclient builds hardened HTTP clients for outbound operator traffic
// (Harbor API calls and registry probes). Every client built here refuses HTTP
// redirects so credentials or internal endpoints cannot be bounced to an
// attacker, pins explicit dial/TLS/response-header timeouts so a black-holed
// endpoint cannot stall a reconcile, and exposes ReadLimited so response bodies
// are bounded before they are buffered in memory.
package httpclient

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io"
	"net"
	"net/http"
	"time"
)

const (
	// DefaultTimeout bounds one complete request round trip.
	DefaultTimeout = 10 * time.Second
	// DefaultDialTimeout bounds TCP connection establishment.
	DefaultDialTimeout = 5 * time.Second
	// DefaultKeepAlive bounds TCP keep-alive probes on pooled connections.
	DefaultKeepAlive = 30 * time.Second
	// DefaultTLSHandshakeTimeout bounds the TLS handshake.
	DefaultTLSHandshakeTimeout = 5 * time.Second
	// DefaultResponseHeaderTimeout bounds the wait for response headers.
	DefaultResponseHeaderTimeout = 10 * time.Second
	// DefaultIdleConnTimeout closes idle pooled connections.
	DefaultIdleConnTimeout = 90 * time.Second
	// DefaultMaxIdleConns caps pooled idle connections across hosts.
	DefaultMaxIdleConns = 100
	// DefaultMaxIdleConnsPerHost caps pooled idle connections per host.
	DefaultMaxIdleConnsPerHost = 32
	// DefaultMaxResponseBytes caps a buffered response body at 1 MiB.
	DefaultMaxResponseBytes int64 = 1 << 20
)

// ErrResponseTooLarge is returned by ReadLimited when a body exceeds its limit.
// The returned bytes are still truncated to the limit so callers may inspect a
// prefix for diagnostics without ever buffering the whole payload.
var ErrResponseTooLarge = errors.New("http response body exceeds limit")

// Options configures NewSafeClient. Zero values select the defaults above.
type Options struct {
	// Timeout bounds one complete request including body read.
	Timeout time.Duration
	// DialTimeout bounds TCP connection establishment.
	DialTimeout time.Duration
	// KeepAlive bounds TCP keep-alive probes.
	KeepAlive time.Duration
	// TLSHandshakeTimeout bounds the TLS handshake.
	TLSHandshakeTimeout time.Duration
	// ResponseHeaderTimeout bounds the wait for response headers.
	ResponseHeaderTimeout time.Duration
	// IdleConnTimeout closes idle pooled connections.
	IdleConnTimeout time.Duration
	// MaxIdleConns caps pooled idle connections across hosts.
	MaxIdleConns int
	// MaxIdleConnsPerHost caps pooled idle connections per host.
	MaxIdleConnsPerHost int
	// MaxConnsPerHost caps concurrent connections per host (0 means unlimited).
	MaxConnsPerHost int
	// MaxResponseBytes is the body limit returned by ResponseLimit. The
	// transport itself does not enforce it; callers pass it to ReadLimited.
	MaxResponseBytes int64
	// InsecureSkipTLSVerify disables certificate verification. Only set it when
	// an operator explicitly opted into an insecure registry.
	InsecureSkipTLSVerify bool
	// RootCAs optionally supplies custom trust roots for TLS verification.
	RootCAs *x509.CertPool
}

// ResponseLimit returns the effective response body limit for ReadLimited.
func (o Options) ResponseLimit() int64 {
	if o.MaxResponseBytes > 0 {
		return o.MaxResponseBytes
	}
	return DefaultMaxResponseBytes
}

// RefuseRedirect is the CheckRedirect policy shared by every hardened client.
// Returning http.ErrUseLastResponse stops the chain and hands the 3xx response
// back to the caller, so a redirect never re-sends the original request (and
// its Authorization header) to a different origin.
func RefuseRedirect(*http.Request, []*http.Request) error {
	return http.ErrUseLastResponse
}

// NewSafeClient builds an HTTP client with redirects refused and every network
// phase bounded by an explicit timeout. The returned client is safe to share
// across goroutines.
func NewSafeClient(opts Options) *http.Client {
	dialTimeout := positiveOr(opts.DialTimeout, DefaultDialTimeout)
	keepAlive := positiveOr(opts.KeepAlive, DefaultKeepAlive)
	tlsHandshakeTimeout := positiveOr(opts.TLSHandshakeTimeout, DefaultTLSHandshakeTimeout)
	responseHeaderTimeout := positiveOr(opts.ResponseHeaderTimeout, DefaultResponseHeaderTimeout)
	idleConnTimeout := positiveOr(opts.IdleConnTimeout, DefaultIdleConnTimeout)
	maxIdleConns := positiveIntOr(opts.MaxIdleConns, DefaultMaxIdleConns)
	maxIdleConnsPerHost := positiveIntOr(opts.MaxIdleConnsPerHost, DefaultMaxIdleConnsPerHost)

	transport := &http.Transport{
		Proxy: http.ProxyFromEnvironment,
		DialContext: (&net.Dialer{
			Timeout:   dialTimeout,
			KeepAlive: keepAlive,
		}).DialContext,
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          maxIdleConns,
		MaxIdleConnsPerHost:   maxIdleConnsPerHost,
		MaxConnsPerHost:       opts.MaxConnsPerHost,
		IdleConnTimeout:       idleConnTimeout,
		TLSHandshakeTimeout:   tlsHandshakeTimeout,
		ResponseHeaderTimeout: responseHeaderTimeout,
		ExpectContinueTimeout: time.Second,
	}
	if opts.InsecureSkipTLSVerify || opts.RootCAs != nil {
		transport.TLSClientConfig = &tls.Config{
			InsecureSkipVerify: opts.InsecureSkipTLSVerify, //nolint:gosec // opt-in insecure registry
			RootCAs:            opts.RootCAs,
		}
	}
	return &http.Client{
		Transport:     transport,
		Timeout:       positiveOr(opts.Timeout, DefaultTimeout),
		CheckRedirect: RefuseRedirect,
	}
}

// ReadLimited reads at most limit bytes from r. A body larger than limit yields
// the truncated prefix together with ErrResponseTooLarge so the caller can both
// reject the payload and log a bounded excerpt.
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

func positiveOr(value, fallback time.Duration) time.Duration {
	if value > 0 {
		return value
	}
	return fallback
}

func positiveIntOr(value, fallback int) int {
	if value > 0 {
		return value
	}
	return fallback
}
