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

package netguard

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"strings"
	"testing"
)

func TestCheckIP(t *testing.T) {
	p := &Policy{
		AllowedHosts: []string{"registry.registry.svc.cluster.local"},
		AllowedCIDRs: []netip.Prefix{netip.MustParsePrefix("192.168.10.0/24")},
	}
	cases := []struct {
		host string
		ip   string
		ok   bool
	}{
		{"example.com", "93.184.216.34", true},
		{"evil.example", "169.254.169.254", false},
		{"evil.example", "127.0.0.1", false},
		{"evil.example", "::1", false},
		{"evil.example", "0.0.0.0", false},
		{"evil.example", "fe80::1", false},
		{"evil.example", "224.0.0.1", false},
		{"evil.example", "10.96.0.1", false},
		{"evil.example", "100.64.0.1", false},
		{"evil.example", "fd00::1", false},
		{"evil.example", "::ffff:10.0.0.1", false},
		{"registry.registry.svc.cluster.local", "10.96.0.20", true},
		{"REGISTRY.registry.svc.cluster.local.", "10.96.0.20", true},
		{"registry.registry.svc.cluster.local", "169.254.169.254", false},
		{"git.internal", "192.168.10.5", true},
		{"git.internal", "192.168.11.5", false},
	}
	for _, c := range cases {
		err := p.CheckIP(NormalizeHost(c.host), netip.MustParseAddr(c.ip))
		if (err == nil) != c.ok {
			t.Errorf("CheckIP(%s, %s) err=%v, want ok=%t", c.host, c.ip, err, c.ok)
		}
		if err != nil && !errors.Is(err, ErrBlocked) {
			t.Errorf("CheckIP(%s, %s) error %v does not wrap ErrBlocked", c.host, c.ip, err)
		}
	}
}

func TestIsBlockedHostname(t *testing.T) {
	for _, h := range []string{"localhost", "a.localhost", "metadata.google.internal", "169.254.169.254",
		"[::1]:443", "kubernetes.default", "127.0.0.1:5000", ""} {
		if !IsBlockedHostname(h) {
			t.Errorf("IsBlockedHostname(%q) = false", h)
		}
	}
	for _, h := range []string{"github.com", "10.0.0.1", "registry.example.com:5000"} {
		if IsBlockedHostname(h) {
			t.Errorf("IsBlockedHostname(%q) = true", h)
		}
	}
}

func TestParseCIDRs(t *testing.T) {
	got, err := ParseCIDRs([]string{"10.0.0.0/8", " 192.168.1.7 ", "", "fd00::/8"})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 3 || got[1].Bits() != 32 {
		t.Fatalf("ParseCIDRs = %v", got)
	}
	if _, err := ParseCIDRs([]string{"nope"}); err == nil {
		t.Fatal("expected error")
	}
}

func TestHTTPClientBlocksLoopbackAndRedirects(t *testing.T) {
	internal := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("secret"))
	}))
	defer internal.Close()

	blocked := (&Policy{}).HTTPClient(0)
	if _, err := blocked.Get(internal.URL); err == nil || !errors.Is(err, ErrBlocked) {
		t.Fatalf("loopback GET err = %v, want ErrBlocked", err)
	}

	// A public-looking front that redirects to the metadata address is blocked on the hop.
	front := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "http://169.254.169.254/latest/meta-data/", http.StatusFound)
	}))
	defer front.Close()
	allowLoop := (&Policy{AllowLoopback: true}).HTTPClient(0)
	_, err := allowLoop.Get(front.URL)
	if err == nil || !errors.Is(err, ErrBlocked) {
		t.Fatalf("redirect to metadata err = %v, want ErrBlocked", err)
	}
}

