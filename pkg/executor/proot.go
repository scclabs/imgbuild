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
	ExtraBinds []string
	ExtraEnv   []string
	NoSeccomp  bool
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
func (DefaultPRootRunner) Run(ctx context.Context, spec PRootExecSpec) error {
	args := BuildPRootArgs(spec)
	cmd := exec.CommandContext(ctx, spec.PRootBin, args...)
	cmd.Env = slices.Clone(spec.Env)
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

// BuildPRootArgs constructs the proot command-line arguments matching the runtime contract.
func BuildPRootArgs(spec PRootExecSpec) []string {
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
	args = append(args, spec.Command...)
	return args
}

func isBlockedChildEnvKey(k string) bool {
	return k == "DOCKER_CONFIG" || k == "PROOT_NO_SECCOMP" || k == "PROOT_TMP_DIR"
}

// BuildChildEnv constructs an isolated child environment containing ONLY image ENV,
// active stage ARGs, default PATH/HOME if missing, and PRoot's runtime knobs.
// Host secrets such as DOCKER_CONFIG are never inherited.
func BuildChildEnv(imageEnv []string, stageArgs map[string]string, homeDir string, noSeccomp bool) []string {
	env := make([]string, 0, len(imageEnv)+len(stageArgs)+4)
	seen := make(map[string]bool, len(imageEnv)+len(stageArgs)+4)

	for _, kv := range imageEnv {
		k, _, ok := strings.Cut(kv, "=")
		if !ok || k == "" {
			continue
		}
		if isBlockedChildEnvKey(k) {
			continue
		}
		seen[k] = true
		env = append(env, kv)
	}

	for _, k := range slices.Sorted(maps.Keys(stageArgs)) {
		if seen[k] || isBlockedChildEnvKey(k) {
			continue
		}
		seen[k] = true
		env = append(env, k+"="+stageArgs[k])
	}

	if !seen["PATH"] {
		env = append(env, "PATH="+DefaultPATH)
	}
	if !seen["HOME"] && homeDir != "" {
		env = append(env, "HOME="+homeDir)
	}

	prootTmp := strings.TrimSpace(os.Getenv("PROOT_TMP_DIR"))
	if prootTmp == "" {
		prootTmp = strings.TrimSpace(os.Getenv("TMPDIR"))
	}
	if prootTmp == "" {
		prootTmp = "/tmp"
	}
	env = append(env, "PROOT_TMP_DIR="+prootTmp)

	if noSeccomp {
		env = append(env, "PROOT_NO_SECCOMP=1")
	}
	return env
}

// IsSeccompError reports whether a PRoot execution failure indicates seccomp/ptrace
// incompatibility (such as Linux 5.15 + containerd RuntimeDefault seccomp).
func IsSeccompError(err error, stderr string) bool {
	if err == nil {
		return false
	}
	combined := strings.ToLower(err.Error() + "\n" + stderr)
	if strings.Contains(combined, "proot_no_seccomp") ||
		strings.Contains(combined, "seccomp") ||
		strings.Contains(combined, "ptrace(") ||
		strings.Contains(combined, "bad system call") ||
		strings.Contains(combined, "sigsys") {
		return true
	}
	if strings.Contains(combined, "proot error:") && (strings.Contains(combined, "operation not permitted") ||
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
	spec.Env = mergeExtraEnv(BuildChildEnv(imageEnv, stageArgs, homeDir, useNoSeccomp), baseSpec.ExtraEnv)

	err := runner.Run(ctx, spec)
	if err == nil {
		return nil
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
	retrySpec.Env = mergeExtraEnv(BuildChildEnv(imageEnv, stageArgs, homeDir, true), baseSpec.ExtraEnv)
	return runner.Run(ctx, retrySpec)
}

func mergeExtraEnv(base, extra []string) []string {
	if len(extra) == 0 {
		return base
	}
	seen := make(map[string]bool, len(base))
	for _, kv := range base {
		if k, _, ok := strings.Cut(kv, "="); ok {
			seen[k] = true
		}
	}
	out := slices.Clone(base)
	for _, kv := range extra {
		k, _, ok := strings.Cut(kv, "=")
		if !ok || k == "" || isBlockedChildEnvKey(k) {
			continue
		}
		if !seen[k] {
			seen[k] = true
			out = append(out, kv)
		}
	}
	return out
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
