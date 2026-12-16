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

// Package executor implements a zero-privilege userspace OCI Dockerfile builder.
//
// A build runs in three isolated steps: Clone fetches the build context, Build
// executes the Dockerfile and writes the result as an OCI image layout without
// any push credentials, and Push validates that layout and uploads it.
package executor

import (
	"crypto/x509"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/google/go-containerregistry/pkg/authn"
	v1 "github.com/google/go-containerregistry/pkg/v1"

	"github.com/scclabs/imgbuild/pkg/naming"
	"github.com/scclabs/imgbuild/pkg/netguard"
)

const (
	// DefaultWorkDir is the default scratch directory for unpacking layers and stages.
	DefaultWorkDir = "/workspace/work"
	// DefaultOCILayout is the default OCI image layout directory handed from build to push.
	DefaultOCILayout = "/workspace/oci"
	// DefaultTerminationLog is the Kubernetes termination message file path.
	DefaultTerminationLog = "/dev/termination-log"
	// DefaultPRootBin is the default proot binary name resolved via PATH.
	DefaultPRootBin = "proot"
	// DefaultPATH is the default PATH supplied to RUN child processes when unset in image ENV.
	DefaultPATH = "/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"

	// DefaultMaxDownloadBytes bounds one ADD <url> download.
	DefaultMaxDownloadBytes int64 = 512 << 20
	// DefaultDownloadTimeout bounds one ADD <url> download.
	DefaultDownloadTimeout = 5 * time.Minute
	// DefaultMaxFileBytes bounds one file extracted from a layer or archive.
	DefaultMaxFileBytes int64 = 4 << 30
	// DefaultMaxLayerBytes bounds the bytes extracted from one layer or archive.
	DefaultMaxLayerBytes int64 = 16 << 30
	// DefaultMaxLayerEntries bounds the entries extracted from one layer or archive.
	DefaultMaxLayerEntries = 500000
	// DefaultMaxLayoutBytes bounds the local blobs of an OCI layout accepted by push.
	DefaultMaxLayoutBytes int64 = 64 << 30
	// WarningsFile stores optional non-blocking build advisories inside OCILayout.
	WarningsFile = "imgbuild-warnings.json"

	// LayerCompressionGzip compresses built layers with parallel gzip.
	LayerCompressionGzip = "gzip"
	// LayerCompressionZstd compresses built layers with zstd (OCI 1.1).
	LayerCompressionZstd = "zstd"

	// PRootNoSeccompAuto probes/falls back to PROOT_NO_SECCOMP=1 when seccomp errors occur.
	PRootNoSeccompAuto = "auto"
	// PRootNoSeccompAlways forces PROOT_NO_SECCOMP=1 on every PRoot invocation.
	PRootNoSeccompAlways = "true"
	// PRootNoSeccompNever disables automatic PROOT_NO_SECCOMP=1 fallback.
	PRootNoSeccompNever = "false"

	schemeHTTPS = "https"
)

// Limits bounds archive and layer extraction so a tar or gzip bomb cannot
// exhaust the disk or the inodes of the node.
type Limits struct {
	MaxFileBytes    int64
	MaxLayerBytes   int64
	MaxLayerEntries int
}

// DefaultLimits returns the default extraction limits.
func DefaultLimits() Limits {
	return Limits{
		MaxFileBytes:    DefaultMaxFileBytes,
		MaxLayerBytes:   DefaultMaxLayerBytes,
		MaxLayerEntries: DefaultMaxLayerEntries,
	}
}

func (l Limits) withDefaults() Limits {
	d := DefaultLimits()
	if l.MaxFileBytes <= 0 {
		l.MaxFileBytes = d.MaxFileBytes
	}
	if l.MaxLayerBytes <= 0 {
		l.MaxLayerBytes = d.MaxLayerBytes
	}
	if l.MaxLayerEntries <= 0 {
		l.MaxLayerEntries = d.MaxLayerEntries
	}
	return l
}

