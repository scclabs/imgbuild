// Package imagebuild renders the Job that builds and pushes an ImageBuild. It
// does no I/O, so the rendering can be tested on its own.
//
// The Job runs three containers with separate privileges:
//
//   - clone (init): fetches the Git or Archive context; mounts only optional
//     source credentials and never mounts registry credentials.
//   - build (init): runs the Dockerfile, including untrusted RUN steps, and
//     writes an OCI image layout; mounts only read-only pull credentials and
//     explicitly labeled build secrets, never push or git credentials.
//   - push: pure Go that validates the layout and pushes it; it runs no user
//     code and is the only container that mounts the push credentials.
package imagebuild

import (
	"encoding/base64"
	"fmt"
	"maps"
	"net/url"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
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
	// MaxInlineDockerfileBytes bounds an inline or synthesized Dockerfile, which
	// matches the CRD spec.source.dockerfile MaxLength=65536 and travels as a pod annotation.
	MaxInlineDockerfileBytes = 64 * 1024

	// PodSecurityLevel is the Pod Security Standard enforced in build namespaces.
	PodSecurityLevel = "restricted"

	// PushAuthModeBuildNamespaceSecret uses a pre-provisioned dockerconfigjson Secret
	// in <ns>-build (default, backwards-compatible standalone mode).
	PushAuthModeBuildNamespaceSecret = "build-namespace-secret"
	// PushAuthModeTokenExchange exchanges a controller-local System Robot credential
	// for short-lived per-Job OCI Bearer tokens via standard /v2/ token auth.
	PushAuthModeTokenExchange = "token-exchange"

	// ContainerClone, ContainerBuild, ContainerPush and ContainerIndex name the build pod containers.
	ContainerClone = "clone"
	ContainerBuild = "build"
	ContainerPush  = "push"
	ContainerIndex = "index"

	workspaceSrc    = "/workspace/src"
	workspaceWork   = "/workspace/work"
	workspaceOCI    = "/workspace/oci"
	workspaceCache  = "/workspace/cache"
	workspaceMeta   = "/workspace/meta"
	dockerfileMount = "/workspace/dockerfile"
	pullAuthDir     = "/var/run/imgbuild/pull"
	pushAuthDir     = "/var/run/imgbuild/push"
	gitAuthDir      = "/var/run/imgbuild/git-auth"
	buildSecretsDir = "/var/run/imgbuild/secrets"
	caBundleDir     = "/var/run/imgbuild/ca"
	caBundleKey     = "ca-certificates.crt"
	caBundleFile    = caBundleDir + "/" + caBundleKey
	tmpDir          = "/tmp"
	terminationLog  = "/dev/termination-log"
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
	platformPattern = regexp.MustCompile(`^linux/(amd64|arm64|arm/v7|ppc64le|s390x|riscv64)$`)
	// secretIDPattern matches RUN --mount=type=secret,id=<id> identifiers.
	secretIDPattern = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.-]{0,63}$`)
)

// Config is the platform configuration a build needs.
type Config struct {
	// ExecutorImage is the imgbuild-executor image with its tag. Empty uses DefaultExecutorImage.
	ExecutorImage string
	// RuntimeClassName optionally sets PodSpec.RuntimeClassName on build pods
	// (for example "gvisor" or "kata").
	RuntimeClassName string
	// Registry is the domain, with an optional path, of the registry images are pushed to.
	Registry string
	// RepositoryPrefix is prepended to the namespace in the default repository
	// path <registry>/<prefix><namespace>/<repository>. It is not applied when
	// ImageBuild.spec.destination.registry overrides the registry.
	RepositoryPrefix string
	// RegistryInsecure allows plain HTTP or unverified TLS to the Registry host
	// only. Every other registry is always reached with verified TLS.
	RegistryInsecure bool
	// RegistryMirrors maps a registry domain to the mirror builds pull base
	// images from, for example "docker.io" to "mirror.example.com/docker.io".
	// Pushes are not affected.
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
	// AllowedBaseImagePrefixes optionally restricts external FROM references to approved prefixes.
	AllowedBaseImagePrefixes []string
	// NodeSelector constrains the nodes build pods run on.
	NodeSelector map[string]string
	// Tolerations of the build pods.
	Tolerations []corev1.Toleration
	// Resources of the build container.
	Resources corev1.ResourceRequirements
	// StorageLimit is the size limit of each scratch volume (source, rootfs, OCI layout).
	StorageLimit resource.Quantity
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
	// CacheClaimName optionally names a PersistentVolumeClaim in each build
	// namespace that caches pulled base image layers across builds.
	CacheClaimName string
	// CacheMaxBytes caps local PVC cache size with LRU eviction (0 disables).
	CacheMaxBytes int64
	// PushAuthMode selects how push credentials are supplied to build Jobs:
	// "build-namespace-secret" (default) or "token-exchange".
	PushAuthMode string
	// TokenExchangePublicPrefix is an optional repository prefix on Registry
	// (e.g. "public/") that builds in token-exchange mode may also pull read-only.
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
	if c.CacheClaimName != "" {
		if errs := validation.IsDNS1123Subdomain(c.CacheClaimName); len(errs) > 0 {
			return fmt.Errorf("cache claim name %q is invalid: %s", c.CacheClaimName, strings.Join(errs, "; "))
		}
	}
	if c.CacheMaxBytes < 0 {
		return fmt.Errorf("cache max bytes %d must not be negative", c.CacheMaxBytes)
	}
	if c.JobTTL < 0 || c.SucceededJobTTL < 0 || c.CompletedBuildTTL < 0 || c.MaxBuildTimeout < 0 {
		return fmt.Errorf("build TTL and timeout durations must not be negative")
	}
	if c.MaxConcurrentBuilds < 0 || c.MaxConcurrentBuildsPerNamespace < 0 {
		return fmt.Errorf("concurrency limits must not be negative")
	}
	return validatePushAuthConfig(c)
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

func validateGitRevision(rev string) error {
	if rev == "" {
		return nil
	}
	if strings.HasPrefix(rev, "-") {
		return fmt.Errorf("git.revision %q must not start with '-'", rev)
	}
	if hasControlOrSpace(rev) || strings.Contains(rev, "..") {
		return fmt.Errorf("git.revision %q contains invalid characters", rev)
	}
	return nil
}

// Options describes one ImageBuild (or one platform sub-Job of a multi-arch build).
type Options struct {
	// Name is the ImageBuild name.
	Name string
	// JobName optionally overrides the rendered Job name (defaults to Name).
	JobName string
	// JobRole optionally marks the Job role label ("build" or "platform").
	JobRole string
	// Platform optionally selects one target platform (e.g. "linux/arm64").
	Platform string
	// DestinationOverride optionally overrides the pushed image references (e.g. for platform sub-Jobs).
	DestinationOverride []string
	// SourceNamespace is the namespace of the ImageBuild.
	SourceNamespace string
	// PushSecretName is the dockerconfigjson Secret in the build namespace
	// mounted into the push container only.
	PushSecretName string
	// PullSecretNames are dockerconfigjson Secrets in the build namespace
	// mounted read-only into the build and push containers.
	PullSecretNames []string
	Spec            v1.ImageBuildSpec
	Config          Config
}

// Namespace is the build namespace the Job runs in.
func (o Options) Namespace() string { return naming.BuildNamespace(o.SourceNamespace) }

// Validate reports whether the build can run. The CRD checks the shape of the
// spec; this checks what the CRD cannot, such as paths that leave the repository,
// SSRF targets, and CLI option injection.
func Validate(name string, spec v1.ImageBuildSpec) error {
	return ValidateWithConfig(name, spec, Config{})
}

// ValidateWithConfig checks both static spec validity and platform upper bounds.
func ValidateWithConfig(name string, spec v1.ImageBuildSpec, cfg Config) error {
	if errs := validation.IsDNS1123Label(name); len(errs) > 0 {
		return fmt.Errorf("name %q is not a DNS label: %s", name, strings.Join(errs, "; "))
	}
	if err := validateDestination(spec.Destination); err != nil {
		return err
	}
	if err := validateSource(spec.Source); err != nil {
		return err
	}
	if err := validateBuildOptions(spec.Build, spec.Destination.CredentialsSecretRef); err != nil {
		return err
	}
	if err := validateCacheOptions(spec.Cache); err != nil {
		return err
	}
	if err := validatePlatforms(spec.Platforms); err != nil {
		return err
	}
	if err := validateResourceCaps(spec, cfg); err != nil {
		return err
	}
	if _, _, err := layout(spec.Source); err != nil {
		return err
	}
	if df := EffectiveDockerfile(spec.Source); len(df) > MaxInlineDockerfileBytes {
		return fmt.Errorf("the inline Dockerfile is %d bytes, more than %d", len(df), MaxInlineDockerfileBytes)
	}
	return nil
}

func validateDestination(dest v1.ImageBuildDestination) error {
	if reg := normalizeRegistry(dest.Registry); reg != "" {
		if !isValidRegistryRef(reg) {
			return fmt.Errorf("destination registry %q is not a domain with an optional path", dest.Registry)
		}
		if netguard.IsBlockedHostname(registryHost(reg)) {
			return fmt.Errorf("destination registry host %q is not allowed", registryHost(reg))
		}
	}
	if ref := strings.TrimSpace(dest.CredentialsSecretRef); ref != "" {
		if errs := validation.IsDNS1123Subdomain(ref); len(errs) > 0 {
			return fmt.Errorf("credentialsSecretRef %q is not a valid Secret name: %s", ref, strings.Join(errs, "; "))
		}
	}
	if len(dest.Repository) > 200 || !repoPattern.MatchString(dest.Repository) {
		return fmt.Errorf("destination repository %q is invalid", dest.Repository)
	}
	if len(dest.Tags) == 0 {
		return fmt.Errorf("at least one destination tag is required")
	}
	for _, t := range dest.Tags {
		if !tagPattern.MatchString(string(t)) {
			return fmt.Errorf("destination tag %q is invalid", t)
		}
	}
	return nil
}

func validateSource(src v1.ImageBuildSource) error {
	if src.Git != nil && src.Archive != nil {
		return fmt.Errorf("source.git and source.archive cannot both be set")
	}
	if src.Git != nil {
		if err := validateHTTPSURL("git.url", src.Git.URL); err != nil {
			return err
		}
		if err := validateGitRevision(src.Git.Revision); err != nil {
			return err
		}
		if ref := strings.TrimSpace(src.Git.CredentialsSecretRef); ref != "" {
			if errs := validation.IsDNS1123Subdomain(ref); len(errs) > 0 {
				return fmt.Errorf("git.credentialsSecretRef %q is invalid: %s", ref, strings.Join(errs, "; "))
			}
			if strings.HasPrefix(ref, naming.JobAuthSecretPrefix) {
				return fmt.Errorf("git.credentialsSecretRef %q cannot reference a managed job auth Secret", ref)
			}
		}
		if src.Git.Depth != nil && *src.Git.Depth < 0 {
			return fmt.Errorf("git.depth %d must not be negative", *src.Git.Depth)
		}
	}
	if src.Archive != nil {
		if err := validateHTTPSURL("archive.url", src.Archive.URL); err != nil {
			return err
		}
		if !sha256Pattern.MatchString(strings.ToLower(strings.TrimSpace(src.Archive.SHA256))) {
			return fmt.Errorf("archive.sha256 must be 64 lowercase hex characters")
		}
		if ref := strings.TrimSpace(src.Archive.CredentialsSecretRef); ref != "" {
			if errs := validation.IsDNS1123Subdomain(ref); len(errs) > 0 {
				return fmt.Errorf("archive.credentialsSecretRef %q is invalid: %s", ref, strings.Join(errs, "; "))
			}
			if strings.HasPrefix(ref, naming.JobAuthSecretPrefix) {
				return fmt.Errorf("archive.credentialsSecretRef %q cannot reference a managed job auth Secret", ref)
			}
		}
		if src.Archive.StripComponents < 0 || src.Archive.StripComponents > 16 {
			return fmt.Errorf("archive.stripComponents %d must be between 0 and 16", src.Archive.StripComponents)
		}
	}
	return nil
}

func validateBuildOptions(b *v1.ImageBuildOptions, pushSecretRef string) error {
	if b == nil {
		return nil
	}
	for _, kv := range []struct {
		name string
		m    map[string]string
	}{
		{"build.args", b.Args},
		{"build.labels", b.Labels},
		{"build.annotations", b.Annotations},
	} {
		if len(kv.m) > 64 {
			return fmt.Errorf("%s exceeds maximum of 64 entries", kv.name)
		}
		for k, v := range kv.m {
			if k == "" || len(k) > maxKVKeyBytes || hasControlOrSpace(k) || strings.Contains(k, "=") {
				return fmt.Errorf("%s key %q is invalid", kv.name, k)
			}
			if len(v) > maxKVValueBytes {
				return fmt.Errorf("%s value for key %q exceeds %d bytes", kv.name, k, maxKVValueBytes)
			}
		}
	}
	if t := strings.TrimSpace(b.Target); t != "" && !tagPattern.MatchString(t) {
		return fmt.Errorf("build.target %q is invalid", b.Target)
	}
	pushName := strings.TrimSpace(pushSecretRef)
	if pushName == "" {
		pushName = naming.DefaultPushSecretName
	}
	seenIDs := make(map[string]bool, len(b.Secrets))
	for _, s := range b.Secrets {
		if !secretIDPattern.MatchString(s.ID) {
			return fmt.Errorf("build.secrets id %q is invalid", s.ID)
		}
		if seenIDs[s.ID] {
			return fmt.Errorf("duplicate build secret id %q", s.ID)
		}
		seenIDs[s.ID] = true
		if errs := validation.IsDNS1123Subdomain(s.SecretName); len(errs) > 0 {
			return fmt.Errorf("build.secrets secretName %q is invalid: %s", s.SecretName, strings.Join(errs, "; "))
		}
		if s.SecretName == pushName || s.SecretName == naming.DefaultPushSecretName ||
			strings.HasPrefix(s.SecretName, naming.JobAuthSecretPrefix) {
			return fmt.Errorf("build.secrets cannot mount push Secret %q", s.SecretName)
		}
	}
	return nil
}

func validateCacheOptions(c *v1.ImageBuildCache) error {
	if c == nil {
		return nil
	}
	if t := strings.TrimSpace(c.Tag); t != "" && !tagPattern.MatchString(t) {
		return fmt.Errorf("cache.tag %q is invalid", c.Tag)
	}
	if len(c.ExtraSources) > 4 {
		return fmt.Errorf("cache.extraSources exceeds maximum of 4 items")
	}
	for _, src := range c.ExtraSources {
		if strings.TrimSpace(src) == "" || hasControlOrSpace(src) {
			return fmt.Errorf("cache.extraSources entry %q is invalid", src)
		}
		host, _, _ := strings.Cut(src, "/")
		if netguard.IsBlockedHostname(host) {
			return fmt.Errorf("cache.extraSources host %q is not allowed", host)
		}
	}
	return nil
}

func validatePlatforms(platforms []v1.ImageBuildPlatform) error {
	if len(platforms) > 4 {
		return fmt.Errorf("platforms exceeds maximum of 4 items")
	}
	seen := make(map[string]bool, len(platforms))
	for _, p := range platforms {
		s := string(p)
		if !platformPattern.MatchString(s) {
			return fmt.Errorf("platform %q is not supported", s)
		}
		if seen[s] {
			return fmt.Errorf("duplicate platform %q", s)
		}
		seen[s] = true
	}
	return nil
}

func validateResourceCaps(spec v1.ImageBuildSpec, cfg Config) error {
	if spec.Timeout != nil {
		if spec.Timeout.Duration < time.Second {
			return fmt.Errorf("spec.timeout must be at least 1s")
		}
		if maxT := cfg.EffectiveMaxBuildTimeout(); spec.Timeout.Duration > maxT {
			return fmt.Errorf("spec.timeout %s exceeds operator maximum %s", spec.Timeout.Duration, maxT)
		}
		if cfg.EffectivePushAuthMode() == PushAuthModeTokenExchange && cfg.TokenExchangeMaxTTL > 0 &&
			strings.TrimSpace(spec.Destination.CredentialsSecretRef) == "" &&
			strings.TrimSpace(spec.Destination.Registry) == "" &&
			spec.Timeout.Duration > cfg.TokenExchangeMaxTTL {
			return fmt.Errorf(
				"spec.timeout %s exceeds token-exchange max TTL %s "+
					"(reduce spec.timeout or set spec.destination.credentialsSecretRef)",
				spec.Timeout.Duration, cfg.TokenExchangeMaxTTL,
			)
		}
	}
	if spec.Resources != nil {
		if err := validateAllowedResourceKeys("spec.resources.limits", spec.Resources.Limits); err != nil {
			return err
		}
		if err := validateAllowedResourceKeys("spec.resources.requests", spec.Resources.Requests); err != nil {
			return err
		}
		if err := checkResourceCap("cpu", spec.Resources.Limits.Cpu(), cfg.MaxBuildCPULimit); err != nil {
			return err
		}
		if err := checkResourceCap("cpu request", spec.Resources.Requests.Cpu(), cfg.MaxBuildCPULimit); err != nil {
			return err
		}
		if err := checkResourceCap("memory", spec.Resources.Limits.Memory(), cfg.MaxBuildMemoryLimit); err != nil {
			return err
		}
		if err := checkResourceCap("memory request", spec.Resources.Requests.Memory(), cfg.MaxBuildMemoryLimit); err != nil {
			return err
		}
	}
	if spec.StorageLimit != nil {
		if spec.StorageLimit.Sign() <= 0 {
			return fmt.Errorf("spec.storageLimit must be positive")
		}
		if err := checkResourceCap("storageLimit", spec.StorageLimit, cfg.MaxBuildStorageLimit); err != nil {
			return err
		}
	}
	return nil
}

func validateAllowedResourceKeys(field string, list corev1.ResourceList) error {
	for k, v := range list {
		if k != corev1.ResourceCPU && k != corev1.ResourceMemory {
			return fmt.Errorf("%s: resource %q is not allowed (only cpu and memory may be set)", field, k)
		}
		if v.Sign() < 0 {
			return fmt.Errorf("%s: resource %q must not be negative", field, k)
		}
	}
	return nil
}

func checkResourceCap(name string, requested *resource.Quantity, capLimit resource.Quantity) error {
	if requested == nil || requested.IsZero() {
		return nil
	}
	if requested.Sign() < 0 {
		return fmt.Errorf("spec.resources %s must not be negative", name)
	}
	if !capLimit.IsZero() && requested.Cmp(capLimit) > 0 {
		return fmt.Errorf("%s %s exceeds operator maximum %s", name, requested.String(), capLimit.String())
	}
	return nil
}

// EffectiveDockerfile returns src.Dockerfile when set, or synthesizes one from
// src.BaseImage and src.Script when both are provided.
func EffectiveDockerfile(src v1.ImageBuildSource) string {
	if src.Dockerfile != "" {
		return src.Dockerfile
	}
	base := strings.TrimSpace(src.BaseImage)
	if base == "" || strings.TrimSpace(src.Script) == "" {
		return ""
	}
	encoded := base64.StdEncoding.EncodeToString([]byte(src.Script))
	return fmt.Sprintf("FROM %s\nUSER root\nRUN printf '%%s' '%s' | base64 -d | sh -eu\n", base, encoded)
}

// CleanPath returns p relative to the repository root, or an error when p is
// absolute or leaves the root. An empty p is the root.
func CleanPath(p string) (string, error) {
	if p == "" {
		return ".", nil
	}
	if path.IsAbs(p) {
		return "", fmt.Errorf("path %q must be relative to the repository", p)
	}
	c := path.Clean(p)
	if c == ".." || strings.HasPrefix(c, "../") {
		return "", fmt.Errorf("path %q leaves the repository", p)
	}
	return c, nil
}

// layout returns the build context and the Dockerfile path inside the build
// container. An inline Dockerfile or synthesized baseImage+script wins over
// the one in the repository/archive, and without a repo/archive the context is empty.
func layout(src v1.ImageBuildSource) (contextDir, dockerfilePath string, err error) {
	if base := strings.TrimSpace(src.BaseImage); base != "" {
		if hasControlOrSpace(base) || strings.HasPrefix(base, "-") || strings.ContainsAny(base, `"'#$\`) {
			return "", "", fmt.Errorf("baseImage %q contains invalid characters", src.BaseImage)
		}
		if strings.TrimSpace(src.Script) == "" {
			return "", "", fmt.Errorf("source.script is required when source.baseImage is set")
		}
	}
	if strings.TrimSpace(src.Script) != "" && src.Dockerfile == "" && strings.TrimSpace(src.BaseImage) == "" {
		return "", "", fmt.Errorf("source.baseImage is required when source.script is set")
	}
	inline := path.Join(dockerfileMount, DockerfileName)
	inlineDF := EffectiveDockerfile(src)

	var ctxPath, dfPath string
	hasExternalCtx := false
	switch {
	case src.Git != nil:
		hasExternalCtx = true
		ctxPath = src.Git.ContextPath
		dfPath = src.Git.DockerfilePath
	case src.Archive != nil:
		hasExternalCtx = true
		ctxPath = src.Archive.ContextPath
		dfPath = src.Archive.DockerfilePath
	}

	if !hasExternalCtx {
		if inlineDF == "" {
			return "", "", fmt.Errorf("a git repository, an archive, a Dockerfile, or baseImage with script is required")
		}
		return workspaceSrc, inline, nil
	}
	ctx, err := CleanPath(ctxPath)
	if err != nil {
		return "", "", fmt.Errorf("contextPath: %w", err)
	}
	contextDir = path.Join(workspaceSrc, ctx)
	if inlineDF != "" {
		return contextDir, inline, nil
	}
	df, err := CleanPath(dfPath)
	if err != nil {
		return "", "", fmt.Errorf("dockerfilePath: %w", err)
	}
	if df == "." {
		return "", "", fmt.Errorf("dockerfilePath %q is not a file", dfPath)
	}
	if name := path.Base(df); strings.HasPrefix(name, "-") || hasControlOrSpace(name) {
		return "", "", fmt.Errorf("dockerfilePath %q has an invalid file name", dfPath)
	}
	return contextDir, path.Join(workspaceSrc, df), nil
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

