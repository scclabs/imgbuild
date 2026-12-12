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

package harbor

import (
	"context"
	"encoding/json"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/scclabs/imgbuild/pkg/registry"
)

func TestClientSyncProjectPolicies(t *testing.T) {
	var (
		autoScanUpdated   string
		immutableCreated  []string
		retentionCreated  bool
		retentionUpdated  bool
		projectRetention  = ""
		existingImmutable = []immutableTagRule{}
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPut && r.URL.Path == "/api/v2.0/projects/team-a":
			var body projectMetadataUpdate
			_ = json.NewDecoder(r.Body).Decode(&body)
			autoScanUpdated = body.Metadata["auto_scan"]
			w.WriteHeader(http.StatusOK)
		case r.Method == http.MethodGet && r.URL.Path == "/api/v2.0/projects/team-a/immutabletagrules":
			_ = json.NewEncoder(w).Encode(existingImmutable)
		case r.Method == http.MethodPost && r.URL.Path == "/api/v2.0/projects/team-a/immutabletagrules":
			var rule immutableTagRule
			_ = json.NewDecoder(r.Body).Decode(&rule)
			if len(rule.TagSelectors) > 0 {
				immutableCreated = append(immutableCreated, rule.TagSelectors[0].Pattern)
				existingImmutable = append(existingImmutable, rule)
			}
			w.WriteHeader(http.StatusCreated)
		case r.Method == http.MethodGet && r.URL.Path == "/api/v2.0/projects/team-a":
			meta := map[string]string{}
			if projectRetention != "" {
				meta["retention_id"] = projectRetention
			}
			_ = json.NewEncoder(w).Encode(projectDetail{ProjectID: 42, Metadata: meta})
		case r.Method == http.MethodPost && r.URL.Path == "/api/v2.0/retentions":
			retentionCreated = true
			projectRetention = "7"
			w.WriteHeader(http.StatusCreated)
		case r.Method == http.MethodPut && r.URL.Path == "/api/v2.0/retentions/7":
			retentionUpdated = true
			w.WriteHeader(http.StatusOK)
		default:
			t.Errorf("unexpected Harbor request %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	c, err := NewClient(Config{URL: srv.URL, AllowInsecureHTTP: true, Username: "admin", Password: "secret"})
	if err != nil {
		t.Fatal(err)
	}
	keepLast := int32(10)
	autoScan := true
	pol := registry.ProjectPolicies{
		AutoScan:             &autoScan,
		ImmutableTagPatterns: []string{"v*", "release-*"},
		TagRetention: &registry.TagRetentionPolicy{
			KeepLastCount:     &keepLast,
			ExcludeTagPattern: "v*",
		},
	}

	if err := c.SyncProjectPolicies(context.Background(), 42, "team-a", pol); err != nil {
		t.Fatalf("first SyncProjectPolicies: %v", err)
	}
	if autoScanUpdated != "true" {
		t.Fatalf("auto_scan = %q, want true", autoScanUpdated)
	}
	if len(immutableCreated) != 2 || !retentionCreated {
		t.Fatalf("immutableCreated=%v retentionCreated=%v", immutableCreated, retentionCreated)
	}

	// Second sync should be idempotent for immutable rules and update existing retention policy.
	if err := c.SyncProjectPolicies(context.Background(), 42, "team-a", pol); err != nil {
		t.Fatalf("second SyncProjectPolicies: %v", err)
	}
	if len(immutableCreated) != 2 {
		t.Fatalf("immutable rules duplicated: %v", immutableCreated)
	}
	if !retentionUpdated {
		t.Fatal("expected existing retention policy to be updated via PUT")
	}
}

func TestNewClientWithCustomCAFile(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v2.0/projects/team-a" {
			_ = json.NewEncoder(w).Encode(projectDetail{ProjectID: 1})
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	caPath := filepath.Join(t.TempDir(), "harbor-ca.crt")
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw})
	if err := os.WriteFile(caPath, certPEM, 0o600); err != nil {
		t.Fatal(err)
	}

	c, err := NewClient(Config{URL: srv.URL, CAFile: caPath, Username: "admin", Password: "pw"})
	if err != nil {
		t.Fatalf("NewClient with CAFile: %v", err)
	}
	if _, err := c.projectRetentionID(context.Background(), "team-a"); err != nil {
		t.Fatalf("TLS request with custom CA failed: %v", err)
	}
}
