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
	"path"
	"strings"

	v1 "github.com/google/go-containerregistry/pkg/v1"
)

// mergedUsrCandidates are the top-level paths distributions commonly turn into
// symlinks (merged /usr, /var/run -> /run). Longer paths come first.
var mergedUsrCandidates = []string{"var/run", "var/lock", "bin", "sbin", "lib", "lib32", "lib64", "libx32"}

const maxMergedUsrHops = 8

// mergedUsrResolver rewrites fast-path destinations through symlinks of the
// base image. Writing usr/bin/app instead of bin/app matters because a layer
// entry bin/app would make runtimes replace the bin -> usr/bin symlink with a
// directory. The base layers are only scanned, headers only, when a write
// touches a candidate path.
type mergedUsrResolver struct {
	img        v1.Image
	limits     Limits
	scannedAll bool
	links      map[string]string
	err        error
}

func (r *mergedUsrResolver) rewrite(norm string) (string, error) {
	for range maxMergedUsrHops {
		cand := mergedUsrCandidate(norm)
		if cand == "" {
			return norm, nil
		}
		target, ok, err := r.resolveCandidate(cand)
		if err != nil {
			return "", err
		}
		if !ok {
			return norm, nil
		}
		norm = target + norm[len(cand):]
	}
	return "", fmt.Errorf("too many symbolic links resolving %q in base image", norm)
}

func mergedUsrCandidate(norm string) string {
	for _, c := range mergedUsrCandidates {
		if norm == c || strings.HasPrefix(norm, c+"/") {
			return c
		}
	}
	return ""
}

func (r *mergedUsrResolver) resolveCandidate(cand string) (string, bool, error) {
	if r.err != nil {
		return "", false, r.err
	}
	if !r.scannedAll {
		// Scan ALL merged-usr candidates in a single pass on the first hit so
		// writing to /bin and /lib never downloads/decompresses base layers twice.
		found, err := scanBaseSymlinks(r.img, mergedUsrCandidates, r.limits)
		if err != nil {
			r.err = err
			return "", false, err
		}
		r.links = found
		r.scannedAll = true
	}
	t, ok := r.links[cand]
	return t, ok, nil
}

// scanBaseSymlinks reads the base layers top-down, headers only, bounded by lim,
// and returns the candidates that are symlinks in the final filesystem, mapped to
// their cleaned target relative to the root. Whiteouts and opaque directories hide
// lower layers.
func scanBaseSymlinks(img v1.Image, candidates []string, lim Limits) (map[string]string, error) {
	lim = lim.withDefaults()
	layers, err := img.Layers()
	if err != nil {
		return nil, fmt.Errorf("read base image layers: %w", err)
	}
	links := map[string]string{}
	resolved := map[string]bool{}
	isCand := map[string]bool{}
	for _, c := range candidates {
		isCand[c] = true
	}
	for i := len(layers) - 1; i >= 0 && len(resolved) < len(candidates); i-- {
		rc, err := layers[i].Uncompressed()
		if err != nil {
			return nil, fmt.Errorf("open base layer %d: %w", i, err)
		}
		found, hides, err := scanLayerHeaders(rc, isCand, resolved, links, lim)
		_ = rc.Close()
		if err != nil {
			return nil, fmt.Errorf("scan base layer %d: %w", i, err)
		}
		for c := range found {
			resolved[c] = true
		}
		for _, c := range candidates {
			if !resolved[c] && hiddenBy(c, hides) {
				resolved[c] = true
			}
		}
	}
	return links, nil
}

type hide struct {
	prefix string
	opaque bool
}

func scanLayerHeaders(
	r io.Reader,
	isCand, resolved map[string]bool,
	links map[string]string,
	lim Limits,
) (map[string]bool, []hide, error) {
	lim = lim.withDefaults()
	const tarHeaderOverheadPerEntry = 1024
	streamLimit := max(lim.MaxLayerBytes+int64(lim.MaxLayerEntries)*tarHeaderOverheadPerEntry, lim.MaxLayerBytes)
	lr := &io.LimitedReader{R: r, N: streamLimit + 1}

	found := map[string]bool{}
	var hides []hide
	tr := tar.NewReader(lr)
	entries := 0
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return found, hides, nil
		}
		if err != nil {
			return nil, nil, err
		}
		if lr.N <= 0 {
			return nil, nil, fmt.Errorf("%w: base layer stream exceeds %d bytes", ErrLimitExceeded, lim.MaxLayerBytes)
		}
		entries++
		if entries > lim.MaxLayerEntries {
			return nil, nil, fmt.Errorf("%w: base layer exceeds %d entries", ErrLimitExceeded, lim.MaxLayerEntries)
		}
		clean, err := CleanTarPath(hdr.Name)
		if err != nil || clean == "" {
			continue
		}
		base, parent := path.Base(clean), path.Dir(clean)
		if parent == "." {
			parent = ""
		}
		if base == opaqueWhiteout {
			hides = append(hides, hide{prefix: parent, opaque: true})
			continue
		}
		if name, ok := strings.CutPrefix(base, whiteoutPrefix); ok {
			hides = append(hides, hide{prefix: joinRel(parent, name)})
			continue
		}
		if !isCand[clean] || resolved[clean] || found[clean] {
			continue
		}
		found[clean] = true
		if hdr.Typeflag == tar.TypeSymlink {
			if target := symlinkTargetRel(clean, hdr.Linkname); target != "" && target != clean {
				links[clean] = target
			}
		}
	}
}

func hiddenBy(c string, hides []hide) bool {
	for _, h := range hides {
		if h.opaque {
			if h.prefix == "" || strings.HasPrefix(c, h.prefix+"/") {
				return true
			}
			continue
		}
		if c == h.prefix || strings.HasPrefix(c, h.prefix+"/") {
			return true
		}
	}
	return false
}

// symlinkTargetRel resolves a symlink target lexically relative to the root.
func symlinkTargetRel(linkRel, target string) string {
	if !path.IsAbs(target) {
		target = path.Join("/", path.Dir(linkRel), target)
	}
	clean, err := CleanTarPath(target)
	if err != nil {
		return ""
	}
	return clean
}
