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
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"github.com/moby/buildkit/frontend/dockerfile/instructions"
)

const containerCABundlePath = "/etc/ssl/certs/imgbuild-ca.crt"

// preparedRunMounts holds PRoot extra bind args, extra env vars, diff exclusion
// paths, and a cleanup callback for a single RUN invocation.
type preparedRunMounts struct {
	binds   []string
	env     []string
	exclude map[string]bool
	cleanup func()
}

// prepareRunMounts sets up PRoot bind mounts for RUN --mount=type=cache/secret/bind
// plus optional custom CA bundle and HTTP/HTTPS proxy environment variables.
// Mounted targets are always cleaned up and excluded from the layer diff.
func (s *buildSession) prepareRunMounts(
	ctx context.Context,
	st *stageState,
	cmd *instructions.RunCommand,
) (*preparedRunMounts, error) {
	res := &preparedRunMounts{
		exclude: map[string]bool{},
	}
	var actions []func()
	res.cleanup = func() { runRestores(actions) }

	// Propagate operator-configured proxy settings into RUN sub-processes.
	if p := strings.TrimSpace(s.exec.opts.HTTPProxy); p != "" {
		res.env = append(res.env, "HTTP_PROXY="+p, "http_proxy="+p)
	}
	if p := strings.TrimSpace(s.exec.opts.HTTPSProxy); p != "" {
		res.env = append(res.env, "HTTPS_PROXY="+p, "https_proxy="+p)
	}
	if p := strings.TrimSpace(s.exec.opts.NoProxy); p != "" {
		res.env = append(res.env, "NO_PROXY="+p, "no_proxy="+p)
	}
	// Inject platform-managed build-time-only environment variables (e.g. PyPI/HF mirrors).
	// Image ENV and stage ARGs take precedence via mergeExtraEnv, and blocked keys are skipped.
	for _, k := range slices.Sorted(maps.Keys(s.exec.opts.RunEnv)) {
		if k == "" || isBlockedChildEnvKey(k) {
			continue
		}
		res.env = append(res.env, k+"="+s.exec.opts.RunEnv[k])
	}

	// Bind custom CA bundle (merged with system roots so public HTTPS keeps working) into rootfs.
	if ca := strings.TrimSpace(s.exec.opts.CAFile); ca != "" {
		if info, err := os.Stat(ca); err == nil && info.Mode().IsRegular() {
			combinedCA, cleanupCA, cerr := buildCombinedCABundle(st.rootfs, ca, s.exec.opts.WorkDir)
			if cerr != nil {
				res.cleanup()
				return nil, fmt.Errorf("prepare combined CA bundle: %w", cerr)
			}
			if cleanupCA != nil {
				actions = append(actions, cleanupCA)
			}
			rel, restore, berr := ensureBindFileTarget(st.rootfs, containerCABundlePath)
			if berr != nil {
				res.cleanup()
				return nil, fmt.Errorf("prepare CA bind target: %w", berr)
			}
			if restore != nil {
				actions = append(actions, restore)
			}
			res.exclude[rel] = true
			res.binds = append(res.binds, combinedCA+":"+containerCABundlePath)
			res.env = append(res.env,
				"SSL_CERT_FILE="+containerCABundlePath,
				"GIT_SSL_CAINFO="+containerCABundlePath,
				"NODE_EXTRA_CA_CERTS="+containerCABundlePath,
				"REQUESTS_CA_BUNDLE="+containerCABundlePath,
			)
		}
	}

	mounts := instructions.GetMounts(cmd)
	for _, m := range mounts {
		switch m.Type {
		case instructions.MountTypeCache:
			if err := s.prepareCacheMount(st, m, res, &actions); err != nil {
				res.cleanup()
				return nil, err
			}
		case instructions.MountTypeSecret:
			if err := s.prepareSecretMount(st, m, res, &actions); err != nil {
				res.cleanup()
				return nil, err
			}
		case instructions.MountTypeBind:
			if err := s.prepareBindMount(ctx, st, m, res, &actions); err != nil {
				res.cleanup()
				return nil, err
			}
		default:
			res.cleanup()
			return nil, fmt.Errorf("unsupported RUN --mount type %q", m.Type)
		}
	}
	return res, nil
}

