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
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/moby/buildkit/frontend/dockerfile/instructions"
)

func TestBuildPRootArgs(t *testing.T) {
	rootArgs, err := BuildPRootArgs(PRootExecSpec{
		Rootfs:  "/work/rootfs",
		UID:     0,
		GID:     0,
		WorkDir: "/app",
		Command: []string{"/bin/sh", "-c", "echo hi"},
	})
	if err != nil {
		t.Fatalf("BuildPRootArgs: %v", err)
	}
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

	userArgs, err := BuildPRootArgs(PRootExecSpec{
		Rootfs:  "/work/rootfs",
		UID:     1000,
		GID:     2000,
		WorkDir: "",
		Command: []string{"/usr/bin/id"},
	})
	if err != nil {
		t.Fatalf("BuildPRootArgs: %v", err)
	}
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

	args, err := BuildPRootArgs(PRootExecSpec{
		Rootfs:    "/work/rootfs",
		WorkDir:   "/",
		Command:   []string{"/bin/sh", "-c", "true"},
		ExtraEnv:  []string{"LD_PRELOAD=/skip.so"},
		NoSeccomp: false,
	})
	if err != nil {
		t.Fatalf("BuildPRootArgs: %v", err)
	}
	if slices.Contains(args, "LD_PRELOAD=/skip.so") {
		t.Fatalf("LD_PRELOAD must not be injected via ExtraEnv: %v", args)
	}
}

// PRoot 5.4.0 stops option parsing only at the first token that does not start
// with '-' and rejects "--" as an unknown option, so a RUN command whose first
// token starts with '-' would be executed as PRoot options (e.g. "-b /" bind
// mounts the executor root and exposes /var/run/imgbuild/pull/*.json).
func TestDefaultPRootRunnerRejectsOptionLikeCommand(t *testing.T) {
	tmp := t.TempDir()
	marker := filepath.Join(tmp, "proot-invoked")
	script := filepath.Join(tmp, "fake-proot.sh")
	writeTestFile(t, script, "#!/bin/sh\n: > \""+marker+"\"\nexit 0\n", 0o755)

	err := DefaultPRootRunner{}.Run(context.Background(), PRootExecSpec{
		PRootBin: script,
		Rootfs:   "/work/rootfs",
		UID:      1000,
		GID:      1000,
		Command:  []string{"-b", "/:/mnt", "/bin/sh", "-c", "cat /mnt/var/run/imgbuild/pull/000-secret.json"},
	})
	if err == nil {
		t.Fatalf("expected a RUN command starting with '-' to be refused, got nil error")
	}
	if !errors.Is(err, ErrOptionLikeCommand) {
		t.Errorf("expected ErrOptionLikeCommand, got %v", err)
	}
	if _, statErr := os.Stat(marker); statErr == nil {
		t.Fatalf("PRoot must not be launched for an option-like RUN command, err=%v", err)
	}
}

// The same guard must hold for the exec-form and shell-form command lines the
// executor actually assembles, including a Dockerfile SHELL directive.
func TestBuildPRootArgsRefusesOptionLikeCommands(t *testing.T) {
	for _, tc := range []struct {
		name    string
		command []string
	}{
		{"exec form bind injection", []string{"-b", "/:/mnt", "/bin/sh", "-c", "cat /mnt/var/run/imgbuild/pull/000-secret.json"}},
		{"bare separator", []string{"--", "/bin/sh", "-c", "true"}},
		{"identity switch", []string{"-0", "/bin/sh"}},
		{"verbose flag", []string{"-v", "3", "/bin/sh"}},
		{"bare dash", []string{"-"}},
		{"dash with empty payload", []string{"-", ""}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			args, err := BuildPRootArgs(PRootExecSpec{Rootfs: "/work/rootfs", UID: 1000, GID: 1000, Command: tc.command})
			if !errors.Is(err, ErrOptionLikeCommand) {
				t.Fatalf("expected ErrOptionLikeCommand for %v, got args=%v err=%v", tc.command, args, err)
			}
			if args != nil {
				t.Errorf("expected no args on refusal, got %v", args)
			}
		})
	}

	// Shell form: the executor prepends SHELL to the RUN line, so a dash-prefixed
	// SHELL["-b", "/:/mnt", "/bin/sh", "-c"] lands as the first PRoot token too.
	shellInjected := resolveCmdLine(
		[]string{"-b", "/:/mnt", "/bin/sh", "-c"},
		instructions.ShellDependantCmdLine{PrependShell: true, CmdLine: []string{"cat /mnt/var/run/imgbuild/pull/000-secret.json"}},
	)
	if _, err := BuildPRootArgs(PRootExecSpec{Rootfs: "/work/rootfs", UID: 1000, GID: 1000, Command: shellInjected}); !errors.Is(err, ErrOptionLikeCommand) {
		t.Fatalf("expected dash-prefixed SHELL to be refused, got %v (command=%v)", err, shellInjected)
	}

	// Dash tokens after the first one are data, not options: /bin/sh -c "..." must stay allowed.
	allowed, err := BuildPRootArgs(PRootExecSpec{Rootfs: "/work/rootfs", UID: 1000, GID: 1000, Command: []string{"/bin/sh", "-c", "echo -x -v"}})
	if err != nil {
		t.Fatalf("ordinary shell-form RUN must stay allowed: %v", err)
	}
	if !slices.Contains(allowed, "echo -x -v") {
		t.Errorf("unexpected args: %v", allowed)
	}
}

