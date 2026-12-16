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
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"
)

// devIno uniquely identifies an inode without heap-allocating formatted strings.
type devIno struct {
	Dev uint64
	Ino uint64
}

func (d devIno) valid() bool {
	return d.Dev != 0 || d.Ino != 0
}

// SnapshotEntry captures host filesystem attributes used for pre/post RUN diffing.
type SnapshotEntry struct {
	Mode        fs.FileMode
	Size        int64
	ModTimeNano int64
	CtimeNano   int64
	Linkname    string
	DevIno      devIno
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
	topEntries, err := os.ReadDir(rootfs)
	if err != nil {
		return nil, nil, fmt.Errorf("snapshot rootfs %q: %w", rootfs, err)
	}
	if len(topEntries) == 0 {
		return make(map[string]SnapshotEntry), nil, nil
	}

	type shardResult struct {
		snap    map[string]SnapshotEntry
		changed []string
		err     error
	}
	workers := min(max(runtime.GOMAXPROCS(0), 1), 8, len(topEntries))
	// Small trees skip goroutine overhead.
	if workers <= 1 || len(topEntries) <= 2 {
		snap := make(map[string]SnapshotEntry)
		var changed []string
		for _, de := range topEntries {
			if err := walkTopEntry(rootfs, de, normalize, snap, &changed); err != nil {
				return nil, nil, fmt.Errorf("snapshot rootfs %q: %w", rootfs, err)
			}
		}
		return snap, changed, nil
	}

	jobs := make(chan fs.DirEntry, len(topEntries))
	for _, de := range topEntries {
		jobs <- de
	}
	close(jobs)

	results := make([]shardResult, workers)
	var wg sync.WaitGroup
	for i := range workers {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			localSnap := make(map[string]SnapshotEntry, 256)
			var localChanged []string
			for de := range jobs {
				if werr := walkTopEntry(rootfs, de, normalize, localSnap, &localChanged); werr != nil {
					results[idx].err = werr
					return
				}
			}
			results[idx] = shardResult{snap: localSnap, changed: localChanged}
		}(i)
	}
	wg.Wait()

	total := 0
	changedTotal := 0
	for i := range results {
		if results[i].err != nil {
			return nil, nil, fmt.Errorf("snapshot rootfs %q: %w", rootfs, results[i].err)
		}
		total += len(results[i].snap)
		changedTotal += len(results[i].changed)
	}
	snap := make(map[string]SnapshotEntry, total)
	changed := make([]string, 0, changedTotal)
	for i := range results {
		maps.Copy(snap, results[i].snap)
		changed = append(changed, results[i].changed...)
	}
	return snap, changed, nil
}

func walkTopEntry(
	rootfs string,
	de fs.DirEntry,
	normalize bool,
	snap map[string]SnapshotEntry,
	changed *[]string,
) error {
	name := de.Name()
	if isKernelPseudoPath(name) {
		return nil
	}
	full := filepath.Join(rootfs, name)
	if !de.IsDir() {
		info, err := de.Info()
		if err != nil {
			return err
		}
		if entry, ok := snapshotEntryFor(full, info); ok {
			snap[name] = entry
			if normalize && normalizeHostPerm(full, info) {
				*changed = append(*changed, name)
			}
		}
		return nil
	}
	return walkDirFast(full, name, normalize, snap, changed)
}

func walkDirFast(dirHost, dirRel string, normalize bool, snap map[string]SnapshotEntry, changed *[]string) error {
	info, err := os.Lstat(dirHost)
	if err != nil {
		return err
	}
	if entry, ok := snapshotEntryFor(dirHost, info); ok {
		snap[dirRel] = entry
		if normalize && normalizeHostPerm(dirHost, info) {
			*changed = append(*changed, dirRel)
		}
	}
	des, err := os.ReadDir(dirHost)
	if err != nil {
		return err
	}
	for _, de := range des {
		childName := de.Name()
		childRel := dirRel + "/" + childName
		if isKernelPseudoPath(childRel) {
			continue
		}
		childHost := filepath.Join(dirHost, childName)
		if de.IsDir() {
			if err := walkDirFast(childHost, childRel, normalize, snap, changed); err != nil {
				return err
			}
			continue
		}
		cinfo, ierr := de.Info()
		if ierr != nil {
			return ierr
		}
		if entry, ok := snapshotEntryFor(childHost, cinfo); ok {
			snap[childRel] = entry
			if normalize && normalizeHostPerm(childHost, cinfo) {
				*changed = append(*changed, childRel)
			}
		}
	}
	return nil
}