func (s *buildSession) prepareCacheMount(
	st *stageState,
	m *instructions.Mount,
	res *preparedRunMounts,
	actions *[]func(),
) error {
	target := cleanMountTarget(m.Target)
	if target == "" {
		return fmt.Errorf("RUN --mount=type=cache requires target")
	}
	cacheBase := filepath.Join(s.exec.opts.WorkDir, "mounts")
	if strings.TrimSpace(s.exec.opts.CacheDir) != "" {
		cacheBase = filepath.Join(s.exec.opts.CacheDir, "mounts")
	}
	key := m.CacheID
	if key == "" {
		key = target
	}
	sum := sha256.Sum256([]byte(key))
	hostDir := filepath.Join(cacheBase, hex.EncodeToString(sum[:16]))
	if err := os.MkdirAll(hostDir, defaultDirPerm); err != nil {
		return fmt.Errorf("create cache mount dir %q: %w", hostDir, err)
	}
	rel, restore, err := ensureBindDirTarget(st.rootfs, target)
	if err != nil {
		return fmt.Errorf("prepare cache mount target %q: %w", target, err)
	}
	if restore != nil {
		*actions = append(*actions, restore)
	}
	res.exclude[rel] = true
	res.binds = append(res.binds, hostDir+":"+target)
	return nil
}

func (s *buildSession) prepareSecretMount(
	st *stageState,
	m *instructions.Mount,
	res *preparedRunMounts,
	actions *[]func(),
) error {
	id := strings.TrimSpace(m.CacheID)
	if id == "" {
		id = strings.TrimSpace(m.Source)
	}
	if id == "" && m.Target != "" {
		id = path.Base(m.Target)
	}
	if id == "" {
		return fmt.Errorf("RUN --mount=type=secret requires id")
	}
	hostPath, ok := s.exec.opts.SecretFiles[id]
	if !ok || strings.TrimSpace(hostPath) == "" {
		if m.Required {
			return fmt.Errorf("required build secret %q was not provided", id)
		}
		return nil
	}
	info, err := os.Stat(hostPath)
	if err != nil {
		if m.Required || !os.IsNotExist(err) {
			return fmt.Errorf("stat build secret %q: %w", id, err)
		}
		return nil
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("build secret %q is not a regular file", id)
	}
	target := cleanMountTarget(m.Target)
	if target == "" {
		target = "/run/secrets/" + id
	}
	rel, restore, err := ensureBindFileTarget(st.rootfs, target)
	if err != nil {
		return fmt.Errorf("prepare secret mount target %q: %w", target, err)
	}
	if restore != nil {
		*actions = append(*actions, restore)
	}
	res.exclude[rel] = true
	res.binds = append(res.binds, hostPath+":"+target)
	return nil
}

func (s *buildSession) prepareBindMount(
	ctx context.Context,
	st *stageState,
	m *instructions.Mount,
	res *preparedRunMounts,
	actions *[]func(),
) error {
	target := cleanMountTarget(m.Target)
	if target == "" {
		return fmt.Errorf("RUN --mount=type=bind requires target")
	}
	srcRoot := s.exec.opts.ContextDir
	if strings.TrimSpace(m.From) != "" {
		var err error
		srcRoot, _, err = s.resolveCopyFromSource(ctx, m.From, st.index)
		if err != nil {
			return fmt.Errorf("resolve bind mount --from=%q: %w", m.From, err)
		}
	}
	srcRel := strings.TrimPrefix(path.Clean("/"+m.Source), "/")
	if srcRel == "." {
		srcRel = ""
	}
	// Resolve symlinks strictly inside srcRoot so a context symlink cannot escape
	// to sensitive host/container files (e.g. pull credentials or service account tokens).
	_, hostPath, err := ResolveInRootfs(srcRoot, srcRel, true)
	if err != nil {
		return fmt.Errorf("bind mount source %q escapes root: %w", m.Source, err)
	}
	info, err := os.Lstat(hostPath)
	if err != nil {
		return fmt.Errorf("stat bind mount source %q: %w", m.Source, err)
	}
	// PRoot -b mounts are read-write at the PRoot layer.
	// - When binding from an earlier stage or external image (m.From != "") or rw (!m.ReadOnly),
	//   ALWAYS stage an isolated scratch copy so RUN mutations never corrupt source stages,
	//   MetaStores, or ContextDir (matching BuildKit overlay semantics).
	// - When binding read-only from ContextDir on an already read-only OS mount (as in
	//   Kubernetes pods where /workspace/src is mounted ReadOnly: true), verify no
	//   escaping symlinks and bind directly without copying gigabytes of context.
	bindHost := hostPath
	needScratchCopy := strings.TrimSpace(m.From) != "" || !m.ReadOnly || !isReadOnlyFS(hostPath)
	if !needScratchCopy {
		if err := verifyTreeNoEscapingSymlinks(srcRoot, hostPath); err != nil {
			return fmt.Errorf("bind mount source %q contains escaping symlink: %w", m.Source, err)
		}
	}
	if needScratchCopy {
		scratchBase := filepath.Join(s.exec.opts.WorkDir, "ro-binds")
		if err := os.MkdirAll(scratchBase, defaultDirPerm); err != nil {
			return fmt.Errorf("create ro-bind scratch dir: %w", err)
		}
		scratchDir, err := os.MkdirTemp(scratchBase, "bind-*")
		if err != nil {
			return fmt.Errorf("create ro-bind temp dir: %w", err)
		}
		*actions = append(*actions, func() { _ = os.RemoveAll(scratchDir) })
		if info.IsDir() {
			if err := copyTreeSandboxed(srcRoot, hostPath, scratchDir); err != nil {
				return fmt.Errorf("stage read-only bind dir %q: %w", m.Source, err)
			}
			bindHost = scratchDir
		} else {
			dstFile := filepath.Join(scratchDir, filepath.Base(hostPath))
			if err := copyFileSimple(hostPath, dstFile, info.Mode().Perm()); err != nil {
				return fmt.Errorf("stage read-only bind file %q: %w", m.Source, err)
			}
			bindHost = dstFile
		}
	}
	var (
		rel     string
		restore func()
	)
	if info.IsDir() {
		rel, restore, err = ensureBindDirTarget(st.rootfs, target)
	} else {
		rel, restore, err = ensureBindFileTarget(st.rootfs, target)
	}
	if err != nil {
		return fmt.Errorf("prepare bind mount target %q: %w", target, err)
	}
	if restore != nil {
		*actions = append(*actions, restore)
	}
	res.exclude[rel] = true
	res.binds = append(res.binds, bindHost+":"+target)
	return nil
}

