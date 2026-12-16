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
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	v1 "github.com/google/go-containerregistry/pkg/v1"
)

// ErrLimitExceeded reports a layer or archive over the extraction limits.
var ErrLimitExceeded = errors.New("extraction limit exceeded")

func diskDirMode(mode int64) fs.FileMode {
	return fs.FileMode(mode&0o777) | 0o700
}

func diskFileMode(mode int64) fs.FileMode {
	return fs.FileMode(mode&0o777) | 0o600
}

// dirResolveCache memoizes verified parent directory paths during a single tar
// unpack so hundreds of thousands of files under deep prefixes avoid repeated
// segment-by-segment os.Lstat syscalls. Any symlink creation, directory
// replacement, or whiteout invalidates the cache safely.
type dirResolveCache struct {
	entries map[string]resolvedDirEntry
}

type resolvedDirEntry struct {
	rel  string
	host string
}

func (c *dirResolveCache) get(parent string) (resolvedDirEntry, bool) {
	if c == nil {
		return resolvedDirEntry{}, false
	}
	e, ok := c.entries[parent]
	return e, ok
}

func (c *dirResolveCache) put(parent, resolvedRel, host string) {
	if c == nil {
		return
	}
	if c.entries == nil {
		c.entries = make(map[string]resolvedDirEntry, 256)
	}
	c.entries[parent] = resolvedDirEntry{rel: resolvedRel, host: host}
}

func (c *dirResolveCache) invalidate() {
	if c != nil && len(c.entries) > 0 {
		clear(c.entries)
	}
}

// UnpackImageToDir extracts every layer of img sequentially into rootfs, tracking
// original POSIX metadata in ms and handling OCI whiteouts safely as non-root.
// Every layer is bounded by lim.
func UnpackImageToDir(img v1.Image, rootfs string, ms *MetaStore, lim Limits) error {
	if err := os.MkdirAll(rootfs, defaultDirPerm); err != nil {
		return fmt.Errorf("create rootfs %q: %w", rootfs, err)
	}
	layers, err := img.Layers()
	if err != nil {
		return fmt.Errorf("read image layers: %w", err)
	}
	for idx, layer := range layers {
		rc, err := layer.Uncompressed()
		if err != nil {
			return fmt.Errorf("open layer %d stream: %w", idx, err)
		}
		unpackErr := unpackLayerTar(rc, rootfs, ms, lim, true)
		closeErr := rc.Close()
		if unpackErr != nil {
			return fmt.Errorf("unpack layer %d: %w", idx, unpackErr)
		}
		if closeErr != nil {
			return fmt.Errorf("close layer %d stream: %w", idx, closeErr)
		}
	}
	return nil
}

// UnpackLayerTar extracts one tar layer stream into rootfs using ms for virtual
// metadata, bounded by DefaultLimits.
func UnpackLayerTar(r io.Reader, rootfs string, ms *MetaStore) error {
	return unpackLayerTar(r, rootfs, ms, DefaultLimits(), true)
}

