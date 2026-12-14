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

package main

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/google/go-containerregistry/pkg/registry"

	"github.com/scclabs/imgbuild/pkg/executor"
)

func TestParseBuildContract(t *testing.T) {
	tmp := t.TempDir()
	ctxDir := filepath.Join(tmp, "ctx")
	dfPath := filepath.Join(tmp, "Dockerfile")
	workDir := filepath.Join(tmp, "work")
	ociDir := filepath.Join(tmp, "oci")
	t.Setenv("FROM_ENV", "env-value")

	opts, err := parseBuild([]string{
		"--context=" + ctxDir,
		"--dockerfile=" + dfPath,
		"--oci-layout=" + ociDir,
		"--workdir=" + workDir,
		"--registry-mirror=docker.io=mirror.example.com/docker.io",
		"--registry-mirror=ghcr.io=mirror.example.com/ghcr.io",
		"--insecure-registry=reg.local:5000",
		"--auth-dir=/var/run/imgbuild/pull",
		"--allow-host=reg.local",
		"--allow-cidr=10.0.0.0/8",
		"--build-arg=VERSION=1.2.3",
		"--build-arg=FROM_ENV",
		"--build-arg=UNSET_IN_ENV",
		"--cache-dir=/workspace/cache",
		"--max-download-bytes=1024",
		"--download-timeout=30s",
		"--max-file-bytes=2048",
		"--max-layer-bytes=4096",
		"--max-layer-entries=10",
		"--proot-bin=/usr/bin/proot",
		"--proot-no-seccomp",
	})
	if err != nil {
		t.Fatalf("parseBuild failed: %v", err)
	}
	if opts.ContextDir != ctxDir || opts.DockerfilePath != dfPath || opts.OCILayout != ociDir || opts.WorkDir != workDir {
		t.Errorf("unexpected paths: %+v", opts)
	}
	if opts.RegistryMirrors["docker.io"] != "mirror.example.com/docker.io" ||
		opts.RegistryMirrors["ghcr.io"] != "mirror.example.com/ghcr.io" {
		t.Errorf("RegistryMirrors = %v", opts.RegistryMirrors)
	}
	if !slices.Equal(opts.InsecureRegistries, []string{"reg.local:5000"}) {
		t.Errorf("InsecureRegistries = %v", opts.InsecureRegistries)
	}
	if !slices.Equal(opts.AuthDirs, []string{"/var/run/imgbuild/pull"}) {
		t.Errorf("AuthDirs = %v", opts.AuthDirs)
	}
	if !slices.Equal(opts.AllowedHosts, []string{"reg.local"}) || len(opts.AllowedCIDRs) != 1 ||
		opts.AllowedCIDRs[0].String() != "10.0.0.0/8" {
		t.Errorf("network policy = %v %v", opts.AllowedHosts, opts.AllowedCIDRs)
	}
	wantArgs := map[string]string{"VERSION": "1.2.3", "FROM_ENV": "env-value"}
	if len(opts.BuildArgs) != len(wantArgs) || opts.BuildArgs["VERSION"] != "1.2.3" || opts.BuildArgs["FROM_ENV"] != "env-value" {
		t.Errorf("BuildArgs = %v, want %v", opts.BuildArgs, wantArgs)
	}
	if opts.CacheDir != "/workspace/cache" {
		t.Errorf("CacheDir = %q", opts.CacheDir)
	}
	if opts.MaxDownloadBytes != 1024 || opts.DownloadTimeout != 30*time.Second {
		t.Errorf("download limits = %d %s", opts.MaxDownloadBytes, opts.DownloadTimeout)
	}
	if opts.Limits != (executor.Limits{MaxFileBytes: 2048, MaxLayerBytes: 4096, MaxLayerEntries: 10}) {
		t.Errorf("Limits = %+v", opts.Limits)
	}
	if opts.PRootBin != "/usr/bin/proot" || opts.PRootNoSeccomp != executor.PRootNoSeccompAlways {
		t.Errorf("proot = %q %q", opts.PRootBin, opts.PRootNoSeccomp)
	}
}

