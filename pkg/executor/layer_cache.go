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
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/google/go-containerregistry/pkg/name"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/mutate"
	"github.com/google/go-containerregistry/pkg/v1/partial"
	"github.com/google/go-containerregistry/pkg/v1/types"
	"github.com/moby/buildkit/frontend/dockerfile/instructions"
	"github.com/moby/buildkit/frontend/dockerfile/parser"
)

const (
	// CacheMetadataFile stores deterministic stage/step cache entries inside OCILayout
	// so the push container can publish a cache manifest without running user code.
	CacheMetadataFile = "imgbuild-cache.json"
	// cacheAnnotationKey stores JSON-encoded stage/step cache metadata in a cache image config label.
	cacheAnnotationKey = "org.scclabs.imgbuild.cache.v1"
	// maxCacheRecords bounds the metadata embedded into the cache image config label.
	maxCacheRecords = 64
)

// CachedStageRecord describes a cached stage or step-prefix image keyed by a
// deterministic hash of its base image digest, platform, build options,
// cumulative Dockerfile commands, and targeted build context inputs.
type CachedStageRecord struct {
	Key        string          `json:"key"`
	MediaType  types.MediaType `json:"mediaType,omitempty"`
	Layers     []v1.Descriptor `json:"layers,omitempty"`
	ConfigJSON []byte          `json:"configJSON,omitempty"`
	SourceRepo string          `json:"sourceRepo,omitempty"`
}

// CacheMetadata is written to OCILayout/imgbuild-cache.json by build and read by push.
// Version 2 stores both full-stage entries (Stages) and cumulative per-step prefix
// entries (Steps), remaining backward-compatible with Version 1 cache images.
type CacheMetadata struct {
	Version int                          `json:"version"`
	Stages  map[string]CachedStageRecord `json:"stages,omitempty"`
	Steps   map[string]CachedStageRecord `json:"steps,omitempty"`
}

