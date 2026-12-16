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
	"archive/zip"
	"bufio"
	"context"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"

	"github.com/klauspost/pgzip"

	"github.com/scclabs/imgbuild/pkg/netguard"
)

// ArchiveOptions configures downloading and extracting an HTTPS tar, tar.gz, or zip build context.
type ArchiveOptions struct {
	URL              string
	SHA256           string
	Dest             string
	AuthDir          string
	StripComponents  int
	CAFile           string
	HTTPProxy        string
	HTTPSProxy       string
	NoProxy          string
	StrictProxyDNS   bool
	MetaDir          string
	AllowedHosts     []string
	AllowedCIDRs     []netip.Prefix
	AllowLoopback    bool
	MaxDownloadBytes int64
	DownloadTimeout  time.Duration
	Limits           Limits
}

// FetchArchive downloads a SHA-256 verified tar, tar.gz, or zip archive over HTTPS and
// extracts it safely into Dest under netguard and archive extraction Limits.
func FetchArchive(ctx context.Context, o ArchiveOptions) error {
	if strings.TrimSpace(o.Dest) == "" {
		return fmt.Errorf("archive destination is required")
	}
	wantSum := strings.ToLower(strings.TrimSpace(o.SHA256))
	if len(wantSum) != sha256.Size*2 {
		return fmt.Errorf("archive sha256 must be 64 lowercase hex characters")
	}
	if _, err := hex.DecodeString(wantSum); err != nil {
		return fmt.Errorf("invalid archive sha256 %q: %w", o.SHA256, err)
	}
	u, err := url.Parse(strings.TrimSpace(o.URL))
	if err != nil {
		return fmt.Errorf("parse archive url: %w", err)
	}
	if u.Scheme != schemeHTTPS {
		return fmt.Errorf("archive url must use https, got scheme %q", u.Scheme)
	}
	if u.User != nil {
		return fmt.Errorf("archive url must not embed credentials")
	}
	if u.Hostname() == "" {
		return fmt.Errorf("archive url %q has no host", netguard.SanitizeSourceURL(o.URL))
	}

	rootCAs, err := loadOptionalRootCAs(o.CAFile)
	if err != nil {
		return err
	}
	policy := &netguard.Policy{
		AllowedHosts:   o.AllowedHosts,
		AllowedCIDRs:   o.AllowedCIDRs,
		AllowLoopback:  o.AllowLoopback,
		RootCAs:        rootCAs,
		HTTPProxy:      o.HTTPProxy,
		HTTPSProxy:     o.HTTPSProxy,
		NoProxy:        o.NoProxy,
		StrictProxyDNS: o.StrictProxyDNS,
	}
	timeout := o.DownloadTimeout
	if timeout <= 0 {
		timeout = DefaultDownloadTimeout
	}
	maxBytes := o.MaxDownloadBytes
	if maxBytes <= 0 {
		maxBytes = DefaultMaxDownloadBytes
	}
	limits := o.Limits.withDefaults()

	client := policy.HTTPClient(timeout)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return fmt.Errorf("build archive request: %w", err)
	}
	var secretVal string
	if strings.TrimSpace(o.AuthDir) != "" {
		user, secret, cerr := ReadGitCredentials(o.AuthDir)
		if cerr != nil {
			return cerr
		}
		secretVal = secret
		if user == "oauth2" && strings.TrimSpace(readOptionalFile(filepath.Join(o.AuthDir, "username"))) == "" {
			req.Header.Set("Authorization", "Bearer "+secret)
		} else {
			req.SetBasicAuth(user, secret)
		}
	}
	safeURL := netguard.SanitizeSourceURL(u.String())
	resp, err := client.Do(req)
	if err != nil {
		return redactSecret(fmt.Errorf("download archive %q: %w", safeURL, err), secretVal)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("download archive %q: unexpected HTTP status %d", safeURL, resp.StatusCode)
	}

	tmpDir := os.Getenv("TMPDIR")
	if tmpDir == "" {
		tmpDir = os.TempDir()
	}
	tmpFile, err := os.CreateTemp(tmpDir, "imgbuild-archive-*")
	if err != nil {
		return fmt.Errorf("create temp archive file: %w", err)
	}
	tmpPath := tmpFile.Name()
	defer func() { _ = os.Remove(tmpPath) }()

	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(tmpFile, h), io.LimitReader(resp.Body, maxBytes+1))
	if cerr := tmpFile.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return fmt.Errorf("read archive response: %w", err)
	}
	if n > maxBytes {
		return fmt.Errorf("archive exceeds maximum allowed size of %d bytes", maxBytes)
	}
	gotSum := hex.EncodeToString(h.Sum(nil))
	if gotSum != wantSum {
		return fmt.Errorf("archive sha256 mismatch: got %s, want %s", gotSum, wantSum)
	}

	if err := extractArchiveFile(tmpPath, o.Dest, o.StripComponents, limits); err != nil {
		return err
	}
	if strings.TrimSpace(o.MetaDir) != "" {
		if err := os.MkdirAll(o.MetaDir, defaultDirPerm); err != nil {
			return err
		}
		if sanitized := netguard.SanitizeSourceURL(u.String()); sanitized != "" {
			_ = os.WriteFile(filepath.Join(o.MetaDir, MetaSourceFile), []byte(sanitized+"\n"), defaultRegPerm)
		}
	}
	return nil
}

