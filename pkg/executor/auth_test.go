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

package executor

import (
	"context"
	"encoding/base64"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/name"
	"github.com/google/go-containerregistry/pkg/registry"
	"github.com/google/go-containerregistry/pkg/v1/empty"

	"github.com/scclabs/imgbuild/pkg/ocitoken"
)

func TestPushWithPreExchangedRegistryTokenSendsBearerDirectly(t *testing.T) {
	const expectedToken = "eyJhbGciOiJSUzI1NiJ9.eyJhY2Nlc3MiOltdfQ.test-sig"
	inner := registry.New()

	var (
		mu             sync.Mutex
		sawBearer      bool
		sawTokenServer bool
	)
	var srv *httptest.Server
	srv = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/service/token" {
			mu.Lock()
			sawTokenServer = true
			mu.Unlock()
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		auth := r.Header.Get("Authorization")
		if auth == "" {
			w.Header().Set("Www-Authenticate", fmt.Sprintf(`Bearer realm="%s/service/token",service="harbor-registry"`, srv.URL))
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if auth != "Bearer "+expectedToken {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		mu.Lock()
		sawBearer = true
		mu.Unlock()
		inner.ServeHTTP(w, r)
	}))
	defer srv.Close()

	host := strings.TrimPrefix(srv.URL, "https://")
	authDir := t.TempDir()
	cfgBytes, err := ocitoken.DockerConfigJSON(host, expectedToken)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(authDir, "config.json"), cfgBytes, 0o600); err != nil {
		t.Fatal(err)
	}

	rc, err := NewRegistryClient(RegistryOptions{
		AuthDirs:           []string{authDir},
		InsecureRegistries: []string{host},
		AllowLoopback:      true,
	})
	if err != nil {
		t.Fatal(err)
	}
	digest, err := rc.Push(context.Background(), empty.Image, []string{host + "/team-a/app:v1"})
	if err != nil {
		t.Fatalf("Push with pre-exchanged registrytoken failed: %v", err)
	}
	if !strings.HasPrefix(digest, "sha256:") {
		t.Fatalf("unexpected digest: %q", digest)
	}
	mu.Lock()
	defer mu.Unlock()
	if !sawBearer {
		t.Fatal("registry never received Authorization: Bearer <token>")
	}
	if sawTokenServer {
		t.Fatal("executor unexpectedly contacted /service/token instead of using pre-exchanged Bearer token")
	}
}

func TestKeychainScopedJWTFallsBackForOtherReposOnSameRegistry(t *testing.T) {
	payload := base64.RawURLEncoding.EncodeToString([]byte(
		`{"access":[{"type":"repository","name":"team-a/app","actions":["pull"]}]}`,
	))
	scopedToken := "eyJhbGciOiJSUzI1NiJ9." + payload + ".sig"

	userPullDir := t.TempDir()
	jobPullDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(userPullDir, "01-user.json"), []byte(
		`{"auths":{"harbor.example.com:7443":{"username":"user","password":"secret"}}}`,
	), 0o600); err != nil {
		t.Fatal(err)
	}
	jobCfg, err := ocitoken.DockerConfigJSON("harbor.example.com:7443", scopedToken)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(jobPullDir, "02-job.json"), jobCfg, 0o600); err != nil {
		t.Fatal(err)
	}

	kc, err := LoadKeychain([]string{userPullDir, jobPullDir})
	if err != nil {
		t.Fatal(err)
	}

	// Covered repo uses the pre-exchanged Bearer token.
	appRepo, err := name.NewRepository("harbor.example.com:7443/team-a/app")
	if err != nil {
		t.Fatal(err)
	}
	appAuth, err := kc.Resolve(appRepo)
	if err != nil {
		t.Fatal(err)
	}
	appCfg, err := appAuth.Authorization()
	if err != nil || appCfg.RegistryToken != scopedToken {
		t.Fatalf("expected scoped RegistryToken for team-a/app, got %+v err=%v", appCfg, err)
	}

	// Uncovered repo (e.g. proxy cache base image in Git/Archive build) falls back to user pull secret!
	proxyRepo, err := name.NewRepository("harbor.example.com:7443/proxy/docker.io/library/alpine")
	if err != nil {
		t.Fatal(err)
	}
	proxyAuth, err := kc.Resolve(proxyRepo)
	if err != nil {
		t.Fatal(err)
	}
	proxyCfg, err := proxyAuth.Authorization()
	if err != nil || proxyCfg.Username != "user" || proxyCfg.RegistryToken != "" {
		t.Fatalf("expected fallback to user pull credentials for uncovered repo, got %+v err=%v", proxyCfg, err)
	}

	// Without user pull secret, uncovered repo falls back to Anonymous instead of sending wrong-scope Bearer token.
	kcOnlyJob, err := LoadKeychain([]string{jobPullDir})
	if err != nil {
		t.Fatal(err)
	}
	anonAuth, err := kcOnlyJob.Resolve(proxyRepo)
	if err != nil || anonAuth != authn.Anonymous {
		t.Fatalf("expected Anonymous fallback for uncovered repo without user pull secret, got %v err=%v", anonAuth, err)
	}
}
