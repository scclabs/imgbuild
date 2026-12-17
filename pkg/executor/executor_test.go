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
	"encoding/json"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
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
	"github.com/google/go-containerregistry/pkg/v1/tarball"
)

func startTestRegistry(t *testing.T) string {
	t.Helper()
	srv := httptest.NewServer(registry.New())
	t.Cleanup(srv.Close)
	parsed, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatalf("parse registry url: %v", err)
	}
	return parsed.Host
}

func pushTestBaseImage(t *testing.T, regHost, repoTag string, cfg v1.Config, entries []tarSpecEntry) {
	t.Helper()
	rawTar := makeTarStream(t, entries)
	layer, err := tarball.LayerFromOpener(func() (io.ReadCloser, error) {
		return io.NopCloser(bytes.NewReader(rawTar)), nil
	})
	if err != nil {
		t.Fatalf("create base layer: %v", err)
	}
	img, err := mutate.AppendLayers(empty.Image, layer)
	if err != nil {
		t.Fatalf("append base layer: %v", err)
	}
	cf, err := img.ConfigFile()
	if err != nil {
		t.Fatalf("get config file: %v", err)
	}
	cf.OS = runtime.GOOS
	cf.Architecture = runtime.GOARCH
	cf.Config = cfg
	img, err = mutate.ConfigFile(img, cf)
	if err != nil {
		t.Fatalf("mutate config file: %v", err)
	}
	ref, err := name.ParseReference(regHost+"/"+repoTag, name.Insecure)
	if err != nil {
		t.Fatalf("parse ref: %v", err)
	}
	if err := remote.Write(ref, img); err != nil {
		t.Fatalf("write base image: %v", err)
	}
}

func pullTestImage(t *testing.T, fullRef string) v1.Image {
	t.Helper()
	ref, err := name.ParseReference(fullRef, name.Insecure)
	if err != nil {
		t.Fatalf("parse ref %q: %v", fullRef, err)
	}
	img, err := remote.Image(ref)
	if err != nil {
		t.Fatalf("pull ref %q: %v", fullRef, err)
	}
	return img
}

func readAllImageEntries(t *testing.T, img v1.Image) map[string]tarSpecEntry {
	t.Helper()
	layers, err := img.Layers()
	if err != nil {
		t.Fatalf("image layers: %v", err)
	}
	combined := make(map[string]tarSpecEntry)
	for _, layer := range layers {
		rc, err := layer.Uncompressed()
		if err != nil {
			t.Fatalf("uncompressed layer: %v", err)
		}
		entries := readTarEntries(t, rc)
		_ = rc.Close()
		maps.Copy(combined, entries)
	}
	return combined
}

// buildAndPush runs Build into a temporary OCI layout and pushes the layout
// to dests, like the build and push containers of a build pod.
func buildAndPush(t *testing.T, opts Options, runner PRootRunner, termLog string, dests ...string) *BuildResult {
	t.Helper()
	opts.AllowLoopback = true
	if opts.OCILayout == "" {
		opts.OCILayout = filepath.Join(t.TempDir(), "oci")
	}
	if opts.WorkDir == "" {
		opts.WorkDir = filepath.Join(t.TempDir(), "work")
	}
	e, err := NewWithDeps(opts, nil, runner)
	if err != nil {
		t.Fatalf("New executor: %v", err)
	}
	res, err := e.Build(context.Background())
	if err != nil {
		t.Fatalf("Build: %v", err)
	}
	if termLog == "" {
		termLog = filepath.Join(t.TempDir(), "termination-log")
	}
	digest, err := Push(context.Background(), PushOptions{
		RegistryOptions: RegistryOptions{
			RegistryMirrors:    opts.RegistryMirrors,
			InsecureRegistries: opts.InsecureRegistries,
			AllowLoopback:      true,
		},
		OCILayout:      opts.OCILayout,
		Destinations:   dests,
		TerminationLog: termLog,
	})
	if err != nil {
		t.Fatalf("Push: %v", err)
	}
	if digest != res.Digest {
		t.Fatalf("pushed digest %s != built digest %s", digest, res.Digest)
	}
	return res
}