// ParseDigest returns the digest a builder wrote to its termination message, or
// "" when the message is not a digest.
func ParseDigest(msg string) string {
	d := strings.TrimSpace(msg)
	if digestPattern.MatchString(d) {
		return d
	}
	return ""
}

// ParseCommit returns the 40-char hex git commit SHA from clone's termination message, or "".
func ParseCommit(msg string) string {
	c := strings.TrimSpace(msg)
	if commitPattern.MatchString(c) {
		return c
	}
	return ""
}

// Labels returns the labels of the Job and the pods of an ImageBuild.
func Labels(o Options) map[string]string {
	l := map[string]string{
		naming.LabelManagedBy:       naming.ManagedBy,
		naming.LabelSourceNamespace: o.SourceNamespace,
		naming.LabelImageBuild:      o.Name,
	}
	if o.JobRole != "" {
		l[naming.LabelJobRole] = o.JobRole
	}
	if o.Platform != "" {
		l[naming.LabelPlatform] = PlatformSlug(o.Platform)
	}
	return l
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
	args := make([]string, 0, len(hosts)+len(c.AllowedCIDRs)+4)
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

func restrictedSecurityContext() *corev1.SecurityContext {
	return &corev1.SecurityContext{
		RunAsNonRoot:             new(true),
		RunAsUser:                new(int64(builderUID)),
		RunAsGroup:               new(int64(builderUID)),
		ReadOnlyRootFilesystem:   new(true),
		AllowPrivilegeEscalation: new(false),
		SeccompProfile:           &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault},
		Capabilities:             &corev1.Capabilities{Drop: []corev1.Capability{capAll}},
	}
}