// loadRemoteCaches pulls cache metadata labels from CacheFrom references using pull credentials.
// Missing or unreadable cache tags are logged and skipped so builds never fail due to a cold cache.
func loadRemoteCaches(
	ctx context.Context,
	reg *RegistryClient,
	refs, allowedPrefixes []string,
) map[string]CachedStageRecord {
	out := make(map[string]CachedStageRecord)
	if reg == nil || len(refs) == 0 {
		return out
	}
	for _, raw := range refs {
		raw = strings.TrimSpace(raw)
		if raw == "" {
			continue
		}
		if len(allowedPrefixes) > 0 && !matchesAllowedBaseImage(raw, allowedPrefixes) {
			reg.logger("Skipping remote cache source disallowed by allowed-base-image-prefix ref=%s", raw)
			continue
		}
		img, repoName, err := reg.PullWithRepo(ctx, raw)
		if err != nil {
			reg.logger("Remote cache miss ref=%s err=%v", raw, err)
			continue
		}
		if repoName == "" {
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
		merge := func(src map[string]CachedStageRecord) {
			for k, rec := range src {
				if _, exists := out[k]; !exists {
					// Always bind SourceRepo to the actual repository (mirror or upstream)
					// that served the trusted --cache-from manifest.
					rec.SourceRepo = repoName
					out[k] = rec
				}
			}
		}
		merge(meta.Steps)
		merge(meta.Stages)
	}
	return out
}

type stageCacheInputs struct {
	baseDigest       string
	platform         v1.Platform
	globalArgs       map[string]string
	buildArgs        map[string]string
	upstreamDigests  map[int]string
	labels           map[string]string
	annotations      map[string]string
	runEnv           map[string]string
	secretDigests    map[string]string
	layerCompression string
	preserveBaseUser bool
	onBuildTriggers  []string
	isFinalStage     bool
}

// computeSecretFileDigests computes one-way SHA-256 digests of mounted secret files
// so rotating a secret invalidates stale cache entries without ever storing secret values.
// Do NOT pass O_NOFOLLOW here: Kubernetes ProjectedVolume secret mounts are kubelet
// symlinks to ..data/<key>, and O_NONBLOCK + IsRegular() still rejects FIFOs/devices.
func computeSecretFileDigests(secretFiles map[string]string) map[string]string {
	if len(secretFiles) == 0 {
		return nil
	}
	out := make(map[string]string, len(secretFiles))
	for id, p := range secretFiles {
		h := sha256.New()
		f, err := os.OpenFile(p, os.O_RDONLY|syscall.O_NONBLOCK, 0)
		if err == nil {
			info, serr := f.Stat()
			if serr == nil && info.Mode().IsRegular() {
				_, _ = io.Copy(h, io.LimitReader(f, 4*1024*1024))
				_ = f.Close()
				out[id] = hex.EncodeToString(h.Sum(nil))
				continue
			}
			_ = f.Close()
		}
		out[id] = "missing:" + p
	}
	return out
}

// computeStepCacheKeys computes cumulative SHA-256 keys for every command index
// in cmds, plus the final stage key. Context files are hashed selectively only
// for the files referenced by each COPY/ADD/RUN --mount=type=bind command.
func computeStepCacheKeys(
	in stageCacheInputs,
	cmds []instructions.Command,
	contextDir string,
	plan *PlannedDockerfile,
	fallbackContextHash func() (string, error),
) (stepKeys []string, stageKey string, err error) {
	seed := sha256.New()
	_, _ = io.WriteString(seed, "v3\n")
	_, _ = io.WriteString(seed, in.baseDigest+"\n")
	_, _ = io.WriteString(seed, in.platform.OS+"/"+in.platform.Architecture+"/"+in.platform.Variant+"\n")
	_, _ = fmt.Fprintf(seed, "COMP:%s\nPBU:%t\n", in.layerCompression, in.preserveBaseUser)
	for _, ob := range in.onBuildTriggers {
		_, _ = io.WriteString(seed, "OB:"+ob+"\n")
	}
	for _, k := range slices.Sorted(maps.Keys(in.globalArgs)) {
		_, _ = io.WriteString(seed, "G:"+k+"="+in.globalArgs[k]+"\n")
	}
	for _, k := range slices.Sorted(maps.Keys(in.buildArgs)) {
		_, _ = io.WriteString(seed, "B:"+k+"="+in.buildArgs[k]+"\n")
	}
	for _, idx := range slices.Sorted(maps.Keys(in.upstreamDigests)) {
		_, _ = fmt.Fprintf(seed, "U:%d=%s\n", idx, in.upstreamDigests[idx])
	}
	for _, k := range slices.Sorted(maps.Keys(in.runEnv)) {
		_, _ = io.WriteString(seed, "RE:"+k+"="+in.runEnv[k]+"\n")
	}
	for _, k := range slices.Sorted(maps.Keys(in.secretDigests)) {
		_, _ = io.WriteString(seed, "SD:"+k+"="+in.secretDigests[k]+"\n")
	}
	if in.isFinalStage {
		for _, k := range slices.Sorted(maps.Keys(in.labels)) {
			_, _ = io.WriteString(seed, "L:"+k+"="+in.labels[k]+"\n")
		}
		for _, k := range slices.Sorted(maps.Keys(in.annotations)) {
			_, _ = io.WriteString(seed, "A:"+k+"="+in.annotations[k]+"\n")
		}
	}

	curKey := hex.EncodeToString(seed.Sum(nil))
	if len(cmds) == 0 {
		return nil, curKey, nil
	}
	stepKeys = make([]string, len(cmds))
	for i, cmd := range cmds {
		h := sha256.New()
		_, _ = io.WriteString(h, curKey+"\n")
		_, _ = io.WriteString(h, "CMD:"+cmd.Name()+":"+fmt.Sprint(cmd)+"\n")
		writeCommandInlinePayloads(h, cmd)
		ctxHash, herr := hashCommandContextInputs(cmd, contextDir, plan, fallbackContextHash)
		if herr != nil {
			return nil, "", herr
		}
		if ctxHash != "" {
			_, _ = io.WriteString(h, "CTX:"+ctxHash+"\n")
		}
		curKey = hex.EncodeToString(h.Sum(nil))
		stepKeys[i] = curKey
	}
	return stepKeys, curKey, nil
}

// hashCommandContextInputs hashes only the context paths actually referenced by
// cmd, falling back to full context hashing only when source patterns contain
// unexpanded variable references ($VAR).
func hashCommandContextInputs(
	cmd instructions.Command,
	contextDir string,
	plan *PlannedDockerfile,
	fallbackContextHash func() (string, error),
) (string, error) {
	if strings.TrimSpace(contextDir) == "" {
		return "", nil
	}
	var patterns []string
	switch c := cmd.(type) {
	case *instructions.CopyCommand:
		if strings.TrimSpace(c.From) != "" {
			return "", nil
		}
		patterns = c.SourcePaths
	case *instructions.AddCommand:
		for _, src := range c.SourcePaths {
			if !isHTTPURL(src) {
				patterns = append(patterns, src)
			}
		}
	case *instructions.RunCommand:
		patterns = extractUnexpandedRunBindSources(c)
	default:
		return "", nil
	}
	if len(patterns) == 0 {
		return "", nil
	}
	for _, p := range patterns {
		if strings.Contains(p, "$") {
			if fallbackContextHash != nil {
				return fallbackContextHash()
			}
			return computeContextDirHash(contextDir, plan)
		}
	}
	return hashMatchedContextPatterns(contextDir, patterns, plan)
}

func writeCommandInlinePayloads(w io.Writer, cmd instructions.Command) {
	switch c := cmd.(type) {
	case *instructions.RunCommand:
		for _, f := range c.Files {
			_, _ = fmt.Fprintf(w, "FILE:%s:%t:%d:%s\n", f.Name, f.Chomp, len(f.Data), f.Data)
		}
	case *instructions.CopyCommand:
		for _, sc := range c.SourceContents {
			_, _ = fmt.Fprintf(w, "SC:%s:%t:%d:%s\n", sc.Path, sc.Expand, len(sc.Data), sc.Data)
		}
	case *instructions.AddCommand:
		for _, sc := range c.SourceContents {
			_, _ = fmt.Fprintf(w, "SC:%s:%t:%d:%s\n", sc.Path, sc.Expand, len(sc.Data), sc.Data)
		}
	}
}

// extractUnexpandedRunBindSources parses raw `--mount=...` flags on RunCommand
// directly because BuildKit's instructions.GetMounts leaves m.Type=bind and
// m.Source="" for ALL mount types (including cache and secret!) prior to cmd.Expand.
func extractUnexpandedRunBindSources(cmd *instructions.RunCommand) []string {
	if !slices.Contains(cmd.FlagsUsed, "mount") {
		return nil
	}
	var src strings.Builder
	src.WriteString(cmd.String())
	for _, f := range cmd.Files {
		src.WriteByte('\n')
		src.WriteString(f.Data)
		src.WriteString(f.Name)
	}
	src.WriteByte('\n')
	parsed, err := parser.Parse(strings.NewReader(src.String()))
	if err != nil || len(parsed.AST.Children) == 0 {
		return nil
	}
	cloned, err := instructions.ParseCommand(parsed.AST.Children[0])
	if err != nil {
		return nil
	}
	rc, ok := cloned.(*instructions.RunCommand)
	if !ok {
		return nil
	}
	// Expand with an identity expander that preserves $VAR literals so m.Type, m.From,
	// and m.Source are populated without losing variable-detection for fallback hashing.
	_ = rc.Expand(func(word string) (string, error) { return word, nil })
	var patterns []string
	for _, m := range instructions.GetMounts(rc) {
		if m.Type == instructions.MountTypeBind && strings.TrimSpace(m.From) == "" {
			src := strings.TrimSpace(m.Source)
			if src == "" {
				src = "."
			}
			patterns = append(patterns, src)
		}
	}
	return patterns
}

func hashMatchedContextPatterns(contextDir string, patterns []string, plan *PlannedDockerfile) (string, error) {
	seen := map[string]bool{}
	var relFiles []string
	addPath := func(rel string) {
		if rel == "" || rel == "." || seen[rel] {
			return
		}
		seen[rel] = true
		relFiles = append(relFiles, rel)
	}
	for _, pat := range patterns {
		matches, err := matchSourcePattern(contextDir, pat, plan, true)
		if err != nil {
			// Fall back to full context hash on unusual patterns.
			return computeContextDirHash(contextDir, plan)
		}
		for _, m := range matches {
			if !m.info.IsDir() {
				addPath(m.rootRel)
				continue
			}
			dirHost := hostPath(contextDir, m.rootRel)
			_ = filepath.WalkDir(dirHost, func(p string, d fs.DirEntry, werr error) error {
				if werr != nil {
					return nil
				}
				subOS, rerr := filepath.Rel(dirHost, p)
				if rerr != nil || subOS == "." {
					return nil
				}
				subRel := filepath.ToSlash(subOS)
				ctxRel := joinRel(m.relPath, subRel)
				if ctxRel == ".git" || strings.HasPrefix(ctxRel, ".git/") {
					if d.IsDir() {
						return filepath.SkipDir
					}
					return nil
				}
				if plan != nil {
					if ignored, ierr := plan.IsIgnored(ctxRel); ierr == nil && ignored {
						if d.IsDir() && !plan.HasIgnoreExceptions {
							return filepath.SkipDir
						}
						return nil
					}
				}
				addPath(joinRel(m.rootRel, subRel))
				return nil
			})
		}
	}
	slices.Sort(relFiles)
	return hashFileListParallel(contextDir, relFiles)
}

func computeContextDirHash(contextDir string, plan *PlannedDockerfile) (string, error) {
	if strings.TrimSpace(contextDir) == "" {
		return "", nil
	}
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
		return "", err
	}
	slices.Sort(paths)
	return hashFileListParallel(contextDir, paths)
}

