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
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"

	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/partial"
	"github.com/google/go-containerregistry/pkg/v1/types"
)

// The build container writes a sparse OCI image layout that the push container
// validates and uploads: it holds the config, the manifest and the layers built
// locally, while base image layers stay in their registries and are listed in
// SourcesFile so push can mount or stream them.
const (
	// sha256Algorithm is the only digest algorithm of the layouts written and accepted.
	sha256Algorithm = "sha256"

	// SourcesFile lists the repository of every layer left out of the layout.
	SourcesFile = "imgbuild-sources.json"

	layoutVersion       = "1.0.0"
	maxLayoutMetaBytes  = 1 << 20
	maxManifestBytes    = 4 << 20
	maxConfigBytes      = 16 << 20
	maxSourcesFileBytes = 16 << 20
)

type layoutIndex struct {
	SchemaVersion int             `json:"schemaVersion"`
	MediaType     types.MediaType `json:"mediaType,omitempty"`
	Manifests     []v1.Descriptor `json:"manifests"`
}

type layoutSources struct {
	Layers map[string]LayerSource `json:"layers"`
}

func blobDir(layout string) string {
	return filepath.Join(layout, "blobs", sha256Algorithm)
}

// layoutWriteResult summarizes a written layout.
type layoutWriteResult struct {
	digest       v1.Hash
	localLayers  int
	remoteLayers int
}

// writeLayout stores img in the OCI layout dir. Layers with a known source are
// referenced instead of copied, every other layer blob is stored locally, and
// blobs the manifest does not reference are deleted.
func writeLayout(dir string, img v1.Image, sources map[string]LayerSource) (*layoutWriteResult, error) {
	blobs := blobDir(dir)
	if err := os.MkdirAll(blobs, defaultDirPerm); err != nil {
		return nil, fmt.Errorf("create layout blob dir: %w", err)
	}
	rawManifest, err := img.RawManifest()
	if err != nil {
		return nil, fmt.Errorf("serialize manifest: %w", err)
	}
	manifest, err := v1.ParseManifest(bytes.NewReader(rawManifest))
	if err != nil {
		return nil, fmt.Errorf("parse manifest: %w", err)
	}
	rawConfig, err := img.RawConfigFile()
	if err != nil {
		return nil, fmt.Errorf("serialize config: %w", err)
	}
	layers, err := img.Layers()
	if err != nil {
		return nil, fmt.Errorf("read image layers: %w", err)
	}
	if len(layers) != len(manifest.Layers) {
		return nil, fmt.Errorf("manifest lists %d layers but image has %d", len(manifest.Layers), len(layers))
	}

	keep := map[string]bool{manifest.Config.Digest.Hex: true}
	used := layoutSources{Layers: map[string]LayerSource{}}
	res := &layoutWriteResult{}
	for i, desc := range manifest.Layers {
		blobPath := filepath.Join(blobs, desc.Digest.Hex)
		if info, serr := os.Lstat(blobPath); serr == nil && info.Mode().IsRegular() && info.Size() == desc.Size {
			keep[desc.Digest.Hex] = true
			res.localLayers++
			continue
		}
		if src, ok := sources[desc.Digest.String()]; ok {
			used.Layers[desc.Digest.String()] = src
			res.remoteLayers++
			continue
		}
		if err := copyLayerBlob(layers[i], blobs, desc); err != nil {
			return nil, err
		}
		keep[desc.Digest.Hex] = true
		res.localLayers++
	}

	if err := writeBlob(blobs, manifest.Config.Digest, rawConfig); err != nil {
		return nil, err
	}
	digest, size, err := v1.SHA256(bytes.NewReader(rawManifest))
	if err != nil {
		return nil, err
	}
	if err := writeBlob(blobs, digest, rawManifest); err != nil {
		return nil, err
	}
	keep[digest.Hex] = true
	res.digest = digest

	mt, err := img.MediaType()
	if err != nil {
		return nil, err
	}
	index := layoutIndex{
		SchemaVersion: 2,
		MediaType:     types.OCIImageIndex,
		Manifests:     []v1.Descriptor{{MediaType: mt, Digest: digest, Size: size}},
	}
	if err := writeJSONFile(filepath.Join(dir, "index.json"), index); err != nil {
		return nil, err
	}
	layoutFile := map[string]string{"imageLayoutVersion": layoutVersion}
	if err := writeJSONFile(filepath.Join(dir, "oci-layout"), layoutFile); err != nil {
		return nil, err
	}
	if err := writeJSONFile(filepath.Join(dir, SourcesFile), used); err != nil {
		return nil, err
	}
	return res, pruneBlobs(blobs, keep)
}