func cleanMountTarget(raw string) string {
	t := strings.TrimSpace(raw)
	if t == "" || strings.ContainsAny(t, ":\x00\r\n") {
		return ""
	}
	c := path.Clean("/" + t)
	if c == "/" {
		return ""
	}
	return c
}

func ensureBindDirTarget(rootfs, target string) (rel string, restore func(), err error) {
	rel = strings.TrimPrefix(target, "/")
	resolvedRel, hostPath, err := ResolveInRootfs(rootfs, rel, false)
	if err != nil {
		return "", nil, err
	}
	if _, serr := os.Lstat(hostPath); serr == nil {
		return resolvedRel, nil, nil
	} else if !errors.Is(serr, fs.ErrNotExist) {
		return "", nil, serr
	}
	// Record every newly-created directory so restore removes only empty placeholders
	// bottom-up, never destroying sibling files installed by RUN (e.g. under /etc/ssl).
	createdDirs := collectMissingDirs(rootfs, resolvedRel)
	if err := os.MkdirAll(hostPath, defaultDirPerm); err != nil {
		return "", nil, err
	}
	return resolvedRel, func() {
		removeEmptyDirsBottomUp(createdDirs)
	}, nil
}

func ensureBindFileTarget(rootfs, target string) (rel string, restore func(), err error) {
	rel = strings.TrimPrefix(target, "/")
	resolvedRel, hostPath, err := ResolveInRootfs(rootfs, rel, false)
	if err != nil {
		return "", nil, err
	}
	if _, serr := os.Lstat(hostPath); serr == nil {
		return resolvedRel, nil, nil
	} else if !errors.Is(serr, fs.ErrNotExist) {
		return "", nil, serr
	}
	parentRel := path.Dir(resolvedRel)
	var createdDirs []string
	if parentRel != "." && parentRel != "" {
		createdDirs = collectMissingDirs(rootfs, parentRel)
		if err := os.MkdirAll(filepath.Dir(hostPath), defaultDirPerm); err != nil {
			return "", nil, err
		}
	}
	f, ferr := os.OpenFile(hostPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, defaultRegPerm)
	if ferr != nil {
		removeEmptyDirsBottomUp(createdDirs)
		return "", nil, ferr
	}
	_ = f.Close()
	return resolvedRel, func() {
		_ = os.Remove(hostPath)
		removeEmptyDirsBottomUp(createdDirs)
	}, nil
}