// unpackLayerTar extracts a tar stream bounded by lim. With whiteouts false
// (ADD archives) .wh. entries are extracted as ordinary files.
func unpackLayerTar(r io.Reader, rootfs string, ms *MetaStore, lim Limits, whiteouts bool) error {
	lim = lim.withDefaults()
	// Bound the total uncompressed stream bytes so non-regular entries or
	// trailing padding cannot trigger tar/gzip bomb CPU exhaustion.
	const tarHeaderOverheadPerEntry = 1024
	streamLimit := max(lim.MaxLayerBytes+int64(lim.MaxLayerEntries)*tarHeaderOverheadPerEntry, lim.MaxLayerBytes)
	lr := &io.LimitedReader{R: r, N: streamLimit + 1}
	tr := tar.NewReader(lr)
	dc := &dirResolveCache{}
	var entries int
	var total int64
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("read tar header: %w", err)
		}
		if lr.N <= 0 {
			return fmt.Errorf("%w: layer stream exceeds %d bytes", ErrLimitExceeded, lim.MaxLayerBytes)
		}
		entries++
		if entries > lim.MaxLayerEntries {
			return fmt.Errorf("%w: more than %d entries", ErrLimitExceeded, lim.MaxLayerEntries)
		}
		if hdr.Typeflag == tar.TypeXGlobalHeader {
			continue
		}
		if hdr.Size < 0 || hdr.Size > lim.MaxFileBytes {
			return fmt.Errorf("%w: entry %q has %d bytes, limit %d", ErrLimitExceeded, hdr.Name, hdr.Size, lim.MaxFileBytes)
		}
		if isRegularTarEntry(hdr.Typeflag) {
			total += hdr.Size
			if total > lim.MaxLayerBytes {
				return fmt.Errorf("%w: more than %d bytes", ErrLimitExceeded, lim.MaxLayerBytes)
			}
		}

		cleanRel, err := CleanTarPath(hdr.Name)
		if err != nil {
			return err
		}
		if cleanRel == "" {
			continue
		}

		base := path.Base(cleanRel)
		parent := path.Dir(cleanRel)
		if parent == "." {
			parent = ""
		}

		if whiteouts && base == opaqueWhiteout {
			dc.invalidate()
			if err := applyOpaqueWhiteout(rootfs, parent, ms); err != nil {
				return err
			}
			continue
		}
		if targetName, ok := strings.CutPrefix(base, whiteoutPrefix); whiteouts && ok {
			if targetName == "" || targetName == "." || targetName == ".." || strings.ContainsAny(targetName, "/\\") {
				return fmt.Errorf("invalid whiteout entry %q", hdr.Name)
			}
			dc.invalidate()
			if err := applyEntryWhiteout(rootfs, parent, targetName, ms); err != nil {
				return err
			}
			continue
		}

		if err := unpackTarEntry(tr, hdr, rootfs, parent, base, ms, dc); err != nil {
			return err
		}
	}
}

func isRegularTarEntry(typ byte) bool {
	return typ == tar.TypeReg || typ == 0 || typ == tar.TypeGNUSparse
}

func applyOpaqueWhiteout(rootfs, parent string, ms *MetaStore) error {
	resolvedParent, parentHost, err := ResolveInRootfs(rootfs, parent, true)
	if err != nil {
		return err
	}
	entries, err := os.ReadDir(parentHost)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("read dir for opaque whiteout %q: %w", resolvedParent, err)
	}
	for _, entry := range entries {
		if err := os.RemoveAll(filepath.Join(parentHost, entry.Name())); err != nil {
			return fmt.Errorf("remove %q for opaque whiteout: %w", entry.Name(), err)
		}
	}
	ms.ClearDir(resolvedParent)
	return nil
}

func applyEntryWhiteout(rootfs, parent, targetName string, ms *MetaStore) error {
	if targetName == "" || targetName == "." || targetName == ".." || strings.ContainsAny(targetName, "/\\") {
		return fmt.Errorf("invalid whiteout target %q", targetName)
	}
	resolvedParent, parentHost, err := ResolveInRootfs(rootfs, parent, true)
	if err != nil {
		return err
	}
	targetRel := targetName
	if resolvedParent != "" {
		targetRel = resolvedParent + "/" + targetName
	}
	targetHost := filepath.Join(parentHost, targetName)
	if !isWithinRoot(rootfs, targetHost) || filepath.Clean(targetHost) == filepath.Clean(rootfs) {
		return fmt.Errorf("whiteout target %q escapes rootfs", targetRel)
	}
	if err := os.RemoveAll(targetHost); err != nil {
		return fmt.Errorf("remove %q for whiteout: %w", targetRel, err)
	}
	ms.DeleteTree(targetRel)
	return nil
}

func ensureParentDirs(rootfs, parent string, ms *MetaStore) (string, string, error) {
	return ensureParentDirsCached(rootfs, parent, ms, nil)
}