func TestCheckRedirectDowngrade(t *testing.T) {
	httpsReq := &http.Request{URL: &url.URL{Scheme: "https", Host: "a"}}
	httpReq := &http.Request{URL: &url.URL{Scheme: "http", Host: "b"}}
	if err := CheckRedirect(httpReq, []*http.Request{httpsReq}); err == nil {
		t.Fatal("downgrade allowed")
	}
	via := make([]*http.Request, MaxRedirects)
	for i := range via {
		via[i] = httpsReq
	}
	if err := CheckRedirect(httpsReq, via); err == nil {
		t.Fatal("redirect limit not enforced")
	}
}

func TestResolvePinsAllowedAddress(t *testing.T) {
	p := &Policy{AllowLoopback: true}
	addr, err := p.Resolve(context.Background(), "127.0.0.1")
	if err != nil || addr.String() != "127.0.0.1" {
		t.Fatalf("Resolve = %v, %v", addr, err)
	}
	if _, err := (&Policy{}).Resolve(context.Background(), "169.254.169.254"); err == nil {
		t.Fatal("metadata IP resolved")
	}
}

func TestAlwaysBlockedCannotBeBypassed(t *testing.T) {
	cidrs, err := ParseCIDRs([]string{"0.0.0.0/0", "::/0", "169.254.0.0/16"})
	if err != nil {
		t.Fatal(err)
	}
	p := &Policy{
		AllowedCIDRs: cidrs,
		AllowedHosts: []string{
			"169.254.169.254",
			"127.0.0.1",
			"kubernetes.default.svc.cluster.local",
			"metadata.internal",
		},
	}
	for _, rawIP := range []string{"169.254.169.254", "127.0.0.1", "::1", "fe80::1", "0.0.0.0"} {
		ip := netip.MustParseAddr(rawIP)
		if err := p.CheckIP(rawIP, ip); !errors.Is(err, ErrBlocked) {
			t.Errorf("CheckIP(%q) = %v, want ErrBlocked", rawIP, err)
		}
		if _, err := p.Resolve(context.Background(), rawIP); !errors.Is(err, ErrBlocked) {
			t.Errorf("Resolve(%q) = %v, want ErrBlocked", rawIP, err)
		}
	}
	for _, host := range []string{
		"kubernetes.default.svc.cluster.local",
		"api.kubernetes.default.svc.cluster.local",
		"metadata.internal",
		"metadata.google.internal",
	} {
		if err := p.CheckHost(host); !errors.Is(err, ErrBlocked) {
			t.Errorf("CheckHost(%q) = %v, want ErrBlocked", host, err)
		}
		if !IsBlockedHostname(host) {
			t.Errorf("IsBlockedHostname(%q) = false, want true", host)
		}
	}
}

func TestCheckRedirectMultiHopDowngradeAndAuthStrip(t *testing.T) {
	httpReq := &http.Request{URL: &url.URL{Scheme: "http", Host: "a.example.com"}}
	httpsReq := &http.Request{URL: &url.URL{Scheme: "https", Host: "a.example.com"}}
	downgradeReq := &http.Request{URL: &url.URL{Scheme: "http", Host: "a.example.com"}}
	if err := CheckRedirect(downgradeReq, []*http.Request{httpReq, httpsReq}); !errors.Is(err, ErrBlocked) {
		t.Fatalf("http -> https -> http downgrade err = %v, want ErrBlocked", err)
	}

	crossHost := &http.Request{
		URL: &url.URL{Scheme: "https", Host: "sub.a.example.com"},
		Header: http.Header{
			"Authorization":       []string{"Bearer secret"},
			"Proxy-Authorization": []string{"Basic secret"},
			"Cookie":              []string{"session=abc"},
			"X-Custom":            []string{"keep"},
		},
	}
	if err := CheckRedirect(crossHost, []*http.Request{httpsReq}); err != nil {
		t.Fatalf("crossHost redirect err = %v", err)
	}
	for _, h := range []string{"Authorization", "Proxy-Authorization", "Cookie"} {
		if got := crossHost.Header.Get(h); got != "" {
			t.Errorf("header %s was not stripped on cross-host redirect: %q", h, got)
		}
	}
	if crossHost.Header.Get("X-Custom") != "keep" {
		t.Errorf("non-sensitive header lost")
	}
}

