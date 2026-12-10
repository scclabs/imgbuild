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