// hashFileListParallel hashes each sorted path concurrently with a bounded worker
// pool and combines the per-file digests in deterministic sorted order.
func hashFileListParallel(contextDir string, paths []string) (string, error) {
	if len(paths) == 0 {
		h := sha256.New()
		return hex.EncodeToString(h.Sum(nil)), nil
	}
	digests := make([][sha256.Size]byte, len(paths))
	errs := make([]error, len(paths))
	workers := min(max(runtime.GOMAXPROCS(0), 1), 8)
	if len(paths) < 16 || workers <= 1 {
		for i, rel := range paths {
			digests[i], errs[i] = hashOneContextPath(contextDir, rel)
		}
	} else {
		jobs := make(chan int, len(paths))
		for i := range paths {
			jobs <- i
		}
		close(jobs)
		var wg sync.WaitGroup
		for range workers {
			wg.Go(func() {
				for i := range jobs {
					digests[i], errs[i] = hashOneContextPath(contextDir, paths[i])
				}
			})
		}
		wg.Wait()
	}

	master := sha256.New()
	for i := range paths {
		if errs[i] != nil {
			return "", errs[i]
		}
		_, _ = master.Write(digests[i][:])
	}
	return hex.EncodeToString(master.Sum(nil)), nil
}

func hashOneContextPath(contextDir, rel string) ([sha256.Size]byte, error) {
	h := sha256.New()
	full := filepath.Join(contextDir, filepath.FromSlash(rel))
	info, serr := os.Lstat(full)
	if serr != nil {
		return [sha256.Size]byte{}, nil
	}
	_, _ = fmt.Fprintf(h, "F:%s:%o:%d\n", rel, info.Mode(), info.Size())
	if info.Mode().IsRegular() {
		f, oerr := openRegularNoFollow(full)
		if oerr != nil {
			return [sha256.Size]byte{}, oerr
		}
		_, cerr := io.Copy(h, f)
		_ = f.Close()
		if cerr != nil {
			return [sha256.Size]byte{}, cerr
		}
	} else if info.Mode()&os.ModeSymlink != 0 {
		if target, lerr := os.Readlink(full); lerr == nil {
			_, _ = io.WriteString(h, "L:"+target+"\n")
		}
	}
	var out [sha256.Size]byte
	h.Sum(out[:0])
	return out, nil
}

