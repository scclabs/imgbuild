// Package imagebuild renders the Job that builds and pushes an ImageBuild. It
// does no I/O, so the rendering can be tested on its own.
//
// The Job runs three containers with separate privileges:
//
//   - clone (init): fetches the Git context; mounts no registry credentials.
//   - build (init): runs the Dockerfile, including untrusted RUN steps, and
//     writes an OCI image layout; mounts only the read-only pull credentials.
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
	// DefaultJobTTL keeps a finished Job, so the logs of a failed build can be read.
	DefaultJobTTL = time.Hour
	// MaxInlineDockerfileBytes bounds an inline or synthesized Dockerfile, which
	// travels as a pod annotation (the API server caps annotations at 256 KiB).
	MaxInlineDockerfileBytes = 200 * 1024

	// PodSecurityLevel is the Pod Security Standard enforced in build namespaces.
	PodSecurityLevel = "restricted"

	// ContainerClone, ContainerBuild and ContainerPush name the build pod containers.
	ContainerClone = "clone"
	ContainerBuild = "build"
	ContainerPush  = "push"

	workspaceSrc    = "/workspace/src"
	workspaceWork   = "/workspace/work"
	workspaceOCI    = "/workspace/oci"
	workspaceCache  = "/workspace/cache"
	dockerfileMount = "/workspace/dockerfile"
	pullAuthDir     = "/var/run/imgbuild/pull"
	pushAuthDir     = "/var/run/imgbuild/push"
	tmpDir          = "/tmp"
	terminationLog  = "/dev/termination-log"
	// builderUID runs every container of the build pod.
	builderUID = 1000

	volSrc        = "src"
	volWork       = "work"
	volOCI        = "oci"
	volTmp        = "tmp"
	volCache      = "cache"
	volDockerfile = "dockerfile"
	volPull       = "pull-auth"
	volPush       = "push-auth"

	capAll corev1.Capability = "ALL"
)

var (
	digestPattern = regexp.MustCompile(`^sha256:[a-f0-9]{64}$`)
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
	// NodeSelector constrains the nodes build pods run on.
	NodeSelector map[string]string
	// Tolerations of the build pods.
	Tolerations []corev1.Toleration
	// Resources of the build container.
	Resources corev1.ResourceRequirements
	// StorageLimit is the size limit of each scratch volume (source, rootfs, OCI layout).
	StorageLimit resource.Quantity
	// JobTTL is how long a finished Job is kept. Successful Jobs are deleted by
	// the operator right away; the TTL keeps failed ones around for their logs.
	JobTTL time.Duration
	// CacheClaimName optionally names a PersistentVolumeClaim in each build
	// namespace that caches pulled base image layers across builds.
	CacheClaimName string
}