func loadOptionalRootCAs(caFile string) (*x509.CertPool, error) {
	ca := strings.TrimSpace(caFile)
	if ca == "" {
		return nil, nil
	}
	if _, err := os.Stat(ca); err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	return netguard.LoadRootCAs(ca)
}

func readOptionalFile(p string) string {
	b, err := os.ReadFile(p)
	if err != nil {
		return ""
	}
	return string(b)
}

func extractArchiveFile(archivePath, dest string, strip int, limits Limits) error {
	if err := os.MkdirAll(dest, defaultDirPerm); err != nil {
		return fmt.Errorf("create archive dest %q: %w", dest, err)
	}
	f, err := os.Open(archivePath)
	if err != nil {
		return fmt.Errorf("open downloaded archive: %w", err)
	}
	defer func() { _ = f.Close() }()

	br := bufio.NewReader(f)
	magic, err := br.Peek(4)
	if err != nil && !errors.Is(err, io.EOF) {
		return fmt.Errorf("peek archive header: %w", err)
	}
	if len(magic) >= 2 && magic[0] == 'P' && magic[1] == 'K' {
		return extractZipFile(archivePath, dest, strip, limits)
	}
	var r io.Reader = br
	if len(magic) >= 2 && magic[0] == 0x1f && magic[1] == 0x8b {
		gz, gerr := pgzip.NewReader(br)
		if gerr != nil {
			return fmt.Errorf("open gzip stream: %w", gerr)
		}
		defer func() { _ = gz.Close() }()
		r = gz
	}

	// Hard physical bound on decompressed stream to prevent gzip/tar bomb CPU exhaustion.
	const tarHeaderOverheadPerEntry = 1024
	streamLimit := max(limits.MaxLayerBytes+int64(limits.MaxLayerEntries)*tarHeaderOverheadPerEntry, limits.MaxLayerBytes)
	lr := &io.LimitedReader{R: r, N: streamLimit + 1}

	root, err := os.OpenRoot(dest)
	if err != nil {
		return fmt.Errorf("open archive destination %q: %w", dest, err)
	}
	defer func() { _ = root.Close() }()

	tr := tar.NewReader(lr)
	var totalBytes int64
	entries := 0
	for {
		hdr, terr := tr.Next()
		if errors.Is(terr, io.EOF) {
			break
		}
		if terr != nil {
			return fmt.Errorf("read tar entry: %w", terr)
		}
		if lr.N <= 0 {
			return fmt.Errorf("%w: archive decompressed stream exceeds limit %d", ErrLimitExceeded, limits.MaxLayerBytes)
		}
		entries++
		if entries > limits.MaxLayerEntries {
			return fmt.Errorf("archive exceeds max entries limit (%d)", limits.MaxLayerEntries)
		}
		rel, ok, cerr := cleanArchiveRelPath(hdr.Name, strip)
		if cerr != nil {
			return cerr
		}
		if !ok {
			continue
		}
		if err := extractArchiveEntry(root, dest, rel, strip, hdr, tr, limits, &totalBytes); err != nil {
			return err
		}
	}
	return verifyAllSymlinksInRoot(root, dest)
}