// auxResources are the resources of the clone, push, and index containers.
func auxResources() corev1.ResourceRequirements {
	return corev1.ResourceRequirements{
		Requests: corev1.ResourceList{
			corev1.ResourceCPU:    resource.MustParse("50m"),
			corev1.ResourceMemory: resource.MustParse("64Mi"),
		},
		Limits: corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("1Gi")},
	}
}

func emptyDir(limit *resource.Quantity) corev1.VolumeSource {
	ed := &corev1.EmptyDirVolumeSource{}
	if limit != nil && !limit.IsZero() {
		ed.SizeLimit = new(limit.DeepCopy())
	}
	return corev1.VolumeSource{EmptyDir: ed}
}

func effectiveBuildResources(cfg Config, override *corev1.ResourceRequirements) corev1.ResourceRequirements {
	res := *cfg.Resources.DeepCopy()
	if override == nil {
		return res
	}
	if res.Requests == nil && len(override.Requests) > 0 {
		res.Requests = corev1.ResourceList{}
	}
	if res.Limits == nil && len(override.Limits) > 0 {
		res.Limits = corev1.ResourceList{}
	}
	for _, k := range []corev1.ResourceName{corev1.ResourceCPU, corev1.ResourceMemory} {
		if v, ok := override.Requests[k]; ok {
			res.Requests[k] = v.DeepCopy()
		}
		if v, ok := override.Limits[k]; ok {
			res.Limits[k] = v.DeepCopy()
		}
	}
	return res
}