// snapshotEntryFor builds the snapshot entry of one path, or false for sockets
// and devices, which are never part of a layer.
func snapshotEntryFor(fullPath string, info fs.FileInfo) (SnapshotEntry, bool) {
	m := info.Mode()
	if m&(fs.ModeSocket|fs.ModeDevice|fs.ModeCharDevice|fs.ModeIrregular) != 0 {
		return SnapshotEntry{}, false
	}
	entry := SnapshotEntry{
		Mode:        m,
		Size:        info.Size(),
		ModTimeNano: info.ModTime().UnixNano(),
		CtimeNano:   statCtimeNano(info),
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
		entry.DevIno = devIno{Dev: uint64(st.Dev), Ino: uint64(st.Ino)} //nolint:unconvert // Dev/Ino widths vary across OSes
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
		if entry, ok := snapshotEntryFor(fullPath, info); ok {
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
	items := make([]diffItem, 0, len(deleted)+64)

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

	// Scan post without sorting all N entries up front; only the K changed items are sorted below.
	for relPath, cur := range post {
		prev, existed := pre[relPath]
		metaAttrChanged := existed && isAttrOnlyChange(prev, cur, ms, relPath)
		if existed && snapshotEqual(prev, cur) && !metaAttrChanged {
			continue
		}
		if excludeUnchanged[relPath] && existed &&
			cur.Size == prev.Size && cur.ModTimeNano == prev.ModTimeNano && cur.Linkname == prev.Linkname {
			continue
		}
		// Skip existing directories whose file type and full mode bits did not change (only mtime bumped by child edits).
		if cur.IsDir && existed && prev.IsDir && fullModeFromFS(cur.Mode) == fullModeFromFS(prev.Mode) && !metaAttrChanged {
			continue
		}
		if existed && prev.IsDir && !cur.IsDir {
			ms.DeleteTree(relPath)
		}
		meta := mergeSnapshotMeta(relPath, cur, prev, existed, metaAttrChanged, ms, defaultUID, defaultGID)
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

func hasNonDirAncestorInPost(relPath string, post map[string]SnapshotEntry) bool {
	for p := path.Dir(relPath); p != "." && p != ""; p = path.Dir(p) {
		if entry, exists := post[p]; exists && !entry.IsDir {
			return true
		}
	}
	return false
}

func isAttrOnlyChange(prev, cur SnapshotEntry, ms *MetaStore, relPath string) bool {
	if cur.IsSymlink || cur.CtimeNano == 0 || prev.CtimeNano == 0 || cur.CtimeNano == prev.CtimeNano {
		return false
	}
	if cur.ModTimeNano != prev.ModTimeNano || cur.Size != prev.Size ||
		cur.IsDir != prev.IsDir || cur.IsFifo != prev.IsFifo {
		return false
	}
	oldMeta, ok := ms.Get(relPath)
	return ok && oldMeta.Mode != fullModeFromFS(cur.Mode)
}

func collectDeletedPaths(pre, post map[string]SnapshotEntry, excluded map[string]bool) []string {
	var raw []string
	for relPath := range pre {
		if excluded[relPath] {
			continue
		}
		if _, exists := post[relPath]; !exists {
			if hasNonDirAncestorInPost(relPath, post) {
				continue
			}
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
	existed, metaAttrChanged bool,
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
	if sameType && hasOld && !metaAttrChanged {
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
	seenInodes := make(map[devIno]string)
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

func writeDiffTarItem(rootfs string, tw *tar.Writer, item diffItem, seenInodes map[devIno]string) error {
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

	if item.entry.DevIno.valid() {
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
