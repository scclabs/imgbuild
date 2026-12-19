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
	"archive/zip"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/go-containerregistry/pkg/name"
	"github.com/google/go-containerregistry/pkg/registry"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/empty"
	"github.com/google/go-containerregistry/pkg/v1/mutate"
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

	// Seed a multi-arch OCI Image Index in the source repository, then test Copy (single-platform & preserve-all-platforms + size cap).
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

	// Assemble a source multi-arch index directly in test registry to verify Copy(PreserveAllPlatforms).
	amdRef, _ := name.ParseReference(host+"/team/app@"+amd64Digest, name.Insecure)
	armRef, _ := name.ParseReference(host+"/team/app@"+arm64Digest, name.Insecure)
	amdImg, err := remote.Image(amdRef)
	if err != nil {
		t.Fatal(err)
	}
	armImg, err := remote.Image(armRef)
	if err != nil {
		t.Fatal(err)
	}
	srcIdx := mutate.IndexMediaType(mutate.AppendManifests(empty.Index,
		mutate.IndexAddendum{Add: amdImg, Descriptor: v1.Descriptor{Platform: &v1.Platform{OS: "linux", Architecture: "amd64"}}},
		mutate.IndexAddendum{Add: armImg, Descriptor: v1.Descriptor{Platform: &v1.Platform{OS: "linux", Architecture: "arm64"}}},
	), types.OCIImageIndex)
	srcIdxRef, _ := name.ParseReference(host+"/ext/multi:v1", name.Insecure)
	if err := remote.WriteIndex(srcIdxRef, srcIdx); err != nil {
		t.Fatalf("seed source index: %v", err)
	}
	wantIdxDigest, _ := srcIdx.Digest()

	// Copy preserving all platforms must preserve digest and copy all manifests.
	copyTerm := filepath.Join(t.TempDir(), "copy-term")
	copyRes, err := Copy(context.Background(), CopyOptions{
		RegistryOptions:      regOpts,
		Source:               host + "/ext/multi:v1",
		Destinations:         []string{host + "/team/imported:v1", host + "/team/imported:latest"},
		PreserveAllPlatforms: true,
		TerminationLog:       copyTerm,
	})
	if err != nil {
		t.Fatalf("Copy(PreserveAllPlatforms): %v", err)
	}
	if copyRes.Digest != wantIdxDigest.String() || copyRes.LayerCount != 2 || copyRes.SizeBytes <= 0 {
		t.Fatalf("unexpected copy result: %+v (want digest %s)", copyRes, wantIdxDigest)
	}
	ref, err := name.ParseReference(host+"/team/imported:latest", name.Insecure)
	if err != nil {
		t.Fatal(err)
	}
	desc, err := remote.Get(ref)
	if err != nil {
		t.Fatalf("fetch copied index: %v", err)
	}
	if desc.MediaType != types.OCIImageIndex || desc.Digest != wantIdxDigest {
		t.Fatalf("copied index mediaType=%s digest=%s want %s / %s", desc.MediaType, desc.Digest, types.OCIImageIndex, wantIdxDigest)
	}
	// MaxImageBytes hard cap must block before push.
	if _, err := Copy(context.Background(), CopyOptions{
		RegistryOptions: regOpts,
		Source:          host + "/team/app:amd64",
		Destinations:    []string{host + "/team/too-big:v1"},
		MaxImageBytes:   10,
		TerminationLog:  filepath.Join(t.TempDir(), "copy-big-term"),
	}); err == nil || !strings.Contains(err.Error(), "exceeds maximum allowed size") {
		t.Fatalf("expected MaxImageBytes error, got: %v", err)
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

func TestZstdLayerCompressionAndMaxImageSizeAndWarnings(t *testing.T) {
	regSrv := httptest.NewServer(registry.New())
	defer regSrv.Close()
	host := strings.TrimPrefix(regSrv.URL, "http://")

	ctxDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(ctxDir, "model.txt"), []byte(strings.Repeat("hello-zstd-", 1000)), 0o600); err != nil {
		t.Fatal(err)
	}
	df := filepath.Join(ctxDir, "Dockerfile")
	if err := os.WriteFile(df, []byte("FROM scratch\nCOPY model.txt /model.txt\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	ociDir := t.TempDir()
	regOpts := RegistryOptions{InsecureRegistries: []string{host}, AllowLoopback: true}
	e, err := New(Options{
		RegistryOptions:  regOpts,
		ContextDir:       ctxDir,
		DockerfilePath:   df,
		OCILayout:        ociDir,
		WorkDir:          t.TempDir(),
		LayerCompression: LayerCompressionZstd,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.Build(context.Background()); err != nil {
		t.Fatalf("Build(zstd): %v", err)
	}

	// Enforce MaxImageBytes before push.
	if _, err := Push(context.Background(), PushOptions{
		RegistryOptions: regOpts,
		OCILayout:       ociDir,
		Destinations:    []string{host + "/team/zstd:too-big"},
		MaxImageBytes:   32,
		TerminationLog:  filepath.Join(t.TempDir(), "term-big"),
	}); err == nil || !strings.Contains(err.Error(), "exceeds maximum allowed size") {
		t.Fatalf("expected MaxImageBytes failure, got: %v", err)
	}

	termLog := filepath.Join(t.TempDir(), "term-zstd")
	if _, err := Push(context.Background(), PushOptions{
		RegistryOptions: regOpts,
		OCILayout:       ociDir,
		Destinations:    []string{host + "/team/zstd:v1"},
		MaxImageBytes:   10 << 20,
		TerminationLog:  termLog,
	}); err != nil {
		t.Fatalf("Push(zstd): %v", err)
	}
	ref, _ := name.ParseReference(host+"/team/zstd:v1", name.Insecure)
	img, err := remote.Image(ref)
	if err != nil {
		t.Fatal(err)
	}
	mt, _ := img.MediaType()
	m, _ := img.Manifest()
	if mt != types.OCIManifestSchema1 || len(m.Layers) != 1 || m.Layers[0].MediaType != types.OCILayerZStd {
		t.Fatalf("expected OCI manifest + zstd layer, got mt=%s layers=%+v", mt, m.Layers)
	}
	data, _ := os.ReadFile(termLog)
	var tr TerminationResult
	if err := json.Unmarshal(data, &tr); err != nil || tr.SizeBytes <= 0 || tr.LayerCount != 1 {
		t.Fatalf("unexpected termination JSON: %s (%v)", string(data), err)
	}

	// Static NVIDIA driver warning: ignore /stubs/, warn outside /stubs/.
	msStub := NewMetaStore()
	msStub.Set("usr/local/cuda/lib64/stubs/libcuda.so", FileMeta{Type: tar.TypeReg})
	if ws := detectImageWarnings(msStub); len(ws) != 0 {
		t.Fatalf("stub libcuda.so must not trigger warning, got %v", ws)
	}
	msDriver := NewMetaStore()
	msDriver.Set("usr/lib/x86_64-linux-gnu/libcuda.so.550.54", FileMeta{Type: tar.TypeReg})
	if ws := detectImageWarnings(msDriver); len(ws) != 1 {
		t.Fatalf("expected NVIDIA driver library warning, got %v", ws)
	}
}

func TestPreserveBaseUserAndBuildRunEnv(t *testing.T) {
	regSrv := httptest.NewServer(registry.New())
	defer regSrv.Close()
	host := strings.TrimPrefix(regSrv.URL, "http://")

	// Seed a base image with USER 1000:1000 and stale parent provenance labels.
	baseImg := empty.Image
	cf, _ := baseImg.ConfigFile()
	cf = cf.DeepCopy()
	cf.Config.User = "1000:1000"
	cf.Config.Labels = map[string]string{
		"org.opencontainers.image.base.name": "stale-grandparent:v0",
		"org.opencontainers.image.created":   "2020-01-01T00:00:00Z",
	}
	baseImg, err := mutate.ConfigFile(baseImg, cf)
	if err != nil {
		t.Fatal(err)
	}
	baseRef, _ := name.ParseReference(host+"/base/jovyan:v1", name.Insecure)
	if err := remote.Write(baseRef, baseImg); err != nil {
		t.Fatal(err)
	}

	ctxDir := t.TempDir()
	df := filepath.Join(ctxDir, "Dockerfile")
	if err := os.WriteFile(df, []byte("FROM "+host+"/base/jovyan:v1\nUSER root\nRUN echo ok\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	runner := &capturePRootRunner{}
	ociDir := t.TempDir()
	e, err := NewWithDeps(Options{
		RegistryOptions: RegistryOptions{
			InsecureRegistries: []string{host},
			AllowLoopback:      true,
		},
		ContextDir:       ctxDir,
		DockerfilePath:   df,
		OCILayout:        ociDir,
		WorkDir:          t.TempDir(),
		PreserveBaseUser: true,
		RunEnv: map[string]string{
			"PIP_INDEX_URL": "https://pypi.internal/simple",
			"DOCKER_CONFIG": "/should-be-blocked",
		},
	}, nil, runner)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.Build(context.Background()); err != nil {
		t.Fatalf("Build: %v", err)
	}
	if len(runner.specs) != 1 {
		t.Fatalf("expected 1 PRoot run, got %d", len(runner.specs))
	}
	if !slices.Contains(runner.specs[0].Env, "PIP_INDEX_URL=https://pypi.internal/simple") {
		t.Fatalf("RUN env missing PIP_INDEX_URL: %v", runner.specs[0].Env)
	}
	for _, kv := range runner.specs[0].Env {
		if strings.HasPrefix(kv, "DOCKER_CONFIG=") {
			t.Fatalf("blocked key DOCKER_CONFIG leaked into RUN env: %v", runner.specs[0].Env)
		}
	}

	// Verify final image restored USER 1000:1000 and did NOT persist PIP_INDEX_URL into Config.Env.
	img, err := loadLayout(context.Background(), ociDir, DefaultMaxLayoutBytes, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = img.Close() }()
	outCF, err := img.ConfigFile()
	if err != nil {
		t.Fatal(err)
	}
	if outCF.Config.User != "1000:1000" {
		t.Fatalf("final Config.User = %q, want 1000:1000", outCF.Config.User)
	}
	if got := outCF.Config.Labels["org.opencontainers.image.base.name"]; got != host+"/base/jovyan:v1" {
		t.Fatalf("org.opencontainers.image.base.name = %q, want refreshed parent %q", got, host+"/base/jovyan:v1")
	}
	if got := outCF.Config.Labels["org.opencontainers.image.created"]; got == "2020-01-01T00:00:00Z" || got == "" {
		t.Fatalf("org.opencontainers.image.created was not refreshed: %q", got)
	}
	for _, kv := range outCF.Config.Env {
		if strings.HasPrefix(kv, "PIP_INDEX_URL=") {
			t.Fatalf("build-time RunEnv leaked into final image Config.Env: %v", outCF.Config.Env)
		}
	}
}

func TestFetchZipArchiveAndZipSlipProtection(t *testing.T) {
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	w, err := zw.Create("repo-main/Dockerfile")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = w.Write([]byte("FROM scratch\n"))
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	payload := buf.Bytes()
	sum := sha256.Sum256(payload)

	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write(payload)
	}))
	defer srv.Close()

	caFile := filepath.Join(t.TempDir(), "ca.pem")
	_ = os.WriteFile(caFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw}), 0o600)

	dest := t.TempDir()
	if err := FetchArchive(context.Background(), ArchiveOptions{
		URL:             srv.URL + "/src.zip",
		SHA256:          hex.EncodeToString(sum[:]),
		Dest:            dest,
		StripComponents: 1,
		CAFile:          caFile,
		AllowLoopback:   true,
	}); err != nil {
		t.Fatalf("FetchArchive(zip): %v", err)
	}
	got, err := os.ReadFile(filepath.Join(dest, "Dockerfile"))
	if err != nil || string(got) != "FROM scratch\n" {
		t.Fatalf("extracted zip Dockerfile = %q (%v)", string(got), err)
	}

	// Malicious zip with escaping symlink must be blocked.
	var badBuf bytes.Buffer
	bzw := zip.NewWriter(&badBuf)
	hdr := &zip.FileHeader{Name: "escape"}
	hdr.SetMode(os.ModeSymlink | 0o777)
	bw, err := bzw.CreateHeader(hdr)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = bw.Write([]byte("../../../etc/passwd"))
	_ = bzw.Close()
	badZipPath := filepath.Join(t.TempDir(), "bad.zip")
	_ = os.WriteFile(badZipPath, badBuf.Bytes(), 0o600)
	if err := extractArchiveFile(badZipPath, t.TempDir(), 0, DefaultLimits()); err == nil {
		t.Fatal("expected escaping symlink in zip archive to be rejected")
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func TestBlobRetryTransport(t *testing.T) {
	calls := 0
	tr := &blobRetryTransport{
		base: roundTripFunc(func(_ *http.Request) (*http.Response, error) {
			calls++
			if calls < 3 {
				return &http.Response{
					StatusCode:    http.StatusOK,
					ContentLength: 0,
					Body:          io.NopCloser(strings.NewReader("")),
				}, nil
			}
			return &http.Response{
				StatusCode:    http.StatusOK,
				ContentLength: 5,
				Body:          io.NopCloser(strings.NewReader("hello")),
			}, nil
		}),
		maxAttempts: 4,
		baseDelay:   time.Millisecond,
	}

	req, _ := http.NewRequestWithContext(
		context.Background(),
		http.MethodGet,
		"https://mirror.example/v2/proxy/docker.io/library/alpine/blobs/sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		nil,
	)
	resp, err := tr.RoundTrip(req)
	if err != nil {
		t.Fatalf("RoundTrip: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if calls != 3 || string(body) != "hello" {
		t.Fatalf("expected retry to succeed on 3rd attempt with body 'hello', got calls=%d body=%q", calls, string(body))
	}

	// Zero-byte blob digest must NOT be retried.
	emptyCalls := 0
	trEmpty := &blobRetryTransport{
		base: roundTripFunc(func(_ *http.Request) (*http.Response, error) {
			emptyCalls++
			return &http.Response{
				StatusCode:    http.StatusOK,
				ContentLength: 0,
				Body:          io.NopCloser(strings.NewReader("")),
			}, nil
		}),
		maxAttempts: 4,
		baseDelay:   time.Millisecond,
	}
	emptyReq, _ := http.NewRequestWithContext(
		context.Background(),
		http.MethodGet,
		"https://mirror.example/v2/repo/blobs/"+emptyBlobSHA256,
		nil,
	)
	emptyResp, err := trEmpty.RoundTrip(emptyReq)
	if err != nil {
		t.Fatalf("RoundTrip(empty): %v", err)
	}
	_ = emptyResp.Body.Close()
	if emptyCalls != 1 {
		t.Fatalf("empty blob digest should not retry, got %d calls", emptyCalls)
	}
}

func TestBlobRetryTransportCappedBackoffAndDefaults(t *testing.T) {
	const blobURL = "https://mirror.example/v2/proxy/docker.io/vllm/vllm-openai/blobs/sha256:658b8def00000000000000000000000000000000000000000000000000000000"

	var logs []string
	raw := newBlobRetryTransport(roundTripFunc(func(_ *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode:    http.StatusOK,
			ContentLength: 0,
			Body:          io.NopCloser(strings.NewReader("")),
		}, nil
	}), func(format string, args ...any) {
		logs = append(logs, fmt.Sprintf(format, args...))
	})

	tr, ok := raw.(*blobRetryTransport)
	if !ok {
		t.Fatalf("expected *blobRetryTransport, got %T", raw)
	}
	if tr.maxAttempts != defaultBlobRetryMaxAttempts ||
		tr.baseDelay != defaultBlobRetryBaseDelay ||
		tr.maxDelay != defaultBlobRetryMaxDelay {
		t.Fatalf("unexpected defaults: maxAttempts=%d baseDelay=%s maxDelay=%s",
			tr.maxAttempts, tr.baseDelay, tr.maxDelay)
	}

	calls := 0
	tr.base = roundTripFunc(func(_ *http.Request) (*http.Response, error) {
		calls++
		return &http.Response{
			StatusCode:    http.StatusOK,
			ContentLength: 0,
			Body:          io.NopCloser(strings.NewReader("")),
		}, nil
	})
	var delays []time.Duration
	tr.sleep = func(_ context.Context, d time.Duration) error {
		delays = append(delays, d)
		return nil
	}

	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, blobURL, nil)
	if err != nil {
		t.Fatalf("NewRequestWithContext: %v", err)
	}
	resp, err := tr.RoundTrip(req)
	if err != nil {
		t.Fatalf("RoundTrip: %v", err)
	}
	_ = resp.Body.Close()

	if calls != defaultBlobRetryMaxAttempts {
		t.Fatalf("expected %d attempts, got %d", defaultBlobRetryMaxAttempts, calls)
	}
	wantDelays := []time.Duration{
		2 * time.Second,
		4 * time.Second,
		8 * time.Second,
		16 * time.Second,
		20 * time.Second,
		20 * time.Second,
		20 * time.Second,
		20 * time.Second,
		20 * time.Second,
		20 * time.Second,
		20 * time.Second,
		20 * time.Second,
		20 * time.Second,
		20 * time.Second,
		20 * time.Second,
		20 * time.Second,
		20 * time.Second,
	}
	if !slices.Equal(delays, wantDelays) {
		t.Fatalf("unexpected backoff sequence:\ngot:  %v\nwant: %v", delays, wantDelays)
	}
	var total time.Duration
	for _, d := range delays {
		total += d
	}
	if total != 290*time.Second {
		t.Fatalf("expected total retry window 290s, got %s", total)
	}
	if len(logs) != len(wantDelays) {
		t.Fatalf("expected %d retry logs, got %d", len(wantDelays), len(logs))
	}
	for _, wantSubstr := range []string{
		"attempt=1/18 retry_in=2s",
		"attempt=4/18 retry_in=16s",
		"attempt=5/18 retry_in=20s",
		"attempt=17/18 retry_in=20s",
	} {
		found := false
		for _, line := range logs {
			if strings.Contains(line, wantSubstr) {
				found = true
				break
			}
		}
		if !found {
			t.Errorf("expected retry log containing %q, got %v", wantSubstr, logs)
		}
	}

	// Verify maxDelay caps baseDelay even when baseDelay > maxDelay.
	var capped []time.Duration
	trCap := &blobRetryTransport{
		base: roundTripFunc(func(_ *http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode:    http.StatusOK,
				ContentLength: 0,
				Body:          io.NopCloser(strings.NewReader("")),
			}, nil
		}),
		maxAttempts: 4,
		baseDelay:   10 * time.Second,
		maxDelay:    3 * time.Second,
		sleep: func(_ context.Context, d time.Duration) error {
			capped = append(capped, d)
			return nil
		},
	}
	respCap, err := trCap.RoundTrip(req)
	if err != nil {
		t.Fatalf("RoundTrip(cap): %v", err)
	}
	_ = respCap.Body.Close()
	if !slices.Equal(capped, []time.Duration{3 * time.Second, 3 * time.Second, 3 * time.Second}) {
		t.Fatalf("expected all delays capped at 3s, got %v", capped)
	}

	// Verify nextBlobRetryDelay does not overflow near math.MaxInt64.
	huge := time.Duration(math.MaxInt64 - 1)
	if got := nextBlobRetryDelay(huge-5, huge); got != huge {
		t.Fatalf("expected overflow-safe cap %v, got %v", huge, got)
	}
}

func TestBlobRetryTransportContextCancellation(t *testing.T) {
	const blobURL = "https://mirror.example/v2/proxy/docker.io/vllm/vllm-openai/blobs/sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"

	t.Run("cancel during backoff stops immediately", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		calls := 0
		tr := &blobRetryTransport{
			base: roundTripFunc(func(_ *http.Request) (*http.Response, error) {
				calls++
				return &http.Response{
					StatusCode:    http.StatusOK,
					ContentLength: 0,
					Body:          io.NopCloser(strings.NewReader("")),
				}, nil
			}),
			maxAttempts: 5,
			baseDelay:   time.Minute,
			maxDelay:    time.Minute,
		}

		req, err := http.NewRequestWithContext(ctx, http.MethodGet, blobURL, nil)
		if err != nil {
			t.Fatalf("NewRequestWithContext: %v", err)
		}
		go func() {
			time.Sleep(25 * time.Millisecond)
			cancel()
		}()

		start := time.Now()
		resp, err := tr.RoundTrip(req)
		elapsed := time.Since(start)
		if resp != nil {
			_ = resp.Body.Close()
		}
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled, got %v", err)
		}
		if calls != 1 {
			t.Fatalf("expected 1 attempt before cancel, got %d", calls)
		}
		if elapsed > 2*time.Second {
			t.Fatalf("expected prompt cancellation, waited %s", elapsed)
		}
	})

	t.Run("already canceled context skips retry and log", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()

		logged := false
		tr := &blobRetryTransport{
			base: roundTripFunc(func(_ *http.Request) (*http.Response, error) {
				return &http.Response{
					StatusCode:    http.StatusOK,
					ContentLength: 0,
					Body:          io.NopCloser(strings.NewReader("")),
				}, nil
			}),
			logger:      func(string, ...any) { logged = true },
			maxAttempts: 5,
			baseDelay:   time.Minute,
			maxDelay:    time.Minute,
		}

		req, err := http.NewRequestWithContext(ctx, http.MethodGet, blobURL, nil)
		if err != nil {
			t.Fatalf("NewRequestWithContext: %v", err)
		}
		resp, err := tr.RoundTrip(req)
		if resp != nil {
			_ = resp.Body.Close()
		}
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled, got %v", err)
		}
		if logged {
			t.Fatalf("expected no retry log when context is already canceled")
		}
	})

	t.Run("deadline exceeded during backoff", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 25*time.Millisecond)
		defer cancel()

		calls := 0
		tr := &blobRetryTransport{
			base: roundTripFunc(func(_ *http.Request) (*http.Response, error) {
				calls++
				return &http.Response{
					StatusCode:    http.StatusOK,
					ContentLength: 0,
					Body:          io.NopCloser(strings.NewReader("")),
				}, nil
			}),
			maxAttempts: 5,
			baseDelay:   time.Minute,
			maxDelay:    time.Minute,
		}

		req, err := http.NewRequestWithContext(ctx, http.MethodGet, blobURL, nil)
		if err != nil {
			t.Fatalf("NewRequestWithContext: %v", err)
		}
		resp, err := tr.RoundTrip(req)
		if resp != nil {
			_ = resp.Body.Close()
		}
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("expected context.DeadlineExceeded, got %v", err)
		}
		if calls != 1 {
			t.Fatalf("expected 1 attempt before deadline exceeded, got %d", calls)
		}
	})
}