func copyLayerBlob(layer v1.Layer, blobs string, desc v1.Descriptor) error {
	rc, err := layer.Compressed()
	if err != nil {
		return fmt.Errorf("open layer %s: %w", desc.Digest, err)
	}
	defer func() { _ = rc.Close() }()
	tmp, err := os.CreateTemp(blobs, ".copy-*")
	if err != nil {
		return err
	}
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(tmp, h), rc)
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err == nil && (n != desc.Size || hex.EncodeToString(h.Sum(nil)) != desc.Digest.Hex) {
		err = fmt.Errorf("layer %s content does not match its descriptor", desc.Digest)
	}
	if err != nil {
		_ = os.Remove(tmp.Name())
		return fmt.Errorf("store layer %s: %w", desc.Digest, err)
	}
	return os.Rename(tmp.Name(), filepath.Join(blobs, desc.Digest.Hex))
}

func writeBlob(blobs string, digest v1.Hash, data []byte) error {
	if err := os.WriteFile(filepath.Join(blobs, digest.Hex), data, defaultRegPerm); err != nil {
		return fmt.Errorf("write blob %s: %w", digest, err)
	}
	return nil
}

func writeJSONFile(p string, v any) error {
	data, err := json.Marshal(v)
	if err != nil {
		return err
	}
	if err := os.WriteFile(p, data, defaultRegPerm); err != nil {
		return fmt.Errorf("write %q: %w", p, err)
	}
	return nil
}

func pruneBlobs(blobs string, keep map[string]bool) error {
	entries, err := os.ReadDir(blobs)
	if err != nil {
		return fmt.Errorf("list layout blobs: %w", err)
	}
	for _, e := range entries {
		if keep[e.Name()] {
			continue
		}
		if err := os.RemoveAll(filepath.Join(blobs, e.Name())); err != nil {
			return fmt.Errorf("remove unreferenced blob %q: %w", e.Name(), err)
		}
	}
	return nil
}

// layoutImage is a v1.Image backed by a validated sparse layout. It returns
// remote layers unwrapped so remote.Write can mount them across repositories.
type layoutImage struct {
	root        *os.Root
	rawManifest []byte
	manifest    *v1.Manifest
	rawConfig   []byte
	digest      v1.Hash
	layers      []v1.Layer
}

func (i *layoutImage) Close() error {
	if i == nil || i.root == nil {
		return nil
	}
	return i.root.Close()
}

var _ v1.Image = (*layoutImage)(nil)

func (i *layoutImage) Layers() ([]v1.Layer, error)         { return i.layers, nil }
func (i *layoutImage) MediaType() (types.MediaType, error) { return i.manifest.MediaType, nil }
func (i *layoutImage) Size() (int64, error)                { return int64(len(i.rawManifest)), nil }
func (i *layoutImage) ConfigName() (v1.Hash, error)        { return i.manifest.Config.Digest, nil }
func (i *layoutImage) RawConfigFile() ([]byte, error)      { return i.rawConfig, nil }
func (i *layoutImage) Digest() (v1.Hash, error)            { return i.digest, nil }
func (i *layoutImage) Manifest() (*v1.Manifest, error)     { return i.manifest.DeepCopy(), nil }
func (i *layoutImage) RawManifest() ([]byte, error)        { return i.rawManifest, nil }
func (i *layoutImage) ConfigFile() (*v1.ConfigFile, error) {
	return v1.ParseConfigFile(bytes.NewReader(i.rawConfig))
}
func (i *layoutImage) LayerByDiffID(h v1.Hash) (v1.Layer, error) {
	cf, err := i.ConfigFile()
	if err != nil {
		return nil, err
	}
	for idx, d := range cf.RootFS.DiffIDs {
		if d == h && idx < len(i.layers) {
			return i.layers[idx], nil
		}
	}
	return nil, fmt.Errorf("layer with diffID %s not found", h)
}

func (i *layoutImage) LayerByDigest(h v1.Hash) (v1.Layer, error) {
	if h == i.manifest.Config.Digest {
		return partial.ConfigLayer(i)
	}
	for idx, d := range i.manifest.Layers {
		if d.Digest == h {
			return i.layers[idx], nil
		}
	}
	return nil, fmt.Errorf("layer with digest %s not found", h)
}

// layerFetcher returns a layer that is not stored in the layout.
type layerFetcher func(ctx context.Context, repository string, digest v1.Hash) (v1.Layer, error)

