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
	"io"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

// fakeGit records every invocation, one line of arguments and one of env.
func fakeGit(t *testing.T) (bin, logPath string) {
	t.Helper()
	dir := t.TempDir()
	logPath = filepath.Join(dir, "calls.log")
	bin = filepath.Join(dir, "git")
	script := "#!/bin/sh\n" +
		"for a in \"$@\"; do printf '%s\\037' \"$a\"; done >> '" + logPath + "'\n" +
		"printf '\\n' >> '" + logPath + "'\n" +
		"env | sort | tr '\\n' '\\037' >> '" + logPath + "'\n" +
		"printf '\\n' >> '" + logPath + "'\n"
	writeTestFile(t, bin, script, 0o755)
	return bin, logPath
}

func readGitCalls(t *testing.T, logPath string) (args, envs [][]string) {
	t.Helper()
	data, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSuffix(string(data), "\n"), "\n")
	for i := 0; i+1 < len(lines); i += 2 {
		args = append(args, strings.Split(strings.TrimSuffix(lines[i], "\x1f"), "\x1f"))
		envs = append(envs, strings.Split(strings.TrimSuffix(lines[i+1], "\x1f"), "\x1f"))
	}
	return args, envs
}

func TestCloneRunsPinnedShallowFetch(t *testing.T) {
	bin, logPath := fakeGit(t)
	t.Setenv("TMPDIR", "/tmp/clone-home")
	dest := filepath.Join(t.TempDir(), "src")
	err := Clone(context.Background(), CloneOptions{
		URL:           "https://127.0.0.1:8443/org/repo.git",
		Revision:      "v1.2.3",
		Dest:          dest,
		AllowLoopback: true,
		GitBin:        bin,
	})
	if err != nil {
		t.Fatalf("Clone: %v", err)
	}
	calls, envs := readGitCalls(t, logPath)
	if len(calls) != 3 {
		t.Fatalf("want 3 git invocations, got %d: %v", len(calls), calls)
	}
	wantCfg := []string{
		"-c", "http.curloptResolve=127.0.0.1:8443:127.0.0.1",
		"-c", "http.followRedirects=false",
		"-c", "protocol.allow=never",
		"-c", "protocol.https.allow=always",
		"-c", "core.hooksPath=/dev/null",
		"-c", "core.fsmonitor=false",
		"-c", "credential.helper=",
		"-c", "submodule.recurse=false",
		"-c", "safe.directory=*",
	}
	wantSteps := [][]string{
		{"init", "-q", dest},
		{"-C", dest, "fetch", "-q", "--depth", "1", "--no-recurse-submodules", "--",
			"https://127.0.0.1:8443/org/repo.git", "v1.2.3"},
		{"-C", dest, "checkout", "-q", "FETCH_HEAD"},
	}
	for i, call := range calls {
		want := append(slices.Clone(wantCfg), wantSteps[i]...)
		if !slices.Equal(call, want) {
			t.Errorf("git call %d =\n  %q\nwant\n  %q", i, call, want)
		}
		for _, kv := range []string{
			"GIT_TERMINAL_PROMPT=0", "GIT_ALLOW_PROTOCOL=https", "GIT_CONFIG_NOSYSTEM=1", "HOME=/tmp/clone-home",
		} {
			if !slices.Contains(envs[i], kv) {
				t.Errorf("git call %d env misses %s: %v", i, kv, envs[i])
			}
		}
	}
}

func TestCloneDefaultsRevisionToHEAD(t *testing.T) {
	bin, logPath := fakeGit(t)
	if err := Clone(context.Background(), CloneOptions{
		URL: "https://127.0.0.1/r.git", Dest: t.TempDir(), AllowLoopback: true, GitBin: bin,
	}); err != nil {
		t.Fatal(err)
	}
	calls, _ := readGitCalls(t, logPath)
	if fetch := calls[1]; fetch[len(fetch)-1] != "HEAD" || !slices.Contains(fetch, "http.curloptResolve=127.0.0.1:443:127.0.0.1") {
		t.Errorf("fetch = %q", fetch)
	}
}

func TestCloneRejectsUnsafeInput(t *testing.T) {
	bin, logPath := fakeGit(t)
	cases := map[string]CloneOptions{
		"http scheme":     {URL: "http://127.0.0.1/r.git"},
		"ssh scheme":      {URL: "ssh://git@127.0.0.1/r.git"},
		"file scheme":     {URL: "file:///etc"},
		"scp syntax":      {URL: "git@127.0.0.1:org/r.git"},
		"userinfo":        {URL: "https://user:token@127.0.0.1/r.git"},
		"username only":   {URL: "https://user@127.0.0.1/r.git"},
		"option revision": {URL: "https://127.0.0.1/r.git", Revision: "--upload-pack=evil"},
		"no dest":         {URL: "https://127.0.0.1/r.git", Dest: " "},
		"loopback denied": {URL: "https://127.0.0.1/r.git", Dest: "/x"},
	}
	for name, o := range cases {
		if o.Dest == "" {
			o.Dest = filepath.Join(t.TempDir(), "src")
		}
		o.GitBin = bin
		o.AllowLoopback = name != "loopback denied"
		if err := Clone(context.Background(), o); err == nil {
			t.Errorf("%s: expected Clone to fail", name)
		}
	}
	if _, err := os.Stat(logPath); !os.IsNotExist(err) {
		t.Errorf("git must not run for rejected input")
	}
}