func ensureParentDirsCached(rootfs, parent string, ms *MetaStore, dc *dirResolveCache) (string, string, error) {
	if parent == "" {
		return "", rootfs, nil
	}
	if cached, ok := dc.get(parent); ok {
		return cached.rel, cached.host, nil
	}
	resolvedParent, _, err := ResolveInRootfs(rootfs, parent, true)
	if err != nil {
		return "", "", err
	}
	if resolvedParent == "" {
		dc.put(parent, "", rootfs)
		return "", rootfs, nil
	}
	curRel := ""
	for seg := range strings.SplitSeq(resolvedParent, "/") {
		if seg == "" {
			continue
		}
		if curRel == "" {
			curRel = seg
		} else {
			curRel += "/" + seg
		}
		curHost := filepath.Join(rootfs, filepath.FromSlash(curRel))
		info, lerr := os.Lstat(curHost)
		if errors.Is(lerr, fs.ErrNotExist) {
			if err := os.Mkdir(curHost, defaultDirPerm); err != nil {
				return "", "", fmt.Errorf("mkdir parent %q: %w", curRel, err)
			}
			if _, ok := ms.Get(curRel); !ok {
				ms.Set(curRel, FileMeta{
					Mode:    defaultDirPerm,
					Type:    tar.TypeDir,
					ModTime: time.Now().UTC(),
				})
			}
			continue
		}
		if lerr != nil {
			return "", "", fmt.Errorf("stat parent %q: %w", curRel, lerr)
		}
		if info.IsDir() {
			if info.Mode().Perm()&0o700 != 0o700 {
				_ = os.Chmod(curHost, info.Mode().Perm()|0o700)
			}
		}
	}
	host := filepath.Join(rootfs, filepath.FromSlash(resolvedParent))
	dc.put(parent, resolvedParent, host)
	return resolvedParent, host, nil
}

