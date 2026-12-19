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
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"hash"
	"io"
	"maps"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/name"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/cache"
	"github.com/google/go-containerregistry/pkg/v1/partial"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/google/go-containerregistry/pkg/v1/types"
	"golang.org/x/sync/errgroup"

	"github.com/scclabs/imgbuild/pkg/netguard"
)

// LayerSource is the repository a layer left out of an OCI layout is fetched from.
type LayerSource struct {
	Repository string `json:"repository"`
	Insecure   bool   `json:"insecure"`
}

// RegistryClient pulls images (with mirror fallback) and pushes built images.
// Every connection goes through the network policy, and TLS verification is
// only skipped for the configured insecure registries.
type RegistryClient struct {
	mirrors   map[string]string
	insecure  map[string]bool
	policy    *netguard.Policy
	platform  v1.Platform
	keychain  authn.Keychain
	secure    http.RoundTripper
	insecureT http.RoundTripper
	cache     cache.Cache
	logger    func(format string, args ...any)

	mu      sync.Mutex
	sources map[string]LayerSource
	pullers map[bool]*remote.Puller
	pushers map[bool]*remote.Pusher
}

// NewRegistryClient constructs a RegistryClient from opts.
func NewRegistryClient(opts RegistryOptions) (*RegistryClient, error) {
	if err := opts.normalize(); err != nil {
		return nil, err
	}
	var (
		kc  authn.Keychain
		err error
	)
	if opts.Keychain != nil {
		kc = opts.Keychain
	} else {
		kc, err = LoadKeychain(opts.AuthDirs)
		if err != nil {
			return nil, err
		}
	}
	mirrors := make(map[string]string, len(opts.RegistryMirrors)*2)
	for host, mirror := range opts.RegistryMirrors {
		h := strings.ToLower(strings.TrimSpace(host))
		m := strings.TrimRight(strings.TrimSpace(mirror), "/")
		if h == "" || m == "" {
			continue
		}
		mirrors[h] = m
		switch h {
		case "docker.io":
			mirrors[name.DefaultRegistry] = m
		case name.DefaultRegistry:
			mirrors["docker.io"] = m
		}
	}
	insecure := make(map[string]bool, len(opts.InsecureRegistries))
	for _, h := range opts.InsecureRegistries {
		if h = strings.ToLower(strings.TrimSpace(h)); h != "" {
			insecure[h] = true
		}
	}
	policy := opts.Policy()
	c := &RegistryClient{
		mirrors:   mirrors,
		insecure:  insecure,
		policy:    policy,
		platform:  opts.Platform,
		keychain:  kc,
		secure:    newBlobRetryTransport(policy.Transport(false), opts.Logger),
		insecureT: newBlobRetryTransport(policy.Transport(true), opts.Logger),
		logger:    opts.Logger,
		sources:   map[string]LayerSource{},
		pullers:   map[bool]*remote.Puller{},
		pushers:   map[bool]*remote.Pusher{},
	}
	if opts.CacheDir != "" {
		fc, ferr := newAtomicLayerCache(filepath.Clean(opts.CacheDir))
		if ferr != nil {
			return nil, ferr
		}
		c.cache = fc
	}
	return c, nil
}

// atomicLayerCache implements go-containerregistry's cache.Cache with lazy
// streaming, atomic temp-file + rename writes, SHA-256 verification, flock
// concurrency safety across pods sharing an RWX PVC, and true-LRU mtime touches.
type atomicLayerCache struct {
	rootDir  string
	blobsDir string
}

func newAtomicLayerCache(rootDir string) (*atomicLayerCache, error) {
	blobsDir := filepath.Join(rootDir, "blobs")
	if err := os.MkdirAll(blobsDir, defaultDirPerm); err != nil {
		return nil, fmt.Errorf("create cache dir %q: %w", blobsDir, err)
	}
	return &atomicLayerCache{rootDir: rootDir, blobsDir: blobsDir}, nil
}

func (c *atomicLayerCache) compressedPath(h v1.Hash) string {
	return filepath.Join(c.blobsDir, "c-"+h.Hex)
}

