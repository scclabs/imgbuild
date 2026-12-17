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
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"slices"
	"strings"
)

const maxCapturedStderrBytes = 64 * 1024

// PRootExecSpec defines a single PRoot invocation for a Dockerfile RUN step.
type PRootExecSpec struct {
	PRootBin   string
	Rootfs     string
	UID        int
	GID        int
	WorkDir    string
	Command    []string
	Env        []string
	GuestEnv   []string
	ExtraBinds []string
	ExtraEnv   []string
	NoSeccomp  bool
	Stdin      io.Reader
	Stdout     io.Writer
	Stderr     io.Writer
}

// PRootRunner executes a PRoot command specification. Tests may supply a fake runner.
type PRootRunner interface {
	Run(ctx context.Context, spec PRootExecSpec) error
}

// PRootRunError wraps an execution failure together with captured stderr for diagnostics.
type PRootRunError struct {
	Err    error
	Stderr string
}

func (e *PRootRunError) Error() string {
	if e.Stderr != "" {
		return fmt.Sprintf("%v: %s", e.Err, strings.TrimSpace(e.Stderr))
	}
	return e.Err.Error()
}

func (e *PRootRunError) Unwrap() error {
	return e.Err
}

// DefaultPRootRunner launches the configured proot binary using os/exec.
type DefaultPRootRunner struct{}

// Run executes spec using the host proot binary and an isolated child environment.
// A refused command returns ErrOptionLikeCommand as a bare error before PRoot starts;
// every other failure is a *PRootRunError carrying captured stderr.
func (DefaultPRootRunner) Run(ctx context.Context, spec PRootExecSpec) error {
	args, err := BuildPRootArgs(spec)
	if err != nil {
		return err
	}
	cmd := exec.CommandContext(ctx, spec.PRootBin, args...)
	cmd.Env = slices.Clone(spec.Env)
	if spec.Stdin != nil {
		cmd.Stdin = spec.Stdin
	}
	if spec.Stdout != nil {
		cmd.Stdout = spec.Stdout
	}
	var errBuf limitedBuffer
	errBuf.limit = maxCapturedStderrBytes
	if spec.Stderr != nil {
		cmd.Stderr = io.MultiWriter(spec.Stderr, &errBuf)
	} else {
		cmd.Stderr = &errBuf
	}
	if err := cmd.Run(); err != nil {
		return &PRootRunError{Err: err, Stderr: errBuf.String()}
	}
	return nil
}

type limitedBuffer struct {
	buf   bytes.Buffer
	limit int
}

func (l *limitedBuffer) Write(p []byte) (int, error) {
	if l.buf.Len() < l.limit {
		remain := l.limit - l.buf.Len()
		if len(p) > remain {
			_, _ = l.buf.Write(p[:remain])
		} else {
			_, _ = l.buf.Write(p)
		}
	}
	return len(p), nil
}

func (l *limitedBuffer) String() string {
	return l.buf.String()
}

// ErrOptionLikeCommand reports a PRoot command whose first token would be parsed
// as a PRoot option instead of being executed.
var ErrOptionLikeCommand = errors.New("RUN/SHELL command must start with an executable path, not an option")

