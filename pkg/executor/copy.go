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
	"compress/bzip2"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
)

type copySink interface {
	EnsureDir(relPath string, uid, gid int, mode int64, explicitOwner bool) error
	WriteFile(relPath, srcHost string, size int64, uid, gid int, mode int64, modTime time.Time, ownedTemp bool) error
	WriteSymlink(relPath, target string, uid, gid int, modTime time.Time) error
	IsDir(relPath string) bool
}

type fastEntry struct {
	relPath   string
	isDir     bool
	isSymlink bool
	srcHost   string
	linkname  string
	size      int64
	uid       int
	gid       int
	mode      int64
	modTime   time.Time
	ownedTemp bool
}

type fastLayerBuilder struct {
	entries map[string]fastEntry
	now     time.Time
}

func newFastLayerBuilder(now time.Time) *fastLayerBuilder {
	return &fastLayerBuilder{
		entries: make(map[string]fastEntry),
		now:     now,
	}
}

func (b *fastLayerBuilder) EnsureDir(relPath string, uid, gid int, mode int64, explicitOwner bool) error {
	norm := normalizeMetaKey(relPath)
	if norm == "" {
		return nil
	}
	if mode == 0 {
		mode = defaultDirPerm
	}
	parts := strings.Split(norm, "/")
	cur := ""
	for idx, seg := range parts {
		if cur == "" {
			cur = seg
		} else {
			cur += "/" + seg
		}
		isFinal := idx == len(parts)-1
		existing, exists := b.entries[cur]
		if !exists {
			dirMode := int64(defaultDirPerm)
			if isFinal {
				dirMode = mode
			}
			b.entries[cur] = fastEntry{
				relPath: cur,
				isDir:   true,
				uid:     uid,
				gid:     gid,
				mode:    dirMode,
				modTime: b.now,
			}
			continue
		}
		if existing.isDir && explicitOwner {
			existing.uid = uid
			existing.gid = gid
			if isFinal && mode != 0 {
				existing.mode = mode
			}
			b.entries[cur] = existing
		}
	}
	return nil
}

func (b *fastLayerBuilder) WriteFile(
	relPath, srcHost string,
	size int64,
	uid, gid int,
	mode int64,
	modTime time.Time,
	ownedTemp bool,
) error {
	norm := normalizeMetaKey(relPath)
	if norm == "" {
		return fmt.Errorf("cannot overwrite root directory with file")
	}
	if parent := path.Dir(norm); parent != "." && parent != "" {
		if err := b.EnsureDir(parent, uid, gid, defaultDirPerm, false); err != nil {
			return err
		}
	}
	if old, ok := b.entries[norm]; ok && old.ownedTemp && old.srcHost != srcHost {
		_ = os.Remove(old.srcHost)
	}
	if modTime.IsZero() {
		modTime = b.now
	}
	b.entries[norm] = fastEntry{
		relPath:   norm,
		srcHost:   srcHost,
		size:      size,
		uid:       uid,
		gid:       gid,
		mode:      mode,
		modTime:   modTime,
		ownedTemp: ownedTemp,
	}
	return nil
}

func (b *fastLayerBuilder) WriteSymlink(relPath, target string, uid, gid int, modTime time.Time) error {
	norm := normalizeMetaKey(relPath)
	if norm == "" {
		return fmt.Errorf("cannot overwrite root directory with symlink")
	}
	if parent := path.Dir(norm); parent != "." && parent != "" {
		if err := b.EnsureDir(parent, uid, gid, defaultDirPerm, false); err != nil {
			return err
		}
	}
	if modTime.IsZero() {
		modTime = b.now
	}
	b.entries[norm] = fastEntry{
		relPath:   norm,
		isSymlink: true,
		linkname:  target,
		uid:       uid,
		gid:       gid,
		mode:      0o777,
		modTime:   modTime,
	}
	return nil
}

func (b *fastLayerBuilder) IsDir(relPath string) bool {
	norm := normalizeMetaKey(relPath)
	if norm == "" {
		return true
	}
	entry, ok := b.entries[norm]
	return ok && entry.isDir
}

