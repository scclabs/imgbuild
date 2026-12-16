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
	"crypto/sha256"
	"encoding/hex"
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

	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/moby/buildkit/frontend/dockerfile/instructions"
)

type copySink interface {
	// EnsureDir makes sure relPath is a directory; it only sets the owner and
	// mode of an existing directory when explicitOwner is true.
	EnsureDir(relPath string, uid, gid int, mode int64, explicitOwner bool) error
	// WriteDir writes a directory copied from a source.
	WriteDir(relPath string, uid, gid int, mode int64, explicitOwner bool) error
	// WriteFile writes size bytes of src; a temp src is owned and removed by the sink.
	WriteFile(relPath string, src sourceFile, size int64, uid, gid int, mode int64, modTime time.Time) error
	WriteSymlink(relPath, target string, uid, gid int, modTime time.Time) error
	IsDir(relPath string) bool
}

type fastEntry struct {
	relPath   string
	isDir     bool
	implicit  bool
	isSymlink bool
	src       sourceFile
	linkname  string
	size      int64
	uid       int
	gid       int
	mode      int64
	modTime   time.Time
}

// fastLayerBuilder collects the entries of a stage that never unpacks its base
// image and writes them as one layer.
type fastLayerBuilder struct {
	entries map[string]fastEntry
	now     time.Time
	// scratch stages emit implicit parent directories; other stages rely on the
	// base image or on the runtime creating missing parents.
	scratch bool
	usr     *mergedUsrResolver
}

func newFastLayerBuilder(now time.Time, base v1.Image, scratch bool, lim Limits) *fastLayerBuilder {
	b := &fastLayerBuilder{
		entries: make(map[string]fastEntry),
		now:     now,
		scratch: scratch,
	}
	if !scratch && base != nil {
		b.usr = &mergedUsrResolver{img: base, limits: lim}
	}
	return b
}

// key normalizes relPath and rewrites it through the merged-/usr symlinks of
// the base image, so COPY app /bin/app writes usr/bin/app when bin -> usr/bin.
func (b *fastLayerBuilder) key(relPath string) (string, error) {
	norm := normalizeMetaKey(relPath)
	if b.usr == nil || norm == "" {
		return norm, nil
	}
	return b.usr.rewrite(norm)
}

func (b *fastLayerBuilder) EnsureDir(relPath string, uid, gid int, mode int64, explicitOwner bool) error {
	return b.ensureDir(relPath, uid, gid, mode, explicitOwner)
}

func (b *fastLayerBuilder) WriteDir(relPath string, uid, gid int, mode int64, _ bool) error {
	return b.ensureDir(relPath, uid, gid, mode, true)
}

// ensureDir records relPath as a directory; missing ancestors are implicit and
// the final directory is explicit when requested.
func (b *fastLayerBuilder) ensureDir(relPath string, uid, gid int, mode int64, explicit bool) error {
	norm, err := b.key(relPath)
	if err != nil || norm == "" {
		return err
	}
	if mode == 0 {
		mode = defaultDirPerm
	}
	parts := strings.Split(norm, "/")
	cur := ""
	for idx, seg := range parts {
		cur = joinRel(cur, seg)
		isFinal := idx == len(parts)-1
		existing, exists := b.entries[cur]
		if !exists {
			dirMode := int64(defaultDirPerm)
			dirUID, dirGID := 0, 0
			if isFinal {
				dirMode = mode
				if explicit {
					dirUID, dirGID = uid, gid
				}
			}
			b.entries[cur] = fastEntry{
				relPath:  cur,
				isDir:    true,
				implicit: !isFinal || !explicit,
				uid:      dirUID,
				gid:      dirGID,
				mode:     dirMode,
				modTime:  b.now,
			}
			continue
		}
		if !existing.isDir {
			if !isFinal {
				return fmt.Errorf("destination parent %q exists and is not a directory", cur)
			}
			b.dropTemp(cur, sourceFile{})
			b.entries[cur] = fastEntry{
				relPath:  cur,
				isDir:    true,
				implicit: !explicit,
				uid:      uid,
				gid:      gid,
				mode:     mode,
				modTime:  b.now,
			}
			continue
		}
		if isFinal && explicit {
			existing.uid = uid
			existing.gid = gid
			existing.mode = mode
			existing.implicit = false
			b.entries[cur] = existing
		}
	}
	return nil
}

