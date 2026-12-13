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
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/google/go-containerregistry/pkg/name"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/empty"
	"github.com/google/go-containerregistry/pkg/v1/mutate"
	"github.com/google/go-containerregistry/pkg/v1/types"
	"github.com/moby/buildkit/frontend/dockerfile/instructions"
)

const (
	// CacheMetadataFile stores deterministic stage cache entries inside OCILayout
	// so the push container can publish a cache manifest without running user code.
	CacheMetadataFile = "imgbuild-cache.json"
	// cacheAnnotationKey stores JSON-encoded stage cache metadata in a cache image config label.
	cacheAnnotationKey = "org.scclabs.imgbuild.cache.v1"
)

// CachedStageRecord describes a cached final stage image keyed by a deterministic
// hash of its base image digest, platform, Dockerfile commands, and build context inputs.
type CachedStageRecord struct {
	Key        string          `json:"key"`
	MediaType  types.MediaType `json:"mediaType,omitempty"`
	Layers     []v1.Descriptor `json:"layers,omitempty"`
	ConfigJSON []byte          `json:"configJSON,omitempty"`
	SourceRepo string          `json:"sourceRepo,omitempty"`
}

// CacheMetadata is written to OCILayout/imgbuild-cache.json by build and read by push.
type CacheMetadata struct {
	Version int                          `json:"version"`
	Stages  map[string]CachedStageRecord `json:"stages"`
}

// loadRemoteCaches pulls cache metadata labels from CacheFrom references using pull credentials.
// Missing or unreadable cache tags are logged and skipped so builds never fail due to a cold cache.
func loadRemoteCaches(ctx context.Context, reg *RegistryClient, refs []string) map[string]CachedStageRecord {
	out := make(map[string]CachedStageRecord)
	if reg == nil || len(refs) == 0 {
		return out
	}
	for _, raw := range refs {
		raw = strings.TrimSpace(raw)
		if raw == "" {
			continue
		}
		img, err := reg.Pull(ctx, raw)
		if err != nil {
			reg.logger("Remote cache miss ref=%s err=%v", raw, err)
			continue
		}
		cf, err := img.ConfigFile()
		if err != nil || cf == nil || cf.Config.Labels == nil {
			continue
		}
		rawMeta := cf.Config.Labels[cacheAnnotationKey]
		if rawMeta == "" {
			continue
		}
		var meta CacheMetadata
		if err := json.Unmarshal([]byte(rawMeta), &meta); err != nil {
			reg.logger("Ignoring malformed remote cache metadata ref=%s err=%v", raw, err)
			continue
		}
		parsedRef, _, perr := reg.parseReference(raw)
		repoName := ""
		if perr == nil {
			repoName = parsedRef.Context().Name()
		}
		if repoName == "" {
			continue
		}
		for k, rec := range meta.Stages {
			if _, exists := out[k]; !exists {
				// Always bind SourceRepo to the trusted --cache-from reference so a
				// poisoned cache manifest cannot redirect layer pulls to another repo.
				rec.SourceRepo = repoName
				out[k] = rec
			}
		}
	}
	return out
}