// BuildPRootArgs constructs the proot command-line arguments matching the runtime contract.
// It refuses commands that PRoot would parse as options: PRoot 5.4.0 stops option
// parsing only at the first token that does not start with '-' (verified: a dash
// token placed after the command reaches it as an argument) and rejects "--" as
// an unknown option ("proot error: unknown option '--'"), so there is no separator
// that could make such a command safe. Command[0] is the only command token that
// can land in an option position; every option imgbuild emits before it takes a
// value, so dash tokens further along can only be command arguments.
func BuildPRootArgs(spec PRootExecSpec) ([]string, error) {
	if len(spec.Command) > 0 && strings.HasPrefix(spec.Command[0], "-") {
		return nil, fmt.Errorf("%w: %q", ErrOptionLikeCommand, spec.Command[0])
	}
	workDir := spec.WorkDir
	if workDir == "" {
		workDir = "/"
	}
	args := make([]string, 0, 16+len(spec.Command))
	args = append(args, "-r", spec.Rootfs)
	if spec.UID == 0 && spec.GID == 0 {
		args = append(args, "-0")
	} else {
		args = append(args, "-i", fmt.Sprintf("%d:%d", spec.UID, spec.GID))
	}
	args = append(args,
		"-w", workDir,
		"-b", "/dev",
		"-b", "/proc",
		"-b", "/sys",
		"-b", "/etc/resolv.conf",
		"-b", "/etc/hosts",
	)
	for _, b := range spec.ExtraBinds {
		if strings.TrimSpace(b) != "" {
			args = append(args, "-b", b)
		}
	}
	cmd := spec.Command
	if len(spec.GuestEnv) > 0 && spec.Rootfs != "" {
		if envBin := resolveGuestEnvBinary(spec.Rootfs); envBin != "" {
			wrapped := make([]string, 0, 1+len(spec.GuestEnv)+len(cmd))
			wrapped = append(wrapped, envBin)
			wrapped = append(wrapped, spec.GuestEnv...)
			wrapped = append(wrapped, cmd...)
			cmd = wrapped
		}
	}
	args = append(args, cmd...)
	return args, nil
}

func resolveGuestEnvBinary(rootfs string) string {
	for _, cand := range []string{"usr/bin/env", "bin/env"} {
		if _, hostPath, err := ResolveInRootfs(rootfs, cand, true); err == nil {
			if info, serr := os.Stat(hostPath); serr == nil && info.Mode().IsRegular() {
				return "/" + cand
			}
		}
	}
	return ""
}

func isBlockedChildEnvKey(k string) bool {
	if k == "DOCKER_CONFIG" || strings.HasPrefix(k, "PROOT_") {
		return true
	}
	switch k {
	case "GCONV_PATH", "LOCPATH", "HOSTALIASES", "NLSPATH", "RES_OPTIONS":
		return true
	}
	return false
}

func isGuestOnlyLoaderEnvKey(k string) bool {
	return strings.HasPrefix(k, "LD_")
}

// BuildChildEnv constructs an isolated child environment containing ONLY image ENV,
// active stage ARGs, default PATH/HOME if missing, and PRoot's runtime knobs.
// Host secrets (DOCKER_CONFIG), arbitrary PROOT_* loader variables, and glibc
// host dynamic-linker variables (LD_*) are never passed in PRoot's own host env.
func BuildChildEnv(imageEnv []string, stageArgs map[string]string, homeDir string, noSeccomp bool) []string {
	env, _ := buildChildAndGuestEnv(imageEnv, stageArgs, nil, homeDir, noSeccomp)
	return env
}

func buildChildAndGuestEnv(
	imageEnv []string,
	stageArgs map[string]string,
	extraEnv []string,
	homeDir string,
	noSeccomp bool,
) (hostEnv, guestEnv []string) {
	hostEnv = make([]string, 0, len(imageEnv)+len(stageArgs)+len(extraEnv)+4)
	seen := make(map[string]bool, len(imageEnv)+len(stageArgs)+len(extraEnv)+4)

	addKV := func(k, kv string) {
		if k == "" || seen[k] || isBlockedChildEnvKey(k) {
			return
		}
		seen[k] = true
		if isGuestOnlyLoaderEnvKey(k) {
			// Pass safe LD_LIBRARY_PATH inside the guest rootfs only (never LD_PRELOAD/LD_AUDIT on host proot).
			if k == "LD_LIBRARY_PATH" {
				guestEnv = append(guestEnv, kv)
			}
			return
		}
		hostEnv = append(hostEnv, kv)
	}

	for _, kv := range imageEnv {
		if k, _, ok := strings.Cut(kv, "="); ok {
			addKV(k, kv)
		}
	}
	for _, k := range slices.Sorted(maps.Keys(stageArgs)) {
		addKV(k, k+"="+stageArgs[k])
	}
	for _, kv := range extraEnv {
		if k, _, ok := strings.Cut(kv, "="); ok {
			addKV(k, kv)
		}
	}

	if !seen["PATH"] {
		hostEnv = append(hostEnv, "PATH="+DefaultPATH)
	}
	if !seen["HOME"] && homeDir != "" {
		hostEnv = append(hostEnv, "HOME="+homeDir)
	}

	prootTmp := strings.TrimSpace(os.Getenv("PROOT_TMP_DIR"))
	if prootTmp == "" {
		prootTmp = strings.TrimSpace(os.Getenv("TMPDIR"))
	}
	if prootTmp == "" {
		prootTmp = "/tmp"
	}
	hostEnv = append(hostEnv, "PROOT_TMP_DIR="+prootTmp)

	if noSeccomp {
		hostEnv = append(hostEnv, "PROOT_NO_SECCOMP=1")
	}
	return hostEnv, guestEnv
}