func (b *fastLayerBuilder) WriteTar(tarOutPath string) (bool, error) {
	if len(b.entries) == 0 {
		return false, nil
	}
	defer b.cleanupTempFiles()

	if err := os.MkdirAll(filepath.Dir(tarOutPath), defaultDirPerm); err != nil {
		return false, fmt.Errorf("create layer dir: %w", err)
	}
	out, err := os.Create(tarOutPath)
	if err != nil {
		return false, fmt.Errorf("create fast layer tar %q: %w", tarOutPath, err)
	}
	tw := tar.NewWriter(out)

	keys := slices.Sorted(maps.Keys(b.entries))
	for _, k := range keys {
		entry := b.entries[k]
		if err := writeFastEntry(tw, entry); err != nil {
			_ = tw.Close()
			_ = out.Close()
			_ = os.Remove(tarOutPath)
			return false, err
		}
	}
	if err := tw.Close(); err != nil {
		_ = out.Close()
		return false, fmt.Errorf("close fast tar writer: %w", err)
	}
	if err := out.Close(); err != nil {
		return false, fmt.Errorf("close fast tar file %q: %w", tarOutPath, err)
	}
	return true, nil
}

func (b *fastLayerBuilder) cleanupTempFiles() {
	for _, entry := range b.entries {
		if entry.ownedTemp && entry.srcHost != "" {
			_ = os.Remove(entry.srcHost)
		}
	}
}

func writeFastEntry(tw *tar.Writer, entry fastEntry) error {
	if entry.isDir {
		hdr := &tar.Header{
			Name:     strings.TrimSuffix(entry.relPath, "/") + "/",
			Mode:     entry.mode,
			Uid:      entry.uid,
			Gid:      entry.gid,
			ModTime:  entry.modTime,
			Typeflag: tar.TypeDir,
			Format:   tar.FormatPAX,
		}
		return tw.WriteHeader(hdr)
	}
	if entry.isSymlink {
		hdr := &tar.Header{
			Name:     entry.relPath,
			Linkname: entry.linkname,
			Mode:     0o777,
			Uid:      entry.uid,
			Gid:      entry.gid,
			ModTime:  entry.modTime,
			Typeflag: tar.TypeSymlink,
			Format:   tar.FormatPAX,
		}
		return tw.WriteHeader(hdr)
	}
	f, err := os.Open(entry.srcHost)
	if err != nil {
		return fmt.Errorf("open source file %q: %w", entry.srcHost, err)
	}
	defer func() { _ = f.Close() }()

	hdr := &tar.Header{
		Name:     entry.relPath,
		Mode:     entry.mode,
		Uid:      entry.uid,
		Gid:      entry.gid,
		Size:     entry.size,
		ModTime:  entry.modTime,
		Typeflag: tar.TypeReg,
		Format:   tar.FormatPAX,
	}
	if err := tw.WriteHeader(hdr); err != nil {
		return err
	}
	if _, err := io.CopyN(tw, f, entry.size); err != nil {
		return fmt.Errorf("stream %q into tar: %w", entry.relPath, err)
	}
	return nil
}

type rootfsCopySink struct {
	rootfs string
	ms     *MetaStore
	now    time.Time
}

