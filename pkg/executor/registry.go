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
	"crypto/tls"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/name"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/remote"
)

// RegistryClient pulls base images (with mirror fallback) and pushes built OCI images.
type RegistryClient struct {
	insecure          bool
	mirrors           map[string]string
	platform          v1.Platform
	keychain          authn.Keychain
	secureTransport   http.RoundTripper
	insecureTransport http.RoundTripper
	logger            func(format string, args ...any)
}

// NewRegistryClient constructs a RegistryClient configured with DOCKER_CONFIG auth,
// platform selection, optional registry mirrors, and optional insecure TLS/HTTP push.
func NewRegistryClient(opts Options) *RegistryClient {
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
			mirrors["index.docker.io"] = m
		case "index.docker.io":
			mirrors["docker.io"] = m
		}
	}

	insecureTransport := newInsecureTransport()
	logger := opts.Logger
	if logger == nil {
		logger = func(string, ...any) {}
	}

	return &RegistryClient{
		insecure:          opts.RegistryInsecure,
		mirrors:           mirrors,
		platform:          opts.Platform,
		keychain:          authn.DefaultKeychain,
		secureTransport:   remote.DefaultTransport,
		insecureTransport: insecureTransport,
		logger:            logger,
	}
}

func newInsecureTransport() http.RoundTripper {
	if base, ok := remote.DefaultTransport.(*http.Transport); ok {
		tr := base.Clone()
		if tr.TLSClientConfig == nil {
			tr.TLSClientConfig = &tls.Config{}
		}
		tr.TLSClientConfig.InsecureSkipVerify = true
		return tr
	}
	return &http.Transport{
		TLSClientConfig: &tls.Config{InsecureSkipVerify: true},
	}
}

// Pull fetches a base image matching the configured platform, trying any configured
// pull-through mirror first and falling back to the upstream registry on error.
func (c *RegistryClient) Pull(ctx context.Context, rawRef string) (v1.Image, error) {
	origRef, err := c.parseReference(rawRef, c.insecure)
	if err != nil {
		return nil, fmt.Errorf("parse image reference %q: %w", rawRef, err)
	}

	regHost := strings.ToLower(origRef.Context().RegistryStr())
	if mirrorSpec, ok := c.mirrors[regHost]; ok {
		img, merr := c.pullFromMirror(ctx, origRef, mirrorSpec)
		if merr == nil {
			return img, nil
		}
		c.logger("Mirror pull failed, falling back to upstream registry: upstream=%s mirror=%s err=%v",
			origRef.Name(), mirrorSpec, merr)
	}

	img, err := c.pullParsed(ctx, origRef, c.insecure)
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
	forceHTTP := false
	forceHTTPS := false
	cleanMirror := mirrorSpec
	if rest, ok := strings.CutPrefix(mirrorSpec, "http://"); ok {
		forceHTTP = true
		cleanMirror = rest
	} else if rest, ok := strings.CutPrefix(mirrorSpec, "https://"); ok {
		forceHTTPS = true
		cleanMirror = rest
	}
	cleanMirror = strings.TrimRight(cleanMirror, "/")
	if cleanMirror == "" {
		return nil, fmt.Errorf("empty mirror host in %q", mirrorSpec)
	}

	mirrorRefStr := buildMirrorRef(cleanMirror, origRef)

	if forceHTTP {
		return c.pullString(ctx, mirrorRefStr, true)
	}
	if forceHTTPS {
		return c.pullString(ctx, mirrorRefStr, c.insecure)
	}

	img, err := c.pullString(ctx, mirrorRefStr, c.insecure)
	if err == nil {
		return img, nil
	}
	// If no scheme was specified on the mirror and HTTPS failed, try plain HTTP on the mirror
	// before falling back to upstream.
	if !c.insecure {
		if httpImg, httpErr := c.pullString(ctx, mirrorRefStr, true); httpErr == nil {
			return httpImg, nil
		}
	}
	return nil, err
}

func buildMirrorRef(cleanMirror string, origRef name.Reference) string {
	repoPath := origRef.Context().RepositoryStr()
	base := cleanMirror + "/" + repoPath
	switch typedRef := origRef.(type) {
	case name.Digest:
		return base + "@" + typedRef.DigestStr()
	case name.Tag:
		return base + ":" + typedRef.TagStr()
	default:
		return base + ":latest"
	}
}

func (c *RegistryClient) pullString(ctx context.Context, refStr string, allowInsecure bool) (v1.Image, error) {
	ref, err := c.parseReference(refStr, allowInsecure)
	if err != nil {
		return nil, err
	}
	return c.pullParsed(ctx, ref, allowInsecure)
}

func (c *RegistryClient) pullParsed(ctx context.Context, ref name.Reference, allowInsecure bool) (v1.Image, error) {
	tr := c.secureTransport
	if allowInsecure {
		tr = c.insecureTransport
	}
	return remote.Image(
		ref,
		remote.WithContext(ctx),
		remote.WithAuthFromKeychain(c.keychain),
		remote.WithPlatform(c.platform),
		remote.WithTransport(tr),
	)
}

// Push writes img to every destination reference (never using pull mirrors)
// and returns the canonical manifest digest (sha256:...).
func (c *RegistryClient) Push(ctx context.Context, img v1.Image, destRefs []string) (string, error) {
	if len(destRefs) == 0 {
		return "", fmt.Errorf("at least one destination reference is required")
	}

	tr := c.secureTransport
	if c.insecure {
		tr = c.insecureTransport
	}

	for _, rawDst := range destRefs {
		ref, err := c.parseReference(rawDst, c.insecure)
		if err != nil {
			return "", fmt.Errorf("parse destination %q: %w", rawDst, err)
		}
		if err := remote.Write(
			ref,
			img,
			remote.WithContext(ctx),
			remote.WithAuthFromKeychain(c.keychain),
			remote.WithTransport(tr),
		); err != nil {
			return "", fmt.Errorf("push image %q: %w", rawDst, err)
		}
	}

	digest, err := img.Digest()
	if err != nil {
		return "", fmt.Errorf("compute image digest: %w", err)
	}
	return digest.String(), nil
}

func (c *RegistryClient) parseReference(raw string, allowInsecure bool) (name.Reference, error) {
	if allowInsecure {
		return name.ParseReference(strings.TrimSpace(raw), name.Insecure)
	}
	return name.ParseReference(strings.TrimSpace(raw))
}

// WriteTerminationLog writes "<digest>\n" to terminationLogPath when non-empty.
func WriteTerminationLog(terminationLogPath, digest string) error {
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
	if err := os.WriteFile(trimmed, []byte(digest+"\n"), defaultRegPerm); err != nil {
		return fmt.Errorf("write termination log %q: %w", trimmed, err)
	}
	return nil
}