func extractZipFile(archivePath, dest string, strip int, limits Limits) error {
	zr, err := zip.OpenReader(archivePath)
	if err != nil {
		return fmt.Errorf("open zip archive: %w", err)
	}
	defer func() { _ = zr.Close() }()

	if len(zr.File) > limits.MaxLayerEntries {
		return fmt.Errorf("archive exceeds max entries limit (%d)", limits.MaxLayerEntries)
	}

	root, err := os.OpenRoot(dest)
	if err != nil {
		return fmt.Errorf("open archive destination %q: %w", dest, err)
	}
	defer func() { _ = root.Close() }()

	var totalBytes int64
	for _, zf := range zr.File {
		rel, ok, cerr := cleanArchiveRelPath(zf.Name, strip)
		if cerr != nil {
			return cerr
		}
		if !ok {
			continue
		}
		if err := ensureNoParentSymlinkInRoot(root, rel); err != nil {
			return fmt.Errorf("archive entry %q: %w", zf.Name, err)
		}
		mode := zf.Mode()
		switch {
		case zf.FileInfo().IsDir() || strings.HasSuffix(zf.Name, "/"):
			if err := mkdirAllInRoot(root, rel); err != nil {
				return err
			}
		case mode&os.ModeSymlink != 0:
			if err := extractZipSymlink(root, dest, rel, zf); err != nil {
				return err
			}
		default:
			if err := extractZipRegFile(root, rel, zf, limits, &totalBytes); err != nil {
				return err
			}
		}
	}
	return verifyAllSymlinksInRoot(root, dest)
}

func extractZipRegFile(root *os.Root, rel string, zf *zip.File, limits Limits, totalBytes *int64) error {
	if zf.UncompressedSize64 > uint64(limits.MaxFileBytes) {
		return fmt.Errorf("archive file %q exceeds max file size %d", zf.Name, limits.MaxFileBytes)
	}
	rc, err := zf.Open()
	if err != nil {
		return fmt.Errorf("open zip entry %q: %w", zf.Name, err)
	}
	defer func() { _ = rc.Close() }()

	if parent := path.Dir(rel); parent != "." && parent != "" {
		if err := mkdirAllInRoot(root, parent); err != nil {
			return err
		}
	}
	perm := zf.Mode().Perm()
	if perm == 0 {
		perm = defaultRegPerm
	}
	perm |= 0o600
	relOS := filepath.FromSlash(rel)
	// Remove any pre-existing entry (including a leaf symlink) before O_EXCL creation.
	_ = root.Remove(relOS)
	out, oerr := root.OpenFile(relOS, os.O_CREATE|os.O_WRONLY|os.O_EXCL, perm)
	if oerr != nil {
		return oerr
	}
	remain := max(limits.MaxLayerBytes-*totalBytes, 0)
	readCap := min(limits.MaxFileBytes, remain)
	written, cerr := io.Copy(out, io.LimitReader(rc, readCap+1))
	if clErr := out.Close(); cerr == nil {
		cerr = clErr
	}
	if cerr != nil {
		return cerr
	}
	if written > limits.MaxFileBytes {
		return fmt.Errorf("archive file %q exceeds max file size %d", zf.Name, limits.MaxFileBytes)
	}
	*totalBytes += written
	if *totalBytes > limits.MaxLayerBytes {
		return fmt.Errorf("archive exceeds max extracted size %d", limits.MaxLayerBytes)
	}
	return nil
}