func (s *rootfsCopySink) EnsureDir(relPath string, uid, gid int, mode int64, explicitOwner bool) error {
	norm := normalizeMetaKey(relPath)
	if norm == "" {
		return nil
	}
	if mode == 0 {
		mode = defaultDirPerm
	}
	parts := strings.Split(norm, "/")
	cur := ""
	for idx, seg := range parts {
		if cur == "" {
			cur = seg
		} else {
			cur += "/" + seg
		}
		isFinal := idx == len(parts)-1
		resolvedRel, hostPath, err := ResolveInRootfs(s.rootfs, cur, true)
		if err != nil {
			return err
		}
		info, lerr := os.Lstat(hostPath)
		if errors.Is(lerr, fs.ErrNotExist) {
			dirMode := int64(defaultDirPerm)
			if isFinal {
				dirMode = mode
			}
			if merr := os.Mkdir(hostPath, diskDirMode(dirMode)); merr != nil {
				return fmt.Errorf("mkdir %q: %w", resolvedRel, merr)
			}
			s.ms.Set(resolvedRel, FileMeta{
				UID:     uid,
				GID:     gid,
				Mode:    dirMode,
				Type:    tar.TypeDir,
				ModTime: s.now,
			})
			continue
		}
		if lerr != nil {
			return lerr
		}
		if !info.IsDir() {
			return fmt.Errorf("destination parent %q exists and is not a directory", resolvedRel)
		}
		if explicitOwner && isFinal {
			oldMeta, ok := s.ms.Get(resolvedRel)
			if !ok {
				oldMeta = FileMeta{Mode: fullModeFromFS(info.Mode()), Type: tar.TypeDir, ModTime: info.ModTime()}
			}
			oldMeta.UID = uid
			oldMeta.GID = gid
			if mode != 0 {
				oldMeta.Mode = mode
			}
			s.ms.Set(resolvedRel, oldMeta)
		}
	}
	return nil
}

func (s *rootfsCopySink) WriteFile(
	relPath, srcHost string,
	size int64,
	uid, gid int,
	mode int64,
	modTime time.Time,
	ownedTemp bool,
) error {
	if ownedTemp {
		defer func() { _ = os.Remove(srcHost) }()
	}
	norm := normalizeMetaKey(relPath)
	if norm == "" {
		return fmt.Errorf("cannot overwrite rootfs root with file")
	}
	parent := path.Dir(norm)
	if parent != "." && parent != "" {
		if err := s.EnsureDir(parent, uid, gid, defaultDirPerm, false); err != nil {
			return err
		}
	}
	resolvedRel, destHost, err := ResolveInRootfs(s.rootfs, norm, false)
	if err != nil {
		return err
	}
	if err := removeExisting(destHost); err != nil {
		return err
	}

	srcFile, err := os.Open(srcHost)
	if err != nil {
		return err
	}
	defer func() { _ = srcFile.Close() }()

	dstFile, err := os.OpenFile(destHost, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, diskFileMode(mode))
	if err != nil {
		return err
	}
	_, copyErr := io.CopyN(dstFile, srcFile, size)
	closeErr := dstFile.Close()
	if copyErr != nil {
		return copyErr
	}
	if closeErr != nil {
		return closeErr
	}
	if modTime.IsZero() {
		modTime = s.now
	}
	_ = os.Chtimes(destHost, modTime, modTime)
	s.ms.Set(resolvedRel, FileMeta{
		UID:     uid,
		GID:     gid,
		Mode:    mode,
		Type:    tar.TypeReg,
		ModTime: modTime,
	})
	return nil
}

func (s *rootfsCopySink) WriteSymlink(relPath, target string, uid, gid int, modTime time.Time) error {
	norm := normalizeMetaKey(relPath)
	if norm == "" {
		return fmt.Errorf("cannot overwrite rootfs root with symlink")
	}
	parent := path.Dir(norm)
	if parent != "." && parent != "" {
		if err := s.EnsureDir(parent, uid, gid, defaultDirPerm, false); err != nil {
			return err
		}
	}
	resolvedRel, destHost, err := ResolveInRootfs(s.rootfs, norm, false)
	if err != nil {
		return err
	}
	if err := removeExisting(destHost); err != nil {
		return err
	}
	if err := os.Symlink(target, destHost); err != nil {
		return err
	}
	if modTime.IsZero() {
		modTime = s.now
	}
	s.ms.Set(resolvedRel, FileMeta{
		UID:      uid,
		GID:      gid,
		Mode:     0o777,
		Type:     tar.TypeSymlink,
		Linkname: target,
		ModTime:  modTime,
	})
	return nil
}