func (b *fastLayerBuilder) WriteFile(
	relPath string,
	src sourceFile,
	size int64,
	uid, gid int,
	mode int64,
	modTime time.Time,
) error {
	norm, err := b.key(relPath)
	if err != nil {
		return err
	}
	if norm == "" {
		return fmt.Errorf("cannot overwrite root directory with file")
	}
	if parent := path.Dir(norm); parent != "." && parent != "" {
		if err := b.ensureDir(parent, 0, 0, defaultDirPerm, false); err != nil {
			return err
		}
	}
	b.dropSubtree(norm)
	b.dropTemp(norm, src)
	if modTime.IsZero() {
		modTime = b.now
	}
	b.entries[norm] = fastEntry{
		relPath: norm,
		src:     src,
		size:    size,
		uid:     uid,
		gid:     gid,
		mode:    mode,
		modTime: modTime,
	}
	return nil
}

// dropTemp removes the temp file of an entry about to be replaced.
func (b *fastLayerBuilder) dropTemp(norm string, next sourceFile) {
	if old, ok := b.entries[norm]; ok && old.src.temp != "" && old.src.temp != next.temp {
		_ = os.Remove(old.src.temp)
	}
}

// dropSubtree removes any buffered descendants under norm when a directory is
// overwritten by a regular file or symlink.
func (b *fastLayerBuilder) dropSubtree(norm string) {
	prefix := norm + "/"
	for k, e := range b.entries {
		if strings.HasPrefix(k, prefix) {
			if e.src.temp != "" {
				_ = os.Remove(e.src.temp)
			}
			delete(b.entries, k)
		}
	}
}

func (b *fastLayerBuilder) WriteSymlink(relPath, target string, uid, gid int, modTime time.Time) error {
	norm, err := b.key(relPath)
	if err != nil {
		return err
	}
	if norm == "" {
		return fmt.Errorf("cannot overwrite root directory with symlink")
	}
	if parent := path.Dir(norm); parent != "." && parent != "" {
		if err := b.ensureDir(parent, 0, 0, defaultDirPerm, false); err != nil {
			return err
		}
	}
	b.dropSubtree(norm)
	b.dropTemp(norm, sourceFile{})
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
	norm, err := b.key(relPath)
	if err != nil {
		return false
	}
	if norm == "" {
		return true
	}
	entry, ok := b.entries[norm]
	return ok && entry.isDir
}

// WriteTar streams the collected entries as a tar to w. It writes nothing and
// returns false when the stage produced no entry.
func (b *fastLayerBuilder) WriteTar(w io.Writer) (bool, error) {
	defer b.cleanupTempFiles()
	keys := slices.Sorted(maps.Keys(b.entries))
	hasChild := make(map[string]bool, len(keys))
	for _, k := range keys {
		for p := path.Dir(k); p != "." && p != "/" && !hasChild[p]; p = path.Dir(p) {
			hasChild[p] = true
		}
	}
	emit := keys[:0:0]
	for _, k := range keys {
		e := b.entries[k]
		// An implicit parent is left to the base image or the runtime unless
		// this is a scratch stage or it would otherwise be missing entirely.
		if e.isDir && e.implicit && !b.scratch && hasChild[k] {
			continue
		}
		emit = append(emit, k)
	}
	if len(emit) == 0 {
		return false, nil
	}
	tw := tar.NewWriter(w)
	for _, k := range emit {
		if err := writeFastEntry(tw, b.entries[k]); err != nil {
			return false, err
		}
	}
	if err := tw.Close(); err != nil {
		return false, fmt.Errorf("close fast tar writer: %w", err)
	}
	return true, nil
}

