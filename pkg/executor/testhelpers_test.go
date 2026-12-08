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
	"bytes"
	"compress/gzip"
	"context"
	"path/filepath"
	"testing"

	v1 "github.com/google/go-containerregistry/pkg/v1"
)

// buildLayout runs Build into a fresh OCI layout and loads it back the way
// push does, fetching layers that stayed in their source registry.
func buildLayout(t *testing.T, opts Options, runner PRootRunner) (*BuildResult, v1.Image, error) {
	t.Helper()
	opts.AllowLoopback = true
	if opts.OCILayout == "" {
		opts.OCILayout = filepath.Join(t.TempDir(), "oci")
	}
	if opts.WorkDir == "" {
		opts.WorkDir = filepath.Join(t.TempDir(), "work")
	}
	e, err := NewWithDeps(opts, nil, runner)
	if err != nil {
		return nil, nil, err
	}
	res, err := e.Build(context.Background())
	if err != nil {
		return nil, nil, err
	}
	reg, err := NewRegistryClient(RegistryOptions{
		AllowLoopback:      true,
		InsecureRegistries: opts.InsecureRegistries,
	})
	if err != nil {
		t.Fatal(err)
	}
	img, err := loadLayout(context.Background(), opts.OCILayout, DefaultMaxLayoutBytes, reg.RemoteLayer)
	if err != nil {
		t.Fatalf("load built layout: %v", err)
	}
	return res, img, nil
}

func mustBuildLayout(t *testing.T, opts Options, runner PRootRunner) (*BuildResult, v1.Image) {
	t.Helper()
	res, img, err := buildLayout(t, opts, runner)
	if err != nil {
		t.Fatalf("Build: %v", err)
	}
	return res, img
}

// layerEntries returns the entries of layer idx; a negative idx counts from the top.
func layerEntries(t *testing.T, img v1.Image, idx int) map[string]tarSpecEntry {
	t.Helper()
	layers, err := img.Layers()
	if err != nil {
		t.Fatal(err)
	}
	if idx < 0 {
		idx += len(layers)
	}
	if idx < 0 || idx >= len(layers) {
		t.Fatalf("layer %d out of range (image has %d layers)", idx, len(layers))
	}
	rc, err := layers[idx].Uncompressed()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rc.Close() }()
	return readTarEntries(t, rc)
}

func gzipBytes(t testing.TB, raw []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	if _, err := gz.Write(raw); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}