// reconstructCachedImage rebuilds a v1.Image from a CachedStageRecord using remote
// mountable layers without eagerly downloading or decompressing blobs, so push can
// cross-repo mount them directly and cache hits make zero blob GETs unless unpacked.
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
	mt := types.OCIManifestSchema1
	if rec.MediaType != "" {
		mt = rec.MediaType
	}
	repo, err := name.NewRepository(rec.SourceRepo)
	if err != nil {
		return nil, err
	}
	insecure := reg.isInsecure(repo.RegistryStr())
	layers := make([]v1.Layer, 0, len(rec.Layers))
	for _, desc := range rec.Layers {
		layer, lerr := reg.RemoteLayer(ctx, rec.SourceRepo, desc.Digest)
		if lerr != nil {
			return nil, fmt.Errorf("remote cached layer %s: %w", desc.Digest, lerr)
		}
		reg.mu.Lock()
		reg.sources[desc.Digest.String()] = LayerSource{Repository: rec.SourceRepo, Insecure: insecure}
		reg.mu.Unlock()
		layers = append(layers, layer)
	}
	cfgHash, cfgSize, err := v1.SHA256(bytes.NewReader(rec.ConfigJSON))
	if err != nil {
		return nil, err
	}
	cfgMT := types.OCIConfigJSON
	if mt == types.DockerManifestSchema2 {
		cfgMT = types.DockerConfigJSON
	}
	manifest := &v1.Manifest{
		SchemaVersion: 2,
		MediaType:     mt,
		Config: v1.Descriptor{
			MediaType: cfgMT,
			Size:      cfgSize,
			Digest:    cfgHash,
		},
		Layers: slices.Clone(rec.Layers),
	}
	rawManifest, err := json.Marshal(manifest)
	if err != nil {
		return nil, err
	}
	manifestDigest, _, err := v1.SHA256(bytes.NewReader(rawManifest))
	if err != nil {
		return nil, err
	}
	return &remoteCachedImage{
		rawManifest: rawManifest,
		manifest:    manifest,
		rawConfig:   slices.Clone(rec.ConfigJSON),
		digest:      manifestDigest,
		layers:      layers,
	}, nil
}

