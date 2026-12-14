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
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	v1 "github.com/google/go-containerregistry/pkg/v1"
)

const (
	whiteoutPrefix = ".wh."
	opaqueWhiteout = ".wh..wh..opq"
	maxSymlinkHops = 40
	defaultDirPerm = 0o755
	defaultRegPerm = 0o644
	specialBitMask = 0o7777
)

// FileMeta tracks virtual POSIX metadata for a path inside a stage rootfs.
// Keeping ownership and restrictive modes in memory allows UID 1000 to unpack
// and mutate root-owned or read-only trees without calling os.Chown or hitting EACCES.
type FileMeta struct {
	UID      int
	GID      int
	Mode     int64
	Type     byte
	Linkname string
	ModTime  time.Time
}

// MetaStore stores virtual file metadata keyed by clean POSIX path relative to rootfs.
type MetaStore struct {
	mu      sync.RWMutex
	entries map[string]FileMeta
	// track collects the paths set between BeginTrack and EndTrack; removed
	// records whether any path was deleted in that window.
	track   map[string]struct{}
	removed bool
}

// BeginTrack starts recording the paths changed through Set.
func (m *MetaStore) BeginTrack() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.track = make(map[string]struct{})
	m.removed = false
}

// markRemoved records a deletion made outside the store while tracking.
func (m *MetaStore) markRemoved() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.removed = m.removed || m.track != nil
}

// EndTrack stops recording and returns the sorted changed paths and whether
// any path was deleted while tracking.
func (m *MetaStore) EndTrack() ([]string, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	paths := slices.Sorted(maps.Keys(m.track))
	removed := m.removed
	m.track = nil
	m.removed = false
	return paths, removed
}

// NewMetaStore constructs an empty MetaStore.
func NewMetaStore() *MetaStore {
	return &MetaStore{entries: make(map[string]FileMeta)}
}

// Set records metadata for a clean relative POSIX path.
func (m *MetaStore) Set(relPath string, meta FileMeta) {
	p := normalizeMetaKey(relPath)
	if p == "" {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.entries[p] = meta
	if m.track != nil {
		m.track[p] = struct{}{}
	}
}

// Get retrieves recorded metadata for a clean relative POSIX path.
func (m *MetaStore) Get(relPath string) (FileMeta, bool) {
	p := normalizeMetaKey(relPath)
	m.mu.RLock()
	defer m.mu.RUnlock()
	meta, ok := m.entries[p]
	return meta, ok
}

// Delete removes a single path from the store.
func (m *MetaStore) Delete(relPath string) {
	p := normalizeMetaKey(relPath)
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.entries, p)
	m.removed = m.removed || m.track != nil
}

// DeleteTree removes relPath and all descendants beneath it.
func (m *MetaStore) DeleteTree(relPath string) {
	p := normalizeMetaKey(relPath)
	m.mu.Lock()
	defer m.mu.Unlock()
	m.removed = m.removed || m.track != nil
	if p == "" {
		clear(m.entries)
		return
	}
	prefix := p + "/"
	delete(m.entries, p)
	for k := range m.entries {
		if strings.HasPrefix(k, prefix) {
			delete(m.entries, k)
		}
	}
}

// ClearDir removes all descendants beneath dirRel while preserving dirRel itself.
func (m *MetaStore) ClearDir(dirRel string) {
	p := normalizeMetaKey(dirRel)
	m.mu.Lock()
	defer m.mu.Unlock()
	m.removed = m.removed || m.track != nil
	if p == "" {
		clear(m.entries)
		return
	}
	prefix := p + "/"
	for k := range m.entries {
		if strings.HasPrefix(k, prefix) {
			delete(m.entries, k)
		}
	}
}