func writeTestFile(t *testing.T, filePath, content string, perm os.FileMode) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(filePath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filePath, []byte(content), perm); err != nil {
		t.Fatal(err)
	}
}

func TestFastPathScratchMultiTagAndEntrypointReset(t *testing.T) {
	regHost := startTestRegistry(t)
	tmp := t.TempDir()
	ctxDir := filepath.Join(tmp, "ctx")
	workDir := filepath.Join(tmp, "work")
	termLog := filepath.Join(tmp, "term.log")

	writeTestFile(t, filepath.Join(ctxDir, "hello.txt"), "world\n", 0o644)
	dfPath := filepath.Join(ctxDir, "Dockerfile")
	dockerfile := `
ARG GREETING=hi
FROM scratch
ARG NAME=imgbuild
ARG OPT
ENV MODE=${OPT:-fast} ALT=${NAME:+set} GREET=$GREETING
WORKDIR /app
COPY hello.txt ./hello.txt
LABEL org.example=fast
EXPOSE 8080 53/udp
VOLUME /data
STOPSIGNAL SIGTERM
USER 1000:1000
CMD ["should-be-cleared"]
ENTRYPOINT ["/bin/app"]
`
	writeTestFile(t, dfPath, dockerfile, 0o644)

	dest1 := regHost + "/team/scratch-app:v1"
	dest2 := regHost + "/team/scratch-app:latest"
	res := buildAndPush(t, Options{
		ContextDir:     ctxDir,
		DockerfilePath: dfPath,
		WorkDir:        workDir,
	}, nil, termLog, dest1, dest2)
	if !res.FastPath {
		t.Errorf("expected FastPath=true")
	}
	if !strings.HasPrefix(res.Digest, "sha256:") {
		t.Errorf("expected sha256 digest, got %q", res.Digest)
	}

	termBytes, err := os.ReadFile(termLog)
	var termRes TerminationResult
	if err != nil || json.Unmarshal(termBytes, &termRes) != nil || termRes.Digest != res.Digest || termRes.SizeBytes <= 0 {
		t.Errorf("termination log = %q err=%v parsed=%+v, want digest %q", string(termBytes), err, termRes, res.Digest)
	}

	img1 := pullTestImage(t, dest1)
	img2 := pullTestImage(t, dest2)
	d1, err := img1.Digest()
	if err != nil {
		t.Fatal(err)
	}
	d2, err := img2.Digest()
	if err != nil {
		t.Fatal(err)
	}
	if d1.String() != d2.String() || d1.String() != res.Digest {
		t.Errorf("digest mismatch across tags: d1=%s d2=%s res=%s", d1, d2, res.Digest)
	}

	cf, err := img1.ConfigFile()
	if err != nil {
		t.Fatal(err)
	}
	if cf.Config.WorkingDir != "/app" {
		t.Errorf("WorkingDir = %q, want /app", cf.Config.WorkingDir)
	}
	if cf.Config.User != "1000:1000" {
		t.Errorf("User = %q, want 1000:1000", cf.Config.User)
	}
	if len(cf.Config.Cmd) != 0 {
		t.Errorf("expected ENTRYPOINT to reset CMD to empty, got %v", cf.Config.Cmd)
	}
	if !slices.Equal(cf.Config.Entrypoint, []string{"/bin/app"}) {
		t.Errorf("Entrypoint = %v, want [/bin/app]", cf.Config.Entrypoint)
	}
	if cf.Config.Labels["org.example"] != "fast" {
		t.Errorf("Labels = %v", cf.Config.Labels)
	}
	if _, ok := cf.Config.ExposedPorts["8080/tcp"]; !ok {
		t.Errorf("expected 8080/tcp exposed, got %v", cf.Config.ExposedPorts)
	}
	if _, ok := cf.Config.ExposedPorts["53/udp"]; !ok {
		t.Errorf("expected 53/udp exposed, got %v", cf.Config.ExposedPorts)
	}
	if _, ok := cf.Config.Volumes["/data"]; !ok {
		t.Errorf("expected /data volume, got %v", cf.Config.Volumes)
	}
	if cf.Config.StopSignal != "SIGTERM" {
		t.Errorf("StopSignal = %q, want SIGTERM", cf.Config.StopSignal)
	}
	if !slices.Contains(cf.Config.Env, "MODE=fast") || !slices.Contains(cf.Config.Env, "ALT=set") {
		t.Errorf("unexpected Env: %v", cf.Config.Env)
	}

	entries := readAllImageEntries(t, img1)
	if e, ok := entries["app/hello.txt"]; !ok || e.body != "world\n" {
		t.Errorf("expected app/hello.txt in pushed image, got %+v (ok=%v)", e, ok)
	}
	if _, ok := entries["app/"]; !ok {
		t.Errorf("expected WORKDIR app/ dir entry in pushed image")
	}
}

