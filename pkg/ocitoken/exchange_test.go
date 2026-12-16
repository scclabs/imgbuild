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

package ocitoken

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func makeTestJWT(t *testing.T, access any) string {
	t.Helper()
	hdr := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"RS256","typ":"JWT"}`))
	claims := map[string]any{"sub": "robot$imgbuild-push", "exp": time.Now().Add(time.Hour).Unix()}
	if access != nil {
		claims["access"] = access
	}
	b, err := json.Marshal(claims)
	if err != nil {
		t.Fatal(err)
	}
	pl := base64.RawURLEncoding.EncodeToString(b)
	return hdr + "." + pl + ".sig"
}

func writeCredFile(t *testing.T, dir, host, user, pass string) string {
	t.Helper()
	p := filepath.Join(dir, ".dockerconfigjson")
	raw, err := json.Marshal(map[string]any{
		"auths": map[string]any{
			host: map[string]string{
				"username": user,
				"password": pass,
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestExchangeSuccessAndScopeVerification(t *testing.T) {
	var seenScopes []string
	var seenUser, seenPass string
	var srv *httptest.Server
	srv = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v2/":
			w.Header().Set("Www-Authenticate", fmt.Sprintf(`Bearer realm="%s/service/token",service="harbor-registry"`, srv.URL))
			w.WriteHeader(http.StatusUnauthorized)
		case "/service/token":
			u, p, ok := r.BasicAuth()
			if !ok {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			seenUser, seenPass = u, p
			seenScopes = append([]string(nil), r.URL.Query()["scope"]...)
			var access []map[string]any
			for _, sc := range seenScopes {
				parts := strings.Split(sc, ":")
				if len(parts) == 3 && !strings.HasPrefix(parts[1], "missing/") {
					access = append(access, map[string]any{
						"type":    parts[0],
						"name":    parts[1],
						"actions": strings.Split(parts[2], ","),
					})
				}
			}
			if access == nil {
				access = []map[string]any{}
			}
			tok := makeTestJWT(t, access)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"token":      tok,
				"expires_in": 3600,
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	host := strings.TrimPrefix(srv.URL, "https://")
	credFile := writeCredFile(t, t.TempDir(), host, "robot$imgbuild-push", "s3cr3t")

	ex, err := NewExchanger(Config{
		Registry:        host,
		CredentialsFile: credFile,
		Insecure:        true,
		AllowLoopback:   true,
	})
	if err != nil {
		t.Fatalf("NewExchanger: %v", err)
	}

	tok, err := ex.Exchange(context.Background(), []Scope{
		{Repository: "team-a/app", Actions: []string{ActionPush, ActionPull}},
		{Repository: "team-a/base", Actions: []string{ActionPull}},
	})
	if err != nil {
		t.Fatalf("Exchange: %v", err)
	}
	if seenUser != "robot$imgbuild-push" || seenPass != "s3cr3t" {
		t.Fatalf("unexpected basic auth: %q / %q", seenUser, seenPass)
	}
	wantScopes := []string{"repository:team-a/app:pull,push", "repository:team-a/base:pull"}
	if !slices.Equal(seenScopes, wantScopes) {
		t.Fatalf("scopes = %v, want %v", seenScopes, wantScopes)
	}
	if tok.ExpiresIn != time.Hour || tok.Value == "" {
		t.Fatalf("unexpected token metadata: %+v", tok)
	}

	cfgBytes, err := DockerConfigJSON(host, tok.Value)
	if err != nil {
		t.Fatalf("DockerConfigJSON: %v", err)
	}
	var parsed struct {
		Auths map[string]struct {
			RegistryToken string `json:"registrytoken"`
		} `json:"auths"`
	}
	if err := json.Unmarshal(cfgBytes, &parsed); err != nil {
		t.Fatal(err)
	}
	if parsed.Auths[host].RegistryToken != tok.Value {
		t.Fatalf("registrytoken mismatch")
	}

	// Non-existent Harbor project returns HTTP 200 with empty access: [] -> ErrScopeDenied.
	_, err = ex.Exchange(context.Background(), []Scope{
		{Repository: "missing/app", Actions: []string{ActionPull, ActionPush}},
	})
	if !errors.Is(err, ErrScopeDenied) {
		t.Fatalf("missing project error = %v, want ErrScopeDenied", err)
	}
}

func TestExchangeRefusesRedirectsAndHTTPDowngrade(t *testing.T) {
	var srv *httptest.Server
	srv = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v2/":
			w.Header().Set("Www-Authenticate", fmt.Sprintf(`Bearer realm="%s/redirect",service="harbor-registry"`, srv.URL))
			w.WriteHeader(http.StatusUnauthorized)
		case "/redirect":
			http.Redirect(w, r, "https://attacker.example/steal", http.StatusFound)
		}
	}))
	defer srv.Close()

	host := strings.TrimPrefix(srv.URL, "https://")
	credFile := writeCredFile(t, t.TempDir(), host, "robot$push", "super-secret-value")
	ex, err := NewExchanger(Config{
		Registry:        host,
		CredentialsFile: credFile,
		Insecure:        true,
		AllowLoopback:   true,
	})
	if err != nil {
		t.Fatal(err)
	}
	_, err = ex.Exchange(context.Background(), []Scope{{Repository: "team-a/app", Actions: []string{ActionPush}}})
	if err == nil {
		t.Fatal("expected error on 302 redirect")
	}
	if strings.Contains(err.Error(), "super-secret-value") {
		t.Fatalf("error leaked secret: %v", err)
	}

	// HTTP downgrade in realm must be rejected when Insecure=false.
	exStrict := &Exchanger{
		registryHost: "harbor.example.com",
		insecure:     false,
		policy:       ex.policy,
	}
	if err := exStrict.validateRealmURL("http://harbor.example.com/service/token"); err == nil {
		t.Fatal("expected http realm to be rejected when insecure=false")
	}
}

func TestExchangeHotReloadsCredentialsFile(t *testing.T) {
	var lastPass string
	var srv *httptest.Server
	srv = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v2/" {
			w.Header().Set("Www-Authenticate", fmt.Sprintf(`Bearer realm="%s/service/token",service="s"`, srv.URL))
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		_, p, _ := r.BasicAuth()
		lastPass = p
		_ = json.NewEncoder(w).Encode(map[string]any{"token": "opaque-token", "expires_in": 600})
	}))
	defer srv.Close()

	dir := t.TempDir()
	host := strings.TrimPrefix(srv.URL, "https://")
	credFile := writeCredFile(t, dir, host, "robot$push", "pass-v1")

	ex, err := NewExchanger(Config{
		Registry:        host,
		CredentialsFile: credFile,
		Insecure:        true,
		AllowLoopback:   true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ex.Exchange(context.Background(), []Scope{{Repository: "team-a/app", Actions: []string{ActionPush}}}); err != nil {
		t.Fatal(err)
	}
	if lastPass != "pass-v1" {
		t.Fatalf("first password = %q, want pass-v1", lastPass)
	}

	// Simulate atomic Kubernetes Secret rotation via rename.
	tmp := filepath.Join(dir, "new-cred")
	raw, _ := json.Marshal(map[string]any{
		"auths": map[string]any{
			host: map[string]string{
				"auth": base64.StdEncoding.EncodeToString([]byte("robot$push:pass-v2")),
			},
		},
	})
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(tmp, credFile); err != nil {
		t.Fatal(err)
	}
	if _, err := ex.Exchange(context.Background(), []Scope{{Repository: "team-a/app", Actions: []string{ActionPush}}}); err != nil {
		t.Fatal(err)
	}
	if lastPass != "pass-v2" {
		t.Fatalf("rotated password = %q, want pass-v2", lastPass)
	}
}

func TestExtractAllowedBaseReposEnforcesTenantBoundary(t *testing.T) {
	df := `
