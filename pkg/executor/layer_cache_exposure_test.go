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
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/moby/buildkit/frontend/dockerfile/instructions"
)

// layerStoreExposure reports the first PRoot bind that would let the guest reach
// the layer cache blob store. The store is trusted by file name alone (see
// atomicLayerCache.Get), so any bind that exposes it turns a cache read into
// attacker-controlled content. A bind violates the invariant when its source is
// the store, a descendant of it, the cache root, or any ancestor of the store.
func layerStoreExposure(binds []string, cacheDir string) error {
	store := filepath.Join(filepath.Clean(cacheDir), "blobs")
	for _, b := range binds {
		src := bindSource(b)
		if src == store || strings.HasPrefix(src, store+string(os.PathSeparator)) {
			return fmt.Errorf("bind %q exposes the layer cache store", b)
		}
		if src == string(os.PathSeparator) || strings.HasPrefix(store, src+string(os.PathSeparator)) {
			return fmt.Errorf("bind %q exposes an ancestor of the layer cache store", b)
		}
	}
	return nil
}

// bindSource splits a "source:target" PRoot bind spec, returning the source.
func bindSource(b string) string {
	src := b
	if i := strings.Index(b, ":"); i >= 0 {
		src = b[:i]
	}
	return filepath.Clean(src)
}

// TestLayerStoreExposureDetectsViolations proves the guard used by
// TestRunCacheMountsNeverExposeLayerCacheStore is not vacuous: it must reject
// binds that reach the store and accept the binds imgbuild actually emits.
func TestLayerStoreExposureDetectsViolations(t *testing.T) {
	const cacheDir = "/workspace/cache"
	cases := []struct {
		name  string
		binds []string
		want  bool
	}{
		{"blob store bound", []string{"/workspace/cache/blobs:/blobs"}, true},
		{"blob bound directly", []string{"/workspace/cache/blobs/c-abc:/blob"}, true},
		{"cache root bound", []string{"/workspace/cache:/cache"}, true},
		{"workspace ancestor bound", []string{"/workspace:/workspace"}, true},
		{"host root bound", []string{"/:/host"}, true},
		{"cache mount dir bound", []string{"/workspace/cache/mounts/0123456789abcdef:/root/.cache"}, false},
		{"cache mount named blobs", []string{"/workspace/cache/mounts/blobs:/blobs"}, false},
		{"blobs prefix sibling", []string{"/workspace/cache/blobs-old:/old"}, false},
		{"workspace sibling", []string{"/workspace/work:/work"}, false},
		{"runtime binds", []string{"/dev:/dev", "/proc:/proc", "/sys:/sys", "/etc/resolv.conf:/etc/resolv.conf"}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := layerStoreExposure(tc.binds, cacheDir)
			if tc.want && err == nil {
				t.Fatalf("guard accepted %v, want rejection", tc.binds)
			}
			if !tc.want && err != nil {
				t.Fatalf("guard rejected safe binds %v: %v", tc.binds, err)
			}
		})
	}
}

// TestRunCacheMountsNeverExposeLayerCacheStore pins the invariant that makes
// atomicLayerCache.Get's filename-only trust acceptable: RUN --mount=type=cache
// hands the guest a fresh directory under <cache>/mounts, never the blob store,
// and never a directory from which the store is reachable. If this test starts
// failing, Get must verify blob content before serving it.
func TestRunCacheMountsNeverExposeLayerCacheStore(t *testing.T) {
	dir := t.TempDir()
	cacheDir := filepath.Join(dir, "cache")
	workDir := filepath.Join(dir, "work")
	rootfs := filepath.Join(dir, "rootfs")
	for _, p := range []string{filepath.Join(cacheDir, "blobs"), workDir, rootfs} {
		if err := os.MkdirAll(p, defaultDirPerm); err != nil {
			t.Fatal(err)
		}
	}
	// Sentinel: a blob whose name claims a digest the guest must never be served.
	cachedBlob := filepath.Join(cacheDir, "blobs", "c-"+strings.Repeat("a", 64))
	if err := os.WriteFile(cachedBlob, []byte(`{"poisoned":true}`), defaultRegPerm); err != nil {
		t.Fatal(err)
	}

	targets := []string{
		"/root/.cache/go-build",
		"/blobs",
		"/cache",
		"/workspace/cache/blobs",
		"blobs",
	}
	for _, cacheDirOpt := range []string{cacheDir, ""} {
		opts := Options{WorkDir: workDir}
		opts.CacheDir = cacheDirOpt
		s := &buildSession{exec: &Executor{opts: opts}}
		st := &stageState{rootfs: rootfs}
		res := &preparedRunMounts{exclude: map[string]bool{}}
		var actions []func()
		for _, target := range targets {
			m := &instructions.Mount{Type: instructions.MountTypeCache, Target: target, CacheID: "key-" + target}
			if err := s.prepareCacheMount(st, m, res, &actions); err != nil {
				t.Fatalf("prepareCacheMount(%q, cacheDir=%q): %v", target, cacheDirOpt, err)
			}
		}
		if err := layerStoreExposure(res.binds, cacheDir); err != nil {
			t.Fatalf("cacheDir=%q: %v", cacheDirOpt, err)
		}
		// The guest's window must be the per-key directory under mounts/, and it
		// must not contain the cached blob.
		mountsBase := filepath.Join(cacheDir, "mounts")
		if cacheDirOpt == "" {
			mountsBase = filepath.Join(workDir, "mounts")
		}
		if len(res.binds) != len(targets) {
			t.Fatalf("cacheDir=%q: got %d binds, want %d", cacheDirOpt, len(res.binds), len(targets))
		}
		for _, b := range res.binds {
			src := bindSource(b)
			if !strings.HasPrefix(src, mountsBase+string(os.PathSeparator)) {
				t.Fatalf("cache bind %q is not a per-key directory under %q", b, mountsBase)
			}
			if _, err := os.Stat(filepath.Join(src, filepath.Base(cachedBlob))); err == nil {
				t.Fatalf("bind %q lets the guest stat the cached layer blob", b)
			}
		}
	}
}