// loadLayout validates the layout dir and returns its image. Every file is read
// through an os.Root without following symlinks, and every local blob must
// match its descriptor; missing layers must have a recorded source.
func loadLayout(ctx context.Context, dir string, maxBytes int64, fetch layerFetcher) (*layoutImage, error) {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, fmt.Errorf("open oci layout %q: %w", dir, err)
	}
	ok := false
	defer func() {
		if !ok {
			_ = root.Close()
		}
	}()

	var marker struct {
		Version string `json:"imageLayoutVersion"`
	}
	if err := readJSONInRoot(root, "oci-layout", maxLayoutMetaBytes, &marker); err != nil {
		return nil, err
	}
	if marker.Version != layoutVersion {
		return nil, fmt.Errorf("unsupported oci layout version %q", marker.Version)
	}
	var index layoutIndex
	if err := readJSONInRoot(root, "index.json", maxLayoutMetaBytes, &index); err != nil {
		return nil, err
	}
	if index.SchemaVersion != 2 || len(index.Manifests) != 1 {
		return nil, fmt.Errorf("oci layout index must list exactly one manifest, got %d", len(index.Manifests))
	}
	mdesc := index.Manifests[0]
	if mdesc.MediaType != types.OCIManifestSchema1 && mdesc.MediaType != types.DockerManifestSchema2 {
		return nil, fmt.Errorf("unsupported manifest media type %q", mdesc.MediaType)
	}
	rawManifest, err := readBlobInRoot(root, mdesc, maxManifestBytes)
	if err != nil {
		return nil, err
	}
	manifest, err := v1.ParseManifest(bytes.NewReader(rawManifest))
	if err != nil {
		return nil, fmt.Errorf("parse manifest: %w", err)
	}
	if manifest.MediaType == "" {
		manifest.MediaType = mdesc.MediaType
	}
	if manifest.MediaType != mdesc.MediaType {
		return nil, fmt.Errorf("manifest media type %q does not match index %q", manifest.MediaType, mdesc.MediaType)
	}
	rawConfig, err := readBlobInRoot(root, manifest.Config, maxConfigBytes)
	if err != nil {
		return nil, err
	}
	cf, err := v1.ParseConfigFile(bytes.NewReader(rawConfig))
	if err != nil {
		return nil, fmt.Errorf("parse config: %w", err)
	}
	if len(cf.RootFS.DiffIDs) != len(manifest.Layers) {
		return nil, fmt.Errorf("config lists %d diffIDs but manifest has %d layers",
			len(cf.RootFS.DiffIDs), len(manifest.Layers))
	}

	total := int64(len(rawManifest) + len(rawConfig))
	layers, err := resolveLayoutLayers(ctx, root, manifest, cf.RootFS.DiffIDs, total, maxBytes, fetch)
	if err != nil {
		return nil, err
	}

	digest, _, err := v1.SHA256(bytes.NewReader(rawManifest))
	if err != nil {
		return nil, err
	}
	ok = true
	return &layoutImage{
		root:        root,
		rawManifest: rawManifest,
		manifest:    manifest,
		rawConfig:   rawConfig,
		digest:      digest,
		layers:      layers,
	}, nil
}

func resolveLayoutLayers(
	ctx context.Context,
	root *os.Root,
	manifest *v1.Manifest,
	diffIDs []v1.Hash,
	total, maxBytes int64,
	fetch layerFetcher,
) ([]v1.Layer, error) {
	var sources layoutSources
	sourcesLoaded := false
	layers := make([]v1.Layer, 0, len(manifest.Layers))
	for idx, desc := range manifest.Layers {
		if err := validateDescriptor(desc); err != nil {
			return nil, err
		}
		name := blobName(desc.Digest)
		info, lerr := root.Lstat(name)
		if lerr == nil {
			if !info.Mode().IsRegular() {
				return nil, fmt.Errorf("layer blob %s is not a regular file", desc.Digest)
			}
			if info.Size() != desc.Size {
				return nil, fmt.Errorf("layer blob %s has size %d, want %d", desc.Digest, info.Size(), desc.Size)
			}
			total += desc.Size
			if total > maxBytes {
				return nil, fmt.Errorf("oci layout exceeds %d bytes", maxBytes)
			}
			if err := verifyBlobInRoot(root, name, desc); err != nil {
				return nil, err
			}
			layers = append(layers, &blobLayer{
				open:      func() (io.ReadCloser, error) { return root.Open(name) },
				digest:    desc.Digest,
				diffID:    diffIDs[idx],
				size:      desc.Size,
				mediaType: desc.MediaType,
			})
			continue
		}
		if !errors.Is(lerr, fs.ErrNotExist) {
			return nil, fmt.Errorf("stat layer blob %s: %w", desc.Digest, lerr)
		}
		if !sourcesLoaded {
			if err := readJSONInRoot(root, SourcesFile, maxSourcesFileBytes, &sources); err != nil {
				return nil, err
			}
			sourcesLoaded = true
		}
		src, ok := sources.Layers[desc.Digest.String()]
		if !ok || strings.TrimSpace(src.Repository) == "" {
			return nil, fmt.Errorf("layer %s is neither in the layout nor in %s", desc.Digest, SourcesFile)
		}
		layer, err := fetch(ctx, src.Repository, desc.Digest)
		if err != nil {
			return nil, fmt.Errorf("reference layer %s from %s: %w", desc.Digest, src.Repository, err)
		}
		// Verify pull authorization and exact blob size via pullReg BEFORE handing any
		// MountableLayer to pushReg, preventing cross-tenant mount privilege escalation
		// and manifest size spoofing against --max-image-bytes.
		gotSize, serr := layer.Size()
		if serr != nil {
			return nil, fmt.Errorf("verify remote layer %s in %s: %w", desc.Digest, src.Repository, serr)
		}
		if gotSize != desc.Size {
			return nil, fmt.Errorf("remote layer %s in %s has size %d, manifest declares %d",
				desc.Digest, src.Repository, gotSize, desc.Size)
		}
		layers = append(layers, layer)
	}
	return layers, nil
}

