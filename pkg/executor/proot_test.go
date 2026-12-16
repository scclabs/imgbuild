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
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestBuildPRootArgs(t *testing.T) {
	rootArgs := BuildPRootArgs(PRootExecSpec{
		Rootfs:  "/work/rootfs",
		UID:     0,
		GID:     0,
		WorkDir: "/app",
		Command: []string{"/bin/sh", "-c", "echo hi"},
	})
	wantRoot := []string{
		"-r", "/work/rootfs",
		"-0",
		"-w", "/app",
		"-b", "/dev",
		"-b", "/proc",
		"-b", "/sys",
		"-b", "/etc/resolv.conf",
		"-b", "/etc/hosts",
		"/bin/sh", "-c", "echo hi",
	}
	if !slices.Equal(rootArgs, wantRoot) {
		t.Errorf("root args = %v, want %v", rootArgs, wantRoot)
	}

	userArgs := BuildPRootArgs(PRootExecSpec{
		Rootfs:  "/work/rootfs",
		UID:     1000,
		GID:     2000,
		WorkDir: "",
		Command: []string{"/usr/bin/id"},
	})
	wantUser := []string{
		"-r", "/work/rootfs",
		"-i", "1000:2000",
		"-w", "/",
		"-b", "/dev",
		"-b", "/proc",
		"-b", "/sys",
		"-b", "/etc/resolv.conf",
		"-b", "/etc/hosts",
		"/usr/bin/id",
	}
	if !slices.Equal(userArgs, wantUser) {
		t.Errorf("user args = %v, want %v", userArgs, wantUser)
	}
}

func TestBuildChildEnvIsolatesHostSecrets(t *testing.T) {
	t.Setenv("DOCKER_CONFIG", "/var/run/imgbuild/docker")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "super-secret")
	t.Setenv("PROOT_TMP_DIR", "/tmp/proot")

	childEnv := BuildChildEnv(
		[]string{"APP_ENV=prod", "SHARED=from-env"},
		map[string]string{"BUILD_VER": "1.2.3", "SHARED": "from-arg"},
		"/home/app",
		true,
	)

	envMap := make(map[string]string, len(childEnv))
	for _, kv := range childEnv {
		k, v, ok := strings.Cut(kv, "=")
		if ok {
			envMap[k] = v
		}
	}

	if _, leaked := envMap["DOCKER_CONFIG"]; leaked {
		t.Errorf("DOCKER_CONFIG leaked into child env: %v", childEnv)
	}
	if _, leaked := envMap["AWS_SECRET_ACCESS_KEY"]; leaked {
		t.Errorf("host secret leaked into child env: %v", childEnv)
	}
	if envMap["APP_ENV"] != "prod" {
		t.Errorf("expected APP_ENV=prod, got %q", envMap["APP_ENV"])
	}
	if envMap["BUILD_VER"] != "1.2.3" {
		t.Errorf("expected BUILD_VER=1.2.3, got %q", envMap["BUILD_VER"])
	}
	if envMap["SHARED"] != "from-env" {
		t.Errorf("expected ENV to take precedence over ARG, got %q", envMap["SHARED"])
	}
	if envMap["PATH"] != DefaultPATH {
		t.Errorf("expected default PATH %q, got %q", DefaultPATH, envMap["PATH"])
	}
	if envMap["HOME"] != "/home/app" {
		t.Errorf("expected HOME=/home/app, got %q", envMap["HOME"])
	}
	if envMap["PROOT_TMP_DIR"] != "/tmp/proot" {
		t.Errorf("expected PROOT_TMP_DIR=/tmp/proot, got %q", envMap["PROOT_TMP_DIR"])
	}
	if envMap["PROOT_NO_SECCOMP"] != "1" {
		t.Errorf("expected PROOT_NO_SECCOMP=1, got %q", envMap["PROOT_NO_SECCOMP"])
	}
}

func TestPrepareBindTargetsHandlesMissingAndDanglingSymlink(t *testing.T) {
	rootfs := t.TempDir()
	if err := os.MkdirAll(filepath.Join(rootfs, "etc"), 0o755); err != nil {
		t.Fatal(err)
	}
	resolvPath := filepath.Join(rootfs, "etc/resolv.conf")
	danglingTarget := "/run/systemd/resolve/stub-resolv.conf"
	if err := os.Symlink(danglingTarget, resolvPath); err != nil {
		t.Fatal(err)
	}

	restore, exclude, err := PrepareBindTargets(rootfs)
	if err != nil {
		t.Fatalf("PrepareBindTargets: %v", err)
	}
	if !exclude["etc/resolv.conf"] || !exclude["etc/hosts"] {
		t.Errorf("expected etc/resolv.conf and etc/hosts excluded, got %v", exclude)
	}

	// During PRoot execution, both targets must be regular files (no dangling symlink).
	info, err := os.Lstat(resolvPath)
	if err != nil || info.Mode()&os.ModeSymlink != 0 {
		t.Errorf("expected regular placeholder file for dangling resolv.conf, mode=%v err=%v", info.Mode(), err)
	}
	hostsPath := filepath.Join(rootfs, "etc/hosts")
	if _, err := os.Stat(hostsPath); err != nil {
		t.Errorf("expected placeholder etc/hosts to exist, err=%v", err)
	}

	restore()

	// Original dangling symlink restored and temporary etc/hosts removed.
	restoredTarget, err := os.Readlink(resolvPath)
	if err != nil || restoredTarget != danglingTarget {
		t.Errorf("expected dangling symlink %q restored, got %q err=%v", danglingTarget, restoredTarget, err)
	}
	if _, err := os.Lstat(hostsPath); !os.IsNotExist(err) {
		t.Errorf("expected temporary etc/hosts removed after restore, err=%v", err)
	}
}