// RegistryOptions configures registry access and the network policy shared by
// build and push.
type RegistryOptions struct {
	// InsecureRegistries are registry hosts (host or host:port) reached over
	// plain HTTP or TLS without verification. Every other registry verifies TLS.
	InsecureRegistries []string
	// RegistryMirrors maps a registry host to a pull-only mirror, optionally
	// prefixed with http:// (insecure) or https://.
	RegistryMirrors map[string]string
	// AuthDirs hold dockerconfigjson files; later files override earlier ones.
	// Empty uses the default Docker keychain.
	AuthDirs []string
	// Keychain, when non-nil, overrides loading AuthDirs.
	Keychain authn.Keychain
	// AllowedHosts may resolve to private addresses.
	AllowedHosts []string
	// AllowedCIDRs are always reachable.
	AllowedCIDRs []netip.Prefix
	// AllowLoopback permits loopback destinations. Only tests set it.
	AllowLoopback bool
	// CacheDir optional caches pulled layers on disk.
	CacheDir string
	// CacheMaxBytes caps CacheDir size with LRU eviction (0 disables eviction).
	CacheMaxBytes int64
	// CAFile optionally points to a PEM CA certificate bundle appended to system roots.
	CAFile string
	// HTTPProxy, HTTPSProxy, and NoProxy optionally route outbound requests via an HTTP proxy.
	HTTPProxy  string
	HTTPSProxy string
	NoProxy    string
	// StrictProxyDNS fails closed when target hostnames cannot be resolved locally before proxying.
	StrictProxyDNS bool
	// Platform selects the platform of pulled images.
	Platform v1.Platform
	// Logger receives progress logs.
	Logger func(format string, args ...any)

	rootCAs *x509.CertPool
}

// Policy returns the network policy: allowed hosts include the mirrors and the
// insecure registries.
func (r RegistryOptions) Policy() *netguard.Policy {
	hosts := make([]string, 0, len(r.AllowedHosts)+len(r.InsecureRegistries)+len(r.RegistryMirrors))
	hosts = append(hosts, r.AllowedHosts...)
	hosts = append(hosts, r.InsecureRegistries...)
	for _, m := range r.RegistryMirrors {
		hosts = append(hosts, mirrorHost(m))
	}
	return &netguard.Policy{
		AllowedHosts:   hosts,
		AllowedCIDRs:   r.AllowedCIDRs,
		AllowLoopback:  r.AllowLoopback,
		RootCAs:        r.rootCAs,
		HTTPProxy:      r.HTTPProxy,
		HTTPSProxy:     r.HTTPSProxy,
		NoProxy:        r.NoProxy,
		StrictProxyDNS: r.StrictProxyDNS,
	}
}

func (r *RegistryOptions) normalize() error {
	if r.Platform.OS == "" {
		r.Platform.OS = runtime.GOOS
	}
	if r.Platform.Architecture == "" {
		r.Platform.Architecture = runtime.GOARCH
	}
	if r.Logger == nil {
		r.Logger = log.Printf
	}
	for host, mirror := range r.RegistryMirrors {
		trimmed := strings.TrimSpace(mirror)
		if strings.HasPrefix(strings.ToLower(trimmed), "http://") {
			return fmt.Errorf(
				"registry mirror %q=%q must not use plain http:// (use host[:port][/path] and --insecure-registry if needed)",
				host, mirror,
			)
		}
		if strings.TrimSpace(host) == "" || mirrorHost(trimmed) == "" {
			return fmt.Errorf("invalid registry mirror %q=%q", host, mirror)
		}
	}
	if err := netguard.ValidateProxyURL(r.HTTPProxy); err != nil {
		return err
	}
	if err := netguard.ValidateProxyURL(r.HTTPSProxy); err != nil {
		return err
	}
	if ca := strings.TrimSpace(r.CAFile); ca != "" {
		if _, err := os.Stat(ca); err == nil {
			pool, lerr := netguard.LoadRootCAs(ca)
			if lerr != nil {
				return lerr
			}
			r.rootCAs = pool
		} else if !os.IsNotExist(err) {
			return fmt.Errorf("stat CA file %q: %w", ca, err)
		}
	}
	return nil
}

// mirrorHost returns the host[:port] of a mirror spec such as mirror.example/docker.io.
func mirrorHost(spec string) string {
	s := strings.TrimSpace(spec)
	s = strings.TrimPrefix(s, "https://")
	host, _, _ := strings.Cut(s, "/")
	return host
}

