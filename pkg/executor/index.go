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
	"strings"

	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/empty"
	"github.com/google/go-containerregistry/pkg/v1/mutate"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/google/go-containerregistry/pkg/v1/types"
)

// PlatformManifestRef pairs an OCI platform with a pushed single-arch manifest reference.
type PlatformManifestRef struct {
	Platform  v1.Platform
	Reference string
}

// IndexOptions configures assembling and pushing an OCI Image Index from
// already-pushed per-platform manifests.
type IndexOptions struct {
	RegistryOptions

	Manifests      []PlatformManifestRef
	Destinations   []string
	TerminationLog string
}

// Validate checks IndexOptions and normalizes defaults.
func (o *IndexOptions) Validate() error {
	if len(o.Manifests) == 0 {
		return fmt.Errorf("at least one platform manifest is required")
	}
	for _, m := range o.Manifests {
		if m.Platform.OS == "" || m.Platform.Architecture == "" {
			return fmt.Errorf("platform manifest %q requires os and architecture", m.Reference)
		}
		if strings.TrimSpace(m.Reference) == "" {
			return fmt.Errorf("platform manifest reference must not be empty")
		}
	}
	if len(o.Destinations) == 0 {
		return fmt.Errorf("at least one destination reference is required")
	}
	for _, dst := range o.Destinations {
		if strings.TrimSpace(dst) == "" {
			return fmt.Errorf("destination reference must not be empty")
		}
	}
	if strings.TrimSpace(o.TerminationLog) == "" {
		o.TerminationLog = DefaultTerminationLog
	}
	return o.normalize()
}

// PushIndex fetches the descriptors of already-pushed per-platform manifests,
// builds a standard OCI Image Index, pushes it to Destinations, and writes the
// resulting Index digest to TerminationLog.
func PushIndex(ctx context.Context, opts IndexOptions) (string, error) {
	if err := opts.Validate(); err != nil {
		return "", err
	}
	reg, err := NewRegistryClient(opts.RegistryOptions)
	if err != nil {
		return "", err
	}
	addenda := make([]mutate.IndexAddendum, 0, len(opts.Manifests))
	for _, m := range opts.Manifests {
		ref, insecure, perr := reg.parseReference(m.Reference)
		if perr != nil {
			return "", fmt.Errorf("parse platform manifest %q: %w", m.Reference, perr)
		}
		desc, derr := remote.Get(ref, reg.options(ctx, insecure)...)
		if derr != nil {
			return "", fmt.Errorf("fetch platform manifest %q: %w", m.Reference, derr)
		}
		img, ierr := desc.Image()
		if ierr != nil {
			return "", fmt.Errorf("decode platform image %q: %w", m.Reference, ierr)
		}
		plat := m.Platform
		addenda = append(addenda, mutate.IndexAddendum{
			Add: img,
			Descriptor: v1.Descriptor{
				MediaType: desc.MediaType,
				Size:      desc.Size,
				Digest:    desc.Digest,
				Platform:  &plat,
			},
		})
	}
	idx := mutate.IndexMediaType(mutate.AppendManifests(empty.Index, addenda...), types.OCIImageIndex)
	digest, err := reg.PushIndex(ctx, idx, opts.Destinations)
	if err != nil {
		return "", err
	}
	if err := WriteTerminationLog(opts.TerminationLog, digest); err != nil {
		return "", err
	}
	opts.Logger("Pushed OCI image index digest=%s platforms=%d destinations=%s",
		digest, len(opts.Manifests), strings.Join(opts.Destinations, ","))
	return digest, nil
}
