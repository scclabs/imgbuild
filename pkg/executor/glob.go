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
	"compress/bzip2"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
)

// globMatch is one sandboxGlob result.
type globMatch struct {
	// lexRel is the match as spelled by the pattern, relative to the root.
	lexRel string
	// rootRel is the match with every directory symlink resolved inside the
	// root; its last component is not followed.
	rootRel string
}

// sandboxGlob expands a slash-separated pattern under root one path segment at
// a time. Each intermediate directory is resolved with ResolveInRootfs, so a
// symlink (absolute or with ../) can never lead a match outside root, unlike
// filepath.Glob which follows host symlinks.
func sandboxGlob(root, pattern string) ([]globMatch, error) {
	cleaned, err := CleanTarPath(pattern)
	if err != nil {
		return nil, err
	}
	if cleaned == "" {
		return []globMatch{{}}, nil
	}
	segs := strings.Split(cleaned, "/")
	for _, seg := range segs {
		if _, err := path.Match(seg, ""); err != nil {
			return nil, fmt.Errorf("invalid pattern %q: %w", pattern, err)
		}
	}
	cur := []globMatch{{}}
	for i, seg := range segs {
		last := i == len(segs)-1
		var next []globMatch
		for _, m := range cur {
			for _, n := range matchSegment(root, m.rootRel, seg) {
				lex, res := joinRel(m.lexRel, n), joinRel(m.rootRel, n)
				if last {
					if _, err := os.Lstat(hostPath(root, res)); err == nil {
						next = append(next, globMatch{lexRel: lex, rootRel: res})
					}
					continue
				}
				resolved, host, err := ResolveInRootfs(root, res, true)
				if err != nil {
					continue
				}
				if info, err := os.Lstat(host); err != nil || !info.IsDir() {
					continue
				}
				next = append(next, globMatch{lexRel: lex, rootRel: resolved})
			}
		}
		cur = next
		if len(cur) == 0 {
			return nil, nil
		}
	}
	slices.SortFunc(cur, func(a, b globMatch) int { return strings.Compare(a.lexRel, b.lexRel) })
	return cur, nil
}

// matchSegment lists the names in dirRel matching seg; a literal seg is
// returned as is and checked by the caller.
func matchSegment(root, dirRel, seg string) []string {
	if !hasGlobMeta(seg) {
		return []string{unescapeGlob(seg)}
	}
	// A missing or unreadable directory has no matches.
	entries, err := os.ReadDir(hostPath(root, dirRel))
	if err != nil {
		return nil
	}
	var out []string
	for _, e := range entries {
		if ok, _ := path.Match(seg, e.Name()); ok {
			out = append(out, e.Name())
		}
	}
	return out
}

// unescapeGlob removes backslash escapes from a literal segment.
func unescapeGlob(seg string) string {
	if !strings.Contains(seg, `\`) {
		return seg
	}
	var b strings.Builder
	for i := 0; i < len(seg); i++ {
		if seg[i] == '\\' && i+1 < len(seg) {
			i++
		}
		b.WriteByte(seg[i])
	}
	return b.String()
}

func joinRel(dir, name string) string {
	if dir == "" {
		return name
	}
	return dir + "/" + name
}

func hostPath(root, rel string) string {
	if rel == "" {
		return root
	}
	return filepath.Join(root, filepath.FromSlash(rel))
}

// sourceFile is a regular file read for COPY/ADD: either a path inside a
// sandbox root, opened with os.OpenInRoot, or a temp file owned by the build.
type sourceFile struct {
	root string
	rel  string
	temp string
}

func (s sourceFile) open() (*os.File, error) {
	var (
		f   *os.File
		err error
	)
	if s.temp != "" {
		f, err = os.Open(s.temp)
	} else {
		f, err = os.OpenInRoot(s.root, s.rel)
	}
	if err != nil {
		return nil, err
	}
	info, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, err
	}
	if !info.Mode().IsRegular() {
		_ = f.Close()
		return nil, fmt.Errorf("source %q is not a regular file", s.String())
	}
	return f, nil
}

func (s sourceFile) String() string {
	if s.temp != "" {
		return s.temp
	}
	return s.rel
}

// isCopyableSource reports whether a COPY source entry is a directory, a
// regular file or a symlink; sockets, FIFOs and devices are skipped.
func isCopyableSource(mode fs.FileMode) bool {
	return mode.IsDir() || mode.IsRegular() || mode&fs.ModeSymlink != 0
}

// isTarArchive checks the magic bytes of src for a tar, gzip-tar or bzip2 archive.
func isTarArchive(src sourceFile) bool {
	f, err := src.open()
	if err != nil {
		return false
	}
	defer func() { _ = f.Close() }()
	return isTarArchiveReader(f)
}

// isTarArchiveFile checks a host file owned by the build (such as a download).
func isTarArchiveFile(p string) bool {
	return isTarArchive(sourceFile{temp: p})
}

func isTarArchiveReader(f io.ReadSeeker) bool {
	header := make([]byte, 512)
	n, err := io.ReadFull(f, header)
	if err != nil && err != io.ErrUnexpectedEOF && err != io.EOF {
		return false
	}
	header = header[:n]
	if len(header) >= 2 && header[0] == 0x1f && header[1] == 0x8b {
		if _, err := f.Seek(0, io.SeekStart); err != nil {
			return false
		}
		gz, err := newGzipReader(f)
		if err != nil {
			return false
		}
		defer func() { _ = gz.Close() }()
		tarHead := make([]byte, 512)
		tn, _ := io.ReadFull(gz, tarHead)
		return looksLikeTarHeader(tarHead[:tn])
	}
	if len(header) >= 3 && string(header[:3]) == "BZh" {
		if _, err := f.Seek(0, io.SeekStart); err != nil {
			return false
		}
		bz := bzip2.NewReader(f)
		tarHead := make([]byte, 512)
		tn, _ := io.ReadFull(bz, tarHead)
		return looksLikeTarHeader(tarHead[:tn])
	}
	return looksLikeTarHeader(header)
}