func TestFastPathRemoteBaseSymbolicChownAndDockerignore(t *testing.T) {
	regHost := startTestRegistry(t)
	pushTestBaseImage(t, regHost, "base/alpine:3.21", v1.Config{
		Env: []string{"PATH=/bin"},
		Cmd: []string{"/bin/sh"},
	}, []tarSpecEntry{
		{name: "etc/", typeflag: tar.TypeDir, mode: 0o755},
		{name: "etc/passwd", body: "root:x:0:0:root:/root:/bin/sh\napp:x:1001:2002:app:/home/app:/bin/sh\n", mode: 0o644},
		{name: "etc/group", body: "root:x:0:\nstaff:x:3003:\n", mode: 0o644},
	})

	tmp := t.TempDir()
	ctxDir := filepath.Join(tmp, "ctx")
	writeTestFile(t, filepath.Join(ctxDir, ".dockerignore"), "**\n!**/*.txt\nignore.txt\n", 0o644)
	writeTestFile(t, filepath.Join(ctxDir, "keep.txt"), "kept", 0o644)
	writeTestFile(t, filepath.Join(ctxDir, "sub/nested.txt"), "nested", 0o644)
	writeTestFile(t, filepath.Join(ctxDir, "ignore.txt"), "ignored", 0o644)
	writeTestFile(t, filepath.Join(ctxDir, "secret.key"), "ignored-key", 0o644)

	dfPath := filepath.Join(ctxDir, "Dockerfile")
	dockerfile := "FROM " + regHost + "/base/alpine:3.21\n" +
		"SHELL [\"/bin/ash\", \"-ec\"]\n" +
		"COPY --chown=1000:1000 keep.txt /app/keep.txt\n" +
		"COPY --chown=app:staff . /bundle/\n" +
		"CMD echo ok\n"
	writeTestFile(t, dfPath, dockerfile, 0o644)

	dest := regHost + "/out/app:v1"
	res := buildAndPush(t, Options{
		ContextDir:     ctxDir,
		DockerfilePath: dfPath,
		WorkDir:        filepath.Join(tmp, "work"),
	}, nil, filepath.Join(tmp, "term"), dest)
	if !res.FastPath {
		t.Errorf("expected FastPath=true")
	}

	img := pullTestImage(t, dest)
	cf, err := img.ConfigFile()
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(cf.Config.Cmd, []string{"/bin/ash", "-ec", "echo ok"}) {
		t.Errorf("Cmd with custom SHELL = %v", cf.Config.Cmd)
	}

	entries := readAllImageEntries(t, img)
	keepEntry, ok := entries["app/keep.txt"]
	if !ok || keepEntry.uid != 1000 || keepEntry.gid != 1000 {
		t.Errorf("app/keep.txt = %+v (ok=%v), want 1000:1000", keepEntry, ok)
	}
	nestedEntry, ok := entries["bundle/sub/nested.txt"]
	if !ok || nestedEntry.uid != 1001 || nestedEntry.gid != 3003 {
		t.Errorf("bundle/sub/nested.txt = %+v (ok=%v), want 1001:3003", nestedEntry, ok)
	}
	if _, leaked := entries["bundle/ignore.txt"]; leaked {
		t.Errorf("ignore.txt should have been excluded by .dockerignore")
	}
	if _, leaked := entries["bundle/secret.key"]; leaked {
		t.Errorf("secret.key should have been excluded by .dockerignore")
	}
}