func blobName(h v1.Hash) string {
	return path.Join("blobs", h.Algorithm, h.Hex)
}

func validateDescriptor(d v1.Descriptor) error {
	if d.Digest.Algorithm != sha256Algorithm || len(d.Digest.Hex) != sha256.Size*2 {
		return fmt.Errorf("unsupported digest %q", d.Digest)
	}
	if _, err := hex.DecodeString(d.Digest.Hex); err != nil {
		return fmt.Errorf("invalid digest %q", d.Digest)
	}
	if d.Size < 0 {
		return fmt.Errorf("descriptor %s has negative size", d.Digest)
	}
	return nil
}

func openRegularInRoot(root *os.Root, name string) (*os.File, os.FileInfo, error) {
	info, err := root.Lstat(name)
	if err != nil {
		return nil, nil, fmt.Errorf("stat %q in oci layout: %w", name, err)
	}
	if !info.Mode().IsRegular() {
		return nil, nil, fmt.Errorf("%q in oci layout is not a regular file", name)
	}
	f, err := root.Open(name)
	if err != nil {
		return nil, nil, fmt.Errorf("open %q in oci layout: %w", name, err)
	}
	return f, info, nil
}

func readJSONInRoot(root *os.Root, name string, limit int64, v any) error {
	f, info, err := openRegularInRoot(root, name)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	if info.Size() > limit {
		return fmt.Errorf("%q in oci layout is larger than %d bytes", name, limit)
	}
	data, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil {
		return fmt.Errorf("read %q in oci layout: %w", name, err)
	}
	if err := json.Unmarshal(data, v); err != nil {
		return fmt.Errorf("parse %q in oci layout: %w", name, err)
	}
	return nil
}

func readBlobInRoot(root *os.Root, desc v1.Descriptor, limit int64) ([]byte, error) {
	if err := validateDescriptor(desc); err != nil {
		return nil, err
	}
	if desc.Size > limit {
		return nil, fmt.Errorf("blob %s is larger than %d bytes", desc.Digest, limit)
	}
	f, info, err := openRegularInRoot(root, blobName(desc.Digest))
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	if info.Size() != desc.Size {
		return nil, fmt.Errorf("blob %s has size %d, want %d", desc.Digest, info.Size(), desc.Size)
	}
	data, err := io.ReadAll(io.LimitReader(f, desc.Size+1))
	if err != nil {
		return nil, fmt.Errorf("read blob %s: %w", desc.Digest, err)
	}
	sum := sha256.Sum256(data)
	if int64(len(data)) != desc.Size || hex.EncodeToString(sum[:]) != desc.Digest.Hex {
		return nil, fmt.Errorf("blob %s content does not match its digest", desc.Digest)
	}
	return data, nil
}

func verifyBlobInRoot(root *os.Root, name string, desc v1.Descriptor) error {
	f, _, err := openRegularInRoot(root, name)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	h := sha256.New()
	n, err := io.Copy(h, io.LimitReader(f, desc.Size+1))
	if err != nil {
		return fmt.Errorf("read blob %s: %w", desc.Digest, err)
	}
	if n != desc.Size || hex.EncodeToString(h.Sum(nil)) != desc.Digest.Hex {
		return fmt.Errorf("blob %s content does not match its digest", desc.Digest)
	}
	return nil
}