// IsSeccompError reports whether a PRoot execution failure indicates seccomp/ptrace
// incompatibility from PRoot itself (such as Linux 5.15 + containerd RuntimeDefault seccomp),
// without falsely matching user commands that happen to mention "seccomp" in stderr.
func IsSeccompError(err error, stderr string) bool {
	if err == nil {
		return false
	}
	combined := strings.ToLower(err.Error() + "\n" + stderr)
	if strings.Contains(combined, "proot_no_seccomp") ||
		strings.Contains(combined, "bad system call") ||
		strings.Contains(combined, "sigsys") {
		return true
	}
	hasPRootPrefix := strings.Contains(combined, "proot error:") ||
		strings.Contains(combined, "proot warning:") ||
		strings.Contains(combined, "proot info:")
	if hasPRootPrefix && (strings.Contains(combined, "seccomp") ||
		strings.Contains(combined, "ptrace(") ||
		strings.Contains(combined, "operation not permitted") ||
		strings.Contains(combined, "function not implemented") ||
		strings.Contains(combined, "not permitted") ||
		strings.Contains(combined, "invalid argument") ||
		strings.Contains(combined, "killed") ||
		strings.Contains(combined, "segmentation fault")) {
		return true
	}
	return false
}

// PrepareBindTargets ensures /dev, /proc, /sys, /tmp, /etc/resolv.conf, and /etc/hosts
// exist as valid bind-mount targets inside rootfs (fixing missing files or dangling symlinks).
// The returned restore callback undoes any temporary placeholders after PRoot finishes.
func PrepareBindTargets(rootfs string) (func(), map[string]bool, error) {
	for _, dir := range []string{"dev", "proc", "sys", "etc"} {
		_, dirHost, err := ResolveInRootfs(rootfs, dir, false)
		if err != nil {
			return nil, nil, fmt.Errorf("resolve rootfs bind dir %q: %w", dir, err)
		}
		if err := os.MkdirAll(dirHost, defaultDirPerm); err != nil {
			return nil, nil, fmt.Errorf("create rootfs bind dir %q: %w", dir, err)
		}
	}
	_, tmpDir, err := ResolveInRootfs(rootfs, "tmp", false)
	if err != nil {
		return nil, nil, fmt.Errorf("resolve rootfs /tmp: %w", err)
	}
	if err := os.MkdirAll(tmpDir, 0o777); err != nil {
		return nil, nil, fmt.Errorf("create rootfs /tmp: %w", err)
	}

	excludeUnchanged := map[string]bool{
		"etc/resolv.conf": true,
		"etc/hosts":       true,
	}

	var restoreActions []func()
	for _, rel := range []string{"etc/resolv.conf", "etc/hosts"} {
		_, hostPath, rerr := ResolveInRootfs(rootfs, rel, false)
		if rerr != nil {
			runRestores(restoreActions)
			return nil, nil, rerr
		}
		info, err := os.Lstat(hostPath)
		if errors.Is(err, fs.ErrNotExist) {
			f, cerr := os.OpenFile(hostPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, defaultRegPerm)
			if cerr != nil {
				runRestores(restoreActions)
				return nil, nil, fmt.Errorf("create placeholder %q: %w", rel, cerr)
			}
			_ = f.Close()
			p := hostPath
			restoreActions = append(restoreActions, func() { _ = os.Remove(p) })
			continue
		}
		if err != nil {
			runRestores(restoreActions)
			return nil, nil, fmt.Errorf("stat bind target %q: %w", rel, err)
		}
		if info.Mode()&os.ModeSymlink != 0 {
			_, resolvedHost, rerr := ResolveInRootfs(rootfs, rel, true)
			if rerr == nil {
				if _, serr := os.Stat(resolvedHost); serr == nil {
					continue
				}
			}
			// Dangling symlink inside rootfs: swap with an empty regular file for the duration of PRoot.
			origTarget, rerr := os.Readlink(hostPath)
			if rerr != nil {
				continue
			}
			if remErr := os.Remove(hostPath); remErr != nil {
				continue
			}
			f, cerr := os.OpenFile(hostPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, defaultRegPerm)
			if cerr != nil {
				_ = os.Symlink(origTarget, hostPath)
				runRestores(restoreActions)
				return nil, nil, fmt.Errorf("replace dangling symlink %q: %w", rel, cerr)
			}
			_ = f.Close()
			p := hostPath
			tgt := origTarget
			mtime := info.ModTime()
			restoreActions = append(restoreActions, func() {
				_ = os.Remove(p)
				if os.Symlink(tgt, p) == nil {
					// Keep the original timestamp so an unchanged link is not part of the diff.
					restoreSymlinkTimes(p, mtime)
				}
			})
		}
	}

	return func() { runRestores(restoreActions) }, excludeUnchanged, nil
}

