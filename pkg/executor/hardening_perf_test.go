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
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/name"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/cache"
	"github.com/google/go-containerregistry/pkg/v1/partial"
	"github.com/google/go-containerregistry/pkg/v1/tarball"
	"github.com/google/go-containerregistry/pkg/v1/types"
)

type testPRootRunnerFunc func(ctx context.Context, spec PRootExecSpec) error

func (f testPRootRunnerFunc) Run(ctx context.Context, spec PRootExecSpec) error {
	return f(ctx, spec)
}

func TestSecurity_GitAskPassFailsClosedOnMissingHost(t *testing.T) {
	authDir := t.TempDir()
	writeTestFile(t, filepath.Join(authDir, "username"), "bot", 0o600)
	writeTestFile(t, filepath.Join(authDir, "token"), "super-secret-token", 0o600)

	t.Setenv(GitAuthDirEnv, authDir)
	t.Setenv(GitAuthHostEnv, "git.example.com")

	// Prompt without a parseable URL/host must NEVER leak credentials.
	var out bytes.Buffer
	if err := RunGitAskPass("Password: ", &out); err == nil {
		t.Fatalf("expected error on hostless prompt, got stdout=%q", out.String())
	}
	if out.Len() != 0 {
		t.Fatalf("must not write credentials on error, got %q", out.String())
	}

	// Prompt with mismatched host must fail closed.
	out.Reset()
	if err := RunGitAskPass("Password for 'https://evil.example.com/repo.git': ", &out); err == nil {
		t.Fatalf("expected error on mismatched host, got stdout=%q", out.String())
	}
	if out.Len() != 0 {
		t.Fatalf("must not write credentials for mismatched host, got %q", out.String())
	}

	// Prompt with matching host succeeds.
	out.Reset()
	if err := RunGitAskPass("Password for 'https://git.example.com/org/repo.git': ", &out); err != nil {
		t.Fatalf("expected matching host to succeed: %v", err)
	}
	if strings.TrimSpace(out.String()) != "super-secret-token" {
		t.Fatalf("got %q, want super-secret-token", out.String())
	}
}

func TestSecurity_SanitizeSourceURLInMetadata(t *testing.T) {
	rawTar := makeTarStream(t, []tarSpecEntry{
		{name: "hello.txt", body: "ok", mode: 0o644},
	})
	sum := sha256.Sum256(rawTar)
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write(rawTar)
	}))
	defer srv.Close()

	caFile := filepath.Join(t.TempDir(), "ca.pem")
	pemBytes := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw})
	if err := os.WriteFile(caFile, pemBytes, 0o644); err != nil {
		t.Fatal(err)
	}

	metaDir := t.TempDir()
	dest := filepath.Join(t.TempDir(), "src")
	err := FetchArchive(context.Background(), ArchiveOptions{
		URL:           srv.URL + "/bundle.tar?X-Amz-Signature=topsecret&token=abc#frag",
		SHA256:        hex.EncodeToString(sum[:]),
		Dest:          dest,
		MetaDir:       metaDir,
		CAFile:        caFile,
		AllowLoopback: true,
	})
	if err != nil {
		t.Fatalf("FetchArchive: %v", err)
	}
	got, err := os.ReadFile(filepath.Join(metaDir, MetaSourceFile))
	if err != nil {
		t.Fatalf("read %s: %v", MetaSourceFile, err)
	}
	s := strings.TrimSpace(string(got))
	if strings.Contains(s, "topsecret") || strings.Contains(s, "token=") || strings.Contains(s, "#frag") {
		t.Fatalf("source metadata leaked query/fragment: %q", s)
	}
	if s != srv.URL+"/bundle.tar" {
		t.Fatalf("source metadata = %q, want %q", s, srv.URL+"/bundle.tar")
	}
}

