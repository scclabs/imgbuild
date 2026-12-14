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
	"encoding/json"
	"fmt"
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
	"github.com/google/go-containerregistry/pkg/v1/remote"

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
	mirrors                map[string]string
	insecure               map[string]bool
	insecureMirrorPrefixes []string
	policy                 *netguard.Policy
	platform               v1.Platform
	keychain               authn.Keychain
	secure                 http.RoundTripper
	insecureT              http.RoundTripper
	cache                  cache.Cache
	logger                 func(format string, args ...any)

	mu      sync.Mutex
	sources map[string]LayerSource
	pullers map[bool]*remote.Puller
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
	// Record http:// mirror prefixes separately so plain HTTP is scoped only to
	// pull-time mirror traffic and never downgrades unrelated repositories on
	// the same host or push destinations.
	var insecureMirrorPrefixes []string
	for _, m := range mirrors {
		if rest, ok := strings.CutPrefix(m, "http://"); ok {
			if prefix := strings.ToLower(strings.TrimRight(rest, "/")); prefix != "" {
				insecureMirrorPrefixes = append(insecureMirrorPrefixes, prefix)
			}
		}
	}
	policy := opts.Policy()
	c := &RegistryClient{
		mirrors:                mirrors,
		insecure:               insecure,
		insecureMirrorPrefixes: insecureMirrorPrefixes,
		policy:                 policy,
		platform:               opts.Platform,
		keychain:               kc,
		secure:                 newBlobRetryTransport(policy.Transport(false), opts.Logger),
		insecureT:              newBlobRetryTransport(policy.Transport(true), opts.Logger),
		logger:                 opts.Logger,
		sources:                map[string]LayerSource{},
		pullers:                map[bool]*remote.Puller{},
	}
	if opts.CacheDir != "" {
		if err := os.MkdirAll(opts.CacheDir, defaultDirPerm); err != nil {
			return nil, fmt.Errorf("create cache dir %q: %w", opts.CacheDir, err)
		}
		c.cache = cache.NewFilesystemCache(filepath.Clean(opts.CacheDir))
	}
	return c, nil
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
)

type blobRetryTransport struct {
	base        http.RoundTripper
	logger      func(format string, args ...any)
	maxAttempts int
	baseDelay   time.Duration
}