func (c *atomicLayerCache) uncompressedPath(h v1.Hash) string {
	return filepath.Join(c.blobsDir, "u-"+h.Hex)
}

func validCacheHash(h v1.Hash) bool {
	return h.Algorithm == sha256Algorithm && len(h.Hex) == 64
}

func (c *atomicLayerCache) Put(l v1.Layer) (v1.Layer, error) {
	digest, err := l.Digest()
	if err != nil {
		return nil, err
	}
	diffID, err := l.DiffID()
	if err != nil {
		return nil, err
	}
	return &atomicLazyLayer{
		Layer:  l,
		c:      c,
		digest: digest,
		diffID: diffID,
	}, nil
}

// Get returns a cached layer for h, trusting the blob's file name to state its
// content digest. That trust is safe only because two properties hold: the sole
// writer into blobsDir is commit, which hashes the stream and renames the
// temporary file into place only when the digest matches, and blobsDir is never
// reachable from the guest (see TestRunCacheMountsNeverExposeLayerCacheStore).
// A change that lets untrusted code write blobsDir, or that binds it into the
// guest, must make Get verify content before serving it.
func (c *atomicLayerCache) Get(h v1.Hash) (v1.Layer, error) {
	if !validCacheHash(h) {
		return nil, cache.ErrNotFound
	}
	now := time.Now()
	if p := c.compressedPath(h); isRegularFile(p) {
		_ = os.Chtimes(p, now, now)
		info, err := os.Stat(p)
		if err != nil {
			return nil, cache.ErrNotFound
		}
		return partial.CompressedToLayer(&cachedCompressedLayer{
			path:   p,
			digest: h,
			size:   info.Size(),
		})
	}
	if p := c.uncompressedPath(h); isRegularFile(p) {
		_ = os.Chtimes(p, now, now)
		return partial.UncompressedToLayer(&cachedUncompressedLayer{
			path:   p,
			diffID: h,
		})
	}
	return nil, cache.ErrNotFound
}