// Options configures one Dockerfile build into an OCI image layout.
type Options struct {
	RegistryOptions

	ContextDir string
	// ContextRoot optionally bounds ContextDir and in-repo DockerfilePath so
	// symlinks inside a cloned/extracted source workspace cannot escape outside it.
	ContextRoot    string
	DockerfilePath string
	// OCILayout is the directory the built image is written to.
	OCILayout string
	WorkDir   string
	// BuildArgs override ARG defaults.
	BuildArgs map[string]string
	// Target optionally stops a multi-stage build at the named stage.
	Target string
	// Labels adds or overrides OCI image config labels.
	Labels map[string]string
	// Annotations adds OCI image manifest annotations.
	Annotations map[string]string
	// AllowedBaseImagePrefixes optionally restricts external FROM references.
	AllowedBaseImagePrefixes []string
	// SecretFiles maps RUN --mount=type=secret,id=<id> to read-only mounted secret files.
	SecretFiles map[string]string
	// RunEnv supplies platform-managed build-time environment variables injected into RUN
	// subprocesses only (never persisted to image Config.Env; image ENV/ARG take precedence).
	RunEnv map[string]string
	// LayerCompression selects the compression format for newly created layers ("gzip" or "zstd").
	LayerCompression string
	// PreserveBaseUser restores the final stage's base image Config.User after stage execution
	// (used when synthesizing root-executed baseImage script/packages Dockerfiles).
	PreserveBaseUser bool
	// CacheFrom lists remote OCI cache image references to read cached layers from.
	CacheFrom []string
	// WriteCacheMetadata enables writing imgbuild-cache.json into OCILayout for push --cache-to.
	WriteCacheMetadata bool
	// MetaDir optionally points to metadata written by clone (commit.txt, source.txt).
	MetaDir string
	// MaxDownloadBytes and DownloadTimeout bound every ADD <url>.
	MaxDownloadBytes int64
	DownloadTimeout  time.Duration
	// Limits bound layer and archive extraction.
	Limits         Limits
	PRootBin       string
	PRootNoSeccomp string
	// HTTPClient downloads ADD <url> sources; nil uses a client bound by the network policy.
	HTTPClient *http.Client
	Stdout     io.Writer
	Stderr     io.Writer
}

// BuildResult summarizes a completed build.
type BuildResult struct {
	// Digest is the manifest digest of the built image.
	Digest string
	// FastPath reports that no stage unpacked a root filesystem.
	FastPath bool
	// LocalLayers counts the layer blobs written to the layout.
	LocalLayers int
	// RemoteLayers counts the layers left in their source registries.
	RemoteLayers int
}

func absPath(kind, p string) (string, error) {
	if strings.TrimSpace(p) == "" {
		return "", fmt.Errorf("%s is required", kind)
	}
	a, err := filepath.Abs(p)
	if err != nil {
		return "", fmt.Errorf("resolve %s %q: %w", kind, p, err)
	}
	return a, nil
}

// Validate normalizes defaults and checks required fields.
func (o *Options) Validate() error {
	var err error
	if o.ContextDir, err = absPath("context directory", o.ContextDir); err != nil {
		return err
	}
	if strings.TrimSpace(o.ContextRoot) != "" {
		if o.ContextRoot, err = absPath("context root", o.ContextRoot); err != nil {
			return err
		}
		if err := verifyPathContainedInRoot(o.ContextRoot, o.ContextDir); err != nil {
			return fmt.Errorf("context directory escapes context root: %w", err)
		}
	}
	if o.DockerfilePath, err = absPath("dockerfile path", o.DockerfilePath); err != nil {
		return err
	}
	if o.ContextRoot != "" && isWithinRoot(o.ContextRoot, o.DockerfilePath) {
		if err := verifyPathContainedInRoot(o.ContextRoot, o.DockerfilePath); err != nil {
			return fmt.Errorf("dockerfile path escapes context root: %w", err)
		}
	}
	if strings.TrimSpace(o.OCILayout) == "" {
		o.OCILayout = DefaultOCILayout
	}
	if o.OCILayout, err = absPath("oci layout", o.OCILayout); err != nil {
		return err
	}
	if strings.TrimSpace(o.WorkDir) == "" {
		o.WorkDir = DefaultWorkDir
	}
	if o.WorkDir, err = absPath("workdir", o.WorkDir); err != nil {
		return err
	}
	if o.MaxDownloadBytes <= 0 {
		o.MaxDownloadBytes = DefaultMaxDownloadBytes
	}
	if o.DownloadTimeout <= 0 {
		o.DownloadTimeout = DefaultDownloadTimeout
	}
	o.Limits = o.Limits.withDefaults()
	if strings.TrimSpace(o.PRootBin) == "" {
		o.PRootBin = DefaultPRootBin
	}
	switch strings.ToLower(strings.TrimSpace(o.PRootNoSeccomp)) {
	case "", PRootNoSeccompAuto:
		o.PRootNoSeccomp = PRootNoSeccompAuto
	case PRootNoSeccompAlways, "1", "yes":
		o.PRootNoSeccomp = PRootNoSeccompAlways
	case PRootNoSeccompNever, "0", "no":
		o.PRootNoSeccomp = PRootNoSeccompNever
	default:
		return fmt.Errorf("invalid proot-no-seccomp value %q (want auto, true, or false)", o.PRootNoSeccomp)
	}
	switch strings.ToLower(strings.TrimSpace(o.LayerCompression)) {
	case "", LayerCompressionGzip:
		o.LayerCompression = LayerCompressionGzip
	case LayerCompressionZstd:
		o.LayerCompression = LayerCompressionZstd
	default:
		return fmt.Errorf("invalid layer-compression value %q (want gzip or zstd)", o.LayerCompression)
	}
	if err := o.normalize(); err != nil {
		return err
	}
	if o.Stdout == nil {
		o.Stdout = os.Stdout
	}
	if o.Stderr == nil {
		o.Stderr = os.Stderr
	}
	if o.HTTPClient == nil {
		o.HTTPClient = o.Policy().HTTPClient(0)
	}
	return nil
}