func extractZipSymlink(root *os.Root, dest, rel string, zf *zip.File) error {
	rc, err := zf.Open()
	if err != nil {
		return fmt.Errorf("open zip symlink %q: %w", zf.Name, err)
	}
	defer func() { _ = rc.Close() }()
	targetBytes, err := io.ReadAll(io.LimitReader(rc, 4096+1))
	if err != nil {
		return fmt.Errorf("read zip symlink %q: %w", zf.Name, err)
	}
	if len(targetBytes) > 4096 {
		return fmt.Errorf("archive symlink %q target too long", zf.Name)
	}
	hdr := &tar.Header{Name: zf.Name, Linkname: string(targetBytes)}
	return extractArchiveSymlink(root, dest, rel, hdr)
}

func extractArchiveEntry(
	root *os.Root,
	dest, rel string,
	strip int,
	hdr *tar.Header,
	tr *tar.Reader,
	limits Limits,
	totalBytes *int64,
) error {
	// Reject any path that would traverse an already-extracted symlink inside dest.
	if err := ensureNoParentSymlinkInRoot(root, rel); err != nil {
		return fmt.Errorf("archive entry %q: %w", hdr.Name, err)
	}
	switch hdr.Typeflag {
	case tar.TypeDir:
		return mkdirAllInRoot(root, rel)
	case tar.TypeReg, 0:
		return extractArchiveRegFile(root, rel, hdr, tr, limits, totalBytes)
	case tar.TypeSymlink:
		return extractArchiveSymlink(root, dest, rel, hdr)
	case tar.TypeLink:
		return extractArchiveHardlink(root, rel, strip, hdr)
	}
	return nil
}

func extractArchiveHardlink(root *os.Root, rel string, strip int, hdr *tar.Header) error {
	targetRel, ok, err := cleanArchiveRelPath(hdr.Linkname, strip)
	if err != nil {
		return fmt.Errorf("archive hardlink %q -> %q: %w", hdr.Name, hdr.Linkname, err)
	}
	if !ok {
		return fmt.Errorf("archive hardlink %q has empty target", hdr.Name)
	}
	if err := ensureNoParentSymlinkInRoot(root, targetRel); err != nil {
		return fmt.Errorf("archive hardlink %q target: %w", hdr.Name, err)
	}
	targetOS := filepath.FromSlash(targetRel)
	info, err := root.Lstat(targetOS)
	if err != nil {
		return fmt.Errorf("archive hardlink %q target %q: %w", hdr.Name, targetRel, err)
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("archive hardlink %q target %q is not a regular file", hdr.Name, targetRel)
	}
	if parent := path.Dir(rel); parent != "." && parent != "" {
		if err := mkdirAllInRoot(root, parent); err != nil {
			return err
		}
	}
	relOS := filepath.FromSlash(rel)
	_ = root.Remove(relOS)
	return root.Link(targetOS, relOS)
}

func extractArchiveRegFile(
	root *os.Root,
	rel string,
	hdr *tar.Header,
	tr *tar.Reader,
	limits Limits,
	totalBytes *int64,
) error {
	if hdr.Size < 0 || hdr.Size > limits.MaxFileBytes {
		return fmt.Errorf("archive file %q exceeds max file size %d", hdr.Name, limits.MaxFileBytes)
	}
	*totalBytes += hdr.Size
	if *totalBytes > limits.MaxLayerBytes {
		return fmt.Errorf("archive exceeds max extracted size %d", limits.MaxLayerBytes)
	}
	if parent := path.Dir(rel); parent != "." && parent != "" {
		if err := mkdirAllInRoot(root, parent); err != nil {
			return err
		}
	}
	mode := os.FileMode(hdr.Mode)&0o777 | 0o600
	relOS := filepath.FromSlash(rel)
	// Remove any pre-existing entry (including a leaf symlink) before O_EXCL creation.
	_ = root.Remove(relOS)
	out, oerr := root.OpenFile(relOS, os.O_CREATE|os.O_WRONLY|os.O_EXCL, mode)
	if oerr != nil {
		return oerr
	}
	written, cerr := io.Copy(out, io.LimitReader(tr, limits.MaxFileBytes+1))
	if clErr := out.Close(); cerr == nil {
		cerr = clErr
	}
	if cerr != nil {
		return cerr
	}
	if written > limits.MaxFileBytes {
		return fmt.Errorf("archive file %q exceeds max file size %d", hdr.Name, limits.MaxFileBytes)
	}
	return nil
}

