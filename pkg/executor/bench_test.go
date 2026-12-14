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
	"math/rand/v2"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/google/go-containerregistry/pkg/v1/types"
)

// BenchmarkStreamingLayerMemory streams a 64 MiB layer through the layer
// writer (DiffID, gzip and digest in one pass, straight to the blob file) and
// reports the heap growth, which stays bounded independently of the layer size.
func BenchmarkStreamingLayerMemory(b *testing.B) {
	const layerBytes = 64 << 20
	chunk := make([]byte, 1<<20)
	rng := rand.New(rand.NewPCG(1, 2))
	for i := range chunk {
		chunk[i] = byte(rng.IntN(16)) // compressible but not trivial
	}
	dir := b.TempDir()
	b.SetBytes(layerBytes)
	b.ReportAllocs()
	var peak uint64
	for b.Loop() {
		var before runtime.MemStats
		runtime.GC()
		runtime.ReadMemStats(&before)

		lw, err := newLayerWriter(dir, LayerCompressionGzip)
		if err != nil {
			b.Fatal(err)
		}
		tw := tar.NewWriter(lw)
		if err := tw.WriteHeader(&tar.Header{Name: "blob", Mode: 0o644, Size: layerBytes, Typeflag: tar.TypeReg}); err != nil {
			b.Fatal(err)
		}
		for range layerBytes / len(chunk) {
			if _, err := tw.Write(chunk); err != nil {
				b.Fatal(err)
			}
		}
		if err := tw.Close(); err != nil {
			b.Fatal(err)
		}
		var after runtime.MemStats
		runtime.ReadMemStats(&after)
		if after.HeapInuse > before.HeapInuse && after.HeapInuse-before.HeapInuse > peak {
			peak = after.HeapInuse - before.HeapInuse
		}
		layer, err := lw.Commit(types.DockerLayer)
		if err != nil {
			b.Fatal(err)
		}
		_ = os.Remove(layer.path)
	}
	b.ReportMetric(float64(peak)/(1<<20), "peak-heap-MiB")
}

const benchFiles = 50000

func makeBenchRootfs(b *testing.B) (string, *MetaStore) {
	b.Helper()
	rootfs := b.TempDir()
	ms := NewMetaStore()
	now := time.Unix(1700000000, 0)
	for i := range benchFiles {
		dir := fmt.Sprintf("usr/share/d%03d", i%500)
		if i < 500 {
			if err := os.MkdirAll(filepath.Join(rootfs, dir), 0o755); err != nil {
				b.Fatal(err)
			}
		}
		rel := fmt.Sprintf("%s/f%05d", dir, i)
		if err := os.WriteFile(filepath.Join(rootfs, rel), []byte("x"), 0o644); err != nil {
			b.Fatal(err)
		}
		ms.Set(rel, FileMeta{Mode: 0o644, ModTime: now})
	}
	return rootfs, ms
}

// BenchmarkIncrementalCopyOn50kFiles compares committing a one-file COPY on a
// 50k-file rootfs from the tracked paths with the previous full snapshot diff.
func BenchmarkIncrementalCopyOn50kFiles(b *testing.B) {
	rootfs, ms := makeBenchRootfs(b)
	sink := &rootfsCopySink{rootfs: rootfs, ms: ms, now: time.Now()}
	src := filepath.Join(b.TempDir(), "app")
	// A temp source is moved into the rootfs, so write it again for every COPY.
	copyApp := func(b *testing.B) {
		if err := os.WriteFile(src, []byte("app-binary"), 0o755); err != nil {
			b.Fatal(err)
		}
		if err := sink.WriteFile("app/bin", sourceFile{temp: src}, 10, 0, 0, 0o755, time.Now()); err != nil {
			b.Fatal(err)
		}
	}

	b.Run("tracked", func(b *testing.B) {
		for b.Loop() {
			ms.BeginTrack()
			copyApp(b)
			paths, _ := ms.EndTrack()
			if _, err := writeTrackedLayer(rootfs, ms, paths, 0, 0, io.Discard); err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("full-snapshot", func(b *testing.B) {
		for b.Loop() {
			pre, err := TakeSnapshot(rootfs)
			if err != nil {
				b.Fatal(err)
			}
			copyApp(b)
			post, err := TakeSnapshot(rootfs)
			if err != nil {
				b.Fatal(err)
			}
			if _, err := BuildDiffLayer(rootfs, pre, post, ms, 0, 0, nil, io.Discard); err != nil {
				b.Fatal(err)
			}
		}
	})
}