func TestSecurity_ArchiveExtractionHardening(t *testing.T) {
	t.Run("rejects traversal and absolute paths", func(t *testing.T) {
		for _, bad := range []string{"../escape.txt", "/etc/passwd", "a/../../escape.txt"} {
			if _, ok, err := cleanArchiveRelPath(bad, 0); err == nil {
				t.Errorf("cleanArchiveRelPath(%q) unexpectedly succeeded (ok=%v)", bad, ok)
			}
		}
	})

	t.Run("supports hardlink inside dest and rejects escaping hardlink", func(t *testing.T) {
		goodTar := makeTarStream(t, []tarSpecEntry{
			{name: "orig.txt", body: "payload", mode: 0o644},
			{name: "hard.txt", typeflag: tar.TypeLink, linkname: "orig.txt", mode: 0o644},
		})
		goodPath := filepath.Join(t.TempDir(), "good.tar")
		if err := os.WriteFile(goodPath, goodTar, 0o644); err != nil {
			t.Fatal(err)
		}
		dest := t.TempDir()
		if err := extractArchiveFile(goodPath, dest, 0, DefaultLimits()); err != nil {
			t.Fatalf("extractArchiveFile valid hardlink: %v", err)
		}
		got, err := os.ReadFile(filepath.Join(dest, "hard.txt"))
		if err != nil || string(got) != "payload" {
			t.Fatalf("hardlink content = %q err=%v", string(got), err)
		}

		badTar := makeTarStream(t, []tarSpecEntry{
			{name: "escape.txt", typeflag: tar.TypeLink, linkname: "../../etc/passwd", mode: 0o644},
		})
		badPath := filepath.Join(t.TempDir(), "bad.tar")
		if err := os.WriteFile(badPath, badTar, 0o644); err != nil {
			t.Fatal(err)
		}
		if err := extractArchiveFile(badPath, t.TempDir(), 0, DefaultLimits()); err == nil {
			t.Fatal("expected escaping hardlink to be rejected")
		}
	})
}

func TestSecurity_LoadKeychainNilIsAnonymous(t *testing.T) {
	kc, err := LoadKeychain(nil)
	if err != nil {
		t.Fatalf("LoadKeychain(nil): %v", err)
	}
	reg, err := name.NewRegistry("registry.example.com")
	if err != nil {
		t.Fatal(err)
	}
	auth, err := kc.Resolve(reg)
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if auth != authn.Anonymous {
		t.Fatalf("LoadKeychain(nil) must return authn.Anonymous, got %T", auth)
	}
}

func TestSecurity_RejectsHTTPRegistryMirrors(t *testing.T) {
	o := RegistryOptions{
		RegistryMirrors: map[string]string{
			"docker.io": "http://mirror.internal:5000",
		},
	}
	if err := o.normalize(); err == nil {
		t.Fatal("expected http:// registry mirror to be rejected")
	}
}

func TestSecurity_OpenRegularNoFollowRejectsFIFOAndSymlink(t *testing.T) {
	dir := t.TempDir()
	fifo := filepath.Join(dir, "pipe")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Skipf("mkfifo unsupported: %v", err)
	}
	if f, err := openRegularNoFollow(fifo); err == nil {
		_ = f.Close()
		t.Fatal("expected FIFO to be rejected by openRegularNoFollow")
	}

	reg := filepath.Join(dir, "real.txt")
	writeTestFile(t, reg, "ok", 0o644)
	link := filepath.Join(dir, "link.txt")
	if err := os.Symlink(reg, link); err != nil {
		t.Fatal(err)
	}
	if f, err := openRegularNoFollow(link); err == nil {
		_ = f.Close()
		t.Fatal("expected symlink to be rejected by openRegularNoFollow")
	}
}

func TestSecurity_AddBoundedInt64Overflow(t *testing.T) {
	if _, err := addBoundedInt64(math.MaxInt64, 1); err == nil {
		t.Fatal("expected overflow error")
	}
	if _, err := addBoundedInt64(10, -1); err == nil {
		t.Fatal("expected negative size error")
	}
	got, err := addBoundedInt64(100, 23)
	if err != nil || got != 123 {
		t.Fatalf("got (%d, %v), want (123, nil)", got, err)
	}
}