func extractArchiveSymlink(root *os.Root, dest, rel string, hdr *tar.Header) error {
	parentRel := path.Dir(rel)
	if parentRel == "." {
		parentRel = ""
	}
	if err := verifySymlinkTargetInRoot(root, parentRel, hdr.Linkname); err != nil {
		return fmt.Errorf("archive symlink %q: %w", hdr.Name, err)
	}
	if parentRel != "" {
		if err := mkdirAllInRoot(root, parentRel); err != nil {
			return err
		}
	}
	_ = root.Remove(filepath.FromSlash(rel))
	if err := root.Symlink(hdr.Linkname, filepath.FromSlash(rel)); err != nil {
		return err
	}
	_ = dest
	return nil
}

func verifyAllSymlinksInRoot(root *os.Root, dest string) error {
	return filepath.WalkDir(dest, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.Type()&os.ModeSymlink == 0 {
			return nil
		}
		relOS, rerr := filepath.Rel(dest, p)
		if rerr != nil || relOS == "." {
			return rerr
		}
		rel := filepath.ToSlash(relOS)
		target, lerr := root.Readlink(relOS)
		if lerr != nil {
			return lerr
		}
		parentRel := path.Dir(rel)
		if parentRel == "." {
			parentRel = ""
		}
		if verr := verifySymlinkTargetInRoot(root, parentRel, target); verr != nil {
			return fmt.Errorf("archive symlink %q: %w", rel, verr)
		}
		return nil
	})
}

func verifySymlinkTargetInRoot(root *os.Root, parentRel, linkTarget string) error {
	return verifySymlinkWalk(
		func(rel string) (os.FileInfo, error) { return root.Lstat(filepath.FromSlash(rel)) },
		func(rel string) (string, error) { return root.Readlink(filepath.FromSlash(rel)) },
		parentRel,
		linkTarget,
	)
}

func verifySymlinkTargetInDir(rootDir, parentRel, linkTarget string) error {
	return verifySymlinkWalk(
		func(rel string) (os.FileInfo, error) {
			return os.Lstat(filepath.Join(rootDir, filepath.FromSlash(rel)))
		},
		func(rel string) (string, error) { return os.Readlink(filepath.Join(rootDir, filepath.FromSlash(rel))) },
		parentRel,
		linkTarget,
	)
}