func TestMirrorPullFallbackAndPushNeverMirrored(t *testing.T) {
	upstreamHost := startTestRegistry(t)
	mirrorHost := startTestRegistry(t)
	destHost := startTestRegistry(t)

	// Image 1: only on mirror (upstream lacks it), proving mirror is tried first.
	pushTestBaseImage(t, mirrorHost, "org/onlymirror:v1", v1.Config{}, []tarSpecEntry{
		{name: "from-mirror.txt", body: "mirror-ok", mode: 0o644},
	})
	// Image 2: only on upstream (mirror lacks it), proving fallback works.
	pushTestBaseImage(t, upstreamHost, "org/fallback:v1", v1.Config{}, []tarSpecEntry{
		{name: "from-upstream.txt", body: "upstream-ok", mode: 0o644},
	})

	tmp := t.TempDir()
	ctxDir := filepath.Join(tmp, "ctx")
	dfPath := filepath.Join(ctxDir, "Dockerfile")
	dockerfile := "FROM " + upstreamHost + "/org/onlymirror:v1 AS m\n" +
		"FROM " + upstreamHost + "/org/fallback:v1\n" +
		"COPY --from=m /from-mirror.txt /from-mirror.txt\n"
	writeTestFile(t, dfPath, dockerfile, 0o644)

	destRef := destHost + "/pushed/result:v1"
	buildAndPush(t, Options{
		ContextDir:     ctxDir,
		DockerfilePath: dfPath,
		WorkDir:        filepath.Join(tmp, "work"),
		RegistryOptions: RegistryOptions{
			RegistryMirrors: map[string]string{
				upstreamHost: mirrorHost,
			},
			InsecureRegistries: []string{mirrorHost},
		},
	}, nil, filepath.Join(tmp, "term"), destRef)

	img := pullTestImage(t, destRef)
	entries := readAllImageEntries(t, img)
	if entries["from-mirror.txt"].body != "mirror-ok" {
		t.Errorf("expected mirror content, got %+v", entries["from-mirror.txt"])
	}
	if entries["from-upstream.txt"].body != "upstream-ok" {
		t.Errorf("expected fallback upstream content, got %+v", entries["from-upstream.txt"])
	}

	// Verify push did NOT go to mirror.
	mirrorDestRef, err := name.ParseReference(mirrorHost+"/pushed/result:v1", name.Insecure)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := remote.Image(mirrorDestRef); err == nil {
		t.Errorf("push must never target pull mirror")
	}
}