func (s *rootfsCopySink) IsDir(relPath string) bool {
	norm := normalizeMetaKey(relPath)
	if norm == "" {
		return true
	}
	_, hostPath, err := ResolveInRootfs(s.rootfs, norm, true)
	if err != nil {
		return false
	}
	info, err := os.Stat(hostPath)
	return err == nil && info.IsDir()
}

func extractArchiveToRootfs(
	archivePath, destDirRel, rootfs string,
	ms *MetaStore,
	chownUID, chownGID *int,
	chmodMode *int64,
) error {
	f, err := os.Open(archivePath)
	if err != nil {
		return fmt.Errorf("open archive %q: %w", archivePath, err)
	}
	defer func() { _ = f.Close() }()

	header := make([]byte, 3)
	n, _ := io.ReadFull(f, header)
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return err
	}

	var reader io.Reader = f
	if n >= 2 && header[0] == 0x1f && header[1] == 0x8b {
		gz, gerr := gzip.NewReader(f)
		if gerr != nil {
			return fmt.Errorf("open gzip archive %q: %w", archivePath, gerr)
		}
		defer func() { _ = gz.Close() }()
		reader = gz
	} else if n >= 3 && string(header[:3]) == "BZh" {
		reader = bzip2.NewReader(f)
	}

	destNorm := normalizeMetaKey(destDirRel)
	targetRoot := rootfs
	if destNorm != "" {
		if _, _, err := ensureParentDirs(rootfs, destNorm, ms); err != nil {
			return err
		}
		_, resolvedDest, err := ResolveInRootfs(rootfs, destNorm, true)
		if err != nil {
			return err
		}
		targetRoot = resolvedDest
	}

	tempMS := NewMetaStore()
	if err := UnpackLayerTar(reader, targetRoot, tempMS); err != nil {
		return fmt.Errorf("extract tar %q: %w", archivePath, err)
	}

	for rel, meta := range tempMS.entries {
		fullRel := rel
		if destNorm != "" {
			fullRel = destNorm + "/" + rel
		}
		if chownUID != nil && chownGID != nil {
			meta.UID = *chownUID
			meta.GID = *chownGID
		}
		if chmodMode != nil && meta.Type != tar.TypeSymlink {
			meta.Mode = *chmodMode
		}
		ms.Set(fullRel, meta)
	}
	return nil
}

func resolveWorkdirPath(curWorkDir, nextPath string) string {
	cleaned := path.Clean(nextPath)
	if path.IsAbs(nextPath) {
		return cleaned
	}
	base := curWorkDir
	if base == "" {
		base = "/"
	}
	return path.Clean(path.Join(base, cleaned))
}

func resolveDestPath(curWorkDir, rawDest string) (destRel string, trailingSlash bool) {
	trailingSlash = strings.HasSuffix(rawDest, "/") || rawDest == "." ||
		rawDest == "./" || strings.HasSuffix(rawDest, "/.") || rawDest == "/"
	var absDest string
	if path.IsAbs(rawDest) {
		absDest = path.Clean(rawDest)
	} else {
		base := curWorkDir
		if base == "" {
			base = "/"
		}
		absDest = path.Clean(path.Join(base, rawDest))
	}
	return strings.TrimPrefix(absDest, "/"), trailingSlash
}

func parseChmodMode(spec string) (*int64, error) {
	trimmed := strings.TrimSpace(spec)
	if trimmed == "" {
		return nil, nil
	}
	parsed, err := strconv.ParseInt(trimmed, 8, 64)
	if err != nil || parsed < 0 || parsed > specialBitMask {
		return nil, fmt.Errorf("invalid --chmod %q: %w", spec, err)
	}
	return &parsed, nil
}

type matchedSource struct {
	relPath  string
	hostPath string
	info     fs.FileInfo
}