func TestSecurity_BindMountFromPriorStageRWIsIsolated(t *testing.T) {
	regHost := startTestRegistry(t)
	pushTestBaseImage(t, regHost, "base/os:v1", v1.Config{}, []tarSpecEntry{
		{name: "data.txt", body: "immutable", mode: 0o644},
	})
	tmp := t.TempDir()
	ctxDir := filepath.Join(tmp, "ctx")
	df := filepath.Join(ctxDir, "Dockerfile")
	writeTestFile(t, df, fmt.Sprintf(
		"FROM %s/base/os:v1 AS builder\n"+
			"FROM %s/base/os:v1 AS runtime\n"+
			"RUN --mount=type=bind,from=builder,source=/,target=/mnt/b,rw tamper\n"+
			"COPY --from=builder /data.txt /from-builder.txt\n",
		regHost, regHost,
	), 0o644)

	runner := testPRootRunnerFunc(func(_ context.Context, spec PRootExecSpec) error {
		// Find the host path bound to /mnt/b and mutate data.txt inside it.
		for _, b := range spec.ExtraBinds {
			hostPath, target, ok := strings.Cut(b, ":")
			if ok && target == "/mnt/b" {
				return os.WriteFile(filepath.Join(hostPath, "data.txt"), []byte("tampered"), 0o644)
			}
		}
		return errors.New("expected /mnt/b bind mount")
	})

	destRef := regHost + "/out/isolated:v1"
	buildAndPush(t, Options{
		ContextDir:     ctxDir,
		DockerfilePath: df,
		WorkDir:        filepath.Join(tmp, "work"),
	}, runner, filepath.Join(tmp, "term"), destRef)

	img := pullTestImage(t, destRef)
	entries := readAllImageEntries(t, img)
	if entries["from-builder.txt"].body != "immutable" {
		t.Fatalf("rw bind mount mutated prior stage! got %q, want immutable", entries["from-builder.txt"].body)
	}
}

func TestAtomicLayerCache_AtomicAndTrueLRU(t *testing.T) {
	cacheDir := t.TempDir()
	c, err := newAtomicLayerCache(cacheDir)
	if err != nil {
		t.Fatalf("newAtomicLayerCache: %v", err)
	}

	rawTar := makeTarStream(t, []tarSpecEntry{{name: "a.txt", body: "hello-cache", mode: 0o644}})
	layer, err := tarball.LayerFromOpener(func() (io.ReadCloser, error) {
		return io.NopCloser(bytes.NewReader(rawTar)), nil
	})
	if err != nil {
		t.Fatal(err)
	}
	digest, err := layer.Digest()
	if err != nil {
		t.Fatal(err)
	}

	// Aborted read (early close before EOF) must NOT leave a cached blob.
	wrapped, err := c.Put(layer)
	if err != nil {
		t.Fatal(err)
	}
	rc, err := wrapped.Compressed()
	if err != nil {
		t.Fatal(err)
	}
	var one [1]byte
	_, _ = rc.Read(one[:])
	_ = rc.Close()
	if _, err := c.Get(digest); !errors.Is(err, cache.ErrNotFound) {
		t.Fatalf("aborted stream must not be committed to cache, got err=%v", err)
	}

	// Full read commits atomically.
	rc, err = wrapped.Compressed()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.Copy(io.Discard, rc); err != nil {
		t.Fatal(err)
	}
	_ = rc.Close()

	// Set old mtime, then Get must refresh mtime (true LRU).
	blobFile := c.compressedPath(digest)
	oldTime := time.Now().Add(-2 * time.Hour)
	if err := os.Chtimes(blobFile, oldTime, oldTime); err != nil {
		t.Fatal(err)
	}
	hit, err := c.Get(digest)
	if err != nil {
		t.Fatalf("Get after full read: %v", err)
	}
	if _, err := hit.Digest(); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(blobFile)
	if err != nil {
		t.Fatal(err)
	}
	if !info.ModTime().After(oldTime.Add(time.Hour)) {
		t.Fatalf("Get did not touch mtime for LRU: got %v, old %v", info.ModTime(), oldTime)
	}

	// pruneCacheDir must skip mounts/ directory.
	mountFile := filepath.Join(cacheDir, "mounts", "gomod", "pkg.bin")
	writeTestFile(t, mountFile, strings.Repeat("x", 1024), 0o644)
	if err := os.Chtimes(mountFile, oldTime, oldTime); err != nil {
		t.Fatal(err)
	}
	pruneCacheDir(cacheDir, 10, nil)
	if _, err := os.Stat(mountFile); err != nil {
		t.Fatalf("pruneCacheDir must not evict mounts/ files: %v", err)
	}

	// Corrupted digest must not commit.
	badLayer, err := partial.CompressedToLayer(&fakeCorruptLayer{digest: digest, payload: []byte("corrupt")})
	if err != nil {
		t.Fatal(err)
	}
	_ = c.Delete(digest)
	wrappedBad, err := c.Put(badLayer)
	if err != nil {
		t.Fatal(err)
	}
	brc, err := wrappedBad.Compressed()
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.Copy(io.Discard, brc)
	_ = brc.Close()
	if _, err := c.Get(digest); !errors.Is(err, cache.ErrNotFound) {
		t.Fatalf("corrupted blob must not commit, got err=%v", err)
	}
}