// Job renders the Job that clones the repository, builds the image and pushes
// it to the registry, under the restricted Pod Security level.
func Job(o Options) (*batchv1.Job, error) {
	if err := o.Config.Validate(); err != nil {
		return nil, err
	}
	if err := ValidateWithConfig(o.Name, o.Spec, o.Config); err != nil {
		return nil, err
	}
	if strings.TrimSpace(o.PushSecretName) == "" {
		return nil, fmt.Errorf("a push Secret is required")
	}
	contextDir, dockerfilePath, err := layout(o.Spec.Source)
	if err != nil {
		return nil, err
	}
	cfg := o.Config
	registry := cfg.EffectiveRegistry(o.Spec.Destination)
	if registry == "" {
		return nil, fmt.Errorf("no image registry is configured")
	}
	refs := o.DestinationOverride
	if len(refs) == 0 {
		refs = ImageRefs(registry, cfg.RepositoryPath(o.SourceNamespace, o.Spec.Destination), o.Spec.Destination)
	}
	labels := Labels(o)
	storage := cfg.StorageLimit
	if o.Spec.StorageLimit != nil && !o.Spec.StorageLimit.IsZero() {
		storage = o.Spec.StorageLimit.DeepCopy()
	}
	tmpLimit := resource.MustParse("1Gi")
	metaLimit := resource.MustParse("1Mi")

	volumes := []corev1.Volume{
		{Name: volSrc, VolumeSource: emptyDir(&storage)},
		{Name: volWork, VolumeSource: emptyDir(&storage)},
		{Name: volOCI, VolumeSource: emptyDir(&storage)},
		{Name: volMeta, VolumeSource: emptyDir(&metaLimit)},
		{Name: volTmp, VolumeSource: emptyDir(&tmpLimit)},
		{Name: volPush, VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{
			SecretName:  o.PushSecretName,
			Items:       []corev1.KeyToPath{{Key: corev1.DockerConfigJsonKey, Path: "config.json"}},
			DefaultMode: new(int32(0o440)),
		}}},
	}

	var caMounts []corev1.VolumeMount
	if caCM := strings.TrimSpace(cfg.CustomCAConfigMapName); caCM != "" {
		volumes = append(volumes, corev1.Volume{Name: volCA, VolumeSource: corev1.VolumeSource{
			ConfigMap: &corev1.ConfigMapVolumeSource{
				LocalObjectReference: corev1.LocalObjectReference{Name: caCM},
				Optional:             new(true),
				Items:                []corev1.KeyToPath{{Key: caBundleKey, Path: caBundleKey}},
			},
		}})
		caMounts = []corev1.VolumeMount{{Name: volCA, MountPath: caBundleDir, ReadOnly: true}}
	}

	pullMounts := []corev1.VolumeMount(nil)
	if len(o.PullSecretNames) > 0 {
		sources := make([]corev1.VolumeProjection, 0, len(o.PullSecretNames))
		for i, name := range slices.Sorted(slices.Values(o.PullSecretNames)) {
			sources = append(sources, corev1.VolumeProjection{Secret: &corev1.SecretProjection{
				LocalObjectReference: corev1.LocalObjectReference{Name: name},
				// A pull Secret deleted before the pod starts must not block the build.
				Optional: new(true),
				Items: []corev1.KeyToPath{{
					Key: corev1.DockerConfigJsonKey, Path: fmt.Sprintf("%03d-%s.json", i, name),
				}},
			}})
		}
		volumes = append(volumes, corev1.Volume{Name: volPull, VolumeSource: corev1.VolumeSource{
			Projected: &corev1.ProjectedVolumeSource{Sources: sources, DefaultMode: new(int32(0o440))},
		}})
		pullMounts = []corev1.VolumeMount{{Name: volPull, MountPath: pullAuthDir, ReadOnly: true}}
	}

	var podAnnotations map[string]string
	buildMounts := []corev1.VolumeMount{
		{Name: volSrc, MountPath: workspaceSrc, ReadOnly: true},
		{Name: volWork, MountPath: workspaceWork},
		{Name: volOCI, MountPath: workspaceOCI},
		{Name: volMeta, MountPath: workspaceMeta, ReadOnly: true},
		{Name: volTmp, MountPath: tmpDir},
	}
	buildMounts = append(buildMounts, pullMounts...)
	buildMounts = append(buildMounts, caMounts...)
	if df := EffectiveDockerfile(o.Spec.Source); df != "" {
		podAnnotations = map[string]string{naming.AnnotationDockerfile: df}
		volumes = append(volumes, corev1.Volume{Name: volDockerfile, VolumeSource: corev1.VolumeSource{
			DownwardAPI: &corev1.DownwardAPIVolumeSource{Items: []corev1.DownwardAPIVolumeFile{{
				Path:     DockerfileName,
				FieldRef: &corev1.ObjectFieldSelector{FieldPath: "metadata.annotations['" + naming.AnnotationDockerfile + "']"},
			}}},
		}})
		buildMounts = append(buildMounts, corev1.VolumeMount{Name: volDockerfile, MountPath: dockerfileMount, ReadOnly: true})
	}

	buildArgs := []string{
		"build",
		"--context=" + contextDir,
		"--dockerfile=" + dockerfilePath,
		"--oci-layout=" + workspaceOCI,
		"--workdir=" + workspaceWork,
		"--meta-dir=" + workspaceMeta,
	}
	if len(pullMounts) > 0 {
		buildArgs = append(buildArgs, "--auth-dir="+pullAuthDir)
	}
	if cfg.CacheClaimName != "" {
		volumes = append(volumes, corev1.Volume{Name: volCache, VolumeSource: corev1.VolumeSource{
			PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: cfg.CacheClaimName},
		}})
		buildMounts = append(buildMounts, corev1.VolumeMount{Name: volCache, MountPath: workspaceCache})
		buildArgs = append(buildArgs, "--cache-dir="+workspaceCache)
		if cfg.CacheMaxBytes > 0 {
			buildArgs = append(buildArgs, "--cache-max-bytes="+strconv.FormatInt(cfg.CacheMaxBytes, 10))
		}
	}

	buildArgs, volumes, buildMounts = appendBuildOptions(o.Spec.Build, buildArgs, volumes, buildMounts)

	targetPlatform := effectiveTargetPlatform(o)
	if targetPlatform != "" {
		buildArgs = append(buildArgs, "--platform="+targetPlatform)
	}
	for _, prefix := range cfg.AllowedBaseImagePrefixes {
		if p := strings.TrimSpace(prefix); p != "" {
			buildArgs = append(buildArgs, "--allowed-base-image-prefix="+p)
		}
	}
	var cacheRef string
	cacheRef, buildArgs = appendRemoteCacheArgs(o, cfg, targetPlatform, buildArgs)

	buildArgs = append(buildArgs, cfg.registryArgs()...)
	buildArgs = append(buildArgs, cfg.networkArgs(true)...)

	image := cfg.EffectiveExecutorImage()
	tmpEnv := []corev1.EnvVar{
		{Name: "TMPDIR", Value: tmpDir},
		{Name: "HOME", Value: tmpDir},
	}
	var inits []corev1.Container
	cloneContainer, gitAuthVol := renderSourceInitContainer(o.Spec.Source, image, tmpEnv, caMounts, cfg)
	if cloneContainer != nil {
		if gitAuthVol != nil {
			volumes = append(volumes, *gitAuthVol)
		}
		inits = append(inits, *cloneContainer)
	}
	inits = append(inits, corev1.Container{
		Name:  ContainerBuild,
		Image: image,
		Args:  buildArgs,
		Env: append([]corev1.EnvVar{
			{Name: "PROOT_TMP_DIR", Value: tmpDir},
		}, tmpEnv...),
		VolumeMounts:             buildMounts,
		Resources:                effectiveBuildResources(cfg, o.Spec.Resources),
		SecurityContext:          restrictedSecurityContext(),
		TerminationMessagePolicy: corev1.TerminationMessageFallbackToLogsOnError,
	})

	pushArgs := []string{"push", "--oci-layout=" + workspaceOCI}
	for _, ref := range refs {
		pushArgs = append(pushArgs, "--destination="+ref)
	}
	pushArgs = append(pushArgs, "--termination-log="+terminationLog)
	if cacheRef != "" {
		pushArgs = append(pushArgs, "--cache-to="+cacheRef)
	}
	if len(pullMounts) > 0 {
		pushArgs = append(pushArgs, "--pull-auth-dir="+pullAuthDir)
	}
	pushArgs = append(pushArgs, "--auth-dir="+pushAuthDir)
	pushArgs = append(pushArgs, cfg.registryArgs()...)
	pushArgs = append(pushArgs, cfg.networkArgs(true)...)
	pushMounts := make([]corev1.VolumeMount, 0, 3+len(pullMounts)+len(caMounts))
	pushMounts = append(pushMounts,
		corev1.VolumeMount{Name: volOCI, MountPath: workspaceOCI, ReadOnly: true},
		corev1.VolumeMount{Name: volTmp, MountPath: tmpDir},
	)
	pushMounts = append(pushMounts, pullMounts...)
	pushMounts = append(pushMounts, caMounts...)
	pushMounts = append(pushMounts, corev1.VolumeMount{Name: volPush, MountPath: pushAuthDir, ReadOnly: true})
	push := corev1.Container{
		Name:                     ContainerPush,
		Image:                    image,
		Args:                     pushArgs,
		Env:                      tmpEnv,
		VolumeMounts:             pushMounts,
		Resources:                auxResources(),
		SecurityContext:          restrictedSecurityContext(),
		TerminationMessagePolicy: corev1.TerminationMessageFallbackToLogsOnError,
	}

	var runtimeClassName *string
	if cfg.RuntimeClassName != "" {
		runtimeClassName = new(cfg.RuntimeClassName)
	}
	var ttl *int32
	if cfg.JobTTL > 0 {
		secs := max(int32((cfg.JobTTL+time.Second-1)/time.Second), int32(1))
		ttl = new(secs)
	}
	timeout := Timeout
	if o.Spec.Timeout != nil && o.Spec.Timeout.Duration > 0 {
		timeout = o.Spec.Timeout.Duration
	}
	deadlineSecs := max(int64((timeout+time.Second-1)/time.Second), int64(1))
	nodeSelector := platformNodeSelector(cfg.NodeSelector, targetPlatform)
	jobName := o.JobName
	if jobName == "" {
		jobName = o.Name
	}

	return &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{Name: jobName, Namespace: o.Namespace(), Labels: labels},
		Spec: batchv1.JobSpec{
			BackoffLimit:            new(int32(0)),
			ActiveDeadlineSeconds:   new(deadlineSecs),
			TTLSecondsAfterFinished: ttl,
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: labels, Annotations: podAnnotations},
				Spec: corev1.PodSpec{
					RestartPolicy:                corev1.RestartPolicyNever,
					RuntimeClassName:             runtimeClassName,
					NodeSelector:                 nodeSelector,
					Tolerations:                  slices.Clone(cfg.Tolerations),
					AutomountServiceAccountToken: new(false),
					EnableServiceLinks:           new(false),
					SecurityContext: &corev1.PodSecurityContext{
						RunAsNonRoot:   new(true),
						FSGroup:        new(int64(builderUID)),
						SeccompProfile: &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault},
					},
					InitContainers: inits,
					Containers:     []corev1.Container{push},
					Volumes:        volumes,
				},
			},
		},
	}, nil
}