func copySourcesToSink(
	srcPaths []string,
	rawDest string,
	curWorkDir string,
	srcRoot string,
	srcMeta *MetaStore,
	plan *PlannedDockerfile,
	respectIgnore bool,
	sink copySink,
	uid, gid int,
	explicitOwner bool,
	chmodMode *int64,
) error {
	var allMatches []matchedSource
	for _, rawSrc := range srcPaths {
		matches, err := matchSourcePattern(srcRoot, rawSrc, plan, respectIgnore)
		if err != nil {
			return err
		}
		if len(matches) == 0 {
			return fmt.Errorf("COPY/ADD source %q matched no files", rawSrc)
		}
		allMatches = append(allMatches, matches...)
	}

	destRel, trailingSlash := resolveDestPath(curWorkDir, rawDest)
	destIsDir := trailingSlash || len(allMatches) > 1 || sink.IsDir(destRel)

	for _, match := range allMatches {
		if match.info.IsDir() {
			if err := copyDirContents(
				match.hostPath, match.relPath, destRel,
				srcMeta, plan, respectIgnore, sink, uid, gid, explicitOwner, chmodMode,
			); err != nil {
				return err
			}
			continue
		}
		targetRel := destRel
		if destIsDir {
			baseName := path.Base(match.relPath)
			if destRel == "" {
				targetRel = baseName
			} else {
				targetRel = destRel + "/" + baseName
			}
		}
		if err := copySingleEntry(
			match.hostPath, match.relPath, targetRel, match.info,
			srcMeta, sink, uid, gid, chmodMode,
		); err != nil {
			return err
		}
	}
	return nil
}

func matchSourcePattern(
	srcRoot, rawSrc string,
	plan *PlannedDockerfile,
	respectIgnore bool,
) ([]matchedSource, error) {
	cleaned, err := CleanTarPath(rawSrc)
	if err != nil {
		return nil, fmt.Errorf("invalid source path %q: %w", rawSrc, err)
	}

	if cleaned == "" {
		info, serr := os.Stat(srcRoot)
		if serr != nil {
			return nil, fmt.Errorf("stat source root %q: %w", srcRoot, serr)
		}
		return []matchedSource{{relPath: "", hostPath: srcRoot, info: info}}, nil
	}

	if hasGlobMeta(cleaned) {
		patternHost := filepath.Join(srcRoot, filepath.FromSlash(cleaned))
		globMatches, gerr := filepath.Glob(patternHost)
		if gerr != nil {
			return nil, fmt.Errorf("glob %q: %w", rawSrc, gerr)
		}
		slices.Sort(globMatches)
		out := make([]matchedSource, 0, len(globMatches))
		for _, hostMatch := range globMatches {
			relOS, rerr := filepath.Rel(srcRoot, hostMatch)
			if rerr != nil {
				continue
			}
			rel := filepath.ToSlash(relOS)
			if respectIgnore && plan != nil {
				ignored, ierr := plan.IsIgnored(rel)
				if ierr != nil {
					return nil, ierr
				}
				if ignored {
					continue
				}
			}
			info, lerr := os.Lstat(hostMatch)
			if lerr != nil {
				return nil, lerr
			}
			out = append(out, matchedSource{relPath: rel, hostPath: hostMatch, info: info})
		}
		return out, nil
	}

	resolvedRel, hostPath, err := ResolveInRootfs(srcRoot, cleaned, true)
	if err != nil {
		return nil, err
	}
	info, err := os.Lstat(hostPath)
	if err != nil {
		return nil, fmt.Errorf("stat source %q: %w", rawSrc, err)
	}
	if respectIgnore && plan != nil && !info.IsDir() {
		ignored, ierr := plan.IsIgnored(cleaned)
		if ierr != nil {
			return nil, ierr
		}
		if ignored {
			return nil, nil
		}
	}
	return []matchedSource{{relPath: resolvedRel, hostPath: hostPath, info: info}}, nil
}

func hasGlobMeta(s string) bool {
	return strings.ContainsAny(s, "*?[")
}