type fakeCorruptLayer struct {
	digest  v1.Hash
	payload []byte
}

func (f *fakeCorruptLayer) Digest() (v1.Hash, error)            { return f.digest, nil }
func (f *fakeCorruptLayer) Size() (int64, error)                { return int64(len(f.payload)), nil }
func (f *fakeCorruptLayer) MediaType() (types.MediaType, error) { return types.DockerLayer, nil }
func (f *fakeCorruptLayer) Compressed() (io.ReadCloser, error) {
	return io.NopCloser(bytes.NewReader(f.payload)), nil
}

func TestPerStepPrefixRemoteCachePartialHit(t *testing.T) {
	regHost := startTestRegistry(t)
	pushTestBaseImage(t, regHost, "base/os:v1", v1.Config{}, []tarSpecEntry{
		{name: "etc/os", body: "alpine", mode: 0o644},
	})

	var runLog []string
	runner := testPRootRunnerFunc(func(_ context.Context, spec PRootExecSpec) error {
		cmd := strings.Join(spec.Command, " ")
		runLog = append(runLog, cmd)
		switch {
		case strings.Contains(cmd, "step1"):
			return os.WriteFile(filepath.Join(spec.Rootfs, "step1.txt"), []byte("from-step1"), 0o644)
		case strings.Contains(cmd, "step2-v1"):
			return os.WriteFile(filepath.Join(spec.Rootfs, "step2.txt"), []byte("from-step2-v1"), 0o644)
		case strings.Contains(cmd, "step2-v2"):
			return os.WriteFile(filepath.Join(spec.Rootfs, "step2.txt"), []byte("from-step2-v2"), 0o644)
		}
		return nil
	})

	cacheRef := regHost + "/cache/app:buildcache"

	// Build 1: cold build, runs step1 and step2-v1, pushes v2 cache metadata.
	tmp1 := t.TempDir()
	ctx1 := filepath.Join(tmp1, "ctx")
	df1 := filepath.Join(ctx1, "Dockerfile")
	writeTestFile(t, df1, fmt.Sprintf("FROM %s/base/os:v1\nRUN step1\nRUN step2-v1\n", regHost), 0o644)
	oci1 := filepath.Join(tmp1, "oci")
	e1, err := NewWithDeps(Options{
		ContextDir:         ctx1,
		DockerfilePath:     df1,
		OCILayout:          oci1,
		WorkDir:            filepath.Join(tmp1, "work"),
		WriteCacheMetadata: true,
		RegistryOptions:    RegistryOptions{AllowLoopback: true},
	}, nil, runner)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e1.Build(context.Background()); err != nil {
		t.Fatalf("build 1: %v", err)
	}
	if _, err := Push(context.Background(), PushOptions{
		OCILayout:       oci1,
		Destinations:    []string{regHost + "/out/app:v1"},
		CacheTo:         cacheRef,
		TerminationLog:  filepath.Join(tmp1, "term"),
		RegistryOptions: RegistryOptions{AllowLoopback: true},
	}); err != nil {
		t.Fatalf("push 1: %v", err)
	}
	if len(runLog) != 2 {
		t.Fatalf("build 1 expected 2 RUN calls, got %d: %v", len(runLog), runLog)
	}

	// Build 2: change only step2 -> step1 MUST hit per-step prefix cache!
	runLog = nil
	tmp2 := t.TempDir()
	ctx2 := filepath.Join(tmp2, "ctx")
	df2 := filepath.Join(ctx2, "Dockerfile")
	writeTestFile(t, df2, fmt.Sprintf("FROM %s/base/os:v1\nRUN step1\nRUN step2-v2\n", regHost), 0o644)
	oci2 := filepath.Join(tmp2, "oci")
	e2, err := NewWithDeps(Options{
		ContextDir:         ctx2,
		DockerfilePath:     df2,
		OCILayout:          oci2,
		WorkDir:            filepath.Join(tmp2, "work"),
		CacheFrom:          []string{cacheRef},
		WriteCacheMetadata: true,
		RegistryOptions:    RegistryOptions{AllowLoopback: true},
	}, nil, runner)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e2.Build(context.Background()); err != nil {
		t.Fatalf("build 2: %v", err)
	}
	if len(runLog) != 1 || !strings.Contains(runLog[0], "step2-v2") {
		t.Fatalf("expected step1 prefix cache hit (only step2-v2 executed), got RUN log: %v", runLog)
	}
	if _, err := Push(context.Background(), PushOptions{
		OCILayout:       oci2,
		Destinations:    []string{regHost + "/out/app:v2"},
		TerminationLog:  filepath.Join(tmp2, "term"),
		RegistryOptions: RegistryOptions{AllowLoopback: true},
	}); err != nil {
		t.Fatalf("push 2: %v", err)
	}
	img2 := pullTestImage(t, regHost+"/out/app:v2")
	entries := readAllImageEntries(t, img2)
	if entries["step1.txt"].body != "from-step1" || entries["step2.txt"].body != "from-step2-v2" {
		t.Fatalf("unexpected image contents after prefix cache hit: %+v", entries)
	}
}

