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
	"testing"
	"time"

	"github.com/google/go-containerregistry/pkg/name"
	"github.com/google/go-containerregistry/pkg/registry"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/google/go-containerregistry/pkg/v1/types"
)

func TestPlanTargetPruningAndAllowedBaseImagePrefixes(t *testing.T) {
	dir := t.TempDir()
	df := filepath.Join(dir, "Dockerfile")
	content := `FROM scratch AS base
LABEL stage=base

FROM scratch AS unused-test
LABEL stage=test

FROM base AS runtime
LABEL stage=runtime
`
	if err := os.WriteFile(df, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	plat := v1.Platform{OS: "linux", Architecture: "amd64"}
	plan, err := PlanDockerfileWithOptions(df, dir, plat, nil, PlanOptions{Target: "runtime"})
	if err != nil {
		t.Fatalf("PlanDockerfileWithOptions: %v", err)
	}
	if len(plan.Stages) != 2 || plan.Stages[0].Name != "base" || plan.Stages[1].Name != "runtime" {
		t.Fatalf("unexpected pruned stages: %+v", plan.Stages)
	}
	if _, err := PlanDockerfileWithOptions(df, dir, plat, nil, PlanOptions{Target: "missing"}); err == nil {
		t.Fatal("expected error for missing target stage")
	}

	df2 := filepath.Join(dir, "Dockerfile.policy")
	if err := os.WriteFile(df2, []byte("FROM docker.io/library/alpine:3.20\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := PlanDockerfileWithOptions(df2, dir, plat, nil, PlanOptions{
		AllowedBaseImagePrefixes: []string{"harbor.corp.internal/base/"},
	}); err == nil {
		t.Fatal("expected disallowed base image error")
	}
	if _, err := PlanDockerfileWithOptions(df2, dir, plat, nil, PlanOptions{
		AllowedBaseImagePrefixes: []string{"docker.io/library/"},
	}); err != nil {
		t.Fatalf("expected allowed base image to pass, got: %v", err)
	}
}

func TestBuildHealthcheckOnbuildMaintainerLabelsAndAnnotations(t *testing.T) {
	ctxDir := t.TempDir()
	metaDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(metaDir, MetaCommitFile), []byte(strings.Repeat("a", 40)+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(metaDir, MetaSourceFile), []byte("https://git.example.com/org/app.git\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ctxDir, "hello.txt"), []byte("hi"), 0o600); err != nil {
		t.Fatal(err)
	}
	df := filepath.Join(ctxDir, "Dockerfile")
	content := `FROM scratch AS parent
MAINTAINER team@example.com
ONBUILD LABEL triggered=yes

FROM parent AS final
COPY hello.txt /hello.txt
HEALTHCHECK --interval=30s --timeout=5s --retries=3 CMD ["/bin/true"]
`
	if err := os.WriteFile(df, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}

	ociDir := t.TempDir()
	workDir := t.TempDir()
	exec, err := New(Options{
		ContextDir:     ctxDir,
		DockerfilePath: df,
		OCILayout:      ociDir,
		WorkDir:        workDir,
		MetaDir:        metaDir,
		Labels:         map[string]string{"custom.label": "ok"},
		Annotations:    map[string]string{"org.example/build": "123"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := exec.Build(context.Background()); err != nil {
		t.Fatalf("Build: %v", err)
	}

	img, err := loadLayout(context.Background(), ociDir, DefaultMaxLayoutBytes, nil)
	if err != nil {
		t.Fatalf("loadLayout: %v", err)
	}
	defer func() { _ = img.Close() }()

	cf, err := img.ConfigFile()
	if err != nil {
		t.Fatal(err)
	}
	if cf.Config.Healthcheck == nil || cf.Config.Healthcheck.Retries != 3 || cf.Config.Healthcheck.Interval != 30*time.Second {
		t.Fatalf("unexpected healthcheck: %+v", cf.Config.Healthcheck)
	}
	if cf.Config.Labels["triggered"] != "yes" {
		t.Fatalf("expected ONBUILD trigger label=yes, got %+v", cf.Config.Labels)
	}
	if cf.Config.Labels["custom.label"] != "ok" ||
		cf.Config.Labels["org.opencontainers.image.revision"] != strings.Repeat("a", 40) ||
		cf.Config.Labels["org.opencontainers.image.source"] != "https://git.example.com/org/app.git" {
		t.Fatalf("unexpected labels: %+v", cf.Config.Labels)
	}
	if len(cf.Config.OnBuild) != 0 {
		t.Fatalf("expected child stage OnBuild to be cleared, got %v", cf.Config.OnBuild)
	}
	m, err := img.Manifest()
	if err != nil {
		t.Fatal(err)
	}
	if m.Annotations["org.example/build"] != "123" {
		t.Fatalf("unexpected manifest annotations: %+v", m.Annotations)
	}
}

func TestReadGitCredentialsAndAskPass(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "username"), []byte("bot\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "token"), []byte("glpat-super-secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv(GitAuthDirEnv, dir)

	var out bytes.Buffer
	if err := RunGitAskPass("Username for 'https://git.example.com':", &out); err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(out.String()) != "bot" {
		t.Fatalf("username = %q, want bot", out.String())
	}
	out.Reset()
	if err := RunGitAskPass("Password for 'https://bot@git.example.com':", &out); err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(out.String()) != "glpat-super-secret" {
		t.Fatalf("password = %q, want glpat-super-secret", out.String())
	}
}

func TestFetchArchiveSHA256AndStripComponents(t *testing.T) {
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	payload := []byte("FROM scratch\n")
	if err := tw.WriteHeader(&tar.Header{Name: "repo-v1/Dockerfile", Mode: 0o644, Size: int64(len(payload))}); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write(payload); err != nil {
		t.Fatal(err)
	}
	_ = tw.Close()
	_ = gz.Close()
	archiveBytes := buf.Bytes()
	sum := sha256.Sum256(archiveBytes)
	sumHex := hex.EncodeToString(sum[:])

	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write(archiveBytes)
	}))
	defer srv.Close()

	caFile := filepath.Join(t.TempDir(), "ca.crt")
	if err := os.WriteFile(caFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw}), 0o600); err != nil {
		t.Fatal(err)
	}

	dest := t.TempDir()
	err := FetchArchive(context.Background(), ArchiveOptions{
		URL:             srv.URL + "/src.tar.gz",
		SHA256:          sumHex,
		Dest:            dest,
		StripComponents: 1,
		CAFile:          caFile,
		AllowLoopback:   true,
	})
	if err != nil {
		t.Fatalf("FetchArchive: %v", err)
	}
	got, err := os.ReadFile(filepath.Join(dest, "Dockerfile"))
	if err != nil || string(got) != string(payload) {
		t.Fatalf("extracted Dockerfile = (%q, %v), want %q", string(got), err, string(payload))
	}

	// Wrong SHA-256 must fail.
	if err := FetchArchive(context.Background(), ArchiveOptions{
		URL:           srv.URL + "/src.tar.gz",
		SHA256:        strings.Repeat("0", 64),
		Dest:          t.TempDir(),
		CAFile:        caFile,
		AllowLoopback: true,
	}); err == nil || !strings.Contains(err.Error(), "sha256 mismatch") {
		t.Fatalf("expected sha256 mismatch, got %v", err)
	}
}