func TestAddHTTPAndLocalTarExtraction(t *testing.T) {
	regHost := startTestRegistry(t)
	fileSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "downloaded-content")
	}))
	defer fileSrv.Close()

	tmp := t.TempDir()
	ctxDir := filepath.Join(tmp, "ctx")
	if err := os.MkdirAll(ctxDir, 0o755); err != nil {
		t.Fatal(err)
	}

	// Create local .tar.gz archive in context.
	rawTar := makeTarStream(t, []tarSpecEntry{
		{name: "bundle/", typeflag: tar.TypeDir, mode: 0o755},
		{name: "bundle/tool", body: "bin", mode: 0o755},
	})
	var gzBuf bytes.Buffer
	gz := gzip.NewWriter(&gzBuf)
	if _, err := gz.Write(rawTar); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ctxDir, "archive.tar.gz"), gzBuf.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}

	dfPath := filepath.Join(ctxDir, "Dockerfile")
	dockerfile := "FROM scratch\n" +
		"ADD " + fileSrv.URL + "/remote.txt /dl/remote.txt\n" +
		"ADD --chown=1000:1000 archive.tar.gz /opt/\n"
	writeTestFile(t, dfPath, dockerfile, 0o644)

	dest := regHost + "/add/test:v1"
	buildAndPush(t, Options{
		ContextDir:     ctxDir,
		DockerfilePath: dfPath,
		WorkDir:        filepath.Join(tmp, "work"),
	}, nil, filepath.Join(tmp, "term"), dest)

	img := pullTestImage(t, dest)
	entries := readAllImageEntries(t, img)
	if entries["dl/remote.txt"].body != "downloaded-content" {
		t.Errorf("remote ADD = %+v", entries["dl/remote.txt"])
	}
	toolEntry, ok := entries["opt/bundle/tool"]
	if !ok || toolEntry.body != "bin" || toolEntry.uid != 1000 || toolEntry.gid != 1000 {
		t.Errorf("extracted tar entry = %+v (ok=%v)", toolEntry, ok)
	}
}

func TestPRootMultiStageWithFakeRunnerAndDockerConfigIsolation(t *testing.T) {
	t.Setenv("DOCKER_CONFIG", "/var/run/imgbuild/docker")
	regHost := startTestRegistry(t)

	pushTestBaseImage(t, regHost, "base/alpine:3.21", v1.Config{
		Env: []string{"PATH=/usr/local/bin:/usr/bin:/bin"},
	}, []tarSpecEntry{
		{name: "etc/", typeflag: tar.TypeDir, mode: 0o555},
		{name: "etc/obsolete", body: "remove-me", mode: 0o444},
		{name: "etc/passwd", body: "root:x:0:0:root:/root:/bin/sh\n", mode: 0o644},
		{name: "etc/group", body: "root:x:0:\n", mode: 0o644},
	})

	tmp := t.TempDir()
	ctxDir := filepath.Join(tmp, "ctx")
	dfPath := filepath.Join(ctxDir, "Dockerfile")
	dockerfile := "FROM " + regHost + "/base/alpine:3.21 AS builder\n" +
		"ENV MY_VAR=hello\n" +
		"RUN mkdir -p /out && echo multistage-ok > /out/msg.txt && rm /etc/obsolete\n" +
		"FROM " + regHost + "/base/alpine:3.21\n" +
		"COPY --from=builder --chown=1000:1000 /out/msg.txt /app/msg.txt\n" +
		"USER 1000\n" +
		"CMD [\"cat\", \"/app/msg.txt\"]\n"
	writeTestFile(t, dfPath, dockerfile, 0o644)

	var recordedSpecs []PRootExecSpec
	fakeRunner := &stubPRootRunner{
		fn: func(_ int, spec PRootExecSpec) error {
			recordedSpecs = append(recordedSpecs, spec)
			for _, kv := range spec.Env {
				if strings.HasPrefix(kv, "DOCKER_CONFIG=") {
					t.Errorf("DOCKER_CONFIG leaked into PRoot child env: %v", spec.Env)
				}
			}
			if !slices.Contains(spec.Env, "MY_VAR=hello") {
				t.Errorf("expected MY_VAR=hello in PRoot env: %v", spec.Env)
			}
			if err := os.MkdirAll(filepath.Join(spec.Rootfs, "out"), 0o755); err != nil {
				return err
			}
			if err := os.WriteFile(filepath.Join(spec.Rootfs, "out/msg.txt"), []byte("multistage-ok\n"), 0o644); err != nil {
				return err
			}
			return os.Remove(filepath.Join(spec.Rootfs, "etc/obsolete"))
		},
	}

	dest := regHost + "/multi/app:v1"
	res := buildAndPush(t, Options{
		ContextDir:     ctxDir,
		DockerfilePath: dfPath,
		WorkDir:        filepath.Join(tmp, "work"),
	}, fakeRunner, filepath.Join(tmp, "term"), dest)
	if res.FastPath {
		t.Errorf("expected FastPath=false when stage 0 uses RUN")
	}
	if len(recordedSpecs) != 1 {
		t.Fatalf("expected 1 PRoot RUN invocation, got %d", len(recordedSpecs))
	}

	args, err := BuildPRootArgs(recordedSpecs[0])
	if err != nil {
		t.Fatalf("BuildPRootArgs: %v", err)
	}
	if !slices.Contains(args, "-0") || !slices.Contains(args, "/etc/resolv.conf") {
		t.Errorf("unexpected PRoot args: %v", args)
	}

	// Final image received /app/msg.txt with 1000:1000 from stage 0's RUN output.
	img := pullTestImage(t, dest)
	entries := readAllImageEntries(t, img)
	msgEntry, ok := entries["app/msg.txt"]
	if !ok || msgEntry.body != "multistage-ok\n" || msgEntry.uid != 1000 || msgEntry.gid != 1000 {
		t.Errorf("app/msg.txt = %+v (ok=%v)", msgEntry, ok)
	}
}

