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

package imagebuild

import (
	"encoding/json"
	"fmt"
	"maps"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/util/validation"

	v1 "github.com/scclabs/imgbuild/api/v1alpha1"
	"github.com/scclabs/imgbuild/pkg/naming"
	"github.com/scclabs/imgbuild/pkg/netguard"
)

const (
	// DefaultExecutorImage is the default image of every build container.
	DefaultExecutorImage = "ghcr.io/scclabs/imgbuild-executor:latest"
	// DockerfileName is the file name of an inline Dockerfile in the build container.
	DockerfileName = "Dockerfile"
	// Timeout bounds one build, clone and push included.
	Timeout = time.Hour
	// DefaultMaxBuildTimeout caps per-build spec.timeout overrides.
	DefaultMaxBuildTimeout = 4 * time.Hour
	// DefaultJobTTL keeps a finished Job, so the logs of a failed build can be read.
	DefaultJobTTL = time.Hour
	// DefaultCacheTag is the default tag under the destination repository for OCI layer cache.
	DefaultCacheTag = "buildcache"
	// MaxInlineDockerfileBytes bounds a user-provided inline Dockerfile (matches CRD MaxLength=65536).
	MaxInlineDockerfileBytes = 64 * 1024
	// MaxSynthesizedDockerfileBytes bounds a synthesized baseImage+packages/script Dockerfile
	// (base64-encoded 64 KiB script fits comfortably inside Kubernetes's 256 KiB annotation cap).
	MaxSynthesizedDockerfileBytes = 128 * 1024

	// PodSecurityLevel is the Pod Security Standard enforced in build namespaces.
	PodSecurityLevel = "restricted"

	// PushAuthModeBuildNamespaceSecret uses a pre-provisioned dockerconfigjson Secret
	// in <ns>-build (default, backwards-compatible standalone mode).
	PushAuthModeBuildNamespaceSecret = "build-namespace-secret"
	// PushAuthModeTokenExchange exchanges a controller-local System Robot credential
	// for short-lived per-Job OCI Bearer tokens via standard /v2/ token auth.
	PushAuthModeTokenExchange = "token-exchange"

	// ContainerClone, ContainerBuild, ContainerPush and ContainerCopy name the build pod containers.
	ContainerClone = "clone"
	ContainerBuild = "build"
	ContainerPush  = "push"
	ContainerCopy  = "copy"

	// JobRoleBuild and JobRoleCopy distinguish build Jobs from external image import Jobs.
	JobRoleBuild = "build"
	JobRoleCopy  = "copy"

	// LayerCompressionGzip and LayerCompressionZstd select built layer compression formats.
	LayerCompressionGzip = "gzip"
	LayerCompressionZstd = "zstd"

	workspaceSrc         = "/workspace/src"
	workspaceWork        = "/workspace/work"
	workspaceOCI         = "/workspace/oci"
	workspaceCache       = "/workspace/cache"
	workspaceMeta        = "/workspace/meta"
	dockerfileMount      = "/workspace/dockerfile"
	pullAuthDir          = "/var/run/imgbuild/pull"
	jobPullAuthDir       = "/var/run/imgbuild/job-pull"
	sourceAuthDir        = "/var/run/imgbuild/source-auth"
	pushAuthDir          = "/var/run/imgbuild/push"
	gitAuthDir           = "/var/run/imgbuild/git-auth"
	buildSecretsDir      = "/var/run/imgbuild/secrets"
	caBundleDir          = "/var/run/imgbuild/ca"
	caBundleKey          = "ca-certificates.crt"
	caBundleFile         = caBundleDir + "/" + caBundleKey
	dockerConfigFileName = "config.json"
	tmpDir               = "/tmp"
	terminationLog       = "/dev/termination-log"
	// builderUID runs every container of the build pod.
	builderUID = 1000

	volSrc          = "src"
	volWork         = "work"
	volOCI          = "oci"
	volMeta         = "meta"
	volTmp          = "tmp"
	volCache        = "cache"
	volDockerfile   = "dockerfile"
	volPull         = "pull-auth"
	volJobPull      = "job-pull-auth"
	volSourceAuth   = "source-auth"
	volPush         = "push-auth"
	volGitAuth      = "git-auth"
	volBuildSecrets = "build-secrets"
	volCA           = "custom-ca"

	capAll corev1.Capability = "ALL"

	maxKVKeyBytes   = 128
	maxKVValueBytes = 4096
)