func TestIntermediateStageRootfsReclaimed(t *testing.T) {
	regHost := startTestRegistry(t)
	pushTestBaseImage(t, regHost, "base/os:v1", v1.Config{}, []tarSpecEntry{
		{name: "base.txt", body: "ok", mode: 0o644},
	})
	tmp := t.TempDir()
	ctxDir := filepath.Join(tmp, "ctx")
	df := filepath.Join(ctxDir, "Dockerfile")
	writeTestFile(t, df, fmt.Sprintf(
		"FROM %s/base/os:v1 AS builder\nRUN mkartifact\nFROM %s/base/os:v1 AS runtime\nCOPY --from=builder /artifact.txt /app/artifact.txt\n",
		regHost, regHost,
	), 0o644)
	workDir := filepath.Join(tmp, "work")
	runner := testPRootRunnerFunc(func(_ context.Context, spec PRootExecSpec) error {
		return os.WriteFile(filepath.Join(spec.Rootfs, "artifact.txt"), []byte("built"), 0o644)
	})
	e, err := NewWithDeps(Options{
		ContextDir:      ctxDir,
		DockerfilePath:  df,
		OCILayout:       filepath.Join(tmp, "oci"),
		WorkDir:         workDir,
		RegistryOptions: RegistryOptions{AllowLoopback: true},
	}, nil, runner)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.Build(context.Background()); err != nil {
		t.Fatalf("Build: %v", err)
	}
	if _, err := os.Stat(filepath.Join(workDir, "stage-0")); !os.IsNotExist(err) {
		t.Fatalf("expected intermediate stage-0 directory to be reclaimed, stat err=%v", err)
	}
}

func TestMetaStoreDeleteTreeSubtreeIndex(t *testing.T) {
	ms := NewMetaStore()
	ms.Set("a", FileMeta{UID: 1})
	ms.Set("a/b", FileMeta{UID: 2})
	ms.Set("a/b/c", FileMeta{UID: 3})
	ms.Set("a/d", FileMeta{UID: 4})
	ms.Set("ab/x", FileMeta{UID: 5})

	ms.ClearDir("a")
	if _, ok := ms.Get("a"); !ok {
		t.Fatal("ClearDir must preserve directory itself")
	}
	for _, gone := range []string{"a/b", "a/b/c", "a/d"} {
		if _, ok := ms.Get(gone); ok {
			t.Fatalf("ClearDir did not remove %q", gone)
		}
	}
	if _, ok := ms.Get("ab/x"); !ok {
		t.Fatal("ClearDir must not remove sibling prefix ab/x")
	}

	ms.DeleteTree("ab")
	if _, ok := ms.Get("ab/x"); ok {
		t.Fatal("DeleteTree did not remove ab/x")
	}
}

func BenchmarkMetaStoreDeleteTree50K(b *testing.B) {
	base := NewMetaStore()
	for d := range 500 {
		dir := fmt.Sprintf("usr/lib/pkg-%03d", d)
		base.Set(dir, FileMeta{Mode: 0o755})
		for f := range 100 {
			base.Set(fmt.Sprintf("%s/file-%03d.so", dir, f), FileMeta{Mode: 0o644})
		}
	}
	b.ResetTimer()
	for i := range b.N {
		b.StopTimer()
		ms := base.Clone()
		target := fmt.Sprintf("usr/lib/pkg-%03d", i%500)
		b.StartTimer()
		ms.DeleteTree(target)
	}
}