func TestDefaultPRootRunnerScriptExecution(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script test requires POSIX sh")
	}
	t.Setenv("DOCKER_CONFIG", "/secret/docker")
	regHost := startTestRegistry(t)
	pushTestBaseImage(t, regHost, "base/img:v1", v1.Config{}, []tarSpecEntry{
		{name: "etc/", typeflag: tar.TypeDir, mode: 0o755},
	})

	tmp := t.TempDir()
	fakeProot := filepath.Join(tmp, "fake-proot.sh")
	script := `#!/bin/sh
set -eu
rootfs=""
while [ $# -gt 0 ]; do
  case "$1" in
    -r) rootfs="$2"; shift 2 ;;
    -i|-w|-b) shift 2 ;;
    -0) shift ;;
    *) break ;;
  esac
done
if [ -n "${DOCKER_CONFIG:-}" ]; then
  echo "DOCKER_CONFIG leaked" >&2
  exit 99
fi
printf '%s\n' "ok" > "$rootfs/ran.txt"
`
	writeTestFile(t, fakeProot, script, 0o755)

	ctxDir := filepath.Join(tmp, "ctx")
	dfPath := filepath.Join(ctxDir, "Dockerfile")
	writeTestFile(t, dfPath, "FROM "+regHost+"/base/img:v1\nRUN echo ok\n", 0o644)

	dest := regHost + "/script/test:v1"
	buildAndPush(t, Options{
		ContextDir:     ctxDir,
		DockerfilePath: dfPath,
		WorkDir:        filepath.Join(tmp, "work"),
		PRootBin:       fakeProot,
	}, nil, filepath.Join(tmp, "term"), dest)

	img := pullTestImage(t, dest)
	entries := readAllImageEntries(t, img)
	if entries["ran.txt"].body != "ok\n" {
		t.Errorf("expected ran.txt from fake proot script, got %+v", entries["ran.txt"])
	}
}

func TestCloneConfigFileDoesNotMutateBase(t *testing.T) {
	orig := &v1.ConfigFile{
		Config: v1.Config{
			Env:    []string{"A=1"},
			Labels: map[string]string{"k": "v"},
		},
	}
	cloned := cloneConfigFile(orig, v1.Platform{OS: "linux", Architecture: "amd64"}, false, time.Now())
	cloned.Config.Env[0] = "A=2"
	cloned.Config.Labels["k"] = "changed"
	if orig.Config.Env[0] != "A=1" || orig.Config.Labels["k"] != "v" {
		t.Errorf("cloneConfigFile mutated original struct")
	}
}