var (
	digestPattern = regexp.MustCompile(`^sha256:[a-f0-9]{64}$`)
	commitPattern = regexp.MustCompile(`^[a-f0-9]{40}$`)
	sha256Pattern = regexp.MustCompile(`^[a-f0-9]{64}$`)
	// registryHostPattern is a registry domain with an optional port.
	registryHostPattern = regexp.MustCompile(`^[a-z0-9]([a-z0-9.-]*[a-z0-9])?(:[0-9]{1,5})?$`)
	// registryRefPattern is a domain with an optional port and an optional path.
	registryRefPattern = regexp.MustCompile(`^[a-z0-9]([a-z0-9.-]*[a-z0-9])?(:[0-9]{1,5})?(/[A-Za-z0-9._~-]+)*$`)
	// prefixPattern is a repository path prefix such as "team-" or "builds/".
	prefixPattern = regexp.MustCompile(`^[a-z0-9]([a-z0-9._/-]*[a-z0-9._/-])?$`)
	// repoPattern matches OCI repository paths.
	repoPattern = regexp.MustCompile(`^[a-z0-9]+([._-][a-z0-9]+)*(/[a-z0-9]+([._-][a-z0-9]+)*)*$`)
	// tagPattern matches OCI image tags.
	tagPattern = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.-]{0,127}$`)
	// platformPattern matches supported OCI build platforms.
	platformPattern = regexp.MustCompile(`^linux/(amd64|arm64)$`)
	// secretIDPattern matches RUN --mount=type=secret,id=<id> identifiers.
	secretIDPattern = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.-]{0,63}$`)
	// pkgSpecPattern permits safe apt/pip/conda package specifiers without shell metacharacters.
	pkgSpecPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._+@=<>!~,\[\]:/-]{0,255}$`)
)

// TerminationResult aliases the shared structured result written to
// /dev/termination-log by push or copy containers.
type TerminationResult = naming.TerminationResult

// Config is the platform configuration a build needs.
type Config struct {
	// ExecutorImage is the imgbuild-executor image with its tag. Empty uses DefaultExecutorImage.
	ExecutorImage string
	// RuntimeClassName optionally sets PodSpec.RuntimeClassName on build pods
	// (for example "gvisor" or "kata").
	RuntimeClassName string
	// Registry is the domain, with an optional path, of the registry images are pushed to.
	Registry string
	// AllowCustomDestinationRegistry permits individual ImageBuilds to override Registry via
	// spec.destination.registry. Defaults to false so multi-tenant builds stay scoped to Registry.
	AllowCustomDestinationRegistry bool
	// RepositoryPrefix is prepended to the namespace in the default repository
	// path <registry>/<prefix><namespace>/<repository>. It is not applied when
	// ImageBuild.spec.destination.registry overrides the registry.
	RepositoryPrefix string
	// RegistryInsecure allows plain HTTP or unverified TLS to the Registry host
	// only. Every other registry is always reached with verified TLS.
	RegistryInsecure bool
	// RegistryMirrors maps a registry domain to the mirror builds pull base
	// images from, for example "docker.io" to "mirror.example.com/docker.io".
	// Pushes are not affected. Plain http:// prefixes are not permitted.
	RegistryMirrors map[string]string
	// AllowedHosts may resolve to private addresses from builds, in addition to
	// the Registry and mirror hosts that are always allowed.
	AllowedHosts []string
	// AllowedCIDRs are address ranges builds may always reach, such as an
	// internal Git server network.
	AllowedCIDRs []string
	// CustomCAConfigMapName optionally names a ConfigMap in each <ns>-build
	// (key ca-certificates.crt) mounted read-only into clone, build and push.
	CustomCAConfigMapName string
	// HTTPProxy, HTTPSProxy, and NoProxy optionally route outbound build requests via proxy.
	HTTPProxy  string
	HTTPSProxy string
	NoProxy    string
	// ProxyStrictDNS fails closed when target hostnames cannot be resolved locally
	// prior to forwarding through HTTPProxy/HTTPSProxy.
	ProxyStrictDNS bool
	// AllowedBaseImagePrefixes optionally restricts external FROM / source.image references to approved prefixes.
	AllowedBaseImagePrefixes []string
	// NodeSelector constrains the nodes build pods run on.
	NodeSelector map[string]string
	// Tolerations of the build pods.
	Tolerations []corev1.Toleration
	// Resources of the build container.
	Resources corev1.ResourceRequirements
	// StorageLimit is the size limit of each scratch volume (source, rootfs, OCI layout).
	StorageLimit resource.Quantity
	// TmpLimit optionally sets the /tmp emptyDir size limit (defaults to StorageLimit when unset, or 4Gi).
	TmpLimit resource.Quantity
	// ScratchStorageClass optionally provisions work and oci scratch volumes via Kubernetes
	// Generic Ephemeral Volumes instead of node-local emptyDir.
	ScratchStorageClass string
	// PushMemoryLimit optionally sets the memory limit of push and copy containers (defaults to 2Gi).
	PushMemoryLimit resource.Quantity
	// LayerCompression selects the compression format for built layers ("gzip" or "zstd").
	LayerCompression string
	// BuildRunEnv supplies platform-managed build-time-only environment variables injected
	// into RUN steps (never persisted to image Config.Env), e.g. PIP_INDEX_URL or HF_ENDPOINT.
	BuildRunEnv map[string]string
	// JobTTL is how long a failed Job is kept.
	JobTTL time.Duration
	// SucceededJobTTL keeps successful Jobs for this duration before GC (0 deletes immediately).
	SucceededJobTTL time.Duration
	// CompletedBuildTTL optionally deletes terminal ImageBuild CRs after this duration (0 disables).
	CompletedBuildTTL time.Duration
	// MaxConcurrentBuilds caps cluster-wide active builds (0 disables).
	MaxConcurrentBuilds int
	// MaxConcurrentBuildsPerNamespace caps active builds per source namespace (0 disables).
	MaxConcurrentBuildsPerNamespace int
	// MaxBuildTimeout caps per-build spec.timeout overrides (0 uses DefaultMaxBuildTimeout).
	MaxBuildTimeout time.Duration
	// MaxBuildCPULimit, MaxBuildMemoryLimit, MaxBuildStorageLimit cap per-build resource overrides.
	MaxBuildCPULimit     resource.Quantity
	MaxBuildMemoryLimit  resource.Quantity
	MaxBuildStorageLimit resource.Quantity
	// MaxImageSize optionally caps the total compressed size of a pushed or imported image.
	MaxImageSize resource.Quantity
	// MaxLayerBytes, MaxFileBytes, and MaxLayerEntries optionally override executor extraction limits.
	MaxLayerBytes   resource.Quantity
	MaxFileBytes    resource.Quantity
	MaxLayerEntries int
	// CacheClaimName optionally names a PersistentVolumeClaim in each build
	// namespace that caches pulled base image layers across builds.
	CacheClaimName string
	// CacheMaxBytes caps local PVC cache size with LRU eviction (0 disables).
	CacheMaxBytes int64
	// PushAuthMode selects how push credentials are supplied to build Jobs:
	// "build-namespace-secret" (default) or "token-exchange".
	PushAuthMode string
	// TokenExchangePublicPrefix is an optional comma-separated repository prefix list
	// on Registry (e.g. "public/,proxy/") that builds in token-exchange mode may also pull read-only.
	TokenExchangePublicPrefix string
	// TokenExchangeMaxTTL optionally declares the registry Bearer token lifetime
	// so ImageBuilds requesting a longer spec.timeout without an explicit
	// credentialsSecretRef are rejected with an actionable error.
	TokenExchangeMaxTTL time.Duration
}

// EffectivePushAuthMode returns PushAuthMode or PushAuthModeBuildNamespaceSecret when empty.
func (c Config) EffectivePushAuthMode() string {
	if m := strings.TrimSpace(c.PushAuthMode); m != "" {
		return m
	}
	return PushAuthModeBuildNamespaceSecret
}

// TenantRepositoryPrefix returns the OCI repository prefix (always ending with "/")
// owned by namespace under the configured platform Registry (without host[:port]).
func (c Config) TenantRepositoryPrefix(namespace string) string {
	_, basePath, _ := strings.Cut(normalizeRegistry(c.Registry), "/")
	prefix := c.RepositoryPrefix + namespace + "/"
	if basePath != "" {
		return basePath + "/" + prefix
	}
	return prefix
}

// TargetRepositoryPath returns the OCI repository path (without host[:port] or tag)
// under the configured platform Registry for a build in namespace.
func (c Config) TargetRepositoryPath(namespace string, dest v1.ImageBuildDestination) string {
	return c.TenantRepositoryPrefix(namespace) + dest.Repository
}

// EffectiveExecutorImage returns ExecutorImage, or DefaultExecutorImage when it is empty.
func (c Config) EffectiveExecutorImage() string {
	if img := strings.TrimSpace(c.ExecutorImage); img != "" {
		return img
	}
	return DefaultExecutorImage
}

// EffectiveMaxBuildTimeout returns MaxBuildTimeout or DefaultMaxBuildTimeout when unset.
func (c Config) EffectiveMaxBuildTimeout() time.Duration {
	if c.MaxBuildTimeout > 0 {
		return c.MaxBuildTimeout
	}
	return DefaultMaxBuildTimeout
}

// Validate reports whether the configuration can be rendered into a build.
func (c Config) Validate() error {
	if c.RuntimeClassName != "" {
		if errs := validation.IsDNS1123Subdomain(c.RuntimeClassName); len(errs) > 0 {
			return fmt.Errorf("runtimeClassName %q is invalid: %s", c.RuntimeClassName, strings.Join(errs, "; "))
		}
	}
	if reg := normalizeRegistry(c.Registry); reg != "" && !isValidRegistryRef(reg) {
		return fmt.Errorf("registry %q is not a domain with an optional path", c.Registry)
	}
	if c.RepositoryPrefix != "" && (!prefixPattern.MatchString(c.RepositoryPrefix) ||
		strings.Contains(c.RepositoryPrefix, "//") || strings.Contains(c.RepositoryPrefix, "..")) {
		return fmt.Errorf("repository prefix %q is invalid", c.RepositoryPrefix)
	}
	for host, mirror := range c.RegistryMirrors {
		if !registryHostPattern.MatchString(host) {
			return fmt.Errorf("registry mirror %q: %q is not a registry domain", host, host)
		}
		if !isValidRegistryRef(mirror) {
			return fmt.Errorf("registry mirror %q: %q is not a domain with an optional path", host, mirror)
		}
	}
	for _, h := range c.AllowedHosts {
		if !registryHostPattern.MatchString(h) {
			return fmt.Errorf("allowed host %q is not a domain", h)
		}
	}
	if _, err := netguard.ParseCIDRs(c.AllowedCIDRs); err != nil {
		return err
	}
	if err := validateOptionalProxyAndCA(c); err != nil {
		return err
	}
	if err := validateBuildLimitsAndEnv(c); err != nil {
		return err
	}
	return validatePushAuthConfig(c)
}

func validateBuildLimitsAndEnv(c Config) error {
	if c.CacheClaimName != "" {
		if errs := validation.IsDNS1123Subdomain(c.CacheClaimName); len(errs) > 0 {
			return fmt.Errorf("cache claim name %q is invalid: %s", c.CacheClaimName, strings.Join(errs, "; "))
		}
	}
	if sc := strings.TrimSpace(c.ScratchStorageClass); sc != "" {
		if errs := validation.IsDNS1123Subdomain(sc); len(errs) > 0 {
			return fmt.Errorf("scratch storage class %q is invalid: %s", sc, strings.Join(errs, "; "))
		}
	}
	if c.CacheMaxBytes < 0 || c.MaxLayerEntries < 0 {
		return fmt.Errorf("cache max bytes and max layer entries must not be negative")
	}
	if c.MaxImageSize.Sign() < 0 || c.MaxLayerBytes.Sign() < 0 || c.MaxFileBytes.Sign() < 0 ||
		c.TmpLimit.Sign() < 0 || c.PushMemoryLimit.Sign() < 0 {
		return fmt.Errorf("size and memory limits must not be negative")
	}
	switch strings.ToLower(strings.TrimSpace(c.LayerCompression)) {
	case "", LayerCompressionGzip, LayerCompressionZstd:
	default:
		return fmt.Errorf("layerCompression %q must be %q or %q",
			c.LayerCompression, LayerCompressionGzip, LayerCompressionZstd)
	}
	for k, v := range c.BuildRunEnv {
		if k == "" || len(k) > maxKVKeyBytes || hasControlOrSpace(k) || strings.Contains(k, "=") {
			return fmt.Errorf("buildRunEnv key %q is invalid", k)
		}
		if len(v) > maxKVValueBytes {
			return fmt.Errorf("buildRunEnv value for key %q exceeds %d bytes", k, maxKVValueBytes)
		}
	}
	if c.JobTTL < 0 || c.SucceededJobTTL < 0 || c.CompletedBuildTTL < 0 || c.MaxBuildTimeout < 0 {
		return fmt.Errorf("build TTL and timeout durations must not be negative")
	}
	if c.MaxConcurrentBuilds < 0 || c.MaxConcurrentBuildsPerNamespace < 0 {
		return fmt.Errorf("concurrency limits must not be negative")
	}
	return nil
}

func validatePushAuthConfig(c Config) error {
	switch c.EffectivePushAuthMode() {
	case PushAuthModeBuildNamespaceSecret, PushAuthModeTokenExchange:
	default:
		return fmt.Errorf("pushAuthMode %q must be %q or %q",
			c.PushAuthMode, PushAuthModeBuildNamespaceSecret, PushAuthModeTokenExchange)
	}
	if c.TokenExchangeMaxTTL < 0 {
		return fmt.Errorf("tokenExchangeMaxTTL must not be negative")
	}
	if raw := strings.TrimSpace(c.TokenExchangePublicPrefix); raw != "" {
		for part := range strings.SplitSeq(raw, ",") {
			p := strings.TrimSpace(part)
			if p == "" {
				continue
			}
			if !prefixPattern.MatchString(p) || strings.Contains(p, "//") || strings.Contains(p, "..") {
				return fmt.Errorf("tokenExchangePublicPrefix %q is invalid", c.TokenExchangePublicPrefix)
			}
		}
	}
	return nil
}

func validateOptionalProxyAndCA(c Config) error {
	if ca := strings.TrimSpace(c.CustomCAConfigMapName); ca != "" {
		if errs := validation.IsDNS1123Subdomain(ca); len(errs) > 0 {
			return fmt.Errorf("custom CA ConfigMap name %q is invalid: %s", ca, strings.Join(errs, "; "))
		}
	}
	if err := netguard.ValidateProxyURL(c.HTTPProxy); err != nil {
		return err
	}
	if err := netguard.ValidateProxyURL(c.HTTPSProxy); err != nil {
		return err
	}
	return nil
}

func normalizeRegistry(reg string) string {
	return strings.TrimRight(strings.TrimSpace(reg), "/")
}

// EffectiveRegistry returns the destination registry of a build, preferring
// dest.Registry over the configured Registry.
func (c Config) EffectiveRegistry(dest v1.ImageBuildDestination) string {
	if reg := normalizeRegistry(dest.Registry); reg != "" {
		return reg
	}
	return normalizeRegistry(c.Registry)
}

// RepositoryPath is the path of the namespace below the registry. The prefix
// only applies to the configured registry.
func (c Config) RepositoryPath(namespace string, dest v1.ImageBuildDestination) string {
	if normalizeRegistry(dest.Registry) != "" {
		return namespace
	}
	return c.RepositoryPrefix + namespace
}

// registryHost is the host[:port] part of a registry reference.
func registryHost(ref string) string {
	host, _, _ := strings.Cut(normalizeRegistry(ref), "/")
	return host
}

func isValidRegistryRef(ref string) bool {
	if !registryRefPattern.MatchString(ref) {
		return false
	}
	for _, seg := range strings.Split(ref, "/")[1:] {
		if seg == "." || seg == ".." {
			return false
		}
	}
	return true
}

func hasControlOrSpace(s string) bool {
	for i := 0; i < len(s); i++ {
		if c := s[i]; c <= 0x20 || c == 0x7f {
			return true
		}
	}
	return false
}

func validateHTTPSURL(field, raw string) error {
	if raw == "" {
		return fmt.Errorf("%s is required", field)
	}
	if hasControlOrSpace(raw) {
		return fmt.Errorf("%s %q must not contain whitespace or control characters", field, raw)
	}
	u, err := url.Parse(raw)
	if err != nil {
		return fmt.Errorf("%s %q is invalid: %w", field, raw, err)
	}
	if u.Scheme != "https" {
		return fmt.Errorf("%s %q must use https", field, raw)
	}
	if u.User != nil {
		return fmt.Errorf("%s must not embed credentials", field)
	}
	host := netguard.NormalizeHost(u.Hostname())
	if host == "" {
		return fmt.Errorf("%s %q must include a host", field, raw)
	}
	if netguard.IsBlockedHostname(host) {
		return fmt.Errorf("%s host %q is not allowed", field, host)
	}
	return nil
}

// ImageRefs returns the references the tags are pushed to.
func ImageRefs(registry, repositoryPath string, dest v1.ImageBuildDestination) []string {
	refs := make([]string, 0, len(dest.Tags))
	for _, t := range dest.Tags {
		refs = append(refs, registry+"/"+repositoryPath+"/"+dest.Repository+":"+string(t))
	}
	return refs
}

// RepositoryRef returns the repository without tag: <registry>/<repoPath>/<repository>.
func (c Config) RepositoryRef(namespace string, dest v1.ImageBuildDestination) string {
	return c.EffectiveRegistry(dest) + "/" + c.RepositoryPath(namespace, dest) + "/" + dest.Repository
}

// ImageRefsFor returns the references an ImageBuild in namespace is pushed to.
func (c Config) ImageRefsFor(namespace string, dest v1.ImageBuildDestination) []string {
	return ImageRefs(c.EffectiveRegistry(dest), c.RepositoryPath(namespace, dest), dest)
}

// ParseTerminationResult parses either a JSON TerminationResult or a legacy
// bare "sha256:..." digest from a container's termination message.
func ParseTerminationResult(msg string) TerminationResult {
	trimmed := strings.TrimSpace(msg)
	if trimmed == "" {
		return TerminationResult{}
	}
	if strings.HasPrefix(trimmed, "{") {
		var res TerminationResult
		if err := json.Unmarshal([]byte(trimmed), &res); err == nil {
			res.Digest = strings.TrimSpace(res.Digest)
			if !digestPattern.MatchString(res.Digest) {
				res.Digest = ""
			}
			if res.SizeBytes < 0 {
				res.SizeBytes = 0
			}
			if res.LayerCount < 0 {
				res.LayerCount = 0
			}
			return res
		}
	}
	if digestPattern.MatchString(trimmed) {
		return TerminationResult{Digest: trimmed}
	}
	return TerminationResult{}
}

// ParseDigest returns the digest a builder wrote to its termination message, or
// "" when the message is not a valid digest or TerminationResult.
func ParseDigest(msg string) string {
	return ParseTerminationResult(msg).Digest
}

// ParseCommit returns the 40-char hex git commit SHA from clone's termination message, or "".
func ParseCommit(msg string) string {
	c := strings.TrimSpace(msg)
	if commitPattern.MatchString(c) {
		return c
	}
	return ""
}

// PlatformSlug converts a platform string such as "linux/arm64" into a DNS-safe slug ("linux-arm64").
func PlatformSlug(platform string) string {
	return naming.SanitizeName(strings.ReplaceAll(platform, "/", "-"))
}

// networkArgs are the flags that tell an executor which internal destinations it may reach.
func (c Config) networkArgs(includeRegistries bool) []string {
	hosts := map[string]struct{}{}
	if includeRegistries {
		if h := registryHost(c.Registry); h != "" {
			hosts[h] = struct{}{}
		}
		for _, m := range c.RegistryMirrors {
			hosts[registryHost(m)] = struct{}{}
		}
	}
	for _, h := range c.AllowedHosts {
		hosts[strings.ToLower(h)] = struct{}{}
	}
	args := make([]string, 0, len(hosts)+len(c.AllowedCIDRs)+5)
	for _, h := range slices.Sorted(maps.Keys(hosts)) {
		args = append(args, "--allow-host="+h)
	}
	for _, cidr := range c.AllowedCIDRs {
		args = append(args, "--allow-cidr="+strings.TrimSpace(cidr))
	}
	if strings.TrimSpace(c.CustomCAConfigMapName) != "" {
		args = append(args, "--ca-file="+caBundleFile)
	}
	if p := strings.TrimSpace(c.HTTPProxy); p != "" {
		args = append(args, "--http-proxy="+p)
	}
	if p := strings.TrimSpace(c.HTTPSProxy); p != "" {
		args = append(args, "--https-proxy="+p)
	}
	if p := strings.TrimSpace(c.NoProxy); p != "" {
		args = append(args, "--no-proxy="+p)
	}
	if c.ProxyStrictDNS {
		args = append(args, "--proxy-strict-dns=true")
	}
	return args
}

// registryArgs are the mirror and insecure registry flags of the build and push containers.
func (c Config) registryArgs() []string {
	args := make([]string, 0, len(c.RegistryMirrors)+1)
	for _, host := range slices.Sorted(maps.Keys(c.RegistryMirrors)) {
		args = append(args, "--registry-mirror="+host+"="+c.RegistryMirrors[host])
	}
	if c.RegistryInsecure {
		if h := registryHost(c.Registry); h != "" {
			args = append(args, "--insecure-registry="+h)
		}
	}
	return args
}

func (c Config) extractionLimitArgs() []string {
	var args []string
	if !c.MaxFileBytes.IsZero() {
		args = append(args, "--max-file-bytes="+strconv.FormatInt(c.MaxFileBytes.Value(), 10))
	}
	if !c.MaxLayerBytes.IsZero() {
		args = append(args, "--max-layer-bytes="+strconv.FormatInt(c.MaxLayerBytes.Value(), 10))
	}
	if c.MaxLayerEntries > 0 {
		args = append(args, "--max-layer-entries="+strconv.Itoa(c.MaxLayerEntries))
	}
	return args
}

// ExitMessage describes a non-zero exit of a build pod container.
func ExitMessage(container string, code int32) string {
	return "the " + container + " container exited with code " + strconv.Itoa(int(code))
}
