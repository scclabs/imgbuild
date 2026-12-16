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
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/google/go-containerregistry/pkg/registry"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/empty"
)

func TestFetchArchiveRejectsChainedRelativeSymlinkEscape(t *testing.T) {
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	if err := tw.WriteHeader(&tar.Header{Name: "sub/", Typeflag: tar.TypeDir, Mode: 0o755}); err != nil {
		t.Fatal(err)
	}
	if err := tw.WriteHeader(&tar.Header{
		Name: "a", Linkname: "sub", Typeflag: tar.TypeSymlink, Mode: 0o777,
	}); err != nil {
		t.Fatal(err)
	}
	// Through `a -> sub`, `a/../../outside` escapes the archive root even though
	// lexical Clean("a/../../outside") appears to be "../outside" (or "sub/a/..." -> 1 level).
	if err := tw.WriteHeader(&tar.Header{
		Name: "sub/escape", Linkname: "../a/../../outside", Typeflag: tar.TypeSymlink, Mode: 0o777,
	}); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}

	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write(buf.Bytes())
	}))
	defer srv.Close()

	// Trust the test server's TLS certificate via custom CA file.
	caPath := writeServerCertPEM(t, srv)
	arcSum := sha256.Sum256(buf.Bytes())
	err := FetchArchive(context.Background(), ArchiveOptions{
		URL:           srv.URL + "/repo.tar.gz",
		SHA256:        hex.EncodeToString(arcSum[:]),
		Dest:          filepath.Join(t.TempDir(), "src"),
		AllowLoopback: true,
		CAFile:        caPath,
	})
	if err == nil || !strings.Contains(err.Error(), "escapes") {
		t.Fatalf("expected chained symlink escape error, got %v", err)
	}
}

func writeServerCertPEM(t *testing.T, srv *httptest.Server) string {
	t.Helper()
	pemPath := filepath.Join(t.TempDir(), "ca.pem")
	pemBytes := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw})
	if err := os.WriteFile(pemPath, pemBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	return pemPath
}

func TestPlanDockerfileRejectsSymlinkedDockerfileAndDockerignoreInContext(t *testing.T) {
	secretFile := filepath.Join(t.TempDir(), "secret-dockerfile")
	writeTestFile(t, secretFile, "FROM scratch\n", 0o600)

	ctxDir := t.TempDir()
	dfLink := filepath.Join(ctxDir, "Dockerfile")
	if err := os.Symlink(secretFile, dfLink); err != nil {
		t.Fatal(err)
	}
	if _, err := PlanDockerfile(dfLink, ctxDir, v1.Platform{OS: "linux", Architecture: "amd64"}, nil); err == nil {
		t.Fatal("expected symlinked Dockerfile inside contextDir to be rejected")
	}

	// Replace with regular Dockerfile, but make .dockerignore a symlink outside contextDir.
	_ = os.Remove(dfLink)
	writeTestFile(t, dfLink, "FROM scratch\n", 0o644)
	if err := os.Symlink(secretFile, filepath.Join(ctxDir, ".dockerignore")); err != nil {
		t.Fatal(err)
	}
	if _, err := PlanDockerfile(dfLink, ctxDir, v1.Platform{OS: "linux", Architecture: "amd64"}, nil); err == nil {
		t.Fatal("expected symlinked .dockerignore inside contextDir to be rejected")
	}
}