func effectiveTargetPlatform(o Options) string {
	if p := strings.TrimSpace(o.Platform); p != "" {
		return p
	}
	if len(o.Spec.Platforms) == 1 {
		return string(o.Spec.Platforms[0])
	}
	return ""
}

func appendBuildOptions(
	b *v1.ImageBuildOptions,
	buildArgs []string,
	volumes []corev1.Volume,
	buildMounts []corev1.VolumeMount,
) ([]string, []corev1.Volume, []corev1.VolumeMount) {
	if b == nil {
		return buildArgs, volumes, buildMounts
	}
	for _, k := range slices.Sorted(maps.Keys(b.Args)) {
		buildArgs = append(buildArgs, "--build-arg="+k+"="+b.Args[k])
	}
	if t := strings.TrimSpace(b.Target); t != "" {
		buildArgs = append(buildArgs, "--target="+t)
	}
	for _, k := range slices.Sorted(maps.Keys(b.Labels)) {
		buildArgs = append(buildArgs, "--label="+k+"="+b.Labels[k])
	}
	for _, k := range slices.Sorted(maps.Keys(b.Annotations)) {
		buildArgs = append(buildArgs, "--annotation="+k+"="+b.Annotations[k])
	}
	if len(b.Secrets) > 0 {
		projections := make([]corev1.VolumeProjection, 0, len(b.Secrets))
		for _, sec := range b.Secrets {
			key := strings.TrimSpace(sec.Key)
			if key == "" {
				key = sec.ID
			}
			projections = append(projections, corev1.VolumeProjection{Secret: &corev1.SecretProjection{
				LocalObjectReference: corev1.LocalObjectReference{Name: sec.SecretName},
				Items:                []corev1.KeyToPath{{Key: key, Path: sec.ID}},
			}})
			buildArgs = append(buildArgs, "--secret="+sec.ID+"="+buildSecretsDir+"/"+sec.ID)
		}
		volumes = append(volumes, corev1.Volume{Name: volBuildSecrets, VolumeSource: corev1.VolumeSource{
			Projected: &corev1.ProjectedVolumeSource{Sources: projections, DefaultMode: new(int32(0o440))},
		}})
		buildMounts = append(buildMounts, corev1.VolumeMount{
			Name: volBuildSecrets, MountPath: buildSecretsDir, ReadOnly: true,
		})
	}
	return buildArgs, volumes, buildMounts
}

