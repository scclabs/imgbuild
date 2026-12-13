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
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"

	"github.com/google/go-containerregistry/pkg/name"
	"github.com/google/go-containerregistry/pkg/registry"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/mutate"
	"github.com/google/go-containerregistry/pkg/v1/random"
	"github.com/google/go-containerregistry/pkg/v1/remote"
)

const secretBody = "TOP-SECRET-HOST-FILE"

// TestSecurity_CopyGlobSymlinkEscapeBlocked checks that context symlinks,
// absolute or relative with ../, never let COPY read a host file outside the
// build context.
func TestSecurity_CopyGlobSymlinkEscapeBlocked(t *testing.T) {
	tmp := t.TempDir()
	outside := filepath.Join(tmp, "outside")
	writeTestFile(t, filepath.Join(outside, "secret.txt"), secretBody, 0o644)
	ctxDir := filepath.Join(tmp, "a", "b", "ctx")
	if err := os.MkdirAll(ctxDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(ctxDir, "abs")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("../../../outside", filepath.Join(ctxDir, "rel")); err != nil {
		t.Fatal(err)
	}

	// The glob itself must keep every resolved match inside the context.
	for _, pattern := range []string{"abs/*", "rel/*", "abs/secret.txt", "rel/secret.txt", "*/secret.txt", "*/*"} {
		matches, err := sandboxGlob(ctxDir, pattern)
		if err != nil {
			continue
		}
		for _, m := range matches {
			if strings.HasPrefix(m.rootRel, "..") || filepath.IsAbs(m.rootRel) {
				t.Errorf("pattern %q resolved outside the context: %+v", pattern, m)
			}
			if data, err := (sourceFile{root: ctxDir, rel: m.rootRel}).open(); err == nil {
				b := new(bytes.Buffer)
				_, _ = b.ReadFrom(data)
				_ = data.Close()
				if strings.Contains(b.String(), secretBody) {
					t.Errorf("pattern %q read the host secret through %+v", pattern, m)
				}
			}
		}
	}

	for _, src := range []string{"abs/secret.txt", "rel/secret.txt", "abs/*", "rel/*", "*/secret.txt"} {
		t.Run(strings.ReplaceAll(src, "/", "_"), func(t *testing.T) {
			dfPath := filepath.Join(tmp, "Dockerfile."+strings.NewReplacer("/", "_", "*", "x").Replace(src))
			writeTestFile(t, dfPath, "FROM scratch\nCOPY "+src+" /out/\n", 0o644)
			_, img, err := buildLayout(t, Options{ContextDir: ctxDir, DockerfilePath: dfPath}, nil)
			if err != nil {
				return // refusing the COPY is a correct outcome
			}
			for name, e := range readAllImageEntries(t, img) {
				if strings.Contains(e.body, secretBody) {
					t.Errorf("COPY %s leaked the host secret into %s", src, name)
				}
			}
		})
	}
}

// TestSecurity_SSRFAndDNSRebindingBlocked checks that ADD, redirects, push
// destinations and clone URLs cannot reach metadata or internal addresses.
func TestSecurity_SSRFAndDNSRebindingBlocked(t *testing.T) {
	tmp := t.TempDir()
	ctxDir := filepath.Join(tmp, "ctx")
	if err := os.MkdirAll(ctxDir, 0o755); err != nil {
		t.Fatal(err)
	}

	redirector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/to-metadata":
			http.Redirect(w, r, "http://169.254.169.254/latest/meta-data/", http.StatusFound)
		case "/to-private":
			http.Redirect(w, r, "http://10.0.0.1/internal", http.StatusFound)
		default:
			_, _ = w.Write([]byte("ok"))
		}
	}))
	defer redirector.Close()
	ru, err := url.Parse(redirector.URL)
	if err != nil {
		t.Fatal(err)
	}

	addCases := map[string]struct {
		url           string
		allowLoopback bool
	}{
		"metadata-ip":            {url: "http://169.254.169.254/latest/meta-data/", allowLoopback: true},
		"metadata-hostname":      {url: "http://metadata.google.internal/computeMetadata/v1/", allowLoopback: true},
		"redirect-to-metadata":   {url: redirector.URL + "/to-metadata", allowLoopback: true},
		"redirect-to-private":    {url: redirector.URL + "/to-private", allowLoopback: true},
		"name-resolving-to-loop": {url: "http://localhost:" + ru.Port() + "/file"},
	}
	for caseName, tc := range addCases {
		t.Run("ADD-"+caseName, func(t *testing.T) {
			dfPath := filepath.Join(t.TempDir(), "Dockerfile")
			writeTestFile(t, dfPath, "FROM scratch\nADD "+tc.url+" /x\n", 0o644)
			opts := Options{ContextDir: ctxDir, DockerfilePath: dfPath, OCILayout: filepath.Join(t.TempDir(), "oci"),
				WorkDir: filepath.Join(t.TempDir(), "work")}
			opts.AllowLoopback = tc.allowLoopback
			e, err := New(opts)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := e.Build(context.Background()); err == nil {
				t.Fatalf("ADD %s must be blocked by the network policy", tc.url)
			}
		})
	}

	// A destination registry pointing at the metadata service is refused.
	dfPath := filepath.Join(tmp, "Dockerfile")
	writeTestFile(t, filepath.Join(ctxDir, "f"), "x", 0o644)
	writeTestFile(t, dfPath, "FROM scratch\nCOPY f /f\n", 0o644)
	layoutDir := filepath.Join(tmp, "oci")
	if _, _, err := buildLayout(t, Options{ContextDir: ctxDir, DockerfilePath: dfPath, OCILayout: layoutDir}, nil); err != nil {
		t.Fatal(err)
	}
	for _, dest := range []string{"169.254.169.254/x/y:v1", "metadata.google.internal/x/y:v1", "10.0.0.1:5000/x/y:v1"} {
		_, err := Push(context.Background(), PushOptions{
			RegistryOptions: RegistryOptions{InsecureRegistries: []string{"169.254.169.254"}},
			OCILayout:       layoutDir,
			Destinations:    []string{dest},
			TerminationLog:  filepath.Join(tmp, "term"),
		})
		if err == nil {
			t.Errorf("push to %s must be blocked by the network policy", dest)
		}
	}

	// Clone refuses metadata and private hosts before running git.
	for _, u := range []string{
		"https://169.254.169.254/repo.git",
		"https://10.0.0.1/repo.git",
		"https://localhost/repo.git",
		"https://metadata.google.internal/repo.git",
	} {
		err := Clone(context.Background(), CloneOptions{
			URL: u, Dest: filepath.Join(tmp, "src"), GitBin: filepath.Join(tmp, "git-must-not-run"),
		})
		if err == nil || !strings.Contains(err.Error(), "network policy") {
			t.Errorf("clone %s: want network policy error, got %v", u, err)
		}
	}
}

