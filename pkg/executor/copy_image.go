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
	"context"
	"fmt"
	"math"
	"strings"

	v1 "github.com/google/go-containerregistry/pkg/v1"
)

// Copy imports an existing OCI image (or multi-platform OCI Image Index when
// PreserveAllPlatforms is true) directly from opts.Source to opts.Destinations
// without unpacking layers or executing any user code. Pull credentials
// (PullAuthDirs) and push credentials (AuthDirs) stay strictly isolated.
func Copy(ctx context.Context, opts CopyOptions) (*TerminationResult, error) {
	if err := opts.Validate(); err != nil {
		return nil, err
	}
	if len(opts.AllowedBaseImagePrefixes) > 0 &&
		!matchesAllowedBaseImage(opts.Source, opts.AllowedBaseImagePrefixes) {
		return nil, fmt.Errorf("source image %q is not allowed by allowed-base-image-prefix policy", opts.Source)
	}

	pushReg, err := NewRegistryClient(opts.RegistryOptions)
	if err != nil {
		return nil, err
	}
	pullOpts := opts.RegistryOptions
	pullOpts.AuthDirs = opts.PullAuthDirs
	if len(opts.PullAuthDirs) == 0 && len(opts.AuthDirs) > 0 {
		// Never let source image pulls fall back to push credentials or the default keychain.
		pullOpts.Keychain = &dirKeychain{}
	}
	pullReg, err := NewRegistryClient(pullOpts)
	if err != nil {
		return nil, err
	}

	if opts.PreserveAllPlatforms {
		desc, err := pullReg.FetchDescriptor(ctx, opts.Source)
		if err != nil {
			return nil, err
		}
		if desc.MediaType.IsIndex() {
			idx, err := desc.ImageIndex()
			if err != nil {
				return nil, fmt.Errorf("decode source image index %q: %w", opts.Source, err)
			}
			sizeBytes, manifestCount, err := computeIndexSizeAndCount(idx)
			if err != nil {
				return nil, fmt.Errorf("inspect source image index %q: %w", opts.Source, err)
			}
			if opts.MaxImageBytes > 0 && sizeBytes > opts.MaxImageBytes {
				return nil, fmt.Errorf("source image index size %d bytes exceeds maximum allowed size %d bytes",
					sizeBytes, opts.MaxImageBytes)
			}
			digest, err := pushReg.PushIndex(ctx, idx, opts.Destinations)
			if err != nil {
				return nil, err
			}
			res := TerminationResult{
				Digest:     digest,
				SizeBytes:  sizeBytes,
				LayerCount: manifestCount,
			}
			if err := WriteTerminationResult(opts.TerminationLog, res); err != nil {
				return nil, err
			}
			opts.Logger("Copied image index source=%s digest=%s sizeBytes=%d manifests=%d destinations=%s",
				opts.Source, digest, sizeBytes, manifestCount, strings.Join(opts.Destinations, ","))
			return &res, nil
		}
	}

	img, err := pullReg.Pull(ctx, opts.Source)
	if err != nil {
		return nil, err
	}
	rawManifest, err := img.RawManifest()
	if err != nil {
		return nil, fmt.Errorf("read source manifest %q: %w", opts.Source, err)
	}
	manifest, err := img.Manifest()
	if err != nil {
		return nil, fmt.Errorf("parse source manifest %q: %w", opts.Source, err)
	}
	sizeBytes, layerCount, err := imageSizeAndLayerCount(rawManifest, manifest)
	if err != nil {
		return nil, fmt.Errorf("inspect source manifest %q: %w", opts.Source, err)
	}
	if opts.MaxImageBytes > 0 && sizeBytes > opts.MaxImageBytes {
		return nil, fmt.Errorf("source image size %d bytes exceeds maximum allowed size %d bytes",
			sizeBytes, opts.MaxImageBytes)
	}
	digest, err := pushReg.Push(ctx, img, opts.Destinations)
	if err != nil {
		return nil, err
	}
	res := TerminationResult{
		Digest:     digest,
		SizeBytes:  sizeBytes,
		LayerCount: layerCount,
	}
	if err := WriteTerminationResult(opts.TerminationLog, res); err != nil {
		return nil, err
	}
	opts.Logger("Copied image source=%s digest=%s sizeBytes=%d layers=%d destinations=%s",
		opts.Source, digest, sizeBytes, layerCount, strings.Join(opts.Destinations, ","))
	return &res, nil
}

func addBoundedInt64(cur, delta int64) (int64, error) {
	if delta < 0 {
		return 0, fmt.Errorf("negative size %d in image metadata", delta)
	}
	if cur > math.MaxInt64-delta {
		return 0, fmt.Errorf("image size exceeds int64 bounds")
	}
	return cur + delta, nil
}

const maxNestedIndexDepth = 8

func computeIndexSizeAndCount(idx v1.ImageIndex) (int64, int32, error) {
	seenBlobs := map[string]bool{}
	seenIndexes := map[string]bool{}
	var total int64
	count, err := accumulateIndexSize(idx, 0, &total, seenBlobs, seenIndexes)
	if err != nil {
		return 0, 0, err
	}
	return total, count, nil
}

func accumulateIndexSize(
	idx v1.ImageIndex,
	depth int,
	total *int64,
	seenBlobs, seenIndexes map[string]bool,
) (int32, error) {
	if depth > maxNestedIndexDepth {
		return 0, fmt.Errorf("image index nesting exceeds maximum depth (%d)", maxNestedIndexDepth)
	}
	raw, err := idx.RawManifest()
	if err != nil {
		return 0, err
	}
	im, err := idx.IndexManifest()
	if err != nil {
		return 0, err
	}
	if *total, err = addBoundedInt64(*total, int64(len(raw))); err != nil {
		return 0, err
	}
	for _, desc := range im.Manifests {
		switch {
		case desc.MediaType.IsIndex():
			key := desc.Digest.String()
			if seenIndexes[key] {
				continue
			}
			seenIndexes[key] = true
			childIdx, ierr := idx.ImageIndex(desc.Digest)
			if ierr != nil {
				return 0, fmt.Errorf("read nested image index %s: %w", desc.Digest, ierr)
			}
			if _, nerr := accumulateIndexSize(childIdx, depth+1, total, seenBlobs, seenIndexes); nerr != nil {
				return 0, nerr
			}
		case desc.MediaType.IsImage():
			if *total, err = addBoundedInt64(*total, desc.Size); err != nil {
				return 0, err
			}
			img, ierr := idx.Image(desc.Digest)
			if ierr != nil {
				return 0, fmt.Errorf("read child image %s: %w", desc.Digest, ierr)
			}
			m, merr := img.Manifest()
			if merr != nil || m == nil {
				return 0, fmt.Errorf("read child manifest %s: %w", desc.Digest, merr)
			}
			if !seenBlobs[m.Config.Digest.String()] {
				seenBlobs[m.Config.Digest.String()] = true
				if *total, err = addBoundedInt64(*total, m.Config.Size); err != nil {
					return 0, err
				}
			}
			for _, l := range m.Layers {
				if !seenBlobs[l.Digest.String()] {
					seenBlobs[l.Digest.String()] = true
					if *total, err = addBoundedInt64(*total, l.Size); err != nil {
						return 0, err
					}
				}
			}
		default:
			if *total, err = addBoundedInt64(*total, desc.Size); err != nil {
				return 0, err
			}
		}
	}
	return int32(len(im.Manifests)), nil
}