func TestParseBuildDefaultsAndValidation(t *testing.T) {
	tmp := t.TempDir()
	opts, err := parseBuild([]string{
		"--context=" + tmp,
		"--dockerfile=" + filepath.Join(tmp, "Dockerfile"),
	})
	if err != nil {
		t.Fatalf("parseBuild defaults failed: %v", err)
	}
	if opts.WorkDir != executor.DefaultWorkDir || opts.OCILayout != executor.DefaultOCILayout {
		t.Errorf("WorkDir=%q OCILayout=%q", opts.WorkDir, opts.OCILayout)
	}
	if opts.PRootBin != executor.DefaultPRootBin || opts.PRootNoSeccomp != executor.PRootNoSeccompAuto {
		t.Errorf("proot = %q %q", opts.PRootBin, opts.PRootNoSeccomp)
	}
	if opts.MaxDownloadBytes != executor.DefaultMaxDownloadBytes || opts.DownloadTimeout != executor.DefaultDownloadTimeout {
		t.Errorf("download limits = %d %s", opts.MaxDownloadBytes, opts.DownloadTimeout)
	}
	if opts.Limits != executor.DefaultLimits() {
		t.Errorf("Limits = %+v", opts.Limits)
	}

	cases := [][]string{
		{"--dockerfile=/df"},
		{"--context=/ctx"},
		{"--context=/ctx", "--dockerfile=/df", "--registry-mirror=bad"},
		{"--context=/ctx", "--dockerfile=/df", "--allow-cidr=not-a-cidr"},
		{"--context=/ctx", "--dockerfile=/df", "--build-arg==v"},
		{"--context=/ctx", "--dockerfile=/df", "--proot-no-seccomp=maybe"},
		{"--context=/ctx", "--dockerfile=/df", "--destination=a/b:c"},
		{"--context=/ctx", "--dockerfile=/df", "extra"},
	}
	for _, args := range cases {
		if _, err := parseBuild(args); err == nil {
			t.Errorf("expected parseBuild error for %v", args)
		}
	}
}

func TestParsePushContract(t *testing.T) {
	tmp := t.TempDir()
	opts, err := parsePush([]string{
		"--oci-layout=" + tmp,
		"--destination=reg.example.com/ns/app:v1",
		"--destination=reg.example.com/ns/app:latest",
		"--termination-log=" + filepath.Join(tmp, "term"),
		"--insecure-registry=reg.example.com",
		"--registry-mirror=docker.io=mirror.example.com",
		"--pull-auth-dir=/var/run/imgbuild/pull",
		"--auth-dir=/var/run/imgbuild/push",
		"--allow-host=reg.example.com",
		"--allow-cidr=192.168.0.0/16",
	})
	if err != nil {
		t.Fatalf("parsePush failed: %v", err)
	}
	if !slices.Equal(opts.Destinations, []string{"reg.example.com/ns/app:v1", "reg.example.com/ns/app:latest"}) {
		t.Errorf("Destinations = %v", opts.Destinations)
	}
	if !slices.Equal(opts.PullAuthDirs, []string{"/var/run/imgbuild/pull"}) {
		t.Errorf("PullAuthDirs = %v", opts.PullAuthDirs)
	}
	if !slices.Equal(opts.AuthDirs, []string{"/var/run/imgbuild/push"}) {
		t.Errorf("AuthDirs = %v", opts.AuthDirs)
	}
	if opts.OCILayout != tmp || opts.TerminationLog != filepath.Join(tmp, "term") {
		t.Errorf("paths = %q %q", opts.OCILayout, opts.TerminationLog)
	}
	if opts.MaxLayoutBytes != executor.DefaultMaxLayoutBytes {
		t.Errorf("MaxLayoutBytes = %d", opts.MaxLayoutBytes)
	}

	defaults, err := parsePush([]string{"--destination=a/b:c"})
	if err != nil {
		t.Fatalf("parsePush defaults failed: %v", err)
	}
	if defaults.OCILayout != executor.DefaultOCILayout || defaults.TerminationLog != executor.DefaultTerminationLog {
		t.Errorf("defaults = %q %q", defaults.OCILayout, defaults.TerminationLog)
	}
	if _, err := parsePush([]string{"--oci-layout=" + tmp}); err == nil {
		t.Errorf("expected error without --destination")
	}
}