// TestSecurity_PullDoesNotInheritDestInsecureTLS checks that skipping TLS
// verification applies only to the configured hosts.
func TestSecurity_PullDoesNotInheritDestInsecureTLS(t *testing.T) {
	srv := httptest.NewTLSServer(registry.New())
	defer srv.Close()
	u, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	img, err := random.Image(256, 1)
	if err != nil {
		t.Fatal(err)
	}
	cf, err := img.ConfigFile()
	if err != nil {
		t.Fatal(err)
	}
	cf.OS, cf.Architecture = runtime.GOOS, runtime.GOARCH
	if img, err = mutate.ConfigFile(img, cf); err != nil {
		t.Fatal(err)
	}
	ref, err := name.ParseReference(u.Host + "/base/tls:v1")
	if err != nil {
		t.Fatal(err)
	}
	if err := remote.Write(ref, img, remote.WithTransport(srv.Client().Transport)); err != nil {
		t.Fatalf("seed TLS registry: %v", err)
	}

	ctx := context.Background()
	// Another host being insecure (as a destination would be) must not relax TLS for the base.
	strict, err := NewRegistryClient(RegistryOptions{
		AllowLoopback:      true,
		InsecureRegistries: []string{"dest.example.com:5000"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := strict.Pull(ctx, ref.String()); err == nil {
		t.Fatalf("pull from a self-signed registry must fail without --insecure-registry for it")
	}

	relaxed, err := NewRegistryClient(RegistryOptions{
		AllowLoopback:      true,
		InsecureRegistries: []string{u.Host},
	})
	if err != nil {
		t.Fatal(err)
	}
	pulled, err := relaxed.Pull(ctx, ref.String())
	if err != nil {
		t.Fatalf("pull with --insecure-registry=%s: %v", u.Host, err)
	}
	want, _ := img.Digest()
	if got, _ := pulled.Digest(); got != want {
		t.Errorf("pulled digest %s, want %s", got, want)
	}

	// The same holds for a whole build: FROM the TLS registry fails unless that host is insecure.
	tmp := t.TempDir()
	dfPath := filepath.Join(tmp, "Dockerfile")
	writeTestFile(t, dfPath, "FROM "+ref.String()+"\nENV A=b\n", 0o644)
	opts := Options{ContextDir: tmp, DockerfilePath: dfPath}
	opts.InsecureRegistries = []string{"dest.example.com:5000"}
	if _, _, err := buildLayout(t, opts, nil); err == nil {
		t.Errorf("build FROM a self-signed registry must fail without --insecure-registry for it")
	}
	opts.InsecureRegistries = []string{u.Host}
	if _, _, err := buildLayout(t, opts, nil); err != nil {
		t.Errorf("build with --insecure-registry=%s: %v", u.Host, err)
	}
}

// TestSecurity_TarBombRejected checks the entry, file and total size limits of
// layer and archive extraction.
func TestSecurity_TarBombRejected(t *testing.T) {
	lim := Limits{MaxFileBytes: 1 << 10, MaxLayerBytes: 4 << 10, MaxLayerEntries: 16}

	many := make([]tarSpecEntry, 0, 32)
	for i := range 32 {
		many = append(many, tarSpecEntry{name: "f" + strings.Repeat("x", i), body: "a"})
	}
	bigFile := []tarSpecEntry{{name: "big", body: strings.Repeat("z", 2<<10)}}
	total := make([]tarSpecEntry, 0, 8)
	for i := range 8 {
		total = append(total, tarSpecEntry{name: "part" + string(rune('a'+i)), body: strings.Repeat("y", 1000)})
	}
	for kind, entries := range map[string][]tarSpecEntry{"entries": many, "file": bigFile, "total": total} {
		t.Run(kind, func(t *testing.T) {
			rootfs := t.TempDir()
			err := unpackLayerTar(bytes.NewReader(makeTarStream(t, entries)), rootfs, NewMetaStore(), lim, true)
			if !errors.Is(err, ErrLimitExceeded) {
				t.Fatalf("want ErrLimitExceeded, got %v", err)
			}
		})
	}

	// A gzip bomb ADDed from the context is cut off by the build limits.
	tmp := t.TempDir()
	ctxDir := filepath.Join(tmp, "ctx")
	bomb := gzipBytes(t, makeTarStream(t, []tarSpecEntry{{name: "zeros", body: strings.Repeat("\x00", 8<<20)}}))
	writeTestFile(t, filepath.Join(ctxDir, "bomb.tar.gz"), string(bomb), 0o644)
	dfPath := filepath.Join(ctxDir, "Dockerfile")
	writeTestFile(t, dfPath, "FROM scratch\nADD bomb.tar.gz /x/\n", 0o644)
	_, _, err := buildLayout(t, Options{
		ContextDir: ctxDir, DockerfilePath: dfPath,
		Limits: Limits{MaxFileBytes: 1 << 20},
	}, nil)
	if !errors.Is(err, ErrLimitExceeded) {
		t.Fatalf("ADD of a gzip bomb: want ErrLimitExceeded, got %v", err)
	}

	// The base image layers are bounded too.
	regHost := startTestRegistry(t)
	pushTestBaseImage(t, regHost, "bomb/base:v1", v1.Config{}, many)
	dfPath = filepath.Join(tmp, "Dockerfile.base")
	writeTestFile(t, dfPath, "FROM "+regHost+"/bomb/base:v1\nRUN true\n", 0o644)
	_, _, err = buildLayout(t, Options{ContextDir: ctxDir, DockerfilePath: dfPath, Limits: lim},
		&stubPRootRunner{fn: func(int, PRootExecSpec) error { return nil }})
	if !errors.Is(err, ErrLimitExceeded) {
		t.Fatalf("unpacking an oversized base layer: want ErrLimitExceeded, got %v", err)
	}
}

// TestSecurity_PushRemoteLayerDoesNotUsePushAuth checks that push never uses
// destination push credentials to fetch unbundled base layers listed in
// imgbuild-sources.json, even when a compromised build rewrites SourcesFile.
func TestSecurity_PushRemoteLayerDoesNotUsePushAuth(t *testing.T) {
	srcBase := registry.New()
	var (
		mu          sync.Mutex
		srcAuthSeen []string
	)
	srcSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth := r.Header.Get("Authorization")
		mu.Lock()
		if auth != "" {
			srcAuthSeen = append(srcAuthSeen, auth)
		}
		mu.Unlock()
		if auth == "" {
			w.Header().Set("WWW-Authenticate", `Basic realm="src"`)
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		if !strings.HasPrefix(auth, "Basic ") {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		raw, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(auth, "Basic "))
		if err != nil || string(raw) != "pull-user:pull-secret" {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		srcBase.ServeHTTP(w, r)
	}))
	defer srcSrv.Close()
	srcHost := strings.TrimPrefix(srcSrv.URL, "http://")

	// Seed the base image using pull credentials.
	pullAuthDir := t.TempDir()
	writeDockerConfig(t, pullAuthDir, srcHost, "pull-user:pull-secret")
	destHost := startTestRegistry(t)
	pushAuthDir := t.TempDir()
	// Put a credential for srcHost inside the push secret too, simulating a push
	// secret that also works on srcHost. RemoteLayer must never see it.
	pushCfg := map[string]any{"auths": map[string]any{
		srcHost:  map[string]string{"auth": base64.StdEncoding.EncodeToString([]byte("push-user:push-secret"))},
		destHost: map[string]string{"auth": base64.StdEncoding.EncodeToString([]byte("dest-user:dest-secret"))},
	}}
	rawPushCfg, _ := json.Marshal(pushCfg)
	writeTestFile(t, filepath.Join(pushAuthDir, "config.json"), string(rawPushCfg), 0o600)

	tmp := t.TempDir()
	srcSeed, err := NewRegistryClient(RegistryOptions{
		AllowLoopback:      true,
		InsecureRegistries: []string{srcHost},
		AuthDirs:           []string{pullAuthDir},
	})
	if err != nil {
		t.Fatal(err)
	}
	baseImg, err := random.Image(256, 1)
	if err != nil {
		t.Fatal(err)
	}
	cf, err := baseImg.ConfigFile()
	if err != nil {
		t.Fatal(err)
	}
	cf.OS, cf.Architecture = runtime.GOOS, runtime.GOARCH
	if baseImg, err = mutate.ConfigFile(baseImg, cf); err != nil {
		t.Fatal(err)
	}
	if _, err := srcSeed.Push(context.Background(), baseImg, []string{srcHost + "/base/app:v1"}); err != nil {
		t.Fatalf("seed source registry: %v", err)
	}

	ctxDir := filepath.Join(tmp, "ctx")
	writeTestFile(t, filepath.Join(ctxDir, "app.txt"), "hello", 0o644)
	dfPath := filepath.Join(ctxDir, "Dockerfile")
	writeTestFile(t, dfPath, "FROM "+srcHost+"/base/app:v1\nCOPY app.txt /app.txt\n", 0o644)
	layoutDir := filepath.Join(tmp, "oci")
	e, err := New(Options{
		RegistryOptions: RegistryOptions{
			AllowLoopback:      true,
			InsecureRegistries: []string{srcHost},
			AuthDirs:           []string{pullAuthDir},
		},
		ContextDir:     ctxDir,
		DockerfilePath: dfPath,
		OCILayout:      layoutDir,
		WorkDir:        filepath.Join(tmp, "work"),
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.Build(context.Background()); err != nil {
		t.Fatalf("build sparse layout: %v", err)
	}

	// Reset seen headers and run Push WITHOUT PullAuthDirs: RemoteLayer must fail
	// and must never send push-user:push-secret to srcHost.
	mu.Lock()
	srcAuthSeen = nil
	mu.Unlock()
	_, err = Push(context.Background(), PushOptions{
		RegistryOptions: RegistryOptions{
			AllowLoopback:      true,
			InsecureRegistries: []string{srcHost, destHost},
			AuthDirs:           []string{pushAuthDir},
		},
		OCILayout:      layoutDir,
		Destinations:   []string{destHost + "/out/app:v1"},
		TerminationLog: filepath.Join(tmp, "term1"),
	})
	if err == nil {
		t.Fatal("push without pull credentials must fail when source registry requires auth")
	}
	mu.Lock()
	leaked := slicesClone(srcAuthSeen)
	mu.Unlock()
	if len(leaked) > 0 {
		t.Fatalf("push leaked push credentials to remote layer source: %v", leaked)
	}

	// With PullAuthDirs provided, push succeeds using pull-user for srcHost and pushes to destHost.
	if _, err := Push(context.Background(), PushOptions{
		RegistryOptions: RegistryOptions{
			AllowLoopback:      true,
			InsecureRegistries: []string{srcHost, destHost},
			AuthDirs:           []string{pushAuthDir},
		},
		PullAuthDirs:   []string{pullAuthDir},
		OCILayout:      layoutDir,
		Destinations:   []string{destHost + "/out/app:v1"},
		TerminationLog: filepath.Join(tmp, "term2"),
	}); err != nil {
		t.Fatalf("push with separated PullAuthDirs failed: %v", err)
	}
}

func writeDockerConfig(t *testing.T, dir, host, userPass string) {
	t.Helper()
	cfg := map[string]any{"auths": map[string]any{
		host: map[string]string{"auth": base64.StdEncoding.EncodeToString([]byte(userPass))},
	}}
	raw, err := json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, filepath.Join(dir, "config.json"), string(raw), 0o600)
}

func slicesClone(in []string) []string {
	out := make([]string, len(in))
	copy(out, in)
	return out
}

func TestSecurity_WhiteoutParentTraversalBlocked(t *testing.T) {
	parent := t.TempDir()
	sentinel := filepath.Join(parent, "sentinel.txt")
	writeTestFile(t, sentinel, "must-survive", 0o644)
	rootfs := filepath.Join(parent, "rootfs")
	if err := os.MkdirAll(rootfs, 0o755); err != nil {
		t.Fatal(err)
	}

	for _, whName := range []string{".wh...", ".wh.."} {
		var buf bytes.Buffer
		tw := tar.NewWriter(&buf)
		if err := tw.WriteHeader(&tar.Header{Name: whName, Mode: 0o644, Typeflag: tar.TypeReg}); err != nil {
			t.Fatal(err)
		}
		if err := tw.Close(); err != nil {
			t.Fatal(err)
		}
		if err := UnpackLayerTar(&buf, rootfs, NewMetaStore()); err == nil {
			t.Fatalf("expected whiteout %q to be rejected", whName)
		}
	}
	if _, err := os.Stat(sentinel); err != nil {
		t.Fatalf("sentinel file outside rootfs was deleted: %v", err)
	}
}

func TestSecurity_ArchiveChainedSymlinkZipSlipBlocked(t *testing.T) {
	parent := t.TempDir()
	dest := filepath.Join(parent, "dest")
	if err := os.MkdirAll(dest, 0o755); err != nil {
		t.Fatal(err)
	}
	archivePath := filepath.Join(parent, "evil.tar")
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	for _, hdr := range []*tar.Header{
		{Name: "a/b/c", Typeflag: tar.TypeSymlink, Linkname: "../..", Mode: 0o777},
		{Name: "a/b/c/d", Typeflag: tar.TypeSymlink, Linkname: "../..", Mode: 0o777},
		{Name: "d/pwned.txt", Typeflag: tar.TypeReg, Mode: 0o644, Size: 3},
	} {
		if err := tw.WriteHeader(hdr); err != nil {
			t.Fatal(err)
		}
		if hdr.Typeflag == tar.TypeReg {
			if _, err := tw.Write([]byte("pwn")); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(archivePath, buf.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := extractArchiveFile(archivePath, dest, 0, DefaultLimits()); err == nil {
		t.Fatal("expected chained symlink zip-slip archive to be rejected")
	}
	if _, err := os.Stat(filepath.Join(parent, "pwned.txt")); !os.IsNotExist(err) {
		t.Fatalf("chained symlink zip-slip wrote outside dest")
	}
}

func TestSecurity_AllowedBaseImagePrefixesBoundary(t *testing.T) {
	prefixes := []string{"gcr.io/myorg", "harbor.example.com/lib/"}
	if !matchesAllowedBaseImage("gcr.io/myorg/app:v1", prefixes) {
		t.Fatal("expected gcr.io/myorg/app:v1 to be allowed")
	}
	if !matchesAllowedBaseImage("gcr.io/myorg:v1", prefixes) {
		t.Fatal("expected exact repo gcr.io/myorg:v1 to be allowed")
	}
	if matchesAllowedBaseImage("gcr.io/myorg-evil/app:v1", prefixes) {
		t.Fatal("prefix confusion: gcr.io/myorg-evil/app:v1 must be rejected")
	}
	if !matchesAllowedBaseImage("harbor.example.com/lib/alpine:3.20", prefixes) {
		t.Fatal("expected harbor.example.com/lib/alpine:3.20 to be allowed")
	}
}

func TestSecurity_GitAskPassHostMismatchBlocked(t *testing.T) {
	authDir := t.TempDir()
	writeTestFile(t, filepath.Join(authDir, "username"), "bot", 0o600)
	writeTestFile(t, filepath.Join(authDir, "token"), "super-secret-token", 0o600)
	t.Setenv(GitAuthDirEnv, authDir)
	t.Setenv(GitAuthHostEnv, "github.com")

	var out bytes.Buffer
	if err := RunGitAskPass("Password for 'https://evil.example.com': ", &out); err == nil {
		t.Fatalf("expected RunGitAskPass to refuse credentials for mismatched host, got %q", out.String())
	}
	out.Reset()
	if err := RunGitAskPass("Password for 'https://github.com': ", &out); err != nil {
		t.Fatalf("expected RunGitAskPass to allow primary host: %v", err)
	}
	if strings.TrimSpace(out.String()) != "super-secret-token" {
		t.Fatalf("unexpected token output: %q", out.String())
	}
}

func TestBug_BuildDiffLayerFileToDirAndSpecialMode(t *testing.T) {
	rootfs := t.TempDir()
	// Initially /foo is a regular file (0755) and /sticky is a dir (0755).
	writeTestFile(t, filepath.Join(rootfs, "foo"), "old", 0o755)
	if err := os.MkdirAll(filepath.Join(rootfs, "sticky"), 0o755); err != nil {
		t.Fatal(err)
	}
	pre, err := TakeSnapshot(rootfs)
	if err != nil {
		t.Fatal(err)
	}
	// Replace /foo file with a directory (same 0755 perm) and add sticky bit to /sticky.
	if err := os.Remove(filepath.Join(rootfs, "foo")); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(rootfs, "foo"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(filepath.Join(rootfs, "sticky"), 0o755|os.ModeSticky); err != nil {
		t.Fatal(err)
	}
	post, err := TakeSnapshot(rootfs)
	if err != nil {
		t.Fatal(err)
	}
	var diff bytes.Buffer
	changed, err := BuildDiffLayer(rootfs, pre, post, NewMetaStore(), 0, 0, nil, &diff)
	if err != nil || !changed {
		t.Fatalf("BuildDiffLayer changed=%v err=%v, want true/nil", changed, err)
	}
	seen := map[string]tar.Header{}
	tr := tar.NewReader(&diff)
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		seen[strings.TrimSuffix(hdr.Name, "/")] = *hdr
	}
	if h, ok := seen["foo"]; !ok || h.Typeflag != tar.TypeDir {
		t.Fatalf("expected foo directory in diff layer, got %+v (ok=%v)", h, ok)
	}
	if h, ok := seen["sticky"]; !ok || h.Mode&0o1000 == 0 {
		t.Fatalf("expected sticky bit on /sticky in diff layer, got mode=%o (ok=%v)", h.Mode, ok)
	}
}

func TestPerf_CollectDeletedPathsLinear(t *testing.T) {
	pre := make(map[string]SnapshotEntry, 50000)
	for i := range 50000 {
		pre[fmt.Sprintf("var/lib/apt/lists/pkg-%05d", i)] = SnapshotEntry{}
	}
	pre["var/lib/apt/lists"] = SnapshotEntry{IsDir: true}
	kept := collectDeletedPaths(pre, map[string]SnapshotEntry{}, nil)
	if len(kept) != 1 || kept[0] != "var/lib/apt/lists" {
		t.Fatalf("expected single parent whiteout, got %v", kept)
	}
}