func appendRemoteCacheArgs(o Options, cfg Config, targetPlatform string, buildArgs []string) (string, []string) {
	if o.Spec.Cache == nil || !o.Spec.Cache.Enabled {
		return "", buildArgs
	}
	cacheTag := strings.TrimSpace(o.Spec.Cache.Tag)
	if cacheTag == "" {
		cacheTag = DefaultCacheTag
	}
	if targetPlatform != "" && len(o.Spec.Platforms) > 1 {
		cacheTag = cacheTag + "-" + PlatformSlug(targetPlatform)
	}
	cacheRef := cfg.RepositoryRef(o.SourceNamespace, o.Spec.Destination) + ":" + cacheTag
	buildArgs = append(buildArgs, "--cache-from="+cacheRef, "--write-cache-metadata=true")
	for _, extra := range o.Spec.Cache.ExtraSources {
		if e := strings.TrimSpace(extra); e != "" {
			buildArgs = append(buildArgs, "--cache-from="+e)
		}
	}
	return cacheRef, buildArgs
}

func renderSourceInitContainer(
	src v1.ImageBuildSource,
	image string,
	tmpEnv []corev1.EnvVar,
	caMounts []corev1.VolumeMount,
	cfg Config,
) (*corev1.Container, *corev1.Volume) {
	mounts := []corev1.VolumeMount{
		{Name: volSrc, MountPath: workspaceSrc},
		{Name: volMeta, MountPath: workspaceMeta},
		{Name: volTmp, MountPath: tmpDir},
	}
	mounts = append(mounts, caMounts...)
	var authVol *corev1.Volume

	if g := src.Git; g != nil {
		revision := g.Revision
		if revision == "" {
			revision = "HEAD"
		}
		args := []string{
			"clone",
			"--url=" + g.URL,
			"--revision=" + revision,
			"--dest=" + workspaceSrc,
			"--meta-dir=" + workspaceMeta,
			"--termination-log=" + terminationLog,
		}
		if g.Depth != nil {
			args = append(args, "--depth="+strconv.Itoa(int(*g.Depth)))
		}
		if g.Submodules {
			args = append(args, "--submodules=true")
		}
		if ref := strings.TrimSpace(g.CredentialsSecretRef); ref != "" {
			authVol = sourceAuthVolume(ref)
			mounts = append(mounts, corev1.VolumeMount{Name: volGitAuth, MountPath: gitAuthDir, ReadOnly: true})
			args = append(args, "--auth-dir="+gitAuthDir)
		}
		args = append(args, cfg.networkArgs(false)...)
		return &corev1.Container{
			Name:                     ContainerClone,
			Image:                    image,
			Args:                     args,
			Env:                      tmpEnv,
			VolumeMounts:             mounts,
			Resources:                auxResources(),
			SecurityContext:          restrictedSecurityContext(),
			TerminationMessagePolicy: corev1.TerminationMessageFallbackToLogsOnError,
		}, authVol
	}

	if a := src.Archive; a != nil {
		args := []string{
			"fetch-archive",
			"--url=" + a.URL,
			"--sha256=" + strings.ToLower(strings.TrimSpace(a.SHA256)),
			"--dest=" + workspaceSrc,
			"--meta-dir=" + workspaceMeta,
		}
		if a.StripComponents > 0 {
			args = append(args, "--strip-components="+strconv.Itoa(int(a.StripComponents)))
		}
		if ref := strings.TrimSpace(a.CredentialsSecretRef); ref != "" {
			authVol = sourceAuthVolume(ref)
			mounts = append(mounts, corev1.VolumeMount{Name: volGitAuth, MountPath: gitAuthDir, ReadOnly: true})
			args = append(args, "--auth-dir="+gitAuthDir)
		}
		args = append(args, cfg.networkArgs(false)...)
		return &corev1.Container{
			Name:                     ContainerClone,
			Image:                    image,
			Args:                     args,
			Env:                      tmpEnv,
			VolumeMounts:             mounts,
			Resources:                auxResources(),
			SecurityContext:          restrictedSecurityContext(),
			TerminationMessagePolicy: corev1.TerminationMessageFallbackToLogsOnError,
		}, authVol
	}

	return nil, nil
}