// computeStageCacheKey computes a deterministic SHA-256 cache key covering the
// stage's base image digest, platform, expanded commands, build args, upstream
// stage digests, labels/annotations, secret metadata, and (when needed) context files.
func computeStageCacheKey(
	baseDigest string,
	platform v1.Platform,
	ps PlannedStage,
	globalArgs, buildArgs map[string]string,
	upstreamDigests map[int]string,
	labels, annotations, secretFiles map[string]string,
	getContextHash func() (string, error),
) (string, error) {
	h := sha256.New()
	_, _ = io.WriteString(h, "v2\n")
	_, _ = io.WriteString(h, baseDigest+"\n")
	_, _ = io.WriteString(h, platform.OS+"/"+platform.Architecture+"/"+platform.Variant+"\n")
	for _, k := range slices.Sorted(maps.Keys(globalArgs)) {
		_, _ = io.WriteString(h, "G:"+k+"="+globalArgs[k]+"\n")
	}
	for _, k := range slices.Sorted(maps.Keys(buildArgs)) {
		_, _ = io.WriteString(h, "B:"+k+"="+buildArgs[k]+"\n")
	}
	for _, idx := range slices.Sorted(maps.Keys(upstreamDigests)) {
		_, _ = fmt.Fprintf(h, "U:%d=%s\n", idx, upstreamDigests[idx])
	}
	for _, k := range slices.Sorted(maps.Keys(labels)) {
		_, _ = io.WriteString(h, "L:"+k+"="+labels[k]+"\n")
	}
	for _, k := range slices.Sorted(maps.Keys(annotations)) {
		_, _ = io.WriteString(h, "A:"+k+"="+annotations[k]+"\n")
	}
	for _, k := range slices.Sorted(maps.Keys(secretFiles)) {
		_, _ = io.WriteString(h, "S:"+k+"="+secretFiles[k]+"\n")
	}
	needsContext := false
	for _, cmd := range ps.Commands {
		_, _ = io.WriteString(h, "CMD:"+cmd.Name()+":"+fmt.Sprint(cmd)+"\n")
		switch c := cmd.(type) {
		case *instructions.CopyCommand:
			if strings.TrimSpace(c.From) == "" {
				needsContext = true
			}
		case *instructions.AddCommand:
			for _, src := range c.SourcePaths {
				if !isHTTPURL(src) {
					needsContext = true
					break
				}
			}
		case *instructions.RunCommand:
			for _, m := range instructions.GetMounts(c) {
				if m.Type == instructions.MountTypeBind && strings.TrimSpace(m.From) == "" {
					needsContext = true
					break
				}
			}
		}
	}
	if needsContext && getContextHash != nil {
		ctxHash, err := getContextHash()
		if err != nil {
			return "", err
		}
		_, _ = io.WriteString(h, "CTX:"+ctxHash+"\n")
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func computeContextDirHash(contextDir string, plan *PlannedDockerfile) (string, error) {
	if strings.TrimSpace(contextDir) == "" {
		return "", nil
	}
	h := sha256.New()
	if err := hashContextDir(h, contextDir, plan); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func hashContextDir(h io.Writer, contextDir string, plan *PlannedDockerfile) error {
	var paths []string
	err := filepath.WalkDir(contextDir, func(p string, d fs.DirEntry, werr error) error {
		if werr != nil {
			return werr
		}
		rel, rerr := filepath.Rel(contextDir, p)
		if rerr != nil || rel == "." {
			return rerr
		}
		slashRel := filepath.ToSlash(rel)
		if slashRel == ".git" || strings.HasPrefix(slashRel, ".git/") {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if plan != nil {
			if ignored, ierr := plan.IsIgnored(slashRel); ierr == nil && ignored {
				if d.IsDir() && !plan.HasIgnoreExceptions {
					return filepath.SkipDir
				}
				return nil
			}
		}
		paths = append(paths, slashRel)
		return nil
	})
	if err != nil {
		return err
	}
	slices.Sort(paths)
	for _, rel := range paths {
		full := filepath.Join(contextDir, filepath.FromSlash(rel))
		info, serr := os.Lstat(full)
		if serr != nil {
			continue
		}
		_, _ = fmt.Fprintf(h, "F:%s:%o:%d\n", rel, info.Mode(), info.Size())
		if info.Mode().IsRegular() {
			f, oerr := os.Open(full)
			if oerr != nil {
				return oerr
			}
			_, cerr := io.Copy(h, f)
			_ = f.Close()
			if cerr != nil {
				return cerr
			}
		} else if info.Mode()&os.ModeSymlink != 0 {
			if target, lerr := os.Readlink(full); lerr == nil {
				_, _ = io.WriteString(h, "L:"+target+"\n")
			}
		}
	}
	return nil
}

// reconstructCachedImage rebuilds a v1.Image from a CachedStageRecord using remote
// mountable layers so push can cross-repo mount them without downloading or re-uploading.
func reconstructCachedImage(
	ctx context.Context,
	reg *RegistryClient,
	rec CachedStageRecord,
) (v1.Image, error) {
	if len(rec.ConfigJSON) == 0 || rec.SourceRepo == "" {
		return nil, fmt.Errorf("incomplete cache record")
	}
	cf, err := v1.ParseConfigFile(bytes.NewReader(rec.ConfigJSON))
	if err != nil {
		return nil, fmt.Errorf("parse cached config: %w", err)
	}
	if len(rec.Layers) != len(cf.RootFS.DiffIDs) {
		return nil, fmt.Errorf(
			"cached layer count %d does not match config diffIDs %d",
			len(rec.Layers), len(cf.RootFS.DiffIDs),
		)
	}
	img := empty.Image
	mt := types.OCIManifestSchema1
	if rec.MediaType != "" {
		mt = rec.MediaType
	}
	img = mutate.MediaType(img, mt)
	repo, err := name.NewRepository(rec.SourceRepo)
	if err != nil {
		return nil, err
	}
	insecure := reg.isInsecure(repo.RegistryStr()) || reg.isInsecureMirrorRepo(repo.Name())
	for _, desc := range rec.Layers {
		layer, lerr := reg.RemoteLayer(ctx, rec.SourceRepo, desc.Digest)
		if lerr != nil {
			return nil, fmt.Errorf("remote cached layer %s: %w", desc.Digest, lerr)
		}
		reg.mu.Lock()
		reg.sources[desc.Digest.String()] = LayerSource{Repository: rec.SourceRepo, Insecure: insecure}
		reg.mu.Unlock()
		img, err = mutate.Append(img, mutate.Addendum{
			Layer:     layer,
			MediaType: desc.MediaType,
		})
		if err != nil {
			return nil, err
		}
	}
	return mutate.ConfigFile(img, cf)
}

// pushCacheManifest reads OCILayout/imgbuild-cache.json via os.Root and pushes a
// cache image to cacheTo using the push credentials. Cache push failures are
// logged as warnings so a completed main image push is never invalidated.
func pushCacheManifest(
	ctx context.Context,
	pushReg *RegistryClient,
	img *layoutImage,
	cacheTo string,
) error {
	cacheTo = strings.TrimSpace(cacheTo)
	if cacheTo == "" || img == nil || img.root == nil {
		return nil
	}
	var meta CacheMetadata
	if err := readJSONInRoot(img.root, CacheMetadataFile, maxSourcesFileBytes, &meta); err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	if len(meta.Stages) == 0 {
		return nil
	}
	rawMeta, err := json.Marshal(meta)
	if err != nil {
		return err
	}
	cf, err := img.ConfigFile()
	if err != nil {
		return err
	}
	cf = cf.DeepCopy()
	if cf.Config.Labels == nil {
		cf.Config.Labels = map[string]string{}
	}
	cf.Config.Labels[cacheAnnotationKey] = string(rawMeta)
	cacheImg, err := mutate.ConfigFile(img, cf)
	if err != nil {
		return err
	}
	_, err = pushReg.Push(ctx, cacheImg, []string{cacheTo})
	return err
}

// pruneCacheDir enforces maxBytes on a local PVC cache directory by evicting
// oldest regular files by modification time until total size <= maxBytes.
func pruneCacheDir(cacheDir string, maxBytes int64, logger func(string, ...any)) {
	if strings.TrimSpace(cacheDir) == "" || maxBytes <= 0 {
		return
	}
	type cacheFile struct {
		path    string
		size    int64
		modTime time.Time
	}
	var files []cacheFile
	var total int64
	_ = filepath.WalkDir(cacheDir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		info, serr := d.Info()
		if serr != nil || !info.Mode().IsRegular() {
			return nil
		}
		total += info.Size()
		files = append(files, cacheFile{path: p, size: info.Size(), modTime: info.ModTime()})
		return nil
	})
	if total <= maxBytes {
		return
	}
	slices.SortFunc(files, func(a, b cacheFile) int {
		if a.modTime.Before(b.modTime) {
			return -1
		}
		if a.modTime.After(b.modTime) {
			return 1
		}
		return strings.Compare(a.path, b.path)
	})
	evicted := 0
	for _, f := range files {
		if total <= maxBytes {
			break
		}
		if err := os.Remove(f.path); err == nil {
			total -= f.size
			evicted++
		}
	}
	if evicted > 0 && logger != nil {
		logger("Pruned local build cache dir=%s evicted=%d remainingBytes=%d maxBytes=%d",
			cacheDir, evicted, total, maxBytes)
	}
}