type remoteCachedImage struct {
	rawManifest []byte
	manifest    *v1.Manifest
	rawConfig   []byte
	digest      v1.Hash
	layers      []v1.Layer
}

var _ v1.Image = (*remoteCachedImage)(nil)

func (i *remoteCachedImage) Layers() ([]v1.Layer, error)         { return i.layers, nil }
func (i *remoteCachedImage) MediaType() (types.MediaType, error) { return i.manifest.MediaType, nil }
func (i *remoteCachedImage) Size() (int64, error)                { return int64(len(i.rawManifest)), nil }
func (i *remoteCachedImage) ConfigName() (v1.Hash, error)        { return i.manifest.Config.Digest, nil }
func (i *remoteCachedImage) RawConfigFile() ([]byte, error)      { return i.rawConfig, nil }
func (i *remoteCachedImage) Digest() (v1.Hash, error)            { return i.digest, nil }
func (i *remoteCachedImage) Manifest() (*v1.Manifest, error)     { return i.manifest.DeepCopy(), nil }
func (i *remoteCachedImage) RawManifest() ([]byte, error)        { return i.rawManifest, nil }
func (i *remoteCachedImage) ConfigFile() (*v1.ConfigFile, error) {
	return v1.ParseConfigFile(bytes.NewReader(i.rawConfig))
}
func (i *remoteCachedImage) LayerByDiffID(h v1.Hash) (v1.Layer, error) {
	cf, err := i.ConfigFile()
	if err != nil {
		return nil, err
	}
	for idx, d := range cf.RootFS.DiffIDs {
		if d == h && idx < len(i.layers) {
			return i.layers[idx], nil
		}
	}
	return nil, fmt.Errorf("cached layer with diffID %s not found", h)
}
func (i *remoteCachedImage) LayerByDigest(h v1.Hash) (v1.Layer, error) {
	if h == i.manifest.Config.Digest {
		return partial.ConfigLayer(i)
	}
	for idx, d := range i.manifest.Layers {
		if d.Digest == h {
			return i.layers[idx], nil
		}
	}
	return nil, fmt.Errorf("cached layer with digest %s not found", h)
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
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return err
	}
	if len(meta.Stages) == 0 && len(meta.Steps) == 0 {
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

// pruneCacheDir enforces maxBytes on a local PVC cache directory under an
// exclusive advisory lock, evicting least-recently-used layer blobs while
// leaving RUN --mount=type=cache directories ("mounts/") intact.
func pruneCacheDir(cacheDir string, maxBytes int64, logger func(string, ...any)) {
	if strings.TrimSpace(cacheDir) == "" || maxBytes <= 0 {
		return
	}
	_ = withDirLock(cacheDir, true, func() error {
		type cacheFile struct {
			path    string
			size    int64
			modTime time.Time
		}
		var files []cacheFile
		var total int64
		_ = filepath.WalkDir(cacheDir, func(p string, d fs.DirEntry, err error) error {
			if err != nil {
				return nil
			}
			rel, rerr := filepath.Rel(cacheDir, p)
			if rerr == nil && (rel == "mounts" || strings.HasPrefix(rel, "mounts"+string(filepath.Separator))) {
				if d.IsDir() {
					return filepath.SkipDir
				}
				return nil
			}
			if d.IsDir() {
				return nil
			}
			// Never evict lock files; reclaim abandoned .put-* temp files older than 2h.
			if strings.HasPrefix(d.Name(), ".") {
				if strings.HasPrefix(d.Name(), ".put-") {
					if info, serr := d.Info(); serr == nil && time.Since(info.ModTime()) > 2*time.Hour {
						_ = os.Remove(p)
					}
				}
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
			return nil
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
		return nil
	})
}