func (c *atomicLayerCache) Delete(h v1.Hash) error {
	if !validCacheHash(h) {
		return cache.ErrNotFound
	}
	removed := false
	err := withDirLock(c.rootDir, false, func() error {
		for _, p := range []string{c.compressedPath(h), c.uncompressedPath(h)} {
			if rerr := os.Remove(p); rerr == nil {
				removed = true
			} else if !os.IsNotExist(rerr) {
				return rerr
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	if !removed {
		return cache.ErrNotFound
	}
	return nil
}

func isRegularFile(p string) bool {
	info, err := os.Stat(p)
	return err == nil && info.Mode().IsRegular()
}

type atomicLazyLayer struct {
	v1.Layer
	c      *atomicLayerCache
	digest v1.Hash
	diffID v1.Hash
}

func (l *atomicLazyLayer) Compressed() (io.ReadCloser, error) {
	rc, err := l.Layer.Compressed()
	if err != nil {
		return nil, err
	}
	if !validCacheHash(l.digest) {
		return rc, nil
	}
	return l.c.wrapStream(rc, l.c.compressedPath(l.digest), l.digest.Hex)
}

func (l *atomicLazyLayer) Uncompressed() (io.ReadCloser, error) {
	rc, err := l.Layer.Uncompressed()
	if err != nil {
		return nil, err
	}
	if !validCacheHash(l.diffID) {
		return rc, nil
	}
	return l.c.wrapStream(rc, l.c.uncompressedPath(l.diffID), l.diffID.Hex)
}

func (c *atomicLayerCache) wrapStream(rc io.ReadCloser, target, expectedHex string) (io.ReadCloser, error) {
	tmp, err := os.CreateTemp(c.blobsDir, ".put-*")
	if err != nil {
		return rc, nil
	}
	return &atomicCacheReader{
		rc:          rc,
		tmp:         tmp,
		tmpPath:     tmp.Name(),
		target:      target,
		rootDir:     c.rootDir,
		expectedHex: expectedHex,
		hasher:      sha256.New(),
	}, nil
}

type atomicCacheReader struct {
	rc          io.ReadCloser
	tmp         *os.File
	tmpPath     string
	target      string
	rootDir     string
	expectedHex string
	hasher      hash.Hash
	writeErr    error
	committed   bool
	closed      bool
}

func (r *atomicCacheReader) Read(p []byte) (int, error) {
	n, err := r.rc.Read(p)
	if n > 0 && r.writeErr == nil && r.tmp != nil {
		if _, werr := r.tmp.Write(p[:n]); werr != nil {
			r.writeErr = werr
		} else {
			_, _ = r.hasher.Write(p[:n])
		}
	}
	if err == io.EOF && !r.committed {
		r.commit()
	}
	return n, err
}

func (r *atomicCacheReader) commit() {
	r.committed = true
	if r.tmp == nil {
		return
	}
	closeErr := r.tmp.Close()
	r.tmp = nil
	if r.writeErr != nil || closeErr != nil || hex.EncodeToString(r.hasher.Sum(nil)) != r.expectedHex {
		_ = os.Remove(r.tmpPath)
		return
	}
	if err := withDirLock(r.rootDir, false, func() error {
		return os.Rename(r.tmpPath, r.target)
	}); err != nil {
		_ = os.Remove(r.tmpPath)
	}
}

func (r *atomicCacheReader) Close() error {
	if r.closed {
		return nil
	}
	r.closed = true
	if r.tmp != nil {
		_ = r.tmp.Close()
		r.tmp = nil
		_ = os.Remove(r.tmpPath)
	}
	return r.rc.Close()
}

type cachedCompressedLayer struct {
	path   string
	digest v1.Hash
	size   int64
}

func (l *cachedCompressedLayer) Digest() (v1.Hash, error)            { return l.digest, nil }
func (l *cachedCompressedLayer) Size() (int64, error)                { return l.size, nil }
func (l *cachedCompressedLayer) MediaType() (types.MediaType, error) { return types.DockerLayer, nil }
func (l *cachedCompressedLayer) Compressed() (io.ReadCloser, error) {
	return openRegularNoFollow(l.path)
}

type cachedUncompressedLayer struct {
	path   string
	diffID v1.Hash
}

func (l *cachedUncompressedLayer) DiffID() (v1.Hash, error)            { return l.diffID, nil }
func (l *cachedUncompressedLayer) MediaType() (types.MediaType, error) { return types.DockerLayer, nil }
func (l *cachedUncompressedLayer) Uncompressed() (io.ReadCloser, error) {
	return openRegularNoFollow(l.path)
}

// isInsecure reports whether registry (host or host:port) is configured insecure.
func (c *RegistryClient) isInsecure(registry string) bool {
	r := strings.ToLower(strings.TrimSpace(registry))
	if c.insecure[r] {
		return true
	}
	if host, _, err := net.SplitHostPort(r); err == nil {
		return c.insecure[strings.TrimSuffix(strings.TrimPrefix(host, "["), "]")]
	}
	return false
}

const (
	// maxRegistryJobs bounds concurrent OCI blob transfers per executor process so
	// large multi-core nodes do not overwhelm registry proxy caches or memory limits.
	maxRegistryJobs = 4
	// emptyBlobSHA256 is the digest of a zero-byte blob; any other sha256 blob
	// returning HTTP 200 with Content-Length: 0 indicates a truncated proxy response.
	emptyBlobSHA256 = "sha256:e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"

	// defaultBlobRetryMaxAttempts, defaultBlobRetryBaseDelay and defaultBlobRetryMaxDelay
	// configure capped exponential backoff when a pull-through proxy cache (such as
	// Harbor) returns an empty 200 OK while asynchronously warming a cold blob from
	// upstream. With 18 attempts, 2s base and 20s cap (2+4+8+16 + 13*20 = 290s, ~5m),
	// multi-GB ML/CUDA layers have enough time to finish warming without hanging forever.
	defaultBlobRetryMaxAttempts = 18
	defaultBlobRetryBaseDelay   = 2 * time.Second
	defaultBlobRetryMaxDelay    = 20 * time.Second
)

type blobRetryTransport struct {
	base        http.RoundTripper
	logger      func(format string, args ...any)
	maxAttempts int
	baseDelay   time.Duration
	maxDelay    time.Duration
	sleep       func(ctx context.Context, d time.Duration) error
}

func newBlobRetryTransport(base http.RoundTripper, logger func(format string, args ...any)) http.RoundTripper {
	return &blobRetryTransport{
		base:        base,
		logger:      logger,
		maxAttempts: defaultBlobRetryMaxAttempts,
		baseDelay:   defaultBlobRetryBaseDelay,
		maxDelay:    defaultBlobRetryMaxDelay,
	}
}

func isNonEmptySHA256BlobPath(p string) bool {
	idx := strings.LastIndex(p, "/blobs/sha256:")
	if idx < 0 {
		return false
	}
	digest := strings.ToLower(p[idx+len("/blobs/"):])
	return digest != emptyBlobSHA256
}

func nextBlobRetryDelay(cur, maxDelay time.Duration) time.Duration {
	if cur >= maxDelay || cur > maxDelay/2 {
		return maxDelay
	}
	return cur * 2
}

func (t *blobRetryTransport) wait(ctx context.Context, d time.Duration) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if t.sleep != nil {
		return t.sleep(ctx, d)
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func (t *blobRetryTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Method != http.MethodGet || req.URL == nil || !isNonEmptySHA256BlobPath(req.URL.Path) {
		return t.base.RoundTrip(req)
	}
	attempts := max(t.maxAttempts, 1)
	delay := t.baseDelay
	if delay <= 0 {
		delay = defaultBlobRetryBaseDelay
	}
	maxDelay := t.maxDelay
	if maxDelay <= 0 {
		maxDelay = max(defaultBlobRetryMaxDelay, delay)
	} else if delay > maxDelay {
		delay = maxDelay
	}
	var resp *http.Response
	var err error
	for attempt := 1; attempt <= attempts; attempt++ {
		reqCopy := req
		if attempt > 1 {
			reqCopy = req.Clone(req.Context())
		}
		resp, err = t.base.RoundTrip(reqCopy)
		if err != nil {
			return nil, err
		}
		if resp.StatusCode != http.StatusOK || resp.ContentLength != 0 || attempt == attempts {
			return resp, nil
		}
		_ = resp.Body.Close()
		if err := req.Context().Err(); err != nil {
			return nil, err
		}
		if t.logger != nil {
			t.logger("Registry returned empty 200 blob response, retrying host=%s path=%s attempt=%d/%d retry_in=%s",
				req.URL.Host, req.URL.Path, attempt, attempts, delay)
		}
		if err := t.wait(req.Context(), delay); err != nil {
			return nil, err
		}
		delay = nextBlobRetryDelay(delay, maxDelay)
	}
	return resp, err
}

func (c *RegistryClient) options(ctx context.Context, insecure bool) []remote.Option {
	tr := c.secure
	if insecure {
		tr = c.insecureT
	}
	jobs := min(max(runtime.GOMAXPROCS(0), 1), maxRegistryJobs)
	return []remote.Option{
		remote.WithContext(ctx),
		remote.WithAuthFromKeychain(c.keychain),
		remote.WithTransport(tr),
		remote.WithJobs(jobs),
	}
}

// parseReference parses raw, allowing plain HTTP only for insecure registries.
func (c *RegistryClient) parseReference(raw string) (name.Reference, bool, error) {
	raw = strings.TrimSpace(raw)
	ref, err := name.ParseReference(raw)
	if err != nil {
		return nil, false, err
	}
	if c.isInsecure(ref.Context().RegistryStr()) {
		ref, err = name.ParseReference(raw, name.Insecure)
		return ref, true, err
	}
	return ref, false, nil
}

// Pull fetches an image matching the configured platform, trying a configured
// mirror first and falling back to the upstream registry. The repository that
// served each layer is recorded for Sources.
func (c *RegistryClient) Pull(ctx context.Context, rawRef string) (v1.Image, error) {
	img, _, err := c.PullWithRepo(ctx, rawRef)
	return img, err
}

// PullWithRepo behaves like Pull and also returns the canonical repository
// (mirror or upstream) that actually served the image manifest.
func (c *RegistryClient) PullWithRepo(ctx context.Context, rawRef string) (v1.Image, string, error) {
	origRef, insecure, err := c.parseReference(rawRef)
	if err != nil {
		return nil, "", fmt.Errorf("parse image reference %q: %w", rawRef, err)
	}
	regHost := strings.ToLower(origRef.Context().RegistryStr())
	var (
		mirrorRef      name.Reference
		mirrorInsecure bool
		hasMirror      bool
	)
	if mirrorSpec, ok := c.mirrors[regHost]; ok {
		var merr error
		mirrorRef, mirrorInsecure, merr = c.parseMirrorRef(origRef, mirrorSpec)
		if merr == nil {
			hasMirror = true
			img, perr := c.pullParsed(ctx, mirrorRef, mirrorInsecure)
			if perr == nil {
				return img, mirrorRef.Context().Name(), nil
			}
			merr = perr
		}
		c.logger("Mirror pull failed, falling back to upstream registry image=%s mirror=%s err=%v",
			origRef.Name(), mirrorSpec, merr)
	}
	img, err := c.pullParsed(ctx, origRef, insecure)
	if err != nil {
		// In air-gapped or proxy-only clusters where direct upstream access is blocked,
		// pull-through mirrors (e.g. Harbor proxy cache) can transiently return 404/5xx
		// on an initial upstream check timeout; retry the mirror once before failing.
		if hasMirror && ctx.Err() == nil {
			c.logger("Upstream pull also failed, retrying mirror once image=%s mirror=%s",
				origRef.Name(), mirrorRef.Name())
			if retryImg, retryErr := c.pullParsed(ctx, mirrorRef, mirrorInsecure); retryErr == nil {
				return retryImg, mirrorRef.Context().Name(), nil
			}
		}
		return nil, "", fmt.Errorf("pull image %q: %w", rawRef, err)
	}
	return img, origRef.Context().Name(), nil
}

func (c *RegistryClient) parseMirrorRef(origRef name.Reference, mirrorSpec string) (name.Reference, bool, error) {
	cleanMirror := strings.TrimSpace(mirrorSpec)
	if strings.HasPrefix(strings.ToLower(cleanMirror), "http://") {
		return nil, false, fmt.Errorf("mirror %q must not use plain http://", mirrorSpec)
	}
	cleanMirror = strings.TrimRight(strings.TrimPrefix(cleanMirror, "https://"), "/")
	if cleanMirror == "" {
		return nil, false, fmt.Errorf("empty mirror host in %q", mirrorSpec)
	}
	insecure := c.isInsecure(mirrorHost(cleanMirror))
	refStr := buildMirrorRef(cleanMirror, origRef)
	var (
		ref name.Reference
		err error
	)
	if insecure {
		ref, err = name.ParseReference(refStr, name.Insecure)
	} else {
		ref, err = name.ParseReference(refStr)
	}
	return ref, insecure, err
}

func buildMirrorRef(cleanMirror string, origRef name.Reference) string {
	base := cleanMirror + "/" + origRef.Context().RepositoryStr()
	switch typedRef := origRef.(type) {
	case name.Digest:
		return base + "@" + typedRef.DigestStr()
	case name.Tag:
		return base + ":" + typedRef.TagStr()
	default:
		return base + ":latest"
	}
}

func (c *RegistryClient) pullParsed(ctx context.Context, ref name.Reference, insecure bool) (v1.Image, error) {
	p, err := c.puller(insecure)
	if err != nil {
		return nil, err
	}
	desc, err := p.Get(ctx, ref)
	if err != nil {
		return nil, err
	}
	img, err := desc.Image()
	if err != nil {
		return nil, err
	}
	if err := c.recordSources(img, ref.Context(), insecure); err != nil {
		return nil, err
	}
	if c.cache != nil {
		img = cache.Image(img, c.cache)
	}
	return img, nil
}

func (c *RegistryClient) recordSources(img v1.Image, repo name.Repository, insecure bool) error {
	m, err := img.Manifest()
	if err != nil {
		return fmt.Errorf("read manifest of %s: %w", repo.Name(), err)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, l := range m.Layers {
		if _, ok := c.sources[l.Digest.String()]; !ok {
			c.sources[l.Digest.String()] = LayerSource{Repository: repo.Name(), Insecure: insecure}
		}
	}
	return nil
}

// Sources returns the repositories the pulled layers were fetched from, by digest.
func (c *RegistryClient) Sources() map[string]LayerSource {
	c.mu.Lock()
	defer c.mu.Unlock()
	return maps.Clone(c.sources)
}

// RemoteLayer returns the layer with digest from repository, as a mountable
// layer so registries can mount it across repositories instead of copying it.
func (c *RegistryClient) RemoteLayer(ctx context.Context, repository string, digest v1.Hash) (v1.Layer, error) {
	repo, err := name.NewRepository(repository)
	if err != nil {
		return nil, fmt.Errorf("invalid layer source repository %q: %w", repository, err)
	}
	if err := c.policy.CheckHost(repo.RegistryStr()); err != nil {
		return nil, fmt.Errorf("blocked layer source repository %q: %w", repository, err)
	}
	insecure := c.isInsecure(repo.RegistryStr())
	opts := []name.Option{}
	if insecure {
		opts = append(opts, name.Insecure)
	}
	ref, err := name.NewDigest(repo.Name()+"@"+digest.String(), opts...)
	if err != nil {
		return nil, err
	}
	p, err := c.puller(insecure)
	if err != nil {
		return nil, err
	}
	return p.Layer(ctx, ref)
}

// puller returns a shared Puller so all pulls, descriptors, and layers reuse auth tokens.
func (c *RegistryClient) puller(insecure bool) (*remote.Puller, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if p, ok := c.pullers[insecure]; ok {
		return p, nil
	}
	// Do not bind a single caller's context into the long-lived shared Puller;
	// per-request contexts are passed to p.Layer(ctx, ref) / p.Get(ctx, ref).
	opts := append(c.options(context.Background(), insecure), remote.WithPlatform(c.platform))
	p, err := remote.NewPuller(opts...)
	if err != nil {
		return nil, err
	}
	c.pullers[insecure] = p
	return p, nil
}

// pusher returns a shared Pusher so pushes and concurrent secondary tag writes reuse auth tokens.
func (c *RegistryClient) pusher(insecure bool) (*remote.Pusher, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if p, ok := c.pushers[insecure]; ok {
		return p, nil
	}
	p, err := remote.NewPusher(c.options(context.Background(), insecure)...)
	if err != nil {
		return nil, err
	}
	c.pushers[insecure] = p
	return p, nil
}

// Push writes img once to the first destination and concurrently tags every
// other destination in the same repository, returning the manifest digest.
func (c *RegistryClient) Push(ctx context.Context, img v1.Image, destRefs []string) (string, error) {
	return c.pushTaggable(ctx, "image", img, destRefs)
}

// PushIndex writes an OCI ImageIndex once to the first destination and
// concurrently tags every other destination in the same repository.
func (c *RegistryClient) PushIndex(ctx context.Context, idx v1.ImageIndex, destRefs []string) (string, error) {
	return c.pushTaggable(ctx, "image index", idx, destRefs)
}

type digestableTaggable interface {
	remote.Taggable
	Digest() (v1.Hash, error)
}

func (c *RegistryClient) pushTaggable(
	ctx context.Context,
	kind string,
	item digestableTaggable,
	destRefs []string,
) (string, error) {
	if len(destRefs) == 0 {
		return "", fmt.Errorf("at least one destination reference is required")
	}
	type parsedDest struct {
		ref      name.Reference
		insecure bool
	}
	dests := make([]parsedDest, 0, len(destRefs))
	for _, raw := range destRefs {
		ref, ins, err := c.parseReference(raw)
		if err != nil {
			return "", fmt.Errorf("parse destination %q: %w", raw, err)
		}
		dests = append(dests, parsedDest{ref: ref, insecure: ins})
	}

	written := map[string]bool{}
	var secondary []parsedDest
	for _, d := range dests {
		repoKey := d.ref.Context().Name()
		if written[repoKey] {
			secondary = append(secondary, d)
			continue
		}
		pusher, err := c.pusher(d.insecure)
		if err != nil {
			return "", err
		}
		if err := pusher.Push(ctx, d.ref, item); err != nil {
			return "", fmt.Errorf("push %s %q: %w", kind, d.ref.Name(), err)
		}
		written[repoKey] = true
	}

	// Tag remaining destinations in already-pushed repositories concurrently.
	if len(secondary) > 0 {
		g, gctx := errgroup.WithContext(ctx)
		g.SetLimit(maxRegistryJobs)
		for _, d := range secondary {
			g.Go(func() error {
				pusher, err := c.pusher(d.insecure)
				if err != nil {
					return err
				}
				if err := pusher.Put(gctx, d.ref, item); err != nil {
					return fmt.Errorf("tag %s %q: %w", kind, d.ref.Name(), err)
				}
				return nil
			})
		}
		if err := g.Wait(); err != nil {
			return "", err
		}
	}

	digest, err := item.Digest()
	if err != nil {
		return "", fmt.Errorf("compute %s digest: %w", kind, err)
	}
	return digest.String(), nil
}

// FetchDescriptor fetches the remote descriptor (image or image index) for rawRef,
// trying any configured pull-only mirror first and falling back to upstream.
func (c *RegistryClient) FetchDescriptor(ctx context.Context, rawRef string) (*remote.Descriptor, error) {
	origRef, insecure, err := c.parseReference(rawRef)
	if err != nil {
		return nil, fmt.Errorf("parse image reference %q: %w", rawRef, err)
	}
	regHost := strings.ToLower(origRef.Context().RegistryStr())
	if mirrorSpec, ok := c.mirrors[regHost]; ok {
		if desc, merr := c.fetchDescriptorFromMirror(ctx, origRef, mirrorSpec); merr == nil {
			return desc, nil
		} else {
			c.logger("Mirror fetch failed, falling back to upstream registry image=%s mirror=%s err=%v",
				origRef.Name(), mirrorSpec, merr)
		}
	}
	p, err := c.puller(insecure)
	if err != nil {
		return nil, err
	}
	desc, err := p.Get(ctx, origRef)
	if err != nil {
		return nil, fmt.Errorf("fetch image descriptor %q: %w", rawRef, err)
	}
	return desc, nil
}

func (c *RegistryClient) fetchDescriptorFromMirror(
	ctx context.Context,
	origRef name.Reference,
	mirrorSpec string,
) (*remote.Descriptor, error) {
	ref, insecure, err := c.parseMirrorRef(origRef, mirrorSpec)
	if err != nil {
		return nil, err
	}
	p, err := c.puller(insecure)
	if err != nil {
		return nil, err
	}
	return p.Get(ctx, ref)
}

// WriteTerminationLog writes "<text>\n" to terminationLogPath when non-empty.
func WriteTerminationLog(terminationLogPath, text string) error {
	trimmed := strings.TrimSpace(terminationLogPath)
	if trimmed == "" {
		return nil
	}
	dir := filepath.Dir(trimmed)
	if dir != "" && dir != "." && dir != "/dev" {
		if err := os.MkdirAll(dir, defaultDirPerm); err != nil {
			return fmt.Errorf("create termination log dir %q: %w", dir, err)
		}
	}
	if err := os.WriteFile(trimmed, []byte(text+"\n"), defaultRegPerm); err != nil {
		return fmt.Errorf("write termination log %q: %w", trimmed, err)
	}
	return nil
}

// WriteTerminationResult writes a structured JSON TerminationResult to terminationLogPath.
// Warnings are trimmed if needed so the payload always fits inside the 4 KiB Kubernetes limit.
func WriteTerminationResult(terminationLogPath string, res TerminationResult) error {
	if strings.TrimSpace(terminationLogPath) == "" {
		return nil
	}
	const maxTerminationBytes = 3800
	data, err := json.Marshal(res)
	if err != nil {
		return fmt.Errorf("marshal termination result: %w", err)
	}
	for len(data) > maxTerminationBytes && len(res.Warnings) > 0 {
		res.Warnings = res.Warnings[:len(res.Warnings)-1]
		data, err = json.Marshal(res)
		if err != nil {
			return fmt.Errorf("marshal termination result: %w", err)
		}
	}
	return WriteTerminationLog(terminationLogPath, string(data))
}