// HasMatchingPath reports whether any recorded path satisfies fn.
func (m *MetaStore) HasMatchingPath(fn func(relPath string) bool) bool {
	if m == nil || fn == nil {
		return false
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	for k := range m.entries {
		if fn(k) {
			return true
		}
	}
	return false
}

// Clone returns an independent copy of the MetaStore.
func (m *MetaStore) Clone() *MetaStore {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return &MetaStore{entries: maps.Clone(m.entries)}
}

func normalizeMetaKey(relPath string) string {
	cleaned := path.Clean("/" + relPath)
	return strings.TrimPrefix(cleaned, "/")
}

// CleanTarPath normalizes a tar header path to a relative POSIX path without leading
// slashes and rejects any path traversal escaping root.
func CleanTarPath(raw string) (string, error) {
	trimmed := strings.TrimLeft(raw, "/")
	if trimmed == "" || trimmed == "." {
		return "", nil
	}
	cleaned := path.Clean(trimmed)
	if cleaned == "." {
		return "", nil
	}
	if cleaned == ".." || strings.HasPrefix(cleaned, "../") {
		return "", fmt.Errorf("tar entry path %q escapes root", raw)
	}
	return cleaned, nil
}

// ResolveInRootfs resolves relPath inside rootfs, safely containing absolute and relative
// symlinks within rootfs. When followLast is false, a symlink at the final component is not dereferenced.
func ResolveInRootfs(rootfs, relPath string, followLast bool) (string, string, error) {
	cleaned, err := CleanTarPath(relPath)
	if err != nil {
		return "", "", err
	}
	if cleaned == "" {
		return "", rootfs, nil
	}

	parts := strings.Split(cleaned, "/")
	resolved := make([]string, 0, len(parts))
	hops := 0

	for idx := 0; idx < len(parts); idx++ {
		seg := parts[idx]
		if seg == "" || seg == "." {
			continue
		}
		if seg == ".." {
			if len(resolved) > 0 {
				resolved = resolved[:len(resolved)-1]
			}
			continue
		}
		isLast := idx == len(parts)-1
		candidateRel := strings.Join(append(slices.Clone(resolved), seg), "/")
		candidateHost := filepath.Join(rootfs, filepath.FromSlash(candidateRel))
		info, lerr := os.Lstat(candidateHost)
		if lerr == nil && info.Mode()&os.ModeSymlink != 0 && (!isLast || followLast) {
			hops++
			if hops > maxSymlinkHops {
				return "", "", fmt.Errorf("too many symbolic links resolving %q", relPath)
			}
			target, rerr := os.Readlink(candidateHost)
			if rerr != nil {
				return "", "", fmt.Errorf("readlink %q: %w", candidateRel, rerr)
			}
			if strings.HasPrefix(target, "/") {
				resolved = resolved[:0]
			}
			targetParts := strings.Split(target, "/")
			next := make([]string, 0, len(targetParts)+len(parts)-idx-1)
			next = append(next, targetParts...)
			next = append(next, parts[idx+1:]...)
			parts = next
			idx = -1
			continue
		}
		resolved = append(resolved, seg)
	}

	finalRel := strings.Join(resolved, "/")
	if finalRel == "" {
		return "", rootfs, nil
	}
	return finalRel, filepath.Join(rootfs, filepath.FromSlash(finalRel)), nil
}

func diskDirMode(mode int64) fs.FileMode {
	return fs.FileMode(mode&0o777) | 0o700
}

func diskFileMode(mode int64) fs.FileMode {
	return fs.FileMode(mode&0o777) | 0o600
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

// ErrLimitExceeded reports a layer or archive over the extraction limits.
var ErrLimitExceeded = errors.New("extraction limit exceeded")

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
			if err := applyOpaqueWhiteout(rootfs, parent, ms); err != nil {
				return err
			}
			continue
		}
		if targetName, ok := strings.CutPrefix(base, whiteoutPrefix); whiteouts && ok {
			if targetName == "" || targetName == "." || targetName == ".." || strings.ContainsAny(targetName, "/\\") {
				return fmt.Errorf("invalid whiteout entry %q", hdr.Name)
			}
			if err := applyEntryWhiteout(rootfs, parent, targetName, ms); err != nil {
				return err
			}
			continue
		}

		if err := unpackTarEntry(tr, hdr, rootfs, parent, base, ms); err != nil {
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
	if parent == "" {
		return "", rootfs, nil
	}
	resolvedParent, _, err := ResolveInRootfs(rootfs, parent, true)
	if err != nil {
		return "", "", err
	}
	if resolvedParent == "" {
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
	return resolvedParent, filepath.Join(rootfs, filepath.FromSlash(resolvedParent)), nil
}

func unpackTarEntry(tr io.Reader, hdr *tar.Header, rootfs, parent, base string, ms *MetaStore) error {
	resolvedParent, parentHost, err := ensureParentDirs(rootfs, parent, ms)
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
		if err := unpackDirEntry(destHost, meta.Mode); err != nil {
			return fmt.Errorf("unpack dir %q: %w", destRel, err)
		}
		ms.Set(destRel, meta)
	case tar.TypeReg, 0, tar.TypeGNUSparse:
		meta.Type = tar.TypeReg
		if err := replaceExisting(destHost, destRel, ms); err != nil {
			return fmt.Errorf("prepare file %q: %w", destRel, err)
		}
		if err := unpackRegEntry(tr, destHost, meta.Mode, hdr.Size, hdr.ModTime); err != nil {
			return fmt.Errorf("unpack file %q: %w", destRel, err)
		}
		ms.Set(destRel, meta)
	case tar.TypeSymlink:
		if err := replaceExisting(destHost, destRel, ms); err != nil {
			return fmt.Errorf("prepare symlink %q: %w", destRel, err)
		}
		if err := os.Symlink(hdr.Linkname, destHost); err != nil {
			return fmt.Errorf("create symlink %q -> %q: %w", destRel, hdr.Linkname, err)
		}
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
		if _, err := os.Lstat(targetHost); errors.Is(err, fs.ErrNotExist) {
			ms.Set(destRel, meta)
			return nil
		}
		if err := replaceExisting(destHost, destRel, ms); err != nil {
			return fmt.Errorf("prepare hardlink %q: %w", destRel, err)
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

func unpackDirEntry(destHost string, mode int64) error {
	if mode == 0 {
		mode = defaultDirPerm
	}
	info, err := os.Lstat(destHost)
	if err == nil {
		if !info.IsDir() {
			if rerr := os.Remove(destHost); rerr != nil {
				return rerr
			}
			return os.Mkdir(destHost, diskDirMode(mode))
		}
		return os.Chmod(destHost, diskDirMode(mode))
	}
	if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return os.Mkdir(destHost, diskDirMode(mode))
}

func unpackRegEntry(r io.Reader, destHost string, mode, size int64, modTime time.Time) error {
	f, err := os.OpenFile(destHost, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, diskFileMode(mode))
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
func replaceExisting(destHost, destRel string, ms *MetaStore) error {
	info, err := os.Lstat(destHost)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if info.IsDir() {
		if err := os.RemoveAll(destHost); err != nil {
			return err
		}
		ms.DeleteTree(destRel)
		return nil
	}
	return os.Remove(destHost)
}

// SnapshotEntry captures host filesystem attributes used for pre/post RUN diffing.
type SnapshotEntry struct {
	RelPath     string
	Mode        fs.FileMode
	Size        int64
	ModTimeNano int64
	Linkname    string
	DevIno      string
	IsDir       bool
	IsSymlink   bool
	IsFifo      bool
}

// isKernelPseudoPath reports whether relPath lies under /proc, /dev, or /sys.
func isKernelPseudoPath(relPath string) bool {
	return relPath == "proc" || strings.HasPrefix(relPath, "proc/") ||
		relPath == "dev" || strings.HasPrefix(relPath, "dev/") ||
		relPath == "sys" || strings.HasPrefix(relPath, "sys/")
}

// TakeSnapshot records os.Lstat metadata for all non-pseudo files inside rootfs.
// Sockets and devices are skipped; FIFOs are recorded.
func TakeSnapshot(rootfs string) (map[string]SnapshotEntry, error) {
	snap, _, err := walkSnapshot(rootfs, false)
	return snap, err
}

// snapshotAndNormalize snapshots rootfs and, in the same walk, gives the build
// user rwx on every directory and rw on every file (clearing setuid/setgid/
// sticky bits on disk) so later steps and cleanup never fail with EACCES. The
// snapshot keeps the modes seen before normalization; the returned paths were
// changed and must be refreshed with refreshSnapshot after diffing.
func snapshotAndNormalize(rootfs string) (map[string]SnapshotEntry, []string, error) {
	return walkSnapshot(rootfs, true)
}

func walkSnapshot(rootfs string, normalize bool) (map[string]SnapshotEntry, []string, error) {
	snap := make(map[string]SnapshotEntry)
	var changed []string
	err := filepath.WalkDir(rootfs, func(fullPath string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		relOS, err := filepath.Rel(rootfs, fullPath)
		if err != nil {
			return err
		}
		if relOS == "." {
			return nil
		}
		rel := filepath.ToSlash(relOS)
		if isKernelPseudoPath(rel) {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		entry, ok := snapshotEntryFor(rel, fullPath, info)
		if !ok {
			return nil
		}
		snap[rel] = entry
		if normalize && normalizeHostPerm(fullPath, info) {
			changed = append(changed, rel)
		}
		return nil
	})
	if err != nil {
		return nil, nil, fmt.Errorf("snapshot rootfs %q: %w", rootfs, err)
	}
	return snap, changed, nil
}

// snapshotEntryFor builds the snapshot entry of one path, or false for sockets
// and devices, which are never part of a layer.
func snapshotEntryFor(rel, fullPath string, info fs.FileInfo) (SnapshotEntry, bool) {
	m := info.Mode()
	if m&(fs.ModeSocket|fs.ModeDevice|fs.ModeCharDevice|fs.ModeIrregular) != 0 {
		return SnapshotEntry{}, false
	}
	entry := SnapshotEntry{
		RelPath:     rel,
		Mode:        m,
		Size:        info.Size(),
		ModTimeNano: info.ModTime().UnixNano(),
		IsDir:       info.IsDir(),
		IsSymlink:   m&os.ModeSymlink != 0,
		IsFifo:      m&os.ModeNamedPipe != 0,
	}
	if entry.IsSymlink {
		if target, err := os.Readlink(fullPath); err == nil {
			entry.Linkname = target
		}
	}
	if entry.IsFifo || entry.IsDir || entry.IsSymlink {
		entry.Size = 0
	}
	if st, ok := info.Sys().(*syscall.Stat_t); ok {
		entry.DevIno = fmt.Sprintf("%d:%d", st.Dev, st.Ino)
	}
	return entry, true
}

// normalizeHostPerm applies the on-disk permission floor and reports a change.
func normalizeHostPerm(fullPath string, info fs.FileInfo) bool {
	m := info.Mode()
	if m&os.ModeSymlink != 0 || m&os.ModeNamedPipe != 0 {
		return false
	}
	perm := m.Perm()
	floor := fs.FileMode(0o600)
	special := os.ModeSetuid | os.ModeSetgid
	if info.IsDir() {
		floor = 0o700
		special |= os.ModeSticky
	}
	desired := perm | floor
	if desired == perm && m&special == 0 {
		return false
	}
	return os.Chmod(fullPath, desired) == nil
}

// refreshSnapshot updates snap entries for rels from the disk.
func refreshSnapshot(rootfs string, snap map[string]SnapshotEntry, rels []string) {
	for _, rel := range rels {
		fullPath := hostPath(rootfs, rel)
		info, err := os.Lstat(fullPath)
		if err != nil {
			delete(snap, rel)
			continue
		}
		if entry, ok := snapshotEntryFor(rel, fullPath, info); ok {
			snap[rel] = entry
		} else {
			delete(snap, rel)
		}
	}
}

func snapshotEqual(a, b SnapshotEntry) bool {
	return a.IsDir == b.IsDir &&
		a.IsSymlink == b.IsSymlink &&
		a.IsFifo == b.IsFifo &&
		a.Mode == b.Mode &&
		a.Size == b.Size &&
		a.ModTimeNano == b.ModTimeNano &&
		a.Linkname == b.Linkname
}

type diffItem struct {
	relPath  string
	whiteout bool
	entry    SnapshotEntry
	meta     FileMeta
}

// BuildDiffLayer compares pre and post snapshots, updates ms with merged metadata,
// and writes added/modified files plus OCI whiteouts as a tar stream to w. It
// writes nothing and returns false when there is no change.
func BuildDiffLayer(
	rootfs string,
	pre, post map[string]SnapshotEntry,
	ms *MetaStore,
	defaultUID, defaultGID int,
	excludeUnchanged map[string]bool,
	w io.Writer,
) (bool, error) {
	deleted := collectDeletedPaths(pre, post, excludeUnchanged)
	var items []diffItem

	for _, delPath := range deleted {
		ms.DeleteTree(delPath)
		parent := path.Dir(delPath)
		whBase := whiteoutPrefix + path.Base(delPath)
		whPath := whBase
		if parent != "." && parent != "" {
			whPath = parent + "/" + whBase
		}
		items = append(items, diffItem{relPath: whPath, whiteout: true})
	}

	postPaths := slices.Sorted(maps.Keys(post))
	for _, relPath := range postPaths {
		cur := post[relPath]
		prev, existed := pre[relPath]
		if existed && snapshotEqual(prev, cur) {
			continue
		}
		if excludeUnchanged[relPath] && existed &&
			cur.Size == prev.Size && cur.ModTimeNano == prev.ModTimeNano && cur.Linkname == prev.Linkname {
			continue
		}

		// Skip existing directories whose file type and full mode bits did not change (only mtime bumped by child edits).
		if cur.IsDir && existed && prev.IsDir && fullModeFromFS(cur.Mode) == fullModeFromFS(prev.Mode) {
			continue
		}

		meta := mergeSnapshotMeta(relPath, cur, prev, existed, ms, defaultUID, defaultGID)
		ms.Set(relPath, meta)
		items = append(items, diffItem{relPath: relPath, entry: cur, meta: meta})
	}

	if len(items) == 0 {
		return false, nil
	}
	slices.SortFunc(items, func(a, b diffItem) int {
		return strings.Compare(a.relPath, b.relPath)
	})

	if err := writeDiffTar(rootfs, items, w); err != nil {
		return false, err
	}
	return true, nil
}

func collectDeletedPaths(pre, post map[string]SnapshotEntry, excluded map[string]bool) []string {
	var raw []string
	for relPath := range pre {
		if excluded[relPath] {
			continue
		}
		if _, exists := post[relPath]; !exists {
			raw = append(raw, relPath)
		}
	}
	slices.Sort(raw)
	kept := make([]string, 0, len(raw))
	for _, candidate := range raw {
		if n := len(kept); n > 0 && strings.HasPrefix(candidate, kept[n-1]+"/") {
			continue
		}
		kept = append(kept, candidate)
	}
	return kept
}

func mergeSnapshotMeta(
	relPath string,
	cur, prev SnapshotEntry,
	existed bool,
	ms *MetaStore,
	defaultUID, defaultGID int,
) FileMeta {
	sameType := existed &&
		cur.IsDir == prev.IsDir &&
		cur.IsSymlink == prev.IsSymlink &&
		cur.IsFifo == prev.IsFifo

	oldMeta, hasOld := ms.Get(relPath)
	uid, gid := defaultUID, defaultGID
	if sameType && hasOld {
		uid, gid = oldMeta.UID, oldMeta.GID
	}

	mode := fullModeFromFS(cur.Mode)
	if sameType && hasOld {
		if fullModeFromFS(cur.Mode) == fullModeFromFS(prev.Mode) {
			mode = oldMeta.Mode
		} else {
			// Preserve special mode bits only if cur did not change them.
			special := cur.Mode & (os.ModeSetuid | os.ModeSetgid | os.ModeSticky)
			prevSpecial := prev.Mode & (os.ModeSetuid | os.ModeSetgid | os.ModeSticky)
			if special == prevSpecial {
				mode = (oldMeta.Mode &^ 0o777) | int64(cur.Mode.Perm())
			}
		}
	}

	var typ byte = tar.TypeReg
	switch {
	case cur.IsDir:
		typ = tar.TypeDir
	case cur.IsSymlink:
		typ = tar.TypeSymlink
	case cur.IsFifo:
		typ = tar.TypeFifo
	}

	return FileMeta{
		UID:      uid,
		GID:      gid,
		Mode:     mode,
		Type:     typ,
		Linkname: cur.Linkname,
		ModTime:  time.Unix(0, cur.ModTimeNano).UTC(),
	}
}

func fullModeFromFS(m fs.FileMode) int64 {
	mode := int64(m.Perm())
	if m&os.ModeSetuid != 0 {
		mode |= 0o4000
	}
	if m&os.ModeSetgid != 0 {
		mode |= 0o2000
	}
	if m&os.ModeSticky != 0 {
		mode |= 0o1000
	}
	return mode
}

func writeDiffTar(rootfs string, items []diffItem, w io.Writer) error {
	tw := tar.NewWriter(w)
	seenInodes := make(map[string]string)
	for _, item := range items {
		if err := writeDiffTarItem(rootfs, tw, item, seenInodes); err != nil {
			return err
		}
	}
	if err := tw.Close(); err != nil {
		return fmt.Errorf("close tar writer: %w", err)
	}
	return nil
}

func writeDiffTarItem(rootfs string, tw *tar.Writer, item diffItem, seenInodes map[string]string) error {
	if item.whiteout {
		hdr := &tar.Header{
			Name:     item.relPath,
			Mode:     defaultRegPerm,
			Size:     0,
			Typeflag: tar.TypeReg,
			Format:   tar.FormatPAX,
		}
		return tw.WriteHeader(hdr)
	}

	if item.entry.IsDir {
		hdr := &tar.Header{
			Name:     strings.TrimSuffix(item.relPath, "/") + "/",
			Mode:     item.meta.Mode,
			Uid:      item.meta.UID,
			Gid:      item.meta.GID,
			ModTime:  item.meta.ModTime,
			Typeflag: tar.TypeDir,
			Format:   tar.FormatPAX,
		}
		return tw.WriteHeader(hdr)
	}

	if item.entry.IsSymlink {
		hdr := &tar.Header{
			Name:     item.relPath,
			Linkname: item.entry.Linkname,
			Mode:     0o777,
			Uid:      item.meta.UID,
			Gid:      item.meta.GID,
			ModTime:  item.meta.ModTime,
			Typeflag: tar.TypeSymlink,
			Format:   tar.FormatPAX,
		}
		return tw.WriteHeader(hdr)
	}

	if item.entry.IsFifo {
		// A FIFO is never opened: reading it would block the build.
		return tw.WriteHeader(fifoHeader(item.relPath, item.meta))
	}

	if item.entry.DevIno != "" {
		if firstPath, ok := seenInodes[item.entry.DevIno]; ok {
			hdr := &tar.Header{
				Name:     item.relPath,
				Linkname: firstPath,
				Mode:     item.meta.Mode,
				Uid:      item.meta.UID,
				Gid:      item.meta.GID,
				ModTime:  item.meta.ModTime,
				Typeflag: tar.TypeLink,
				Format:   tar.FormatPAX,
			}
			return tw.WriteHeader(hdr)
		}
		seenInodes[item.entry.DevIno] = item.relPath
	}

	f, err := openRegularNoFollow(filepath.Join(rootfs, filepath.FromSlash(item.relPath)))
	if err != nil {
		return fmt.Errorf("open diff file %q: %w", item.relPath, err)
	}
	defer func() { _ = f.Close() }()

	hdr := &tar.Header{
		Name:     item.relPath,
		Mode:     item.meta.Mode,
		Uid:      item.meta.UID,
		Gid:      item.meta.GID,
		Size:     item.entry.Size,
		ModTime:  item.meta.ModTime,
		Typeflag: tar.TypeReg,
		Format:   tar.FormatPAX,
	}
	if err := tw.WriteHeader(hdr); err != nil {
		return err
	}
	if _, err := io.CopyN(tw, f, item.entry.Size); err != nil {
		return fmt.Errorf("copy diff file %q: %w", item.relPath, err)
	}
	return nil
}

type passwdEntry struct {
	name string
	uid  int
	gid  int
	home string
}

// ResolveUser resolves a Dockerfile USER spec (e.g. "1000", "1000:1000", "nobody",
// "app:app") against <rootfs>/etc/passwd and <rootfs>/etc/group.
func ResolveUser(spec, rootfs string) (uid, gid int, home string, err error) {
	trimmed := strings.TrimSpace(spec)
	if trimmed == "" || trimmed == "0" || trimmed == "root" || trimmed == "0:0" || trimmed == "root:root" {
		return 0, 0, "/root", nil
	}
	passwdByName, passwdByUID := readPasswdFromRootfs(rootfs)
	groupByName := readGroupFromRootfs(rootfs)
	return resolveUserMaps(trimmed, passwdByName, passwdByUID, groupByName, false)
}

// ResolveChown resolves a COPY/ADD --chown spec against <rootfs>/etc/passwd and <rootfs>/etc/group.
func ResolveChown(spec, rootfs string) (uid, gid int, err error) {
	trimmed := strings.TrimSpace(spec)
	if trimmed == "" {
		return 0, 0, nil
	}
	passwdByName, passwdByUID := readPasswdFromRootfs(rootfs)
	groupByName := readGroupFromRootfs(rootfs)
	u, g, _, err := resolveUserMaps(trimmed, passwdByName, passwdByUID, groupByName, true)
	return u, g, err
}

// ResolveChownFromImage resolves a COPY/ADD --chown spec by reading numeric IDs directly
// or scanning etc/passwd and etc/group from baseImg layers when symbolic names are used.
func ResolveChownFromImage(spec string, baseImg v1.Image) (uid, gid int, err error) {
	trimmed := strings.TrimSpace(spec)
	if trimmed == "" {
		return 0, 0, nil
	}
	userPart, groupPart, hasGroup := strings.Cut(trimmed, ":")
	uNum, uErr := strconv.Atoi(userPart)
	if uErr == nil && (!hasGroup || groupPart == "") {
		return uNum, uNum, nil
	}
	if uErr == nil && hasGroup {
		if gNum, gErr := strconv.Atoi(groupPart); gErr == nil {
			return uNum, gNum, nil
		}
	}

	files, err := readImageFiles(baseImg, "etc/passwd", "etc/group")
	if err != nil {
		return 0, 0, err
	}
	var passwdByName map[string]passwdEntry
	var passwdByUID map[int]passwdEntry
	var groupByName map[string]int
	if data, ok := files["etc/passwd"]; ok {
		passwdByName, passwdByUID = parsePasswd(bytes.NewReader(data))
	}
	if data, ok := files["etc/group"]; ok {
		groupByName = parseGroup(bytes.NewReader(data))
	}
	u, g, _, err := resolveUserMaps(trimmed, passwdByName, passwdByUID, groupByName, true)
	return u, g, err
}

func resolveUserMaps(
	spec string,
	passwdByName map[string]passwdEntry,
	passwdByUID map[int]passwdEntry,
	groupByName map[string]int,
	defaultGIDMatchesUID bool,
) (uid, gid int, home string, err error) {
	userPart, groupPart, hasGroup := strings.Cut(spec, ":")
	if userPart == "" {
		return 0, 0, "", fmt.Errorf("empty user in spec %q", spec)
	}

	if parsedUID, nerr := strconv.Atoi(userPart); nerr == nil {
		uid = parsedUID
		if entry, ok := passwdByUID[uid]; ok {
			gid = entry.gid
			home = entry.home
		} else if defaultGIDMatchesUID {
			gid = uid
		}
	} else {
		entry, ok := passwdByName[userPart]
		if !ok {
			return 0, 0, "", fmt.Errorf("unknown user %q in /etc/passwd", userPart)
		}
		uid = entry.uid
		gid = entry.gid
		home = entry.home
	}

	if hasGroup && groupPart != "" {
		if parsedGID, nerr := strconv.Atoi(groupPart); nerr == nil {
			gid = parsedGID
		} else if resolvedGID, ok := groupByName[groupPart]; ok {
			gid = resolvedGID
		} else {
			return 0, 0, "", fmt.Errorf("unknown group %q in /etc/group", groupPart)
		}
	}
	if home == "" {
		if uid == 0 {
			home = "/root"
		} else {
			home = "/"
		}
	}
	return uid, gid, home, nil
}

func readPasswdFromRootfs(rootfs string) (map[string]passwdEntry, map[int]passwdEntry) {
	if rootfs == "" {
		return nil, nil
	}
	_, hostPath, err := ResolveInRootfs(rootfs, "etc/passwd", true)
	if err != nil {
		return nil, nil
	}
	f, err := os.Open(hostPath)
	if err != nil {
		return nil, nil
	}
	defer func() { _ = f.Close() }()
	return parsePasswd(f)
}

func readGroupFromRootfs(rootfs string) map[string]int {
	if rootfs == "" {
		return nil
	}
	_, hostPath, err := ResolveInRootfs(rootfs, "etc/group", true)
	if err != nil {
		return nil
	}
	f, err := os.Open(hostPath)
	if err != nil {
		return nil
	}
	defer func() { _ = f.Close() }()
	return parseGroup(f)
}

func parsePasswd(r io.Reader) (map[string]passwdEntry, map[int]passwdEntry) {
	byName := make(map[string]passwdEntry)
	byUID := make(map[int]passwdEntry)
	sc := bufio.NewScanner(r)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		fields := strings.Split(line, ":")
		if len(fields) < 4 {
			continue
		}
		uid, uerr := strconv.Atoi(fields[2])
		gid, gerr := strconv.Atoi(fields[3])
		if uerr != nil || gerr != nil {
			continue
		}
		home := "/"
		if len(fields) >= 6 && fields[5] != "" {
			home = fields[5]
		}
		entry := passwdEntry{name: fields[0], uid: uid, gid: gid, home: home}
		byName[entry.name] = entry
		if _, exists := byUID[uid]; !exists {
			byUID[uid] = entry
		}
	}
	return byName, byUID
}

func parseGroup(r io.Reader) map[string]int {
	byName := make(map[string]int)
	sc := bufio.NewScanner(r)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		fields := strings.Split(line, ":")
		if len(fields) < 3 {
			continue
		}
		gid, err := strconv.Atoi(fields[2])
		if err != nil {
			continue
		}
		byName[fields[0]] = gid
	}
	return byName
}

// readImageFiles scans layers top-down to retrieve final contents of specific paths without full unpack.
func readImageFiles(img v1.Image, targets ...string) (map[string][]byte, error) {
	want := make(map[string]bool, len(targets))
	for _, t := range targets {
		want[normalizeMetaKey(t)] = true
	}
	result := make(map[string][]byte, len(targets))
	deleted := make(map[string]bool)

	layers, err := img.Layers()
	if err != nil {
		return nil, err
	}
	for i := len(layers) - 1; i >= 0 && len(result)+len(deleted) < len(want); i-- {
		rc, err := layers[i].Uncompressed()
		if err != nil {
			return nil, err
		}
		err = scanLayerForTargets(rc, want, result, deleted)
		_ = rc.Close()
		if err != nil {
			return nil, err
		}
	}
	return result, nil
}

func scanLayerForTargets(r io.Reader, want map[string]bool, result map[string][]byte, deleted map[string]bool) error {
	tr := tar.NewReader(r)
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
		cleanRel, err := CleanTarPath(hdr.Name)
		if err != nil || cleanRel == "" {
			continue
		}
		base := path.Base(cleanRel)
		parent := path.Dir(cleanRel)
		if base == opaqueWhiteout {
			markPrefixDeleted(parent, want, result, deleted)
			continue
		}
		if targetRel, ok := strings.CutPrefix(base, whiteoutPrefix); ok {
			if parent != "." && parent != "" {
				targetRel = parent + "/" + targetRel
			}
			markPrefixDeleted(targetRel, want, result, deleted)
			continue
		}
		if !want[cleanRel] || deleted[cleanRel] {
			continue
		}
		if _, already := result[cleanRel]; already {
			continue
		}
		if hdr.Typeflag == tar.TypeReg || hdr.Typeflag == 0 {
			data, err := io.ReadAll(io.LimitReader(tr, 4*1024*1024))
			if err != nil {
				return err
			}
			result[cleanRel] = data
		}
	}
}

func markPrefixDeleted(prefix string, want map[string]bool, result map[string][]byte, deleted map[string]bool) {
	norm := normalizeMetaKey(prefix)
	for k := range want {
		if _, found := result[k]; found {
			continue
		}
		if norm == "" || k == norm || strings.HasPrefix(k, norm+"/") {
			deleted[k] = true
		}
	}
}