// A refusal must not be re-classified as a seccomp failure: the rejected token is
// attacker-controlled, so a retry would re-run PRoot with PROOT_NO_SECCOMP=1.
func TestExecutePRootDoesNotRetryRefusedCommand(t *testing.T) {
	runner := &stubPRootRunner{
		fn: func(_ int, _ PRootExecSpec) error {
			return &PRootRunError{
				Err:    fmt.Errorf("%w: %q", ErrOptionLikeCommand, "-b"),
				Stderr: "proot error: ptrace(TRACEME): Operation not permitted\nTo workaround it, set PROOT_NO_SECCOMP=1",
			}
		},
	}

	sticky := false
	err := executePRootWithFallback(
		context.Background(),
		runner,
		PRootExecSpec{PRootBin: "proot", Rootfs: "/r", Command: []string{"-b", "/:/mnt", "/bin/sh"}},
		nil, nil, "/root", PRootNoSeccompAuto, &sticky, nil,
	)
	if !errors.Is(err, ErrOptionLikeCommand) {
		t.Fatalf("expected ErrOptionLikeCommand, got %v", err)
	}
	if len(runner.calls) != 1 {
		t.Errorf("expected 1 PRoot call (no seccomp retry), got %d", len(runner.calls))
	}
	if sticky {
		t.Errorf("refusal must not mark the build as needing PROOT_NO_SECCOMP=1")
	}
}

// Production shape of the same guarantee: DefaultPRootRunner surfaces the refusal
// as a bare ErrOptionLikeCommand (not a *PRootRunError, so no stderr classification
// can see it), PRoot is never launched, and no seccomp retry follows.
func TestExecutePRootFallbackRefusesBeforeLaunchingPRoot(t *testing.T) {
	tmp := t.TempDir()
	marker := filepath.Join(tmp, "proot-invoked")
	script := filepath.Join(tmp, "fake-proot.sh")
	writeTestFile(t, script, "#!/bin/sh\n: > \""+marker+"\"\necho 'proot error: ptrace(TRACEME): Operation not permitted\nTo workaround it, set PROOT_NO_SECCOMP=1' >&2\nexit 1\n", 0o755)

	sticky := false
	err := executePRootWithFallback(
		context.Background(),
		DefaultPRootRunner{},
		PRootExecSpec{
			PRootBin: script,
			Rootfs:   "/work/rootfs",
			UID:      1000,
			GID:      1000,
			Command:  []string{"-b", "/:/mnt", "/bin/sh", "-c", "cat /mnt/var/run/imgbuild/pull/000-secret.json"},
		},
		nil, nil, "/root", PRootNoSeccompAuto, &sticky, nil,
	)
	if !errors.Is(err, ErrOptionLikeCommand) {
		t.Fatalf("expected ErrOptionLikeCommand, got %v", err)
	}
	if runErr, ok := errors.AsType[*PRootRunError](err); ok {
		t.Errorf("refusal must not be reported as a PRootRunError (stderr would be classified): %v", runErr)
	}
	if _, statErr := os.Stat(marker); statErr == nil {
		t.Fatalf("PRoot must not run for a refused command, err=%v", err)
	}
	if sticky {
		t.Errorf("refusal must not mark the build as needing PROOT_NO_SECCOMP=1")
	}
}