// EffectiveExecutorImage returns ExecutorImage, or DefaultExecutorImage when it is empty.
func (c Config) EffectiveExecutorImage() string {
	if img := strings.TrimSpace(c.ExecutorImage); img != "" {
		return img
	}
	return DefaultExecutorImage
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
	if c.CacheClaimName != "" {
		if errs := validation.IsDNS1123Subdomain(c.CacheClaimName); len(errs) > 0 {
			return fmt.Errorf("cache claim name %q is invalid: %s", c.CacheClaimName, strings.Join(errs, "; "))
		}
	}
	if c.JobTTL < 0 {
		return fmt.Errorf("job TTL %s must not be negative", c.JobTTL)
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

func validateGitURL(raw string) error {
	if raw == "" {
		return fmt.Errorf("git.url is required")
	}
	if hasControlOrSpace(raw) {
		return fmt.Errorf("git.url %q must not contain whitespace or control characters", raw)
	}
	u, err := url.Parse(raw)
	if err != nil {
		return fmt.Errorf("git.url %q is invalid: %w", raw, err)
	}
	if u.Scheme != "https" {
		return fmt.Errorf("git.url %q must use https", raw)
	}
	if u.User != nil {
		return fmt.Errorf("git.url must not embed credentials")
	}
	host := netguard.NormalizeHost(u.Hostname())
	if host == "" {
		return fmt.Errorf("git.url %q must include a host", raw)
	}
	// Cluster-internal names are not rejected here: the clone container blocks
	// private addresses at dial time unless the operator allows the host.
	if netguard.IsBlockedHostname(host) {
		return fmt.Errorf("git.url host %q is not allowed", host)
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

// Options describes one ImageBuild.
type Options struct {
	// Name is the ImageBuild name, which the Job shares.
	Name string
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
	if errs := validation.IsDNS1123Label(name); len(errs) > 0 {
		return fmt.Errorf("name %q is not a DNS label: %s", name, strings.Join(errs, "; "))
	}
	if reg := normalizeRegistry(spec.Destination.Registry); reg != "" {
		if !isValidRegistryRef(reg) {
			return fmt.Errorf("destination registry %q is not a domain with an optional path", spec.Destination.Registry)
		}
		if netguard.IsBlockedHostname(registryHost(reg)) {
			return fmt.Errorf("destination registry host %q is not allowed", registryHost(reg))
		}
	}
	if ref := strings.TrimSpace(spec.Destination.CredentialsSecretRef); ref != "" {
		if errs := validation.IsDNS1123Subdomain(ref); len(errs) > 0 {
			return fmt.Errorf("credentialsSecretRef %q is not a valid Secret name: %s", ref, strings.Join(errs, "; "))
		}
	}
	if len(spec.Destination.Repository) > 200 || !repoPattern.MatchString(spec.Destination.Repository) {
		return fmt.Errorf("destination repository %q is invalid", spec.Destination.Repository)
	}
	if len(spec.Destination.Tags) == 0 {
		return fmt.Errorf("at least one destination tag is required")
	}
	for _, t := range spec.Destination.Tags {
		if !tagPattern.MatchString(string(t)) {
			return fmt.Errorf("destination tag %q is invalid", t)
		}
	}
	if spec.Source.Git != nil {
		if err := validateGitURL(spec.Source.Git.URL); err != nil {
			return err
		}
		if err := validateGitRevision(spec.Source.Git.Revision); err != nil {
			return err
		}
	}
	if _, _, err := layout(spec.Source); err != nil {
		return err
	}
	if df := EffectiveDockerfile(spec.Source); len(df) > MaxInlineDockerfileBytes {
		return fmt.Errorf("the inline Dockerfile is %d bytes, more than %d", len(df), MaxInlineDockerfileBytes)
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
// the one in the repository, and without a repository the context is empty.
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
	if src.Git == nil {
		if inlineDF == "" {
			return "", "", fmt.Errorf("a git repository, a Dockerfile, or baseImage with script is required")
		}
		return workspaceSrc, inline, nil
	}
	ctx, err := CleanPath(src.Git.ContextPath)
	if err != nil {
		return "", "", fmt.Errorf("contextPath: %w", err)
	}
	contextDir = path.Join(workspaceSrc, ctx)
	if inlineDF != "" {
		return contextDir, inline, nil
	}
	df, err := CleanPath(src.Git.DockerfilePath)
	if err != nil {
		return "", "", fmt.Errorf("dockerfilePath: %w", err)
	}
	if df == "." {
		return "", "", fmt.Errorf("dockerfilePath %q is not a file", src.Git.DockerfilePath)
	}
	if name := path.Base(df); strings.HasPrefix(name, "-") || hasControlOrSpace(name) {
		return "", "", fmt.Errorf("dockerfilePath %q has an invalid file name", src.Git.DockerfilePath)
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

// Labels returns the labels of the Job and the pods of an ImageBuild.
func Labels(o Options) map[string]string {
	return map[string]string{
		naming.LabelManagedBy:       naming.ManagedBy,
		naming.LabelSourceNamespace: o.SourceNamespace,
		naming.LabelImageBuild:      o.Name,
	}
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
	args := make([]string, 0, len(hosts)+len(c.AllowedCIDRs))
	for _, h := range slices.Sorted(maps.Keys(hosts)) {
		args = append(args, "--allow-host="+h)
	}
	for _, cidr := range c.AllowedCIDRs {
		args = append(args, "--allow-cidr="+strings.TrimSpace(cidr))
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

// auxResources are the resources of the clone and push containers.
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

// Job renders the Job that clones the repository, builds the image and pushes
// it to the registry, under the restricted Pod Security level.
func Job(o Options) (*batchv1.Job, error) {
	if err := o.Config.Validate(); err != nil {
		return nil, err
	}
	if err := Validate(o.Name, o.Spec); err != nil {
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
	refs := ImageRefs(registry, cfg.RepositoryPath(o.SourceNamespace, o.Spec.Destination), o.Spec.Destination)
	labels := Labels(o)
	storage := cfg.StorageLimit
	tmpLimit := resource.MustParse("1Gi")

	volumes := []corev1.Volume{
		{Name: volSrc, VolumeSource: emptyDir(&storage)},
		{Name: volWork, VolumeSource: emptyDir(&storage)},
		{Name: volOCI, VolumeSource: emptyDir(&storage)},
		{Name: volTmp, VolumeSource: emptyDir(&tmpLimit)},
		{Name: volPush, VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{
			SecretName:  o.PushSecretName,
			Items:       []corev1.KeyToPath{{Key: corev1.DockerConfigJsonKey, Path: "config.json"}},
			DefaultMode: new(int32(0o440)),
		}}},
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
		{Name: volTmp, MountPath: tmpDir},
	}
	buildMounts = append(buildMounts, pullMounts...)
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
	}
	buildArgs = append(buildArgs, cfg.registryArgs()...)
	buildArgs = append(buildArgs, cfg.networkArgs(true)...)

	image := cfg.EffectiveExecutorImage()
	tmpEnv := []corev1.EnvVar{
		{Name: "TMPDIR", Value: tmpDir},
		{Name: "HOME", Value: tmpDir},
	}
	var inits []corev1.Container
	if g := o.Spec.Source.Git; g != nil {
		revision := g.Revision
		if revision == "" {
			revision = "HEAD"
		}
		cloneArgs := append([]string{"clone", "--url=" + g.URL, "--revision=" + revision, "--dest=" + workspaceSrc},
			cfg.networkArgs(false)...)
		inits = append(inits, corev1.Container{
			Name:  ContainerClone,
			Image: image,
			Args:  cloneArgs,
			Env:   tmpEnv,
			VolumeMounts: []corev1.VolumeMount{
				{Name: volSrc, MountPath: workspaceSrc},
				{Name: volTmp, MountPath: tmpDir},
			},
			Resources:                auxResources(),
			SecurityContext:          restrictedSecurityContext(),
			TerminationMessagePolicy: corev1.TerminationMessageFallbackToLogsOnError,
		})
	}
	inits = append(inits, corev1.Container{
		Name:  ContainerBuild,
		Image: image,
		Args:  buildArgs,
		Env: append([]corev1.EnvVar{
			{Name: "PROOT_TMP_DIR", Value: tmpDir},
		}, tmpEnv...),
		VolumeMounts:             buildMounts,
		Resources:                *cfg.Resources.DeepCopy(),
		SecurityContext:          restrictedSecurityContext(),
		TerminationMessagePolicy: corev1.TerminationMessageFallbackToLogsOnError,
	})

	pushArgs := []string{"push", "--oci-layout=" + workspaceOCI}
	for _, ref := range refs {
		pushArgs = append(pushArgs, "--destination="+ref)
	}
	pushArgs = append(pushArgs, "--termination-log="+terminationLog)
	if len(pullMounts) > 0 {
		pushArgs = append(pushArgs, "--pull-auth-dir="+pullAuthDir)
	}
	pushArgs = append(pushArgs, "--auth-dir="+pushAuthDir)
	pushArgs = append(pushArgs, cfg.registryArgs()...)
	pushArgs = append(pushArgs, cfg.networkArgs(true)...)
	pushMounts := make([]corev1.VolumeMount, 0, 3+len(pullMounts))
	pushMounts = append(pushMounts,
		corev1.VolumeMount{Name: volOCI, MountPath: workspaceOCI, ReadOnly: true},
		corev1.VolumeMount{Name: volTmp, MountPath: tmpDir},
	)
	pushMounts = append(pushMounts, pullMounts...)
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
		ttl = new(int32(cfg.JobTTL / time.Second))
	}

	return &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{Name: o.Name, Namespace: o.Namespace(), Labels: labels},
		Spec: batchv1.JobSpec{
			BackoffLimit:            new(int32(0)),
			ActiveDeadlineSeconds:   new(int64(Timeout / time.Second)),
			TTLSecondsAfterFinished: ttl,
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: labels, Annotations: podAnnotations},
				Spec: corev1.PodSpec{
					RestartPolicy:                corev1.RestartPolicyNever,
					RuntimeClassName:             runtimeClassName,
					NodeSelector:                 maps.Clone(cfg.NodeSelector),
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

// ExitMessage describes a non-zero exit of a build pod container.
func ExitMessage(container string, code int32) string {
	return "the " + container + " container exited with code " + strconv.Itoa(int(code))
}