func verifySymlinkWalk(
	lstatFn func(rel string) (os.FileInfo, error),
	readlinkFn func(rel string) (string, error),
	parentRel, linkTarget string,
) error {
	normTarget := strings.ReplaceAll(linkTarget, "\\", "/")
	if strings.HasPrefix(normTarget, "/") || filepath.IsAbs(linkTarget) {
		return fmt.Errorf("points to absolute path %q", linkTarget)
	}
	var stack []string
	if parentRel != "" && parentRel != "." {
		for seg := range strings.SplitSeq(parentRel, "/") {
			if seg != "" && seg != "." {
				stack = append(stack, seg)
			}
		}
	}
	remaining := strings.Split(normTarget, "/")
	hops := 0
	for idx := 0; idx < len(remaining); idx++ {
		seg := remaining[idx]
		if seg == "" || seg == "." {
			continue
		}
		if seg == ".." {
			if len(stack) == 0 {
				return fmt.Errorf("escapes destination (%q)", linkTarget)
			}
			stack = stack[:len(stack)-1]
			continue
		}
		stack = append(stack, seg)
		curRel := strings.Join(stack, "/")
		info, err := lstatFn(curRel)
		if err == nil && info.Mode()&os.ModeSymlink != 0 {
			hops++
			if hops > maxSymlinkHops {
				return fmt.Errorf("too many symbolic links resolving %q", linkTarget)
			}
			subTarget, rerr := readlinkFn(curRel)
			if rerr != nil {
				return rerr
			}
			subNorm := strings.ReplaceAll(subTarget, "\\", "/")
			if strings.HasPrefix(subNorm, "/") || filepath.IsAbs(subTarget) {
				return fmt.Errorf("points to absolute path %q via %q", subTarget, curRel)
			}
			stack = stack[:len(stack)-1]
			subParts := strings.Split(subNorm, "/")
			next := make([]string, 0, len(subParts)+len(remaining)-idx-1)
			next = append(next, subParts...)
			next = append(next, remaining[idx+1:]...)
			remaining = next
			idx = -1
		}
	}
	return nil
}

// ensureNoParentSymlinkInRoot verifies that none of the parent directory
// components of rel inside root is a symlink, preventing chained-symlink
// zip-slip attacks.
func ensureNoParentSymlinkInRoot(root *os.Root, rel string) error {
	parts := strings.Split(rel, "/")
	cur := ""
	for i := range len(parts) - 1 {
		if cur == "" {
			cur = parts[i]
		} else {
			cur += "/" + parts[i]
		}
		info, err := root.Lstat(filepath.FromSlash(cur))
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return nil
			}
			return err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("parent component %q is a symlink (escapes destination)", cur)
		}
		if !info.IsDir() {
			return fmt.Errorf("parent component %q is not a directory", cur)
		}
	}
	return nil
}

func mkdirAllInRoot(root *os.Root, rel string) error {
	parts := strings.Split(rel, "/")
	cur := ""
	for _, p := range parts {
		if p == "" || p == "." {
			continue
		}
		if cur == "" {
			cur = p
		} else {
			cur += "/" + p
		}
		info, err := root.Lstat(filepath.FromSlash(cur))
		if err == nil {
			if info.Mode()&os.ModeSymlink != 0 {
				return fmt.Errorf("path component %q is a symlink", cur)
			}
			if !info.IsDir() {
				return fmt.Errorf("path component %q is not a directory", cur)
			}
			continue
		}
		if !errors.Is(err, os.ErrNotExist) {
			return err
		}
		if err := root.Mkdir(filepath.FromSlash(cur), defaultDirPerm); err != nil && !errors.Is(err, os.ErrExist) {
			return err
		}
	}
	return nil
}

func cleanArchiveRelPath(raw string, strip int) (string, bool, error) {
	norm := strings.ReplaceAll(raw, "\\", "/")
	if strings.HasPrefix(norm, "/") {
		return "", false, fmt.Errorf("archive entry %q uses an absolute path", raw)
	}
	rawParts := strings.Split(norm, "/")
	parts := make([]string, 0, len(rawParts))
	for _, p := range rawParts {
		if p == "" || p == "." {
			continue
		}
		if p == ".." {
			return "", false, fmt.Errorf("archive entry %q escapes destination", raw)
		}
		parts = append(parts, p)
	}
	if len(parts) == 0 {
		return "", false, nil
	}
	if strip > 0 {
		if len(parts) <= strip {
			return "", false, nil
		}
		parts = parts[strip:]
	}
	return strings.Join(parts, "/"), true, nil
}

func isWithinRoot(root, target string) bool {
	absRoot, err1 := filepath.Abs(root)
	absTarget, err2 := filepath.Abs(target)
	if err1 != nil || err2 != nil {
		return false
	}
	rel, err := filepath.Rel(absRoot, absTarget)
	if err != nil {
		return false
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}