func TestEnsureBindDirTargetCleanupPreservesSiblingFilesInSharedParent(t *testing.T) {
	rootfs := t.TempDir()
	_, restore, err := ensureBindDirTarget(rootfs, "/etc/ssl/private/mount")
	if err != nil {
		t.Fatalf("ensureBindDirTarget: %v", err)
	}
	// Simulate RUN installing /etc/ssl/certs/ca-bundle.crt while the bind mount is active.
	certsDir := filepath.Join(rootfs, "etc/ssl/certs")
	if err := os.MkdirAll(certsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	caFile := filepath.Join(certsDir, "ca-bundle.crt")
	writeTestFile(t, caFile, "trusted-ca", 0o644)

	if restore != nil {
		restore()
	}
	// Empty mount leaf /etc/ssl/private/mount and /etc/ssl/private must be removed,
	// while /etc/ssl/certs/ca-bundle.crt must be preserved!
	if _, err := os.Stat(caFile); err != nil {
		t.Fatalf("expected sibling file %q created during RUN to survive mount cleanup: %v", caFile, err)
	}
	if _, err := os.Stat(filepath.Join(rootfs, "etc/ssl/private")); !os.IsNotExist(err) {
		t.Fatalf("expected empty created mount ancestor /etc/ssl/private to be cleaned up, err=%v", err)
	}
}

func TestInlineHeredocCopyAndAddChecksumVerification(t *testing.T) {
	regHost := startTestRegistry(t)
	tmp := t.TempDir()
	ctxDir := filepath.Join(tmp, "ctx")
	if err := os.MkdirAll(ctxDir, 0o755); err != nil {
		t.Fatal(err)
	}
	payload := "verified-payload\n"
	sum := sha256.Sum256([]byte(payload))
	sumHex := hex.EncodeToString(sum[:])
	writeTestFile(t, filepath.Join(ctxDir, "artifact.bin"), payload, 0o644)

	dfPath := filepath.Join(ctxDir, "Dockerfile")
	dockerfile := "FROM scratch\n" +
		"ENV GREETING=hello\n" +
		"COPY <<EOF /etc/expanded.conf\n" +
		"msg=\"${GREETING}\"\n" +
		"EOF\n" +
		"COPY <<'EOF' /etc/literal.conf\n" +
		"msg=\"${GREETING}\"\n" +
		"EOF\n" +
		"ADD --checksum=sha256:" + sumHex + " artifact.bin /opt/artifact.bin\n"
	writeTestFile(t, dfPath, dockerfile, 0o644)

	dest := regHost + "/out/heredoc:v1"
	buildAndPush(t, Options{
		ContextDir:     ctxDir,
		DockerfilePath: dfPath,
		WorkDir:        filepath.Join(tmp, "work"),
	}, nil, filepath.Join(tmp, "term"), dest)

	img := pullTestImage(t, dest)
	entries := readAllImageEntries(t, img)
	if got := entries["etc/expanded.conf"].body; got != "msg=\"hello\"\n" {
		t.Fatalf("expanded heredoc = %q, want %q", got, "msg=\"hello\"\n")
	}
	if got := entries["etc/literal.conf"].body; got != "msg=\"${GREETING}\"\n" {
		t.Fatalf("literal heredoc = %q, want %q", got, "msg=\"${GREETING}\"\n")
	}
	if got := entries["opt/artifact.bin"].body; got != payload {
		t.Fatalf("artifact.bin = %q, want %q", got, payload)
	}

	// Mismatched ADD --checksum must fail the build.
	badDF := filepath.Join(ctxDir, "Dockerfile.bad")
	writeTestFile(t, badDF,
		"FROM scratch\nADD --checksum=sha256:"+strings.Repeat("0", 64)+" artifact.bin /opt/artifact.bin\n",
		0o644,
	)
	ex, err := New(Options{
		ContextDir:     ctxDir,
		DockerfilePath: badDF,
		WorkDir:        filepath.Join(tmp, "work-bad"),
		OCILayout:      filepath.Join(tmp, "oci-bad"),
		RegistryOptions: RegistryOptions{
			AllowLoopback: true,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ex.Build(context.Background()); err == nil || !strings.Contains(err.Error(), "checksum mismatch") {
		t.Fatalf("expected ADD --checksum mismatch error, got %v", err)
	}
}

func TestRegistryPullRetriesMirrorOnceWhenUpstreamFails(t *testing.T) {
	inner := registry.New()
	var mirrorManifestHits atomic.Int32
	mirrorSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/manifests/") {
			if mirrorManifestHits.Add(1) == 1 {
				// Simulate transient Harbor proxy cache 404 on first check.
				w.WriteHeader(http.StatusNotFound)
				return
			}
		}
		inner.ServeHTTP(w, r)
	}))
	defer mirrorSrv.Close()

	// Upstream always fails (simulating blocked upstream in air-gapped/proxy cluster).
	upstreamSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusBadGateway)
	}))
	defer upstreamSrv.Close()

	mirrorHost := strings.TrimPrefix(mirrorSrv.URL, "http://")
	upstreamHost := strings.TrimPrefix(upstreamSrv.URL, "http://")

	seedClient, err := NewRegistryClient(RegistryOptions{
		InsecureRegistries: []string{mirrorHost},
		AllowLoopback:      true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := seedClient.Push(context.Background(), empty.Image, []string{mirrorHost + "/proxy/app:v1"}); err != nil {
		t.Fatalf("seed mirror image: %v", err)
	}
	mirrorManifestHits.Store(0)

	pullClient, err := NewRegistryClient(RegistryOptions{
		InsecureRegistries: []string{mirrorHost, upstreamHost},
		RegistryMirrors:    map[string]string{upstreamHost: mirrorHost + "/proxy"},
		AllowLoopback:      true,
	})
	if err != nil {
		t.Fatal(err)
	}
	img, repo, err := pullClient.PullWithRepo(context.Background(), upstreamHost+"/app:v1")
	if err != nil {
		t.Fatalf("expected PullWithRepo to recover via mirror retry, got err=%v", err)
	}
	if img == nil || !strings.HasPrefix(repo, mirrorHost+"/proxy/") {
		t.Fatalf("unexpected pull result: img=%v repo=%q", img != nil, repo)
	}
	if mirrorManifestHits.Load() < 2 {
		t.Fatalf("expected mirror to be tried at least twice, got %d", mirrorManifestHits.Load())
	}
}
