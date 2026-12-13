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
	"encoding/pem"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
)

func TestLoadRootCAsAndCustomCATLS(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	// Without custom CA, verified TLS fails against self-signed server.
	pNoCA := &Policy{AllowLoopback: true}
	if resp, err := pNoCA.HTTPClient(0).Get(srv.URL); err == nil {
		_ = resp.Body.Close()
		t.Fatal("expected TLS failure without custom CA")
	}

	caPath := filepath.Join(t.TempDir(), "ca.crt")
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw})
	if err := os.WriteFile(caPath, certPEM, 0o600); err != nil {
		t.Fatal(err)
	}
	pool, err := LoadRootCAs(caPath)
	if err != nil {
		t.Fatalf("LoadRootCAs: %v", err)
	}
	pWithCA := &Policy{AllowLoopback: true, RootCAs: pool}
	resp, err := pWithCA.HTTPClient(0).Get(srv.URL)
	if err != nil {
		t.Fatalf("GET with custom CA failed: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
}

func TestProxyBlocksSSRFTargetsBeforeDialingProxy(t *testing.T) {
	var proxyHits atomic.Int32
	proxySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		proxyHits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer proxySrv.Close()

	p := &Policy{
		AllowLoopback: false,
		HTTPProxy:     proxySrv.URL,
		HTTPSProxy:    proxySrv.URL,
		NoProxy:       "internal.corp,.local,10.0.0.0/8",
	}
	tr := p.Transport(false)
	if tr.Proxy == nil {
		t.Fatal("expected Transport.Proxy to be configured")
	}

	for _, target := range []string{
		"http://169.254.169.254/latest/meta-data/",
		"https://metadata.google.internal/computeMetadata/v1/",
		"http://127.0.0.1:8080/secret",
		"https://kubernetes.default.svc/api",
		"https://localhost/admin",
		"http://10.1.2.3/internal",
	} {
		u, err := url.Parse(target)
		if err != nil {
			t.Fatal(err)
		}
		pu, err := tr.Proxy(&http.Request{URL: u})
		if err == nil || !errors.Is(err, ErrBlocked) {
			t.Errorf("Proxy(%s) = (%v, %v), want ErrBlocked", target, pu, err)
		}
	}
	if proxyHits.Load() != 0 {
		t.Fatalf("proxy was contacted %d times for blocked targets", proxyHits.Load())
	}

	// Allowed external target (public IP) routes through the configured proxy.
	extURL, _ := url.Parse("https://93.184.216.34/v2/")
	pu, err := tr.Proxy(&http.Request{URL: extURL})
	if err != nil || pu == nil || pu.String() != proxySrv.URL {
		t.Fatalf("Proxy(external) = (%v, %v), want %s", pu, err, proxySrv.URL)
	}

	// Target matching NO_PROXY bypasses proxy.
	noProxyURL, _ := url.Parse("https://git.internal.corp/org/repo.git")
	pu, err = tr.Proxy(&http.Request{URL: noProxyURL})
	if err != nil || pu != nil {
		t.Fatalf("Proxy(noProxy) = (%v, %v), want (nil, nil)", pu, err)
	}

	// NO_PROXY with explicit port must NOT match default HTTPS port 443.
	pPort := &Policy{
		HTTPSProxy: proxySrv.URL,
		NoProxy:    "93.184.216.34:8443",
	}
	portURL, _ := url.Parse("https://93.184.216.34/v2/")
	if pu, err := pPort.Transport(false).Proxy(&http.Request{URL: portURL}); err != nil || pu == nil {
		t.Fatalf("Proxy(port mismatch) = (%v, %v), want proxy URL", pu, err)
	}
}