func copyDirContents(
	dirHost, dirRel, destRel string,
	srcMeta *MetaStore,
	plan *PlannedDockerfile,
	respectIgnore bool,
	sink copySink,
	uid, gid int,
	explicitOwner bool,
	chmodMode *int64,
) error {
	hasExceptions := plan != nil && plan.HasIgnoreExceptions

	if destRel != "" {
		if err := sink.EnsureDir(destRel, uid, gid, defaultDirPerm, explicitOwner); err != nil {
			return err
		}
	}

	return filepath.WalkDir(dirHost, func(fullPath string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		subRelOS, err := filepath.Rel(dirHost, fullPath)
		if err != nil {
			return err
		}
		if subRelOS == "." {
			return nil
		}
		subRel := filepath.ToSlash(subRelOS)

		ctxRel := subRel
		if dirRel != "" {
			ctxRel = dirRel + "/" + subRel
		}
		if respectIgnore && plan != nil {
			ignored, ierr := plan.IsIgnored(ctxRel)
			if ierr != nil {
				return ierr
			}
			if ignored {
				if d.IsDir() && !hasExceptions {
					return filepath.SkipDir
				}
				if d.IsDir() && hasExceptions {
					return nil
				}
				return nil
			}
		}

		targetRel := subRel
		if destRel != "" {
			targetRel = destRel + "/" + subRel
		}

		info, err := d.Info()
		if err != nil {
			return err
		}
		if info.IsDir() {
			dirMode := modeForSource(ctxRel, info, srcMeta, chmodMode)
			return sink.EnsureDir(targetRel, uid, gid, dirMode, explicitOwner)
		}
		return copySingleEntry(fullPath, ctxRel, targetRel, info, srcMeta, sink, uid, gid, chmodMode)
	})
}

func copySingleEntry(
	srcHost, srcRel, destRel string,
	info fs.FileInfo,
	srcMeta *MetaStore,
	sink copySink,
	uid, gid int,
	chmodMode *int64,
) error {
	if info.Mode()&os.ModeSymlink != 0 {
		target, err := os.Readlink(srcHost)
		if err != nil {
			return fmt.Errorf("readlink %q: %w", srcRel, err)
		}
		return sink.WriteSymlink(destRel, target, uid, gid, info.ModTime())
	}
	mode := modeForSource(srcRel, info, srcMeta, chmodMode)
	return sink.WriteFile(destRel, srcHost, info.Size(), uid, gid, mode, info.ModTime(), false)
}

func modeForSource(srcRel string, info fs.FileInfo, srcMeta *MetaStore, chmodMode *int64) int64 {
	if chmodMode != nil {
		return *chmodMode
	}
	if srcMeta != nil {
		if meta, ok := srcMeta.Get(srcRel); ok && meta.Mode != 0 {
			return meta.Mode
		}
	}
	return fullModeFromFS(info.Mode())
}

func downloadURLToTemp(
	ctx context.Context,
	client *http.Client,
	rawURL, tmpDir string,
) (tempPath, baseName string, size int64, err error) {
	parsedURL, err := url.Parse(rawURL)
	if err != nil {
		return "", "", 0, fmt.Errorf("parse ADD URL %q: %w", rawURL, err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return "", "", 0, fmt.Errorf("create request for %q: %w", rawURL, err)
	}
	resp, err := client.Do(req)
	if err != nil {
		return "", "", 0, fmt.Errorf("fetch %q: %w", rawURL, err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", "", 0, fmt.Errorf("fetch %q: unexpected HTTP status %s", rawURL, resp.Status)
	}

	if err := os.MkdirAll(tmpDir, defaultDirPerm); err != nil {
		return "", "", 0, err
	}
	tmpFile, err := os.CreateTemp(tmpDir, "add-url-*")
	if err != nil {
		return "", "", 0, err
	}
	written, copyErr := io.Copy(tmpFile, resp.Body)
	closeErr := tmpFile.Close()
	if copyErr != nil {
		_ = os.Remove(tmpFile.Name())
		return "", "", 0, fmt.Errorf("download %q: %w", rawURL, copyErr)
	}
	if closeErr != nil {
		_ = os.Remove(tmpFile.Name())
		return "", "", 0, closeErr
	}

	namePart := path.Base(parsedURL.Path)
	if namePart == "" || namePart == "." || namePart == "/" {
		namePart = "index"
	}
	return tmpFile.Name(), namePart, written, nil
}