func TestCloneCurlResolveIPv6(t *testing.T) {
	ct := &cloneTarget{host: "git.example.com", port: "443", ip: netip.MustParseAddr("2001:db8::1")}
	if got := ct.curlResolve(); got != "git.example.com:443:[2001:db8::1]" {
		t.Errorf("curlResolve = %q", got)
	}
	ct.ip = netip.MustParseAddr("192.0.2.7")
	if got := ct.curlResolve(); got != "git.example.com:443:192.0.2.7" {
		t.Errorf("curlResolve = %q", got)
	}
}

// TestCloneRetriesFailedFetch checks that a dropped connection during the
// fetch is retried and that the clone gives up after the configured attempts.
func TestCloneRetriesFailedFetch(t *testing.T) {
	for _, tc := range []struct {
		name     string
		failures int
		wantErr  bool
		wantRuns int
	}{
		{"recovers", 2, false, 5},
		{"gives up", 3, true, 4},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			count := filepath.Join(dir, "fetches")
			calls := filepath.Join(dir, "calls")
			bin := filepath.Join(dir, "git")
			// The fake git fails the first tc.failures fetches.
			writeTestFile(t, bin, "#!/bin/sh\n"+
				"echo x >> '"+calls+"'\n"+
				"case \" $* \" in *\" fetch \"*)\n"+
				"  echo x >> '"+count+"'\n"+
				"  [ \"$(wc -l < '"+count+"')\" -gt "+strconv.Itoa(tc.failures)+" ] || exit 128;;\n"+
				"esac\n", 0o755)
			err := Clone(context.Background(), CloneOptions{
				URL: "https://127.0.0.1:8443/org/repo.git", Dest: filepath.Join(dir, "src"),
				AllowLoopback: true, GitBin: bin, FetchAttempts: 3, FetchRetryDelay: time.Millisecond,
				Stderr: io.Discard,
			})
			if (err != nil) != tc.wantErr {
				t.Fatalf("Clone error = %v, want error %v", err, tc.wantErr)
			}
			data, rerr := os.ReadFile(calls)
			if rerr != nil {
				t.Fatal(rerr)
			}
			if got := strings.Count(string(data), "x"); got != tc.wantRuns {
				t.Fatalf("git ran %d times, want %d", got, tc.wantRuns)
			}
		})
	}
}

func TestCloneSubmoduleNameWithSpacesBlocksSSRF(t *testing.T) {
	dir := t.TempDir()
	dest := filepath.Join(dir, "src")
	calls := filepath.Join(dir, "calls")
	bin := filepath.Join(dir, "git")
	// Fake git creates .gitmodules on checkout and serves `git config --file .gitmodules --null ...`.
	script := "#!/bin/sh\n" +
		"echo \"$*\" >> '" + calls + "'\n" +
		"case \" $* \" in\n" +
		"  *\" checkout \"*)\n" +
		"    printf '[submodule \"foo bar\"]\\n\\tpath = sub\\n\\turl = https://169.254.169.254/latest/meta-data.git\\n' > '" + dest + "/.gitmodules'\n" +
		"    exit 0;;\n" +
		"  *\" --null --get-regexp \"*url*)\n" +
		"    printf 'submodule.foo bar.url\\nhttps://169.254.169.254/latest/meta-data.git\\0'\n" +
		"    exit 0;;\n" +
		"  *\" --null --get-regexp \"*path*)\n" +
		"    printf 'submodule.foo bar.path\\nsub\\0'\n" +
		"    exit 0;;\n" +
		"esac\n"
	writeTestFile(t, bin, script, 0o755)

	err := Clone(context.Background(), CloneOptions{
		URL:           "https://127.0.0.1:8443/org/repo.git",
		Dest:          dest,
		Submodules:    true,
		AllowLoopback: true,
		GitBin:        bin,
		Stderr:        io.Discard,
	})
	if err == nil {
		t.Fatal("expected submodule with space in name pointing at 169.254.169.254 to be blocked")
	}
	logged, _ := os.ReadFile(calls)
	if strings.Contains(string(logged), "submodule update") {
		t.Fatalf("git submodule update must not execute when submodule URL fails SSRF validation:\n%s", logged)
	}
}