func newBlobRetryTransport(base http.RoundTripper, logger func(format string, args ...any)) http.RoundTripper {
	return &blobRetryTransport{
		base:        base,
		logger:      logger,
		maxAttempts: 4,
		baseDelay:   time.Second,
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

func (t *blobRetryTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Method != http.MethodGet || req.URL == nil || !isNonEmptySHA256BlobPath(req.URL.Path) {
		return t.base.RoundTrip(req)
	}
	attempts := max(t.maxAttempts, 1)
	delay := t.baseDelay
	if delay <= 0 {
		delay = time.Second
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
		if t.logger != nil {
			t.logger("Registry returned empty 200 blob response, retrying host=%s path=%s attempt=%d/%d",
				req.URL.Host, req.URL.Path, attempt, attempts)
		}
		timer := time.NewTimer(delay)
		select {
		case <-req.Context().Done():
			timer.Stop()
			return nil, req.Context().Err()
		case <-timer.C:
		}
		delay *= 2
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
	origRef, insecure, err := c.parseReference(rawRef)
	if err != nil {
		return nil, fmt.Errorf("parse image reference %q: %w", rawRef, err)
	}
	regHost := strings.ToLower(origRef.Context().RegistryStr())
	if mirrorSpec, ok := c.mirrors[regHost]; ok {
		img, merr := c.pullFromMirror(ctx, origRef, mirrorSpec)
		if merr == nil {
			return img, nil
		}
		c.logger("Mirror pull failed, falling back to upstream registry image=%s mirror=%s err=%v",
			origRef.Name(), mirrorSpec, merr)
	}
	img, err := c.pullParsed(ctx, origRef, insecure)
	if err != nil {
		return nil, fmt.Errorf("pull image %q: %w", rawRef, err)
	}
	return img, nil
}

func (c *RegistryClient) pullFromMirror(
	ctx context.Context,
	origRef name.Reference,
	mirrorSpec string,
) (v1.Image, error) {
	cleanMirror := mirrorSpec
	var insecure bool
	switch {
	case strings.HasPrefix(mirrorSpec, "http://"):
		cleanMirror, insecure = strings.TrimPrefix(mirrorSpec, "http://"), true
	case strings.HasPrefix(mirrorSpec, "https://"):
		cleanMirror = strings.TrimPrefix(mirrorSpec, "https://")
	default:
		insecure = c.isInsecure(mirrorHost(mirrorSpec))
	}
	cleanMirror = strings.TrimRight(cleanMirror, "/")
	if cleanMirror == "" {
		return nil, fmt.Errorf("empty mirror host in %q", mirrorSpec)
	}
	refStr := buildMirrorRef(cleanMirror, origRef)
	var ref name.Reference
	var err error
	if insecure {
		ref, err = name.ParseReference(refStr, name.Insecure)
	} else {
		ref, err = name.ParseReference(refStr)
	}
	if err != nil {
		return nil, err
	}
	return c.pullParsed(ctx, ref, insecure)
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
	opts := append(c.options(ctx, insecure), remote.WithPlatform(c.platform))
	img, err := remote.Image(ref, opts...)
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

// isInsecureMirrorRepo reports whether repository falls under an explicitly
// configured http:// mirror prefix.
func (c *RegistryClient) isInsecureMirrorRepo(repo string) bool {
	r := strings.ToLower(strings.TrimSpace(repo))
	for _, p := range c.insecureMirrorPrefixes {
		if r == p || strings.HasPrefix(r, p+"/") {
			return true
		}
	}
	return false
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
	insecure := c.isInsecure(repo.RegistryStr()) || c.isInsecureMirrorRepo(repo.Name())
	opts := []name.Option{}
	if insecure {
		opts = append(opts, name.Insecure)
	}
	ref, err := name.NewDigest(repo.Name()+"@"+digest.String(), opts...)
	if err != nil {
		return nil, err
	}
	p, err := c.puller(ctx, insecure)
	if err != nil {
		return nil, err
	}
	return p.Layer(ctx, ref)
}

// puller returns a shared puller so layers from one repository reuse one token.
func (c *RegistryClient) puller(_ context.Context, insecure bool) (*remote.Puller, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if p, ok := c.pullers[insecure]; ok {
		return p, nil
	}
	// Do not bind a single caller's context into the long-lived shared Puller;
	// per-request contexts are passed to p.Layer(ctx, ref) / p.Get(ctx, ref).
	p, err := remote.NewPuller(c.options(context.Background(), insecure)...)
	if err != nil {
		return nil, err
	}
	c.pullers[insecure] = p
	return p, nil
}

// Push writes img once to the first destination and tags every other
// destination in the same repository, returning the manifest digest.
func (c *RegistryClient) Push(ctx context.Context, img v1.Image, destRefs []string) (string, error) {
	return c.pushTaggable(ctx, "image", img, destRefs, func(ref name.Reference, opts []remote.Option) error {
		return remote.Write(ref, img, opts...)
	})
}

// PushIndex writes an OCI ImageIndex once to the first destination and tags every
// other destination in the same repository, returning the index digest.
func (c *RegistryClient) PushIndex(ctx context.Context, idx v1.ImageIndex, destRefs []string) (string, error) {
	return c.pushTaggable(ctx, "image index", idx, destRefs, func(ref name.Reference, opts []remote.Option) error {
		return remote.WriteIndex(ref, idx, opts...)
	})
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
	writeFn func(name.Reference, []remote.Option) error,
) (string, error) {
	if len(destRefs) == 0 {
		return "", fmt.Errorf("at least one destination reference is required")
	}
	refs := make([]name.Reference, 0, len(destRefs))
	insecure := make([]bool, 0, len(destRefs))
	for _, raw := range destRefs {
		ref, ins, err := c.parseReference(raw)
		if err != nil {
			return "", fmt.Errorf("parse destination %q: %w", raw, err)
		}
		refs = append(refs, ref)
		insecure = append(insecure, ins)
	}
	var written []name.Repository
	for i, ref := range refs {
		opts := c.options(ctx, insecure[i])
		if containsRepo(written, ref.Context()) {
			if err := remote.Put(ref, item, opts...); err != nil {
				return "", fmt.Errorf("tag %s %q: %w", kind, ref.Name(), err)
			}
			continue
		}
		if err := writeFn(ref, opts); err != nil {
			return "", fmt.Errorf("push %s %q: %w", kind, ref.Name(), err)
		}
		written = append(written, ref.Context())
	}
	digest, err := item.Digest()
	if err != nil {
		return "", fmt.Errorf("compute %s digest: %w", kind, err)
	}
	return digest.String(), nil
}

func containsRepo(list []name.Repository, r name.Repository) bool {
	for _, x := range list {
		if x.Name() == r.Name() {
			return true
		}
	}
	return false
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
	desc, err := remote.Get(origRef, c.options(ctx, insecure)...)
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
	cleanMirror := mirrorSpec
	var insecure bool
	switch {
	case strings.HasPrefix(mirrorSpec, "http://"):
		cleanMirror, insecure = strings.TrimPrefix(mirrorSpec, "http://"), true
	case strings.HasPrefix(mirrorSpec, "https://"):
		cleanMirror = strings.TrimPrefix(mirrorSpec, "https://")
	default:
		insecure = c.isInsecure(mirrorHost(mirrorSpec))
	}
	cleanMirror = strings.TrimRight(cleanMirror, "/")
	if cleanMirror == "" {
		return nil, fmt.Errorf("empty mirror host in %q", mirrorSpec)
	}
	refStr := buildMirrorRef(cleanMirror, origRef)
	var ref name.Reference
	var err error
	if insecure {
		ref, err = name.ParseReference(refStr, name.Insecure)
	} else {
		ref, err = name.ParseReference(refStr)
	}
	if err != nil {
		return nil, err
	}
	return remote.Get(ref, c.options(ctx, insecure)...)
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
