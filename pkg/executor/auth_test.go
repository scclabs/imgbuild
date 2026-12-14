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
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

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