// PushOptions configures pushing an OCI image layout.
type PushOptions struct {
	RegistryOptions

	// PullAuthDirs hold dockerconfigjson files used only to fetch unbundled
	// base layers listed in imgbuild-sources.json.
	PullAuthDirs []string

	OCILayout      string
	Destinations   []string
	TerminationLog string
	// CacheTo optionally pushes layer cache metadata from OCILayout to a registry tag.
	CacheTo string
	// MaxLayoutBytes bounds the local blobs accepted from the layout.
	MaxLayoutBytes int64
	// MaxImageBytes optionally caps the total compressed image size (manifest + config + all layers).
	MaxImageBytes int64
}

// CopyOptions configures direct remote OCI image (or multi-arch index) import
// without unpacking layers or running user code.
type CopyOptions struct {
	RegistryOptions

	// PullAuthDirs hold dockerconfigjson files used only to pull Source.
	PullAuthDirs []string

	Source                   string
	Destinations             []string
	PreserveAllPlatforms     bool
	AllowedBaseImagePrefixes []string
	MaxImageBytes            int64
	TerminationLog           string
}

// Validate normalizes defaults and checks required fields for CopyOptions.
func (o *CopyOptions) Validate() error {
	o.Source = strings.TrimSpace(o.Source)
	if o.Source == "" {
		return fmt.Errorf("source image reference is required")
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
	if o.MaxImageBytes < 0 {
		return fmt.Errorf("max-image-bytes must not be negative")
	}
	return o.normalize()
}

// TerminationResult is the structured JSON payload written to TerminationLog by push and copy.
type TerminationResult = naming.TerminationResult

// ParsePlatform parses an OCI platform string such as "linux/amd64" or "linux/arm/v7".
func ParsePlatform(raw string) (v1.Platform, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return v1.Platform{}, nil
	}
	parts := strings.Split(s, "/")
	if len(parts) < 2 || len(parts) > 3 || parts[0] == "" || parts[1] == "" {
		return v1.Platform{}, fmt.Errorf("invalid platform %q: expected os/arch[/variant]", raw)
	}
	p := v1.Platform{OS: parts[0], Architecture: parts[1]}
	if len(parts) == 3 {
		p.Variant = parts[2]
	}
	return p, nil
}

// Validate normalizes defaults and checks required fields.
func (o *PushOptions) Validate() error {
	if strings.TrimSpace(o.OCILayout) == "" {
		o.OCILayout = DefaultOCILayout
	}
	var err error
	if o.OCILayout, err = absPath("oci layout", o.OCILayout); err != nil {
		return err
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
	if o.MaxLayoutBytes <= 0 {
		o.MaxLayoutBytes = DefaultMaxLayoutBytes
	}
	if o.MaxImageBytes < 0 {
		return fmt.Errorf("max-image-bytes must not be negative")
	}
	return o.normalize()
}

// verifyPathContainedInRoot checks that targetPath lies lexically within rootDir
// and resolves without traversing any symlink that escapes rootDir.
func verifyPathContainedInRoot(rootDir, targetPath string) error {
	if !isWithinRoot(rootDir, targetPath) {
		return fmt.Errorf("%q is outside %q", targetPath, rootDir)
	}
	relOS, err := filepath.Rel(rootDir, targetPath)
	if err != nil {
		return err
	}
	if relOS == "." {
		return nil
	}
	return verifySymlinkTargetInDir(rootDir, "", filepath.ToSlash(relOS))
}