func TestParseCloneContract(t *testing.T) {
	opts, err := parseClone([]string{
		"--url=https://git.example.com/org/repo.git",
		"--dest=/workspace/src",
		"--allow-host=git.example.com",
		"--allow-cidr=10.1.0.0/16",
	})
	if err != nil {
		t.Fatalf("parseClone failed: %v", err)
	}
	if opts.URL != "https://git.example.com/org/repo.git" || opts.Revision != "HEAD" || opts.Dest != "/workspace/src" {
		t.Errorf("clone options = %+v", opts)
	}
	if !slices.Equal(opts.AllowedHosts, []string{"git.example.com"}) || len(opts.AllowedCIDRs) != 1 {
		t.Errorf("network policy = %v %v", opts.AllowedHosts, opts.AllowedCIDRs)
	}
	for _, args := range [][]string{
		{"--dest=/x"},
		{"--url=https://a/b"},
		{"--url=https://a/b", "--dest=/x", "--allow-cidr=bad"},
	} {
		if _, err := parseClone(args); err == nil {
			t.Errorf("expected parseClone error for %v", args)
		}
	}
}

func TestRunRejectsUnknownSubcommand(t *testing.T) {
	if err := run(context.Background(), nil); err == nil {
		t.Errorf("expected error without subcommand")
	}
	if err := run(context.Background(), []string{"--context=/x"}); err == nil {
		t.Errorf("expected error for flags without subcommand")
	}
}

// TestRunBuildThenPushCLI drives the parsed build and push options like the
// build pod does. The test registry listens on loopback, which the network
// policy blocks outside tests, so the parsed push options get AllowLoopback.
func TestRunBuildThenPushCLI(t *testing.T) {
	srv := httptest.NewServer(registry.New())
	defer srv.Close()
	u, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatal(err)
	}

	tmp := t.TempDir()
	ctxDir := filepath.Join(tmp, "ctx")
	if err := os.MkdirAll(ctxDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ctxDir, "hello.txt"), []byte("cli-ok"), 0o644); err != nil {
		t.Fatal(err)
	}
	dfPath := filepath.Join(ctxDir, "Dockerfile")
	if err := os.WriteFile(dfPath, []byte("FROM scratch\nCOPY hello.txt /hello.txt\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	ociDir := filepath.Join(tmp, "oci")
	termLog := filepath.Join(tmp, "termination-log")
	ctx := context.Background()

	bo, err := parseBuild([]string{
		"--context=" + ctxDir,
		"--dockerfile=" + dfPath,
		"--oci-layout=" + ociDir,
		"--workdir=" + filepath.Join(tmp, "work"),
	})
	if err != nil {
		t.Fatal(err)
	}
	e, err := executor.New(bo)
	if err != nil {
		t.Fatal(err)
	}
	res, err := e.Build(ctx)
	if err != nil {
		t.Fatalf("build failed: %v", err)
	}

	po, err := parsePush([]string{
		"--oci-layout=" + ociDir,
		"--destination=" + u.Host + "/cli/app:v1",
		"--destination=" + u.Host + "/cli/app:latest",
		"--termination-log=" + termLog,
		"--insecure-registry=" + u.Host,
	})
	if err != nil {
		t.Fatal(err)
	}
	// The policy blocks loopback outside tests; the flags are otherwise identical.
	po.AllowLoopback = true
	if _, err := executor.Push(ctx, po); err != nil {
		t.Fatalf("push failed: %v", err)
	}
	data, err := os.ReadFile(termLog)
	if err != nil {
		t.Fatalf("read termination log: %v", err)
	}
	var termRes executor.TerminationResult
	if err := json.Unmarshal(data, &termRes); err != nil {
		t.Fatalf("unmarshal termination log %q: %v", string(data), err)
	}
	if termRes.Digest != res.Digest || termRes.SizeBytes <= 0 || termRes.LayerCount != 1 {
		t.Errorf("termination result = %+v, want digest=%s sizeBytes>0 layerCount=1", termRes, res.Digest)
	}

	// Without the test-only loopback exemption the CLI must refuse to push to loopback.
	err = run(ctx, []string{
		"push", "--oci-layout=" + ociDir, "--destination=" + u.Host + "/cli/app:v2",
		"--termination-log=" + filepath.Join(tmp, "term2"), "--insecure-registry=" + u.Host,
	})
	if err == nil {
		t.Errorf("expected push to a loopback registry to be blocked by the network policy")
	}
}