// sourceAuthVolume mounts only whitelisted credential keys from a source Secret
// (username, password, token) into the clone container. Each key uses its own
// optional SecretProjection so missing optional keys (e.g. password when only
// token is set) do not suppress the remaining keys.
func sourceAuthVolume(secretName string) *corev1.Volume {
	keys := []string{"username", "password", "token"}
	sources := make([]corev1.VolumeProjection, 0, len(keys))
	for _, k := range keys {
		sources = append(sources, corev1.VolumeProjection{
			Secret: &corev1.SecretProjection{
				LocalObjectReference: corev1.LocalObjectReference{Name: secretName},
				Optional:             new(true),
				Items:                []corev1.KeyToPath{{Key: k, Path: k}},
			},
		})
	}
	return &corev1.Volume{
		Name: volGitAuth,
		VolumeSource: corev1.VolumeSource{
			Projected: &corev1.ProjectedVolumeSource{
				DefaultMode: new(int32(0o440)),
				Sources:     sources,
			},
		},
	}
}

func platformNodeSelector(base map[string]string, platform string) map[string]string {
	out := maps.Clone(base)
	p := strings.TrimSpace(platform)
	if p == "" {
		return out
	}
	parts := strings.Split(p, "/")
	if len(parts) < 2 {
		return out
	}
	if out == nil {
		out = map[string]string{}
	}
	out["kubernetes.io/os"] = parts[0]
	out["kubernetes.io/arch"] = parts[1]
	return out
}

// ExitMessage describes a non-zero exit of a build pod container.
func ExitMessage(container string, code int32) string {
	return "the " + container + " container exited with code " + strconv.Itoa(int(code))
}