type stubPRootRunner struct {
	calls []PRootExecSpec
	fn    func(call int, spec PRootExecSpec) error
}

func (s *stubPRootRunner) Run(_ context.Context, spec PRootExecSpec) error {
	s.calls = append(s.calls, spec)
	return s.fn(len(s.calls), spec)
}

func TestExecutePRootSeccompAutoFallback(t *testing.T) {
	t.Setenv("PROOT_NO_SECCOMP", "")

	runner := &stubPRootRunner{
		fn: func(call int, spec PRootExecSpec) error {
			if call == 1 && !spec.NoSeccomp {
				return &PRootRunError{
					Err:    errors.New("exit status 1"),
					Stderr: "proot error: ptrace(TRACEME): Operation not permitted\nTo workaround it, set PROOT_NO_SECCOMP=1",
				}
			}
			return nil
		},
	}

	sticky := false
	err := executePRootWithFallback(
		context.Background(),
		runner,
		PRootExecSpec{PRootBin: "proot", Rootfs: "/r", Command: []string{"/bin/sh", "-c", "true"}},
		nil, nil, "/root", PRootNoSeccompAuto, &sticky, nil,
	)
	if err != nil {
		t.Fatalf("expected auto fallback to succeed, got %v", err)
	}
	if !sticky {
		t.Errorf("expected stickyNoSeccomp to become true")
	}
	if len(runner.calls) != 2 {
		t.Fatalf("expected 2 PRoot calls (initial + retry), got %d", len(runner.calls))
	}
	if runner.calls[0].NoSeccomp || !runner.calls[1].NoSeccomp {
		t.Errorf("unexpected NoSeccomp sequence: %v, %v", runner.calls[0].NoSeccomp, runner.calls[1].NoSeccomp)
	}
	if !slices.Contains(runner.calls[1].Env, "PROOT_NO_SECCOMP=1") {
		t.Errorf("expected PROOT_NO_SECCOMP=1 in retry env: %v", runner.calls[1].Env)
	}

	// Second RUN should immediately use PROOT_NO_SECCOMP=1 without probing again.
	err = executePRootWithFallback(
		context.Background(),
		runner,
		PRootExecSpec{PRootBin: "proot", Rootfs: "/r", Command: []string{"/bin/sh", "-c", "echo ok"}},
		nil, nil, "/root", PRootNoSeccompAuto, &sticky, nil,
	)
	if err != nil || len(runner.calls) != 3 || !runner.calls[2].NoSeccomp {
		t.Errorf("expected sticky NoSeccomp on subsequent RUN, calls=%d err=%v", len(runner.calls), err)
	}
}

func TestIsSeccompErrorDoesNotMatchNormalFailure(t *testing.T) {
	normalErr := errors.New("exit status 1")
	if IsSeccompError(normalErr, "cat: /var/run/imgbuild/docker/config.json: No such file or directory") {
		t.Errorf("normal file-not-found exit must not be misclassified as seccomp error")
	}
	if !IsSeccompError(normalErr, "proot error: ptrace(TRACEME): Operation not permitted") {
		t.Errorf("expected proot ptrace error to be classified as seccomp error")
	}
	if IsSeccompError(normalErr, "checking kernel seccomp support... failed") {
		t.Errorf("user output mentioning 'seccomp' without proot prefix must not trigger retry")
	}
}

func TestBuildChildEnvBlocksHostDynamicLinkerAndPRootInjection(t *testing.T) {
	childEnv := BuildChildEnv(
		[]string{
			"LD_PRELOAD=/evil.so",
			"LD_AUDIT=/evil_audit.so",
			"LD_LIBRARY_PATH=/usr/local/nvidia/lib64",
			"PROOT_LOADER=/evil_loader",
			"PROOT_TMP_DIR=/evil_tmp",
			"GCONV_PATH=/evil_gconv",
		},
		map[string]string{
			"LD_DEBUG": "all",
		},
		"/root",
		false,
	)
	for _, kv := range childEnv {
		k, v, _ := strings.Cut(kv, "=")
		switch k {
		case "LD_PRELOAD", "LD_AUDIT", "LD_LIBRARY_PATH", "LD_DEBUG", "PROOT_LOADER", "GCONV_PATH":
			t.Fatalf("unsafe variable %q leaked into host proot process env: %v", k, childEnv)
		case "PROOT_TMP_DIR":
			if v == "/evil_tmp" {
				t.Fatalf("user-supplied PROOT_TMP_DIR=/evil_tmp overrode trusted host temp dir: %v", childEnv)
			}
		}
	}

	args := BuildPRootArgs(PRootExecSpec{
		Rootfs:    "/work/rootfs",
		WorkDir:   "/",
		Command:   []string{"/bin/sh", "-c", "true"},
		ExtraEnv:  []string{"LD_PRELOAD=/skip.so"},
		NoSeccomp: false,
	})
	if slices.Contains(args, "LD_PRELOAD=/skip.so") {
		t.Fatalf("LD_PRELOAD must not be injected via ExtraEnv: %v", args)
	}
}