ARG REG=cr.dev1.bz1.paratera.com:7443
ARG BASE_TAG=v1
FROM --platform=$BUILDPLATFORM ${REG}/team-a/base:${BASE_TAG} AS builder
FROM ${REG}/public/python:3.12
FROM ${REG}/team-b/victim-secret:latest
FROM ${REG}/team-ab/prefix-confusion:latest
FROM docker.io/library/alpine:3.20
FROM builder AS second
FROM scratch
FROM ${REG}/team-a/nested/runtime@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef
`
	got := ExtractAllowedBaseRepos(
		"cr.dev1.bz1.paratera.com:7443",
		"team-a/",
		"public/",
		df,
		map[string]string{"BASE_TAG": "v2"},
	)
	want := []string{
		"public/python",
		"team-a/base",
		"team-a/nested/runtime",
	}
	if !slices.Equal(got, want) {
		t.Fatalf("ExtractAllowedBaseRepos = %v, want %v", got, want)
	}
}

func TestExtractAllowedBaseReposWithMirrorsAndMultiPublicPrefixes(t *testing.T) {
	df := `
FROM alpine:3.20 AS base
FROM nvcr.io/nvidia/pytorch:25.08-py3
FROM myorg/tool:v1
FROM cr.dev1.bz1.paratera.com:7443/public/python:3.12
FROM cr.dev1.bz1.paratera.com:7443/team-b/secret:v1
FROM cr.dev1.bz1.paratera.com:7443/proxy-evil/foo:v1
`
	mirrors := map[string]string{
		"docker.io": "cr.dev1.bz1.paratera.com:7443/proxy/docker.io",
		"nvcr.io":   "https://cr.dev1.bz1.paratera.com:7443/proxy/nvcr.io/",
	}
	got := ExtractAllowedBaseReposWithMirrors(
		"cr.dev1.bz1.paratera.com:7443",
		"team-a/",
		"public/,proxy/",
		df,
		nil,
		mirrors,
	)
	want := []string{
		"proxy/docker.io/library/alpine",
		"proxy/docker.io/myorg/tool",
		"proxy/nvcr.io/nvidia/pytorch",
		"public/python",
	}
	if !slices.Equal(got, want) {
		t.Fatalf("ExtractAllowedBaseReposWithMirrors = %v, want %v", got, want)
	}
}

func TestExchangeEnforcesTLSOnExternalRealmWhenRegistryInsecure(t *testing.T) {
	// External self-signed token server on a different port/host than registry.
	extAuth := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"token": "should-not-reach", "expires_in": 60})
	}))
	defer extAuth.Close()

	regSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v2/" {
			w.Header().Set("Www-Authenticate", fmt.Sprintf(`Bearer realm="%s/token",service="reg"`, extAuth.URL))
			w.WriteHeader(http.StatusUnauthorized)
		}
	}))
	defer regSrv.Close()

	regHost := strings.TrimPrefix(regSrv.URL, "https://")
	credFile := writeCredFile(t, t.TempDir(), regHost, "robot", "secret")
	ex, err := NewExchanger(Config{
		Registry:        regHost,
		CredentialsFile: credFile,
		Insecure:        true,
		AllowLoopback:   true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ex.Exchange(context.Background(), []Scope{{Repository: "team-a/app", Actions: []string{ActionPush}}}); err == nil {
		t.Fatal("expected TLS verification error for untrusted external realm host even when registry is insecure")
	}
}

func TestExchangeSingleflightAndChallengeRefresh(t *testing.T) {
	var challengeCalls atomic.Int32
	var useV2 atomic.Bool
	var srv *httptest.Server
	srv = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v2/":
			challengeCalls.Add(1)
			time.Sleep(25 * time.Millisecond)
			endpoint := "/token-v1"
			if useV2.Load() {
				endpoint = "/token-v2"
			}
			w.Header().Set("Www-Authenticate", fmt.Sprintf(`Bearer realm="%s%s",service="reg"`, srv.URL, endpoint))
			w.WriteHeader(http.StatusUnauthorized)
		case "/token-v1":
			if useV2.Load() {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"token": "tok-v1", "expires_in": 600})
		case "/token-v2":
			_ = json.NewEncoder(w).Encode(map[string]any{"token": "tok-v2", "expires_in": 600})
		}
	}))
	defer srv.Close()

	host := strings.TrimPrefix(srv.URL, "https://")
	credFile := writeCredFile(t, t.TempDir(), host, "robot", "secret")
	ex, err := NewExchanger(Config{
		Registry:        host,
		CredentialsFile: credFile,
		Insecure:        true,
		AllowLoopback:   true,
	})
	if err != nil {
		t.Fatal(err)
	}

	// 8 concurrent callers should coalesce into a single /v2/ probe.
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			tok, err := ex.Exchange(context.Background(), []Scope{{Repository: "team-a/app", Actions: []string{ActionPush}}})
			if err != nil || tok.Value != "tok-v1" {
				t.Errorf("concurrent Exchange = (%v, %v)", tok, err)
			}
		})
	}
	wg.Wait()
	if got := challengeCalls.Load(); got != 1 {
		t.Fatalf("/v2/ challenge calls = %d, want 1 (singleflight)", got)
	}

	// Rotate token endpoint; cached challenge 404 should auto-refresh once.
	useV2.Store(true)
	tok, err := ex.Exchange(context.Background(), []Scope{{Repository: "team-a/app", Actions: []string{ActionPush}}})
	if err != nil || tok.Value != "tok-v2" {
		t.Fatalf("post-rotation Exchange = (%v, %v), want tok-v2", tok, err)
	}
}

func TestExtractAllowedBaseReposCopyFromAndDefaultArgSyntax(t *testing.T) {
	df := `
