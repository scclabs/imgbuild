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
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/google/go-containerregistry/pkg/registry"

	"github.com/scclabs/imgbuild/pkg/executor"
)

func TestParseArgsContract(t *testing.T) {
	tmp := t.TempDir()
	ctxDir := filepath.Join(tmp, "ctx")
	dfPath := filepath.Join(tmp, "Dockerfile")
	workDir := filepath.Join(tmp, "work")
	termLog := filepath.Join(tmp, "term.log")

	opts, err := parseArgs([]string{
		"--context=" + ctxDir,
		"--dockerfile=" + dfPath,
		"--destination=reg.example.com/ns/app:v1",
		"--destination=reg.example.com/ns/app:latest",
		"--workdir=" + workDir,
		"--termination-log=" + termLog,
		"--registry-insecure",
		"--registry-mirror=docker.io=mirror.example.com/docker.io",
		"--registry-mirror=ghcr.io=mirror.example.com/ghcr.io",
		"--proot-bin=/usr/bin/proot",
		"--proot-no-seccomp",
	})
	if err != nil {
		t.Fatalf("parseArgs failed: %v", err)
	}
	if opts.ContextDir != ctxDir || opts.DockerfilePath != dfPath {
		t.Errorf("unexpected paths: ctx=%s df=%s", opts.ContextDir, opts.DockerfilePath)
	}
	wantDests := []string{"reg.example.com/ns/app:v1", "reg.example.com/ns/app:latest"}
	if !slices.Equal(opts.Destinations, wantDests) {
		t.Errorf("Destinations = %v, want %v", opts.Destinations, wantDests)
	}
	if opts.WorkDir != workDir || opts.TerminationLog != termLog {
		t.Errorf("workdir=%s term=%s", opts.WorkDir, opts.TerminationLog)
	}
	if !opts.RegistryInsecure {
		t.Errorf("expected RegistryInsecure=true")
	}
	if opts.RegistryMirrors["docker.io"] != "mirror.example.com/docker.io" ||
		opts.RegistryMirrors["ghcr.io"] != "mirror.example.com/ghcr.io" {
		t.Errorf("RegistryMirrors = %v", opts.RegistryMirrors)
	}
	if opts.PRootBin != "/usr/bin/proot" {
		t.Errorf("PRootBin = %q", opts.PRootBin)
	}
	if opts.PRootNoSeccomp != executor.PRootNoSeccompAlways {
		t.Errorf("PRootNoSeccomp = %q, want %q", opts.PRootNoSeccomp, executor.PRootNoSeccompAlways)
	}
}

func TestParseArgsDefaultsAndValidation(t *testing.T) {
	tmp := t.TempDir()
	opts, err := parseArgs([]string{
		"--context=" + tmp,
		"--dockerfile=" + filepath.Join(tmp, "Dockerfile"),
		"--destination=reg.example.com/ns/app:v1",
	})
	if err != nil {
		t.Fatalf("parseArgs defaults failed: %v", err)
	}
	if opts.WorkDir != executor.DefaultWorkDir {
		t.Errorf("WorkDir = %q, want %q", opts.WorkDir, executor.DefaultWorkDir)
	}
	if opts.TerminationLog != executor.DefaultTerminationLog {
		t.Errorf("TerminationLog = %q, want %q", opts.TerminationLog, executor.DefaultTerminationLog)
	}
	if opts.PRootBin != executor.DefaultPRootBin {
		t.Errorf("PRootBin = %q, want %q", opts.PRootBin, executor.DefaultPRootBin)
	}
	if opts.PRootNoSeccomp != executor.PRootNoSeccompAuto {
		t.Errorf("PRootNoSeccomp = %q, want %q", opts.PRootNoSeccomp, executor.PRootNoSeccompAuto)
	}

	cases := [][]string{
		{"--dockerfile=/df", "--destination=a/b:c"},
		{"--context=/ctx", "--destination=a/b:c"},
		{"--context=/ctx", "--dockerfile=/df"},
		{"--context=/ctx", "--dockerfile=/df", "--destination=a/b:c", "--registry-mirror=bad"},
	}
	for _, args := range cases {
		if _, err := parseArgs(args); err == nil {
			t.Errorf("expected parseArgs error for %v", args)
		}
	}
}

func TestRunEndToEndCLI(t *testing.T) {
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
	termLog := filepath.Join(tmp, "termination-log")

	err = run(context.Background(), []string{
		"--context=" + ctxDir,
		"--dockerfile=" + dfPath,
		"--destination=" + u.Host + "/cli/app:v1",
		"--workdir=" + filepath.Join(tmp, "work"),
		"--termination-log=" + termLog,
		"--registry-insecure",
	})
	if err != nil {
		t.Fatalf("run failed: %v", err)
	}
	data, err := os.ReadFile(termLog)
	if err != nil {
		t.Fatalf("read termination log: %v", err)
	}
	if !strings.HasPrefix(string(data), "sha256:") || !strings.HasSuffix(string(data), "\n") {
		t.Errorf("unexpected termination log contents: %q", string(data))
	}
}