func TestRemoteLayerCacheAndPushIndexAndPruneCacheDir(t *testing.T) {
	regSrv := httptest.NewServer(registry.New())
	defer regSrv.Close()
	host := strings.TrimPrefix(regSrv.URL, "http://")

	ctxDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(ctxDir, "app.txt"), []byte("v1"), 0o600); err != nil {
		t.Fatal(err)
	}
	df := filepath.Join(ctxDir, "Dockerfile")
	if err := os.WriteFile(df, []byte("FROM scratch\nCOPY app.txt /app.txt\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	regOpts := RegistryOptions{
		InsecureRegistries: []string{host},
		AllowLoopback:      true,
	}

	// Build + Push for amd64 with remote cache write.
	oci1 := t.TempDir()
	ro1 := regOpts
	ro1.Platform = v1.Platform{OS: "linux", Architecture: "amd64"}
	e1, err := New(Options{
		RegistryOptions:    ro1,
		ContextDir:         ctxDir,
		DockerfilePath:     df,
		OCILayout:          oci1,
		WorkDir:            t.TempDir(),
		WriteCacheMetadata: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e1.Build(context.Background()); err != nil {
		t.Fatalf("Build amd64: %v", err)
	}
	amd64Digest, err := Push(context.Background(), PushOptions{
		RegistryOptions: ro1,
		OCILayout:       oci1,
		Destinations:    []string{host + "/team/app:amd64"},
		CacheTo:         host + "/team/app:buildcache",
		TerminationLog:  filepath.Join(t.TempDir(), "term"),
	})
	if err != nil {
		t.Fatalf("Push amd64: %v", err)
	}

	// Second build with CacheFrom hits the remote cache!
	oci2 := t.TempDir()
	e2, err := New(Options{
		RegistryOptions:    ro1,
		ContextDir:         ctxDir,
		DockerfilePath:     df,
		OCILayout:          oci2,
		WorkDir:            t.TempDir(),
		CacheFrom:          []string{host + "/team/app:buildcache"},
		WriteCacheMetadata: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	res2, err := e2.Build(context.Background())
	if err != nil {
		t.Fatalf("Build cached: %v", err)
	}
	if res2.RemoteLayers != 1 || res2.LocalLayers != 0 {
		t.Fatalf("expected cache hit with 1 remote layer and 0 local layers, got %+v", res2)
	}

	// Build + Push for arm64, then assemble OCI Image Index.
	ociArm := t.TempDir()
	roArm := regOpts
	roArm.Platform = v1.Platform{OS: "linux", Architecture: "arm64"}
	eArm, err := New(Options{
		RegistryOptions: roArm,
		ContextDir:      ctxDir,
		DockerfilePath:  df,
		OCILayout:       ociArm,
		WorkDir:         t.TempDir(),
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := eArm.Build(context.Background()); err != nil {
		t.Fatalf("Build arm64: %v", err)
	}
	arm64Digest, err := Push(context.Background(), PushOptions{
		RegistryOptions: roArm,
		OCILayout:       ociArm,
		Destinations:    []string{host + "/team/app:arm64"},
		TerminationLog:  filepath.Join(t.TempDir(), "term"),
	})
	if err != nil {
		t.Fatalf("Push arm64: %v", err)
	}

	idxTerm := filepath.Join(t.TempDir(), "idx-term")
	idxDigest, err := PushIndex(context.Background(), IndexOptions{
		RegistryOptions: regOpts,
		Manifests: []PlatformManifestRef{
			{Platform: v1.Platform{OS: "linux", Architecture: "amd64"}, Reference: host + "/team/app@" + amd64Digest},
			{Platform: v1.Platform{OS: "linux", Architecture: "arm64"}, Reference: host + "/team/app@" + arm64Digest},
		},
		Destinations:   []string{host + "/team/app:multi", host + "/team/app:latest"},
		TerminationLog: idxTerm,
	})
	if err != nil {
		t.Fatalf("PushIndex: %v", err)
	}
	ref, err := name.ParseReference(host+"/team/app:multi", name.Insecure)
	if err != nil {
		t.Fatal(err)
	}
	desc, err := remote.Get(ref)
	if err != nil {
		t.Fatalf("fetch pushed index: %v", err)
	}
	if desc.MediaType != types.OCIImageIndex || desc.Digest.String() != idxDigest {
		t.Fatalf("index mediaType=%s digest=%s want %s / %s", desc.MediaType, desc.Digest, types.OCIImageIndex, idxDigest)
	}
	idx, err := desc.ImageIndex()
	if err != nil {
		t.Fatal(err)
	}
	im, err := idx.IndexManifest()
	if err != nil || len(im.Manifests) != 2 {
		t.Fatalf("expected 2 platform manifests in index, got %v (%v)", im, err)
	}

	// Verify local cache LRU eviction removes oldest files first.
	cacheDir := t.TempDir()
	oldFile := filepath.Join(cacheDir, "old.blob")
	newFile := filepath.Join(cacheDir, "new.blob")
	_ = os.WriteFile(oldFile, make([]byte, 60), 0o600)
	_ = os.WriteFile(newFile, make([]byte, 60), 0o600)
	past := time.Now().Add(-time.Hour)
	_ = os.Chtimes(oldFile, past, past)
	pruneCacheDir(cacheDir, 80, nil)
	if _, err := os.Stat(oldFile); !os.IsNotExist(err) {
		t.Fatal("expected oldest cache file to be evicted")
	}
	if _, err := os.Stat(newFile); err != nil {
		t.Fatalf("expected newest cache file to remain: %v", err)
	}
}

type capturePRootRunner struct {
	specs []PRootExecSpec
}

func (c *capturePRootRunner) Run(_ context.Context, spec PRootExecSpec) error {
	c.specs = append(c.specs, spec)
	return nil
}

func TestRunMountSecretAndCacheExcludedFromImage(t *testing.T) {
	ctxDir := t.TempDir()
	secFile := filepath.Join(t.TempDir(), "mytoken")
	if err := os.WriteFile(secFile, []byte("secret-value"), 0o600); err != nil {
		t.Fatal(err)
	}
	df := filepath.Join(ctxDir, "Dockerfile")
	content := "FROM scratch\nRUN --mount=type=secret,id=mytoken --mount=type=cache,target=/tmp/mycache echo ok\n"
	if err := os.WriteFile(df, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	runner := &capturePRootRunner{}
	e, err := NewWithDeps(Options{
		ContextDir:     ctxDir,
		DockerfilePath: df,
		OCILayout:      t.TempDir(),
		WorkDir:        t.TempDir(),
		SecretFiles:    map[string]string{"mytoken": secFile},
	}, nil, runner)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.Build(context.Background()); err != nil {
		t.Fatalf("Build with RUN --mount: %v", err)
	}
	if len(runner.specs) != 1 {
		t.Fatalf("expected 1 PRoot invocation, got %d", len(runner.specs))
	}
	binds := strings.Join(runner.specs[0].ExtraBinds, ",")
	if !strings.Contains(binds, secFile+":/run/secrets/mytoken") {
		t.Fatalf("expected secret bind mount, got %v", runner.specs[0].ExtraBinds)
	}
	if !strings.Contains(binds, ":/tmp/mycache") {
		t.Fatalf("expected cache bind mount, got %v", runner.specs[0].ExtraBinds)
	}
}