ARG REG=registry.example.com
ARG BASE_TAG
FROM ${REG}/team-a/base:${BASE_TAG:-latest} AS builder
COPY --from=registry.example.com/team-a/tools:v1 /bin/tool /usr/local/bin/tool
COPY --from=registry.example.com/team-b/stolen:v1 /secret /tmp/secret
COPY --from=builder /out /out
RUN --mount=type=bind,from=registry.example.com/public/assets:v2,source=/a,target=/mnt ls /mnt
RUN --mount=type=bind,from=0,source=/b,target=/mnt2 ls /mnt2
`
	mirrors := map[string]string{
		"docker.io": "http://registry.example.com/proxy/docker.io", // http:// must be ignored
	}
	got := ExtractAllowedBaseReposWithMirrors(
		"registry.example.com",
		"team-a/",
		"public/,proxy/",
		df,
		nil,
		mirrors,
	)
	want := []string{
		"public/assets",
		"team-a/base",
		"team-a/tools",
	}
	if !slices.Equal(got, want) {
		t.Fatalf("ExtractAllowedBaseReposWithMirrors = %v, want %v", got, want)
	}
}

func TestExtractAllowedBaseReposForPlatformAndUndeclaredArgs(t *testing.T) {
	df := `
ARG REG=registry.example.com
FROM ${REG}/public/${TARGETARCH}-base:v1
FROM ${REG}/team-a/${UNDECLARED_GLOBAL:-safe}:v1
`
	got := ExtractAllowedBaseReposForPlatform(
		"registry.example.com",
		"team-a/",
		"public/",
		"linux/arm64",
		df,
		map[string]string{
			"UNDECLARED_GLOBAL": "poisoned-without-arg",
		},
		nil,
	)
	want := []string{
		"public/arm64-base",
		"team-a/safe",
	}
	if !slices.Equal(got, want) {
		t.Fatalf("ExtractAllowedBaseReposForPlatform = %v, want %v", got, want)
	}
}