func unpackTarEntry(
	tr io.Reader,
	hdr *tar.Header,
	rootfs, parent, base string,
	ms *MetaStore,
	dc *dirResolveCache,
) error {
	resolvedParent, parentHost, err := ensureParentDirsCached(rootfs, parent, ms, dc)
	if err != nil {
		return err
	}
	destRel := base
	if resolvedParent != "" {
		destRel = resolvedParent + "/" + base
	}
	destHost := filepath.Join(parentHost, base)

	meta := FileMeta{
		UID:      hdr.Uid,
		GID:      hdr.Gid,
		Mode:     hdr.Mode & specialBitMask,
		Type:     hdr.Typeflag,
		Linkname: hdr.Linkname,
		ModTime:  hdr.ModTime,
	}

	switch hdr.Typeflag {
	case tar.TypeDir:
		replaced, err := unpackDirEntry(destHost, meta.Mode)
		if err != nil {
			return fmt.Errorf("unpack dir %q: %w", destRel, err)
		}
		if replaced {
			dc.invalidate()
		}
		ms.Set(destRel, meta)
	case tar.TypeReg, 0, tar.TypeGNUSparse:
		meta.Type = tar.TypeReg
		replacedDir, err := replaceExisting(destHost, destRel, ms)
		if err != nil {
			return fmt.Errorf("prepare file %q: %w", destRel, err)
		}
		if replacedDir {
			dc.invalidate()
		}
		if err := unpackRegEntry(tr, destHost, meta.Mode, hdr.Size, hdr.ModTime); err != nil {
			return fmt.Errorf("unpack file %q: %w", destRel, err)
		}
		ms.Set(destRel, meta)
	case tar.TypeSymlink:
		if _, err := replaceExisting(destHost, destRel, ms); err != nil {
			return fmt.Errorf("prepare symlink %q: %w", destRel, err)
		}
		if err := os.Symlink(hdr.Linkname, destHost); err != nil {
			return fmt.Errorf("create symlink %q -> %q: %w", destRel, hdr.Linkname, err)
		}
		dc.invalidate()
		ms.Set(destRel, meta)
	case tar.TypeLink:
		cleanLink, err := CleanTarPath(hdr.Linkname)
		if err != nil {
			return fmt.Errorf("hardlink %q: %w", destRel, err)
		}
		targetRel, targetHost, err := ResolveInRootfs(rootfs, cleanLink, false)
		if err != nil {
			return fmt.Errorf("resolve hardlink target %q: %w", cleanLink, err)
		}
		meta.Linkname = targetRel
		if targetMeta, ok := ms.Get(targetRel); ok {
			meta = targetMeta
		}
		targetInfo, err := os.Lstat(targetHost)
		if errors.Is(err, fs.ErrNotExist) {
			ms.Set(destRel, meta)
			return nil
		}
		if err != nil {
			return fmt.Errorf("stat hardlink target %q: %w", targetRel, err)
		}
		if targetInfo.IsDir() {
			return fmt.Errorf("hardlink %q target %q is a directory", destRel, targetRel)
		}
		// Self-hardlink (e.g. bin/perl -> usr/bin/perl on merged-/usr where /bin -> usr/bin):
		// replacing destHost would delete targetHost before os.Link runs.
		if filepath.Clean(destHost) == filepath.Clean(targetHost) {
			ms.Set(destRel, meta)
			return nil
		}
		if destInfo, derr := os.Lstat(destHost); derr == nil && os.SameFile(destInfo, targetInfo) {
			ms.Set(destRel, meta)
			return nil
		}
		replacedDir, err := replaceExisting(destHost, destRel, ms)
		if err != nil {
			return fmt.Errorf("prepare hardlink %q: %w", destRel, err)
		}
		if replacedDir {
			dc.invalidate()
		}
		if err := os.Link(targetHost, destHost); err != nil {
			return fmt.Errorf("create hardlink %q -> %q: %w", destRel, targetRel, err)
		}
		ms.Set(destRel, meta)
	case tar.TypeChar, tar.TypeBlock, tar.TypeFifo:
		// Non-root UID 1000 cannot mknod device files; record metadata and skip disk creation.
		ms.Set(destRel, meta)
	default:
		// Ignore extended/unsupported tar entry types.
	}
	return nil
}

func unpackDirEntry(destHost string, mode int64) (replaced bool, err error) {
	if mode == 0 {
		mode = defaultDirPerm
	}
	info, err := os.Lstat(destHost)
	if err == nil {
		if !info.IsDir() {
			if rerr := os.Remove(destHost); rerr != nil {
				return false, rerr
			}
			return true, os.Mkdir(destHost, diskDirMode(mode))
		}
		return false, os.Chmod(destHost, diskDirMode(mode))
	}
	if !errors.Is(err, fs.ErrNotExist) {
		return false, err
	}
	return false, os.Mkdir(destHost, diskDirMode(mode))
}

func unpackRegEntry(r io.Reader, destHost string, mode, size int64, modTime time.Time) error {
	f, err := os.OpenFile(destHost, os.O_CREATE|os.O_WRONLY|os.O_TRUNC|syscall.O_NOFOLLOW, diskFileMode(mode))
	if err != nil {
		return err
	}
	_, copyErr := io.CopyN(f, r, size)
	closeErr := f.Close()
	if copyErr != nil {
		return copyErr
	}
	if closeErr != nil {
		return closeErr
	}
	if !modTime.IsZero() {
		_ = os.Chtimes(destHost, modTime, modTime)
	}
	return nil
}

// replaceExisting removes destHost before it is replaced; a removed directory
// also drops its subtree from ms.
func replaceExisting(destHost, destRel string, ms *MetaStore) (wasDirOrSymlink bool, err error) {
	info, err := os.Lstat(destHost)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if info.IsDir() {
		if err := os.RemoveAll(destHost); err != nil {
			return false, err
		}
		ms.DeleteTree(destRel)
		return true, nil
	}
	isSym := info.Mode()&os.ModeSymlink != 0
	return isSym, os.Remove(destHost)
}