func runRestores(actions []func()) {
	for _, fn := range slices.Backward(actions) {
		fn()
	}
}

func executePRootWithFallback(
	ctx context.Context,
	runner PRootRunner,
	baseSpec PRootExecSpec,
	imageEnv []string,
	stageArgs map[string]string,
	homeDir string,
	noSeccompMode string,
	stickyNoSeccomp *bool,
	logger func(format string, args ...any),
) error {
	useNoSeccomp := resolveNoSeccomp(noSeccompMode, stickyNoSeccomp)
	spec := baseSpec
	spec.NoSeccomp = useNoSeccomp
	spec.Env, spec.GuestEnv = buildChildAndGuestEnv(imageEnv, stageArgs, baseSpec.ExtraEnv, homeDir, useNoSeccomp)

	err := runner.Run(ctx, spec)
	if err == nil {
		return nil
	}
	// The rejected command text is attacker-controlled, so a refusal must never be
	// re-classified as a seccomp failure and retried.
	if errors.Is(err, ErrOptionLikeCommand) {
		return err
	}
	if noSeccompMode != PRootNoSeccompAuto || useNoSeccomp {
		return err
	}
	stderr := ""
	if runErr, ok := errors.AsType[*PRootRunError](err); ok {
		stderr = runErr.Stderr
	}
	if !IsSeccompError(err, stderr) {
		return err
	}

	if stickyNoSeccomp != nil {
		*stickyNoSeccomp = true
	}
	if logger != nil {
		logger("PRoot seccomp check failed, falling back to PROOT_NO_SECCOMP=1")
	}
	retrySpec := baseSpec
	retrySpec.NoSeccomp = true
	retrySpec.Env, retrySpec.GuestEnv = buildChildAndGuestEnv(imageEnv, stageArgs, baseSpec.ExtraEnv, homeDir, true)
	return runner.Run(ctx, retrySpec)
}

func resolveNoSeccomp(mode string, sticky *bool) bool {
	switch mode {
	case PRootNoSeccompAlways:
		return true
	case PRootNoSeccompNever:
		return false
	default:
		if sticky != nil && *sticky {
			return true
		}
		v := strings.ToLower(strings.TrimSpace(os.Getenv("PROOT_NO_SECCOMP")))
		return v == "1" || v == "true" || v == "yes"
	}
}