func TestValidateProxyURLAndStrictDNS(t *testing.T) {
	for _, bad := range []string{
		"http://127.0.0.1:8080",
		"http://localhost:3128",
		"http://169.254.169.254:80",
		"http://kubernetes.default.svc:443",
		"http://user:pass@proxy.corp:8080",
		"socks5://proxy.corp:1080",
	} {
		if err := ValidateProxyURL(bad); err == nil {
			t.Errorf("ValidateProxyURL(%q) = nil, want error", bad)
		}
	}
	for _, good := range []string{"", "http://proxy.corp:8080", "https://proxy.corp:8443"} {
		if err := ValidateProxyURL(good); err != nil {
			t.Errorf("ValidateProxyURL(%q) = %v, want nil", good, err)
		}
	}

	pStrict := &Policy{
		HTTPProxy:      "http://proxy.corp:8080",
		HTTPSProxy:     "https://proxy.corp:8443",
		StrictProxyDNS: true,
	}
	u, _ := url.Parse("https://nonexistent.invalid.test/archive.tar.gz")
	if _, err := pStrict.Transport(false).Proxy(&http.Request{URL: u}); err == nil {
		t.Fatal("StrictProxyDNS should fail closed on unresolvable hostname")
	}
}

func TestReadLimitedAndSanitizeSourceURL(t *testing.T) {
	data, err := ReadLimited(strings.NewReader("hello"), 10)
	if err != nil || string(data) != "hello" {
		t.Fatalf("ReadLimited = (%q, %v)", data, err)
	}
	data, err = ReadLimited(strings.NewReader("0123456789abcdef"), 5)
	if !errors.Is(err, ErrResponseTooLarge) || string(data) != "01234" {
		t.Fatalf("ReadLimited over limit = (%q, %v)", data, err)
	}
	if err := RefuseRedirect(nil, nil); !errors.Is(err, http.ErrUseLastResponse) {
		t.Fatalf("RefuseRedirect = %v", err)
	}

	got := SanitizeSourceURL("https://user:pass@storage.example.com/path/src.tar.gz?X-Amz-Signature=secret#frag")
	if got != "https://storage.example.com/path/src.tar.gz" {
		t.Fatalf("SanitizeSourceURL = %q", got)
	}
}

func TestProxyAllowlistAppliesOnlyToExactHostPort(t *testing.T) {
	p := &Policy{
		HTTPProxy:  "http://10.0.0.50:8080",
		HTTPSProxy: "https://10.0.0.50:8443",
		NoProxy:    "10.0.0.50",
	}
	tr := p.Transport(false)
	// Non-proxy admin port on the same private IP must be blocked even when NO_PROXY matches the host.
	if _, err := tr.DialContext(context.Background(), "tcp", "10.0.0.50:9090"); !errors.Is(err, ErrBlocked) {
		t.Fatalf("DialContext to non-proxy port on proxy host = %v, want ErrBlocked", err)
	}
	// Exact configured proxy endpoints are permitted while other ports on the same host are denied.
	epPolicy := &Policy{
		allowedEndpoints: map[string]bool{"10.0.0.50:8080": true, "10.0.0.50:8443": true},
	}
	if err := epPolicy.checkIPForEndpoint("10.0.0.50", "8080", netip.MustParseAddr("10.0.0.50")); err != nil {
		t.Fatalf("expected configured proxy endpoint 10.0.0.50:8080 to be allowed: %v", err)
	}
	if err := epPolicy.checkIPForEndpoint("10.0.0.50", "9090", netip.MustParseAddr("10.0.0.50")); !errors.Is(err, ErrBlocked) {
		t.Fatalf("expected non-proxy port 10.0.0.50:9090 to be blocked, got %v", err)
	}
}