// buildCombinedCABundle merges the rootfs or host system CA bundle with the
// operator's custom CA file so public HTTPS remains trusted inside RUN steps.
func buildCombinedCABundle(rootfs, customCA, workDir string) (string, func(), error) {
	customData, err := os.ReadFile(customCA)
	if err != nil {
		return "", nil, err
	}
	var sysData []byte
	if rootfs != "" {
		sysCandidates := []string{
			"etc/ssl/certs/ca-certificates.crt",
			"etc/pki/tls/certs/ca-bundle.crt",
			"etc/ssl/ca-bundle.pem",
		}
		for _, rel := range sysCandidates {
			if _, p, rerr := ResolveInRootfs(rootfs, rel, true); rerr == nil {
				if b, berr := os.ReadFile(p); berr == nil && len(b) > 0 {
					sysData = b
					break
				}
			}
		}
	}
	if len(sysData) == 0 {
		for _, hostPath := range []string{"/etc/ssl/certs/ca-certificates.crt", "/etc/pki/tls/certs/ca-bundle.crt"} {
			if b, berr := os.ReadFile(hostPath); berr == nil && len(b) > 0 {
				sysData = b
				break
			}
		}
	}
	if len(sysData) == 0 {
		return customCA, nil, nil
	}
	caDir := filepath.Join(workDir, "ca")
	if err := os.MkdirAll(caDir, defaultDirPerm); err != nil {
		return "", nil, err
	}
	tmp, err := os.CreateTemp(caDir, "combined-ca-*.crt")
	if err != nil {
		return "", nil, err
	}
	outPath := tmp.Name()
	if _, err := tmp.Write(sysData); err != nil {
		_ = tmp.Close()
		_ = os.Remove(outPath)
		return "", nil, err
	}
	if len(sysData) > 0 && sysData[len(sysData)-1] != '\n' {
		_, _ = tmp.WriteString("\n")
	}
	if _, err := tmp.Write(customData); err != nil {
		_ = tmp.Close()
		_ = os.Remove(outPath)
		return "", nil, err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(outPath)
		return "", nil, err
	}
	return outPath, func() { _ = os.Remove(outPath) }, nil
}

func copyFileSimple(src, dst string, perm os.FileMode) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer func() { _ = in.Close() }()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, perm|0o600)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		return err
	}
	return out.Close()
}

func copyTreeSandboxed(srcRoot, srcDir, dstDir string) error {
	return filepath.WalkDir(srcDir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(srcDir, p)
		if err != nil {
			return err
		}
		if rel == "." {
			return nil
		}
		dst := filepath.Join(dstDir, rel)
		if d.Type()&os.ModeSymlink != 0 {
			target, err := os.Readlink(p)
			if err != nil {
				return err
			}
			// Ensure symlink target resolves strictly inside srcRoot without clamping.
			relFromRoot, err := filepath.Rel(srcRoot, p)
			if err != nil {
				return err
			}
			parentRel := path.Dir(filepath.ToSlash(relFromRoot))
			if parentRel == "." {
				parentRel = ""
			}
			if err := verifySymlinkTargetInDir(srcRoot, parentRel, target); err != nil {
				return fmt.Errorf("symlink %q escapes bind root: %w", rel, err)
			}
			return os.Symlink(target, dst)
		}
		if d.IsDir() {
			return os.MkdirAll(dst, defaultDirPerm)
		}
		if d.Type().IsRegular() {
			info, err := d.Info()
			if err != nil {
				return err
			}
			return copyFileSimple(p, dst, info.Mode().Perm())
		}
		return nil
	})
}

func verifyTreeNoEscapingSymlinks(srcRoot, target string) error {
	info, err := os.Lstat(target)
	if err != nil {
		return err
	}
	checkOne := func(p string) error {
		linkTarget, lerr := os.Readlink(p)
		if lerr != nil {
			return lerr
		}
		relFromRoot, rerr := filepath.Rel(srcRoot, p)
		if rerr != nil {
			return rerr
		}
		parentRel := path.Dir(filepath.ToSlash(relFromRoot))
		if parentRel == "." {
			parentRel = ""
		}
		if verr := verifySymlinkTargetInDir(srcRoot, parentRel, linkTarget); verr != nil {
			return fmt.Errorf("symlink %q escapes bind root: %w", relFromRoot, verr)
		}
		return nil
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return checkOne(target)
	}
	if !info.IsDir() {
		return nil
	}
	return filepath.WalkDir(target, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.Type()&os.ModeSymlink == 0 {
			return nil
		}
		return checkOne(p)
	})
}

func collectMissingDirs(rootfs, rel string) []string {
	var created []string
	cur := rootfs
	for p := range strings.SplitSeq(rel, "/") {
		if p == "" || p == "." {
			continue
		}
		cur = filepath.Join(cur, p)
		if _, err := os.Lstat(cur); errors.Is(err, fs.ErrNotExist) {
			created = append(created, cur)
		}
	}
	return created
}

func removeEmptyDirsBottomUp(dirs []string) {
	for _, d := range slices.Backward(dirs) {
		if err := os.Remove(d); err != nil {
			return
		}
	}
}
