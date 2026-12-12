package httpclient

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestNewSafeClientRefusesRedirect(t *testing.T) {
	var redirected atomic.Bool
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		redirected.Store(true)
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(target.Close)
	source := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL+"/steal", http.StatusFound)
	}))
	t.Cleanup(source.Close)

	client := NewSafeClient(Options{Timeout: 2 * time.Second})
	req, err := http.NewRequest(http.MethodGet, source.URL, nil)
	if err != nil {
		t.Fatalf("build request: %v", err)
	}
	req.Header.Set("Authorization", "Bearer super-secret")
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("Do: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusFound {
		t.Fatalf("status = %d, want %d (redirect must not be followed)", resp.StatusCode, http.StatusFound)
	}
	if redirected.Load() {
		t.Fatal("redirect target was contacted; Authorization header could have leaked")
	}
	if got := client.CheckRedirect(req, nil); !errors.Is(got, http.ErrUseLastResponse) {
		t.Fatalf("CheckRedirect = %v, want http.ErrUseLastResponse", got)
	}
}

func TestNewSafeClientTimeoutAndTransport(t *testing.T) {
	client := NewSafeClient(Options{
		Timeout:               3 * time.Second,
		DialTimeout:           2 * time.Second,
		TLSHandshakeTimeout:   time.Second,
		ResponseHeaderTimeout: 4 * time.Second,
		MaxResponseBytes:      2048,
	})
	if client.Timeout != 3*time.Second {
		t.Fatalf("Timeout = %v, want 3s", client.Timeout)
	}
	tr, ok := client.Transport.(*http.Transport)
	if !ok {
		t.Fatalf("Transport = %T, want *http.Transport", client.Transport)
	}
	if tr.DialContext == nil {
		t.Fatal("DialContext must be set explicitly")
	}
	if tr.TLSHandshakeTimeout != time.Second {
		t.Fatalf("TLSHandshakeTimeout = %v, want 1s", tr.TLSHandshakeTimeout)
	}
	if tr.ResponseHeaderTimeout != 4*time.Second {
		t.Fatalf("ResponseHeaderTimeout = %v, want 4s", tr.ResponseHeaderTimeout)
	}
	if tr.TLSClientConfig != nil && tr.TLSClientConfig.InsecureSkipVerify {
		t.Fatal("TLS verification must stay enabled by default")
	}
	if got := (Options{}).ResponseLimit(); got != DefaultMaxResponseBytes {
		t.Fatalf("default ResponseLimit = %d, want %d", got, DefaultMaxResponseBytes)
	}
	if got := (Options{MaxResponseBytes: 2048}).ResponseLimit(); got != 2048 {
		t.Fatalf("ResponseLimit = %d, want 2048", got)
	}
}

func TestNewSafeClientDefaults(t *testing.T) {
	client := NewSafeClient(Options{})
	if client.Timeout != DefaultTimeout {
		t.Fatalf("Timeout = %v, want %v", client.Timeout, DefaultTimeout)
	}
	tr, ok := client.Transport.(*http.Transport)
	if !ok {
		t.Fatalf("Transport = %T, want *http.Transport", client.Transport)
	}
	if tr.TLSHandshakeTimeout != DefaultTLSHandshakeTimeout {
		t.Fatalf("TLSHandshakeTimeout = %v, want %v", tr.TLSHandshakeTimeout, DefaultTLSHandshakeTimeout)
	}
	if tr.MaxIdleConns != DefaultMaxIdleConns || tr.MaxIdleConnsPerHost != DefaultMaxIdleConnsPerHost {
		t.Fatalf("idle conn bounds = (%d,%d), want (%d,%d)",
			tr.MaxIdleConns, tr.MaxIdleConnsPerHost, DefaultMaxIdleConns, DefaultMaxIdleConnsPerHost)
	}
}

func TestNewSafeClientInsecureTLS(t *testing.T) {
	client := NewSafeClient(Options{InsecureSkipTLSVerify: true})
	tr, ok := client.Transport.(*http.Transport)
	if !ok {
		t.Fatalf("Transport = %T, want *http.Transport", client.Transport)
	}
	if tr.TLSClientConfig == nil || !tr.TLSClientConfig.InsecureSkipVerify {
		t.Fatal("explicit insecure option must disable verification")
	}
	if got := tr.TLSClientConfig.MinVersion; got != 0 {
		t.Fatalf("MinVersion must be left to the Go default, got %#x", got)
	}
}

func TestReadLimited(t *testing.T) {
	data, err := ReadLimited(strings.NewReader("0123456789"), 16)
	if err != nil {
		t.Fatalf("under-limit read: %v", err)
	}
	if string(data) != "0123456789" {
		t.Fatalf("data = %q", data)
	}

	data, err = ReadLimited(strings.NewReader("0123456789"), 4)
	if !errors.Is(err, ErrResponseTooLarge) {
		t.Fatalf("over-limit err = %v, want ErrResponseTooLarge", err)
	}
	if string(data) != "0123" {
		t.Fatalf("truncated data = %q, want %q", data, "0123")
	}

	data, err = ReadLimited(strings.NewReader("exact"), 5)
	if err != nil || string(data) != "exact" {
		t.Fatalf("exact-limit read = (%q,%v)", data, err)
	}

	if _, err := ReadLimited(nil, 0); err == nil {
		t.Fatal("nil reader must error")
	}
}

func TestReadLimitedUsesDefaultLimit(t *testing.T) {
	big := strings.Repeat("a", int(DefaultMaxResponseBytes)+10)
	data, err := ReadLimited(strings.NewReader(big), 0)
	if !errors.Is(err, ErrResponseTooLarge) {
		t.Fatalf("err = %v, want ErrResponseTooLarge", err)
	}
	if int64(len(data)) != DefaultMaxResponseBytes {
		t.Fatalf("truncated length = %d, want %d", len(data), DefaultMaxResponseBytes)
	}
}

func TestReadLimitedPropagatesReaderError(t *testing.T) {
	_, err := ReadLimited(io.LimitReader(errReader{}, 1), 8)
	if err == nil {
		t.Fatal("reader error must be propagated")
	}
}

type errReader struct{}

func (errReader) Read([]byte) (int, error) { return 0, errors.New("boom") }
