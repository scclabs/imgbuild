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
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"

	"github.com/moby/buildkit/frontend/dockerfile/instructions"
)

const containerCABundlePath = "/etc/ssl/certs/imgbuild-ca.crt"

// preparedRunMounts holds PRoot extra bind args, extra env vars, diff exclusion
// paths, and a cleanup callback for a single RUN invocation.
type preparedRunMounts struct {
	binds       []string
	env         []string
	exclude     map[string]bool
	excludeDirs []string
	cleanup     func()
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

	// Bind custom CA bundle into rootfs if present on disk.
	if ca := strings.TrimSpace(s.exec.opts.CAFile); ca != "" {
		if info, err := os.Stat(ca); err == nil && info.Mode().IsRegular() {
			rel, restore, berr := ensureBindFileTarget(st.rootfs, containerCABundlePath)
			if berr != nil {
				res.cleanup()
				return nil, fmt.Errorf("prepare CA bind target: %w", berr)
			}
			if restore != nil {
				actions = append(actions, restore)
			}
			res.exclude[rel] = true
			res.binds = append(res.binds, ca+":"+containerCABundlePath)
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
	res.excludeDirs = append(res.excludeDirs, rel)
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
	hostPath := srcRoot
	if srcRel != "" && srcRel != "." {
		hostPath = filepath.Join(srcRoot, filepath.FromSlash(srcRel))
		if !isWithinRoot(srcRoot, hostPath) {
			return fmt.Errorf("bind mount source %q escapes root", m.Source)
		}
	}
	info, err := os.Stat(hostPath)
	if err != nil {
		return fmt.Errorf("stat bind mount source %q: %w", m.Source, err)
	}
	var (
		rel     string
		restore func()
	)
	if info.IsDir() {
		rel, restore, err = ensureBindDirTarget(st.rootfs, target)
		if err == nil {
			res.excludeDirs = append(res.excludeDirs, rel)
		}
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
	res.binds = append(res.binds, hostPath+":"+target)
	return nil
}

func cleanMountTarget(raw string) string {
	t := strings.TrimSpace(raw)
	if t == "" {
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
	_, hostPath, err := ResolveInRootfs(rootfs, rel, false)
	if err != nil {
		return "", nil, err
	}
	if _, serr := os.Lstat(hostPath); serr == nil {
		return rel, nil, nil
	} else if !errors.Is(serr, fs.ErrNotExist) {
		return "", nil, serr
	}
	// Track the highest non-existent directory so we can remove placeholder dirs cleanly.
	createdTop := firstMissingDir(rootfs, rel)
	if err := os.MkdirAll(hostPath, defaultDirPerm); err != nil {
		return "", nil, err
	}
	return rel, func() {
		if createdTop != "" {
			_ = os.RemoveAll(createdTop)
		}
	}, nil
}

func ensureBindFileTarget(rootfs, target string) (rel string, restore func(), err error) {
	rel = strings.TrimPrefix(target, "/")
	_, hostPath, err := ResolveInRootfs(rootfs, rel, false)
	if err != nil {
		return "", nil, err
	}
	if _, serr := os.Lstat(hostPath); serr == nil {
		return rel, nil, nil
	} else if !errors.Is(serr, fs.ErrNotExist) {
		return "", nil, serr
	}
	parentRel := path.Dir(rel)
	var createdTop string
	if parentRel != "." && parentRel != "" {
		createdTop = firstMissingDir(rootfs, parentRel)
		if err := os.MkdirAll(filepath.Dir(hostPath), defaultDirPerm); err != nil {
			return "", nil, err
		}
	}
	f, ferr := os.OpenFile(hostPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, defaultRegPerm)
	if ferr != nil {
		if createdTop != "" {
			_ = os.RemoveAll(createdTop)
		}
		return "", nil, ferr
	}
	_ = f.Close()
	return rel, func() {
		_ = os.Remove(hostPath)
		if createdTop != "" {
			_ = os.RemoveAll(createdTop)
		}
	}, nil
}

func firstMissingDir(rootfs, rel string) string {
	parts := strings.Split(rel, "/")
	cur := rootfs
	for _, p := range parts {
		if p == "" || p == "." {
			continue
		}
		cur = filepath.Join(cur, p)
		if _, err := os.Lstat(cur); errors.Is(err, fs.ErrNotExist) {
			return cur
		}
	}
	return ""
}
