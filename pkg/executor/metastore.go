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
	"fmt"
	"maps"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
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

// MetaStore stores virtual file metadata keyed by clean POSIX path relative to rootfs,
// indexed by parent directory so subtree deletions (whiteouts / directory replacements)
// run in O(subtree) instead of O(total rootfs entries).
type MetaStore struct {
	mu       sync.RWMutex
	entries  map[string]FileMeta
	children map[string]map[string]struct{}
	// track collects the paths set between BeginTrack and EndTrack; removed
	// records whether any path was deleted in that window.
	track   map[string]struct{}
	removed bool
}

// NewMetaStore constructs an empty MetaStore.
func NewMetaStore() *MetaStore {
	return &MetaStore{
		entries:  make(map[string]FileMeta),
		children: make(map[string]map[string]struct{}),
	}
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

func metaParent(p string) string {
	idx := strings.LastIndexByte(p, '/')
	if idx < 0 {
		return ""
	}
	return p[:idx]
}

// linkAncestorsLocked attaches p to its parent directory chain, stopping at the
// first ancestor link that is already indexed.
func (m *MetaStore) linkAncestorsLocked(p string) {
	if m.children == nil {
		m.children = make(map[string]map[string]struct{})
	}
	cur := p
	for cur != "" {
		par := metaParent(cur)
		ch := m.children[par]
		if ch == nil {
			ch = make(map[string]struct{}, 4)
			m.children[par] = ch
		}
		if _, exists := ch[cur]; exists {
			return
		}
		ch[cur] = struct{}{}
		cur = par
	}
}

// Set records metadata for a clean relative POSIX path.
func (m *MetaStore) Set(relPath string, meta FileMeta) {
	p := normalizeMetaKey(relPath)
	if p == "" {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.entries == nil {
		m.entries = make(map[string]FileMeta)
	}
	if _, existed := m.entries[p]; !existed {
		m.linkAncestorsLocked(p)
	}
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
	if len(m.children[p]) == 0 {
		m.unlinkEmptyChainLocked(p)
	}
	m.removed = m.removed || m.track != nil
}

func (m *MetaStore) unlinkEmptyChainLocked(p string) {
	cur := p
	for cur != "" {
		if _, hasEntry := m.entries[cur]; hasEntry {
			return
		}
		if len(m.children[cur]) > 0 {
			return
		}
		delete(m.children, cur)
		par := metaParent(cur)
		if ch := m.children[par]; ch != nil {
			delete(ch, cur)
		}
		cur = par
	}
}

// DeleteTree removes relPath and all descendants beneath it in O(subtree size).
func (m *MetaStore) DeleteTree(relPath string) {
	p := normalizeMetaKey(relPath)
	m.mu.Lock()
	defer m.mu.Unlock()
	m.removed = m.removed || m.track != nil
	if p == "" {
		clear(m.entries)
		clear(m.children)
		return
	}
	m.deleteDescendantsLocked(p)
	delete(m.entries, p)
	m.unlinkEmptyChainLocked(p)
}

// ClearDir removes all descendants beneath dirRel while preserving dirRel itself in O(subtree size).
func (m *MetaStore) ClearDir(dirRel string) {
	p := normalizeMetaKey(dirRel)
	m.mu.Lock()
	defer m.mu.Unlock()
	m.removed = m.removed || m.track != nil
	if p == "" {
		clear(m.entries)
		clear(m.children)
		return
	}
	m.deleteDescendantsLocked(p)
}

func (m *MetaStore) deleteDescendantsLocked(root string) {
	ch := m.children[root]
	if len(ch) == 0 {
		return
	}
	stack := make([]string, 0, len(ch))
	for child := range ch {
		stack = append(stack, child)
	}
	delete(m.children, root)
	for len(stack) > 0 {
		n := len(stack) - 1
		cur := stack[n]
		stack = stack[:n]
		delete(m.entries, cur)
		if sub := m.children[cur]; len(sub) > 0 {
			for c := range sub {
				stack = append(stack, c)
			}
			delete(m.children, cur)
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
	chCopy := make(map[string]map[string]struct{}, len(m.children))
	for k, v := range m.children {
		chCopy[k] = maps.Clone(v)
	}
	return &MetaStore{
		entries:  maps.Clone(m.entries),
		children: chCopy,
	}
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
		candidateRel := seg
		if len(resolved) > 0 {
			candidateRel = strings.Join(resolved, "/") + "/" + seg
		}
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