func (b *fastLayerBuilder) cleanupTempFiles() {
	for _, entry := range b.entries {
		if entry.src.temp != "" {
			_ = os.Remove(entry.src.temp)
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
	f, err := entry.src.open()
	if err != nil {
		return fmt.Errorf("open source file %q: %w", entry.src, err)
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
			dirUID, dirGID := 0, 0
			if isFinal {
				dirMode = mode
				if explicitOwner {
					dirUID, dirGID = uid, gid
				}
			}
			if merr := os.Mkdir(hostPath, diskDirMode(dirMode)); merr != nil {
				return fmt.Errorf("mkdir %q: %w", resolvedRel, merr)
			}
			s.ms.Set(resolvedRel, FileMeta{
				UID:     dirUID,
				GID:     dirGID,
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

func (s *rootfsCopySink) WriteDir(relPath string, uid, gid int, mode int64, explicitOwner bool) error {
	return s.EnsureDir(relPath, uid, gid, mode, explicitOwner)
}

func (s *rootfsCopySink) WriteFile(
	relPath string,
	src sourceFile,
	size int64,
	uid, gid int,
	mode int64,
	modTime time.Time,
) error {
	if src.temp != "" {
		defer func() { _ = os.Remove(src.temp) }()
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
	if _, err := replaceExisting(destHost, resolvedRel, s.ms); err != nil {
		return err
	}

	srcFile, err := src.open()
	if err != nil {
		return fmt.Errorf("open source %q: %w", src, err)
	}
	defer func() { _ = srcFile.Close() }()

	dstFile, err := os.OpenFile(destHost, os.O_CREATE|os.O_WRONLY|os.O_TRUNC|os.O_EXCL, diskFileMode(mode))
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
	if _, err := replaceExisting(destHost, resolvedRel, s.ms); err != nil {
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

// extractArchiveToRootfs extracts a tar, gzip-tar or bzip2-tar archive into
// destDirRel, bounded by lim. Entries named .wh.* are extracted as ordinary
// files: only image layers carry whiteouts.
func extractArchiveToRootfs(
	src sourceFile,
	destDirRel, rootfs string,
	ms *MetaStore,
	chownUID, chownGID *int,
	chmodMode *int64,
	lim Limits,
) error {
	f, err := src.open()
	if err != nil {
		return fmt.Errorf("open archive %q: %w", src, err)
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
			return fmt.Errorf("open gzip archive %q: %w", src, gerr)
		}
		defer func() { _ = gz.Close() }()
		reader = gz
	} else if n >= 3 && string(header[:3]) == "BZh" {
		reader = bzip2.NewReader(f)
	}

	destNorm := normalizeMetaKey(destDirRel)
	resolvedDest, targetRoot := "", rootfs
	if destNorm != "" {
		resolvedDest, targetRoot, err = ensureParentDirs(rootfs, destNorm, ms)
		if err != nil {
			return err
		}
	}

	tempMS := NewMetaStore()
	tempMS.BeginTrack()
	if err := unpackLayerTar(reader, targetRoot, tempMS, lim, false); err != nil {
		return fmt.Errorf("extract archive %q: %w", src, err)
	}
	if _, removed := tempMS.EndTrack(); removed {
		ms.markRemoved()
	}

	for _, rel := range slices.Sorted(maps.Keys(tempMS.entries)) {
		meta := tempMS.entries[rel]
		if chownUID != nil && chownGID != nil {
			meta.UID = *chownUID
			meta.GID = *chownGID
		}
		if chmodMode != nil && meta.Type != tar.TypeSymlink {
			meta.Mode = *chmodMode
		}
		fullRel := joinRel(resolvedDest, rel)
		if meta.Type != tar.TypeDir {
			ms.DeleteTree(fullRel)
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
	// relPath is the source as written, used for naming and .dockerignore.
	relPath string
	// rootRel is the source resolved inside the source root.
	rootRel string
	info    fs.FileInfo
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

	return copyMatchedSourcesToSink(
		allMatches, rawDest, curWorkDir, srcRoot, srcMeta, plan, respectIgnore,
		sink, uid, gid, explicitOwner, chmodMode,
	)
}

func copyMatchedSourcesToSink(
	allMatches []matchedSource,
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
	destRel, trailingSlash := resolveDestPath(curWorkDir, rawDest)
	destIsDir := trailingSlash || len(allMatches) > 1 || sink.IsDir(destRel)
	if destIsDir && destRel != "" {
		if err := sink.EnsureDir(destRel, uid, gid, defaultDirPerm, explicitOwner); err != nil {
			return err
		}
	}

	for _, match := range allMatches {
		if match.info.IsDir() {
			if err := copyDirContents(
				srcRoot, match, destRel,
				srcMeta, plan, respectIgnore, sink, uid, gid, explicitOwner, chmodMode,
			); err != nil {
				return err
			}
			continue
		}
		targetRel := destRel
		if destIsDir {
			targetRel = joinRel(destRel, path.Base(match.relPath))
		}
		if err := copySingleEntry(
			srcRoot, match.rootRel, targetRel, match.info,
			srcMeta, sink, uid, gid, chmodMode,
		); err != nil {
			return err
		}
	}
	return nil
}

func copyInlineSourcesToSink(
	contents []instructions.SourceContent,
	totalSources int,
	rawDest, curWorkDir, tmpDir string,
	sink copySink,
	uid, gid int,
	explicitOwner bool,
	chmodMode *int64,
	now time.Time,
) error {
	if len(contents) == 0 {
		return nil
	}
	if err := os.MkdirAll(tmpDir, defaultDirPerm); err != nil {
		return err
	}
	destRel, trailingSlash := resolveDestPath(curWorkDir, rawDest)
	destIsDir := trailingSlash || totalSources > 1 || sink.IsDir(destRel)
	if destIsDir && destRel != "" {
		if err := sink.EnsureDir(destRel, uid, gid, defaultDirPerm, explicitOwner); err != nil {
			return err
		}
	}
	mode := int64(0o644)
	if chmodMode != nil {
		mode = *chmodMode
	}
	for _, sc := range contents {
		cleanedName, err := CleanTarPath(sc.Path)
		if err != nil || cleanedName == "" {
			return fmt.Errorf("invalid inline heredoc path %q", sc.Path)
		}
		targetRel := destRel
		if destIsDir {
			targetRel = joinRel(destRel, cleanedName)
		}
		tmpFile, err := os.CreateTemp(tmpDir, "copy-heredoc-*")
		if err != nil {
			return err
		}
		_, writeErr := io.WriteString(tmpFile, sc.Data)
		closeErr := tmpFile.Close()
		if writeErr != nil || closeErr != nil {
			_ = os.Remove(tmpFile.Name())
			if writeErr != nil {
				return writeErr
			}
			return closeErr
		}
		if err := sink.WriteFile(
			targetRel, sourceFile{temp: tmpFile.Name()}, int64(len(sc.Data)), uid, gid, mode, now,
		); err != nil {
			_ = os.Remove(tmpFile.Name())
			return err
		}
	}
	return nil
}

func parseAddChecksum(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", nil
	}
	algo, hexDigest, ok := strings.Cut(trimmed, ":")
	if !ok || !strings.EqualFold(algo, "sha256") || len(hexDigest) != sha256.Size*2 {
		return "", fmt.Errorf("invalid ADD --checksum %q (expected sha256:<64-hex>)", raw)
	}
	decoded, err := hex.DecodeString(hexDigest)
	if err != nil || len(decoded) != sha256.Size {
		return "", fmt.Errorf("invalid ADD --checksum %q (expected sha256:<64-hex>)", raw)
	}
	return strings.ToLower(hexDigest), nil
}

func verifySourceChecksum(src sourceFile, expectedSHA256 string) error {
	if expectedSHA256 == "" {
		return nil
	}
	f, err := src.open()
	if err != nil {
		return fmt.Errorf("open source for checksum verification: %w", err)
	}
	defer func() { _ = f.Close() }()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return fmt.Errorf("hash source for checksum verification: %w", err)
	}
	actual := hex.EncodeToString(h.Sum(nil))
	if actual != expectedSHA256 {
		return fmt.Errorf("ADD --checksum mismatch: got sha256:%s, want sha256:%s", actual, expectedSHA256)
	}
	return nil
}

// matchSourcePattern expands rawSrc inside srcRoot without ever leaving it.
// Sockets, FIFOs and devices are not copyable and are skipped.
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
		return []matchedSource{{info: info}}, nil
	}

	if hasGlobMeta(cleaned) {
		globMatches, gerr := sandboxGlob(srcRoot, cleaned)
		if gerr != nil {
			return nil, fmt.Errorf("glob %q: %w", rawSrc, gerr)
		}
		out := make([]matchedSource, 0, len(globMatches))
		for _, m := range globMatches {
			if respectIgnore && plan != nil {
				ignored, ierr := plan.IsIgnored(m.lexRel)
				if ierr != nil {
					return nil, ierr
				}
				if ignored {
					continue
				}
			}
			info, lerr := os.Lstat(hostPath(srcRoot, m.rootRel))
			if lerr != nil {
				return nil, lerr
			}
			if !isCopyableSource(info.Mode()) {
				continue
			}
			out = append(out, matchedSource{relPath: m.lexRel, rootRel: m.rootRel, info: info})
		}
		return out, nil
	}

	resolvedRel, resolvedHost, err := ResolveInRootfs(srcRoot, cleaned, true)
	if err != nil {
		return nil, err
	}
	info, err := os.Lstat(resolvedHost)
	if err != nil {
		return nil, fmt.Errorf("stat source %q: %w", rawSrc, err)
	}
	if !isCopyableSource(info.Mode()) {
		return nil, nil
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
	return []matchedSource{{relPath: cleaned, rootRel: resolvedRel, info: info}}, nil
}

func hasGlobMeta(s string) bool {
	return strings.ContainsAny(s, "*?[")
}

func copyDirContents(
	srcRoot string,
	dir matchedSource,
	destRel string,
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

	dirHost := hostPath(srcRoot, dir.rootRel)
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
		ctxRel := joinRel(dir.relPath, subRel)
		if respectIgnore && plan != nil {
			ignored, ierr := plan.IsIgnored(ctxRel)
			if ierr != nil {
				return ierr
			}
			if ignored {
				if d.IsDir() && !hasExceptions {
					return filepath.SkipDir
				}
				return nil
			}
		}

		info, err := d.Info()
		if err != nil {
			return err
		}
		rootRel := joinRel(dir.rootRel, subRel)
		targetRel := joinRel(destRel, subRel)
		if info.IsDir() {
			dirMode := modeForSource(rootRel, info, srcMeta, chmodMode)
			return sink.WriteDir(targetRel, uid, gid, dirMode, explicitOwner)
		}
		return copySingleEntry(srcRoot, rootRel, targetRel, info, srcMeta, sink, uid, gid, chmodMode)
	})
}

// copySingleEntry copies one symlink or regular file; other types are skipped.
func copySingleEntry(
	srcRoot, rootRel, destRel string,
	info fs.FileInfo,
	srcMeta *MetaStore,
	sink copySink,
	uid, gid int,
	chmodMode *int64,
) error {
	switch {
	case info.Mode()&os.ModeSymlink != 0:
		target, err := os.Readlink(hostPath(srcRoot, rootRel))
		if err != nil {
			return fmt.Errorf("readlink %q: %w", rootRel, err)
		}
		return sink.WriteSymlink(destRel, target, uid, gid, info.ModTime())
	case info.Mode().IsRegular():
		mode := modeForSource(rootRel, info, srcMeta, chmodMode)
		return sink.WriteFile(destRel, sourceFile{root: srcRoot, rel: rootRel}, info.Size(), uid, gid, mode, info.ModTime())
	default:
		return nil
	}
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

// downloadURLToTemp downloads rawURL with client into tmpDir, bounded by
// timeout and maxBytes.
func downloadURLToTemp(
	ctx context.Context,
	client *http.Client,
	rawURL, tmpDir string,
	maxBytes int64,
	timeout time.Duration,
) (tempPath, baseName string, size int64, err error) {
	parsedURL, err := url.Parse(rawURL)
	if err != nil {
		return "", "", 0, fmt.Errorf("parse ADD URL %q: %w", rawURL, err)
	}
	if parsedURL.Scheme != "http" && parsedURL.Scheme != schemeHTTPS {
		return "", "", 0, fmt.Errorf("ADD URL %q must use http or https", rawURL)
	}
	if timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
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
	if maxBytes > 0 && resp.ContentLength > maxBytes {
		return "", "", 0, fmt.Errorf("fetch %q: %w: %d bytes, limit %d",
			rawURL, ErrLimitExceeded, resp.ContentLength, maxBytes)
	}

	if err := os.MkdirAll(tmpDir, defaultDirPerm); err != nil {
		return "", "", 0, err
	}
	tmpFile, err := os.CreateTemp(tmpDir, "add-url-*")
	if err != nil {
		return "", "", 0, err
	}
	var body io.Reader = resp.Body
	if maxBytes > 0 {
		body = io.LimitReader(resp.Body, maxBytes+1)
	}
	written, copyErr := io.Copy(tmpFile, body)
	closeErr := tmpFile.Close()
	if copyErr == nil && maxBytes > 0 && written > maxBytes {
		copyErr = fmt.Errorf("%w: more than %d bytes", ErrLimitExceeded, maxBytes)
	}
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
