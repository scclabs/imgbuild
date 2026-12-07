// Package imagebuild renders the Job that builds and pushes an ImageBuild. It
// does no I/O, so the rendering can be tested on its own.
package imagebuild

import (
	"encoding/base64"
	"fmt"
	"maps"
	"net/netip"
	"net/url"
	"path"
	"regexp"
	"slices"
	"strings"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/validation"

	v1 "github.com/scclabs/imgbuild/api/v1alpha1"
	"github.com/scclabs/imgbuild/pkg/naming"
)

// BuilderMode selects how ImageBuild Jobs build and push OCI images.
type BuilderMode string

const (
	// BuilderModeUserspace runs zero-privilege userspace Dockerfile builds with imgbuild-executor.
	BuilderModeUserspace BuilderMode = "userspace"
	// BuilderModeBuildKit runs Rootless BuildKit builds (requires baseline PSS and Localhost seccomp).
	BuilderModeBuildKit BuilderMode = "buildkit"

	// DefaultUserspaceBuilderImage is the default executor image for userspace mode.
	DefaultUserspaceBuilderImage = "ghcr.io/scclabs/imgbuild-executor:latest"
	// DefaultBuildKitBuilderImage is the default builder image for buildkit mode.
	DefaultBuildKitBuilderImage = "moby/buildkit:v0.34.1-rootless"
)

const (
	// DockerfileKey is the key of the inline Dockerfile in its ConfigMap.
	DockerfileKey = "Dockerfile"
	// Timeout bounds one build, clone and push included.
	Timeout = time.Hour

	workspaceSrc    = "/workspace/src"
	workspaceWork   = "/workspace/work"
	dockerfileMount = "/workspace/dockerfile"
	dockerConfigDir = "/var/run/imgbuild/docker"
	tmpDir          = "/tmp"
	terminationLog  = "/dev/termination-log"
	// builderUID runs the build container and the git clone init container.
	builderUID   = 1000
	metadataFile = "/tmp/metadata.json"
	// buildkitdConfigFile is where the build script writes the BuildKit config.
	buildkitdConfigFile = "/tmp/buildkitd.toml"

	volSrc        = "src"
	volWork       = "work"
	volTmp        = "tmp"
	volDockerfile = "dockerfile"
	volRegistry   = "registry"

	builderContainerName = "build"

	capAll corev1.Capability = "ALL"
)

// cloneScript fetches the revision into the working directory. The URL and the
// revision come from the environment, and "--" prevents option injection.
const cloneScript = `set -eu
git init -q /workspace/src
cd /workspace/src
git fetch -q --depth 1 --no-recurse-submodules -- "$GIT_URL" "$GIT_REVISION"
git checkout -q FETCH_HEAD`

// buildScript writes the BuildKit config when there is one, runs buildctl with
// the arguments that follow it, then writes the digest of the pushed image to the termination message.
const buildScript = `set -u
if [ -n "${BUILDKITD_CONFIG:-}" ]; then
  printf '%s\n' "$BUILDKITD_CONFIG" > ` + buildkitdConfigFile + `
fi
buildctl-daemonless.sh "$@" --metadata-file=` + metadataFile + `
status=$?
if [ "$status" -eq 0 ]; then
  sed -n 's/.*"containerimage.digest": *"\([^"]*\)".*/\1/p' ` + metadataFile + ` > /dev/termination-log
fi
exit "$status"`

var (
	digestPattern = regexp.MustCompile(`^sha256:[a-f0-9]{64}$`)
	// registryHostPattern is a registry domain with an optional port.
	registryHostPattern = regexp.MustCompile(`^[a-z0-9]([a-z0-9.-]*[a-z0-9])?(:[0-9]{1,5})?$`)
	// mirrorPattern is a mirror: a domain with an optional port and an optional path.
	mirrorPattern = regexp.MustCompile(`^[a-z0-9]([a-z0-9.-]*[a-z0-9])?(:[0-9]{1,5})?(/[A-Za-z0-9._~-]+)*$`)
	// repoPattern matches OCI repository paths.
	repoPattern = regexp.MustCompile(`^[a-z0-9]+([._-][a-z0-9]+)*(/[a-z0-9]+([._-][a-z0-9]+)*)*$`)
	// tagPattern matches OCI image tags.
	tagPattern = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.-]{0,127}$`)
)

// DefaultSeccompProfile is the Localhost seccomp profile of the build pods,
// relative to the seccomp directory of the kubelet. The Security Profiles
// Operator installs the SeccompProfile named imagebuild there.
const DefaultSeccompProfile = "operator/imgbuild.json"

// Config is the platform configuration a build needs.
type Config struct {
	// BuilderMode selects the build execution backend: "userspace" (default) or "buildkit".
	BuilderMode BuilderMode
	// BuilderImage overrides the builder image with its tag. Empty uses the
	// default image for EffectiveBuilderMode().
	BuilderImage string
	// GitImage clones the build context. It needs git and sh.
	GitImage string
	// RuntimeClassName optionally sets PodSpec.RuntimeClassName on build Pods
	// (for example "gvisor" or "kata").
	RuntimeClassName string
	// Registry is the domain of the registry the image is pushed to.
	Registry string
	// RegistryProjectPrefix is prepended to the build namespace when forming the
	// default Harbor project name; empty means the project is the namespace name.
	// Ignored when ImageBuild.spec.destination.registry overrides the default registry.
	RegistryProjectPrefix string
	// RegistryInsecure pushes over plain HTTP.
	RegistryInsecure bool
	// SeccompProfile is used in buildkit mode as the Localhost seccomp profile
	// of the build pods, relative to the seccomp directory of the kubelet.
	// Empty means DefaultSeccompProfile (or RuntimeDefault when RuntimeClassName is set).
	SeccompProfile string
	// RegistryMirrors maps a registry domain to the mirror builds pull base
	// images from, for example "docker.io" to "mirror.example.com/docker.io".
	// Pushes are not affected.
	RegistryMirrors map[string]string
	// ExcludeNodes are the names of the nodes the build pods must not run on.
	ExcludeNodes []string
}

// EffectiveBuilderMode returns the configured builder mode, defaulting empty to BuilderModeUserspace.
func (c Config) EffectiveBuilderMode() BuilderMode {
	if c.BuilderMode == "" {
		return BuilderModeUserspace
	}
	return c.BuilderMode
}

// EffectiveBuilderImage returns BuilderImage when set, or the default image for EffectiveBuilderMode().
func (c Config) EffectiveBuilderImage() string {
	if img := strings.TrimSpace(c.BuilderImage); img != "" {
		return img
	}
	if c.EffectiveBuilderMode() == BuilderModeBuildKit {
		return DefaultBuildKitBuilderImage
	}
	return DefaultUserspaceBuilderImage
}

// PodSecurityLevel returns the Pod Security Standard enforce level required by
// EffectiveBuilderMode(): "restricted" for userspace, "baseline" for buildkit.
func (c Config) PodSecurityLevel() string {
	if c.EffectiveBuilderMode() == BuilderModeBuildKit {
		return "baseline"
	}
	return "restricted"
}

// Validate reports whether the configuration can be rendered into a build.
func (c Config) Validate() error {
	switch c.BuilderMode {
	case "", BuilderModeUserspace, BuilderModeBuildKit:
	default:
		return fmt.Errorf("builderMode %q must be %q or %q",
			c.BuilderMode, BuilderModeUserspace, BuilderModeBuildKit)
	}
	if c.RuntimeClassName != "" {
		if errs := validation.IsDNS1123Subdomain(c.RuntimeClassName); len(errs) > 0 {
			return fmt.Errorf("runtimeClassName %q is invalid: %s",
				c.RuntimeClassName, strings.Join(errs, "; "))
		}
	}
	if reg := strings.TrimRight(strings.TrimSpace(c.Registry), "/"); reg != "" {
		if !isValidRegistryRef(reg) {
			return fmt.Errorf("registry %q is not a domain with an optional path", c.Registry)
		}
	}
	for host, mirror := range c.RegistryMirrors {
		if !registryHostPattern.MatchString(host) {
			return fmt.Errorf("registry mirror %q: %q is not a registry domain", host, host)
		}
		if !isValidRegistryRef(mirror) {
			return fmt.Errorf("registry mirror %q: %q is not a domain with an optional path", host, mirror)
		}
	}
	return nil
}

// EffectiveRegistry returns the normalized destination registry for a build,
// preferring dest.Registry when non-empty over c.Registry.
func (c Config) EffectiveRegistry(dest v1.ImageBuildDestination) string {
	if reg := strings.TrimRight(strings.TrimSpace(dest.Registry), "/"); reg != "" {
		return reg
	}
	return strings.TrimRight(strings.TrimSpace(c.Registry), "/")
}

func isValidRegistryRef(ref string) bool {
	if !mirrorPattern.MatchString(ref) {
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
		c := s[i]
		if c <= 0x20 || c == 0x7f {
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
	host := strings.ToLower(strings.TrimSuffix(u.Hostname(), "."))
	if host == "" {
		return fmt.Errorf("git.url %q must include a host", raw)
	}
	if isBlockedHost(host) {
		return fmt.Errorf("git.url host %q is not allowed", host)
	}
	return nil
}

func isBlockedHost(host string) bool {
	if host == "localhost" || strings.HasSuffix(host, ".localhost") ||
		host == "metadata.google.internal" || host == "metadata.goog" ||
		host == "kubernetes" || host == "kubernetes.default" ||
		strings.HasSuffix(host, ".svc") || strings.HasSuffix(host, ".cluster.local") {
		return true
	}
	if addr, err := netip.ParseAddr(host); err == nil {
		addr = addr.Unmap()
		if addr.IsLoopback() || addr.IsLinkLocalUnicast() || addr.IsLinkLocalMulticast() ||
			addr.IsUnspecified() || addr.IsMulticast() {
			return true
		}
	}
	return false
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

func (c Config) seccompProfile() string {
	if c.SeccompProfile == "" {
		return DefaultSeccompProfile
	}
	return c.SeccompProfile
}

// buildkitdConfig is the buildkitd.toml that sends the pulls of the mirrored
// registries to their mirrors, or "" when there are none. The domains and
// mirrors are checked by Validate, so they need no escaping.
func (c Config) buildkitdConfig() string {
	hosts := slices.Sorted(maps.Keys(c.RegistryMirrors))
	var b strings.Builder
	for _, h := range hosts {
		fmt.Fprintf(&b, "[registry.%q]\n  mirrors = [%q]\n", h, c.RegistryMirrors[h])
	}
	return strings.TrimSuffix(b.String(), "\n")
}

// Options describes one ImageBuild.
type Options struct {
	// Name is the ImageBuild name. The Job and the Dockerfile ConfigMap share it.
	Name string
	// Namespace is the build namespace of the project.
	Namespace string
	// Project is the Project name, the value of naming.LabelProject.
	Project string
	// HarborProject is the registry project, the project namespace.
	HarborProject string
	// RegistrySecretName is the Secret in Namespace mounted as DOCKER_CONFIG.
	// When empty, naming.RegistrySecretName is used.
	RegistrySecretName string
	Spec               v1.ImageBuildSpec
	Config             Config
}

// Validate reports whether the build can run. The CRD checks the shape of the
// spec; this checks what the CRD cannot, such as paths that leave the repository,
// SSRF targets, and CLI option injection.
func Validate(name string, spec v1.ImageBuildSpec) error {
	if errs := validation.IsDNS1123Label(name); len(errs) > 0 {
		return fmt.Errorf("name %q is not a DNS label: %s", name, strings.Join(errs, "; "))
	}
	if reg := strings.TrimRight(strings.TrimSpace(spec.Destination.Registry), "/"); reg != "" {
		if !isValidRegistryRef(reg) {
			return fmt.Errorf("destination registry %q is not a domain with an optional path", spec.Destination.Registry)
		}
	}
	if ref := strings.TrimSpace(spec.Destination.CredentialsSecretRef); ref != "" {
		if errs := validation.IsDNS1123Subdomain(ref); len(errs) > 0 {
			return fmt.Errorf("credentialsSecretRef %q is not a valid Secret name: %s", ref, strings.Join(errs, "; "))
		}
	}
	if spec.Destination.Repository != "" {
		if len(spec.Destination.Repository) > 200 || !repoPattern.MatchString(spec.Destination.Repository) {
			return fmt.Errorf("destination repository %q is invalid", spec.Destination.Repository)
		}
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
	if _, _, _, err := layout(spec.Source); err != nil {
		return err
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

// layout returns the build context, the directory of the Dockerfile and the
// Dockerfile name inside the builder. An inline Dockerfile or synthesized
// baseImage+script wins over the one in the repository, and without a
// repository the context is empty.
func layout(src v1.ImageBuildSource) (contextDir, dockerfileDir, dockerfileName string, err error) {
	if base := strings.TrimSpace(src.BaseImage); base != "" {
		if hasControlOrSpace(base) || strings.HasPrefix(base, "-") || strings.ContainsAny(base, `"'#$\`) {
			return "", "", "", fmt.Errorf("baseImage %q contains invalid characters", src.BaseImage)
		}
		if strings.TrimSpace(src.Script) == "" {
			return "", "", "", fmt.Errorf("source.script is required when source.baseImage is set")
		}
	}
	if strings.TrimSpace(src.Script) != "" && src.Dockerfile == "" && strings.TrimSpace(src.BaseImage) == "" {
		return "", "", "", fmt.Errorf("source.baseImage is required when source.script is set")
	}
	inlineDF := EffectiveDockerfile(src)
	if src.Git == nil {
		if inlineDF == "" {
			return "", "", "", fmt.Errorf("a git repository, a Dockerfile, or baseImage with script is required")
		}
		return workspaceSrc, dockerfileMount, DockerfileKey, nil
	}
	ctx, err := CleanPath(src.Git.ContextPath)
	if err != nil {
		return "", "", "", fmt.Errorf("contextPath: %w", err)
	}
	contextDir = path.Join(workspaceSrc, ctx)
	if inlineDF != "" {
		return contextDir, dockerfileMount, DockerfileKey, nil
	}
	df, err := CleanPath(src.Git.DockerfilePath)
	if err != nil {
		return "", "", "", fmt.Errorf("dockerfilePath: %w", err)
	}
	if df == "." {
		return "", "", "", fmt.Errorf("dockerfilePath %q is not a file", src.Git.DockerfilePath)
	}
	dfName := path.Base(df)
	if strings.HasPrefix(dfName, "-") || hasControlOrSpace(dfName) || strings.ContainsAny(dfName, ",=") {
		return "", "", "", fmt.Errorf("dockerfilePath %q has an invalid file name", src.Git.DockerfilePath)
	}
	return contextDir, path.Join(workspaceSrc, path.Dir(df)), dfName, nil
}

// ProjectFor returns the Harbor project name for a build in namespace.
// When dest.Registry overrides the operator's default registry, the Harbor
// project prefix is not applied.
func (c Config) ProjectFor(namespace string, dest v1.ImageBuildDestination) string {
	if strings.TrimSpace(dest.Registry) != "" || c.RegistryProjectPrefix == "" {
		return namespace
	}
	return strings.ToLower(c.RegistryProjectPrefix + namespace)
}

// ImageRefs returns the references the tags are pushed to in the registry project.
func ImageRefs(registry, harborProject string, dest v1.ImageBuildDestination) []string {
	refs := make([]string, 0, len(dest.Tags))
	for _, t := range dest.Tags {
		refs = append(refs, registry+"/"+harborProject+"/"+dest.Repository+":"+string(t))
	}
	return refs
}

// outputValue is the --output value that pushes every reference. Multiple
// names are quoted as one CSV field.
func outputValue(refs []string, insecure bool) string {
	v := `type=image,"name=` + strings.Join(refs, ",") + `",push=true`
	if insecure {
		v += ",registry.insecure=true"
	}
	return v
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

// Labels returns the labels of the objects of an ImageBuild in its build namespace.
func Labels(o Options) map[string]string {
	return map[string]string{
		naming.LabelManagedBy:  naming.ManagedBy,
		naming.LabelWorkspace:  o.Project,
		naming.LabelProject:    o.Project,
		naming.LabelImageBuild: o.Name,
	}
}

// DockerfileConfigMap holds the inline or synthesized Dockerfile of an ImageBuild.
// It is named like the Job. The ConfigMap is nil when the Dockerfile is in the repository.
func DockerfileConfigMap(o Options) *corev1.ConfigMap {
	df := EffectiveDockerfile(o.Spec.Source)
	if df == "" {
		return nil
	}
	return &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: o.Name, Namespace: o.Namespace, Labels: Labels(o)},
		Data:       map[string]string{DockerfileKey: df},
	}
}

// Job renders the Job that clones the repository, builds the image and pushes
// it to the registry. In userspace mode the Job runs under the restricted Pod
// Security level; in buildkit mode it runs Rootless BuildKit under baseline.
func Job(o Options) (*batchv1.Job, error) {
	if err := o.Config.Validate(); err != nil {
		return nil, err
	}
	if err := Validate(o.Name, o.Spec); err != nil {
		return nil, err
	}
	contextDir, dockerfileDir, dockerfileName, err := layout(o.Spec.Source)
	if err != nil {
		return nil, err
	}
	labels := Labels(o)
	registry := o.Config.EffectiveRegistry(o.Spec.Destination)
	refs := ImageRefs(registry, o.HarborProject, o.Spec.Destination)
	userspace := o.Config.EffectiveBuilderMode() == BuilderModeUserspace

	mounts := []corev1.VolumeMount{
		{Name: volSrc, MountPath: workspaceSrc},
		{Name: volRegistry, MountPath: dockerConfigDir, ReadOnly: true},
	}
	registrySecretName := o.RegistrySecretName
	if registrySecretName == "" {
		registrySecretName = naming.RegistrySecretName
	}
	volumes := []corev1.Volume{
		{Name: volSrc, VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}},
		{Name: volRegistry, VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{
			SecretName: registrySecretName,
			Items:      []corev1.KeyToPath{{Key: corev1.DockerConfigJsonKey, Path: "config.json"}},
		}}},
	}
	if userspace {
		volumes = append(volumes,
			corev1.Volume{Name: volWork, VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}},
			corev1.Volume{Name: volTmp, VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}},
		)
		mounts = append(mounts,
			corev1.VolumeMount{Name: volWork, MountPath: workspaceWork},
			corev1.VolumeMount{Name: volTmp, MountPath: tmpDir},
		)
	}
	if EffectiveDockerfile(o.Spec.Source) != "" {
		volumes = append(volumes, corev1.Volume{Name: volDockerfile, VolumeSource: corev1.VolumeSource{
			ConfigMap: &corev1.ConfigMapVolumeSource{
				LocalObjectReference: corev1.LocalObjectReference{Name: o.Name},
				Items:                []corev1.KeyToPath{{Key: DockerfileKey, Path: DockerfileKey}},
			},
		}})
		mounts = append(mounts, corev1.VolumeMount{Name: volDockerfile, MountPath: dockerfileMount, ReadOnly: true})
	}

	var inits []corev1.Container
	if o.Spec.Source.Git != nil {
		inits = append(inits, cloneInitContainer(o, userspace))
	}

	var builder corev1.Container
	podSecurity := &corev1.PodSecurityContext{FSGroup: new(int64(builderUID))}
	if userspace {
		dockerfilePath := path.Join(dockerfileDir, dockerfileName)
		builder = userspaceBuildContainer(o, contextDir, dockerfilePath, refs, mounts)
		podSecurity.RunAsNonRoot = new(true)
		podSecurity.SeccompProfile = &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault}
	} else {
		builder = buildkitBuildContainer(o, contextDir, dockerfileDir, dockerfileName, refs, mounts)
	}

	var runtimeClassName *string
	if o.Config.RuntimeClassName != "" {
		runtimeClassName = new(o.Config.RuntimeClassName)
	}

	return &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{Name: o.Name, Namespace: o.Namespace, Labels: labels},
		Spec: batchv1.JobSpec{
			BackoffLimit:          new(int32(0)),
			ActiveDeadlineSeconds: new(int64(Timeout / time.Second)),
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: labels},
				Spec: corev1.PodSpec{
					RestartPolicy:                corev1.RestartPolicyNever,
					RuntimeClassName:             runtimeClassName,
					Affinity:                     excludeNodes(o.Config.ExcludeNodes),
					AutomountServiceAccountToken: new(false),
					EnableServiceLinks:           new(false),
					SecurityContext:              podSecurity,
					InitContainers:               inits,
					Containers:                   []corev1.Container{builder},
					Volumes:                      volumes,
				},
			},
		},
	}, nil
}

func cloneInitContainer(o Options, userspace bool) corev1.Container {
	g := o.Spec.Source.Git
	revision := g.Revision
	if revision == "" {
		revision = "HEAD"
	}
	cloneMounts := []corev1.VolumeMount{{Name: volSrc, MountPath: workspaceSrc}}
	sc := &corev1.SecurityContext{
		RunAsNonRoot:             new(true),
		RunAsUser:                new(int64(builderUID)),
		RunAsGroup:               new(int64(builderUID)),
		AllowPrivilegeEscalation: new(false),
		SeccompProfile:           &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault},
		Capabilities:             &corev1.Capabilities{Drop: []corev1.Capability{capAll}},
	}
	if userspace {
		cloneMounts = append(cloneMounts, corev1.VolumeMount{Name: volTmp, MountPath: tmpDir})
		sc.ReadOnlyRootFilesystem = new(true)
	}
	return corev1.Container{
		Name:    "clone",
		Image:   o.Config.GitImage,
		Command: []string{"sh", "-c", cloneScript},
		Env: []corev1.EnvVar{
			{Name: "GIT_URL", Value: g.URL},
			{Name: "GIT_REVISION", Value: revision},
			{Name: "GIT_TERMINAL_PROMPT", Value: "0"},
			{Name: "GIT_ALLOW_PROTOCOL", Value: "https"},
			// The emptyDir may not be owned by the user the clone runs as.
			{Name: "GIT_CONFIG_COUNT", Value: "1"},
			{Name: "GIT_CONFIG_KEY_0", Value: "safe.directory"},
			{Name: "GIT_CONFIG_VALUE_0", Value: "*"},
		},
		VolumeMounts:    cloneMounts,
		SecurityContext: sc,
	}
}

func userspaceBuildContainer(
	o Options,
	contextDir, dockerfilePath string,
	refs []string,
	mounts []corev1.VolumeMount,
) corev1.Container {
	args := make([]string, 0, 5+len(refs)+len(o.Config.RegistryMirrors))
	args = append(args,
		"--context="+contextDir,
		"--dockerfile="+dockerfilePath,
	)
	for _, ref := range refs {
		args = append(args, "--destination="+ref)
	}
	args = append(args,
		"--workdir="+workspaceWork,
		"--termination-log="+terminationLog,
	)
	if o.Config.RegistryInsecure {
		args = append(args, "--registry-insecure")
	}
	for _, host := range slices.Sorted(maps.Keys(o.Config.RegistryMirrors)) {
		args = append(args, "--registry-mirror="+host+"="+o.Config.RegistryMirrors[host])
	}
	return corev1.Container{
		Name:  builderContainerName,
		Image: o.Config.EffectiveBuilderImage(),
		Args:  args,
		Env: []corev1.EnvVar{
			{Name: "DOCKER_CONFIG", Value: dockerConfigDir},
			{Name: "PROOT_TMP_DIR", Value: tmpDir},
			{Name: "TMPDIR", Value: tmpDir},
		},
		VolumeMounts: mounts,
		SecurityContext: &corev1.SecurityContext{
			RunAsNonRoot:             new(true),
			RunAsUser:                new(int64(builderUID)),
			RunAsGroup:               new(int64(builderUID)),
			ReadOnlyRootFilesystem:   new(true),
			AllowPrivilegeEscalation: new(false),
			SeccompProfile:           &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault},
			Capabilities:             &corev1.Capabilities{Drop: []corev1.Capability{capAll}},
		},
	}
}

func buildkitBuildContainer(
	o Options,
	contextDir, dockerfileDir, dockerfileName string,
	refs []string,
	mounts []corev1.VolumeMount,
) corev1.Container {
	flags := "--oci-worker-no-process-sandbox"
	env := []corev1.EnvVar{
		// ROOTLESSKIT is not set, so buildctl-daemonless.sh starts buildkitd under rootlesskit.
		{Name: "DOCKER_CONFIG", Value: dockerConfigDir},
	}
	if cfg := o.Config.buildkitdConfig(); cfg != "" {
		flags = "--config=" + buildkitdConfigFile + " " + flags
		env = append(env, corev1.EnvVar{Name: "BUILDKITD_CONFIG", Value: cfg})
	}
	// NoProcessSandbox is accepted only in rootless mode. Rootless mode runs
	// without cgroups, so it does not need the writable /sys that the pod lacks.
	env = append(env, corev1.EnvVar{Name: "BUILDKITD_FLAGS", Value: flags})

	return corev1.Container{
		Name:    builderContainerName,
		Image:   o.Config.EffectiveBuilderImage(),
		Command: []string{"sh", "-c", buildScript, "buildctl"},
		Args: []string{
			"build",
			"--frontend=dockerfile.v0",
			"--local=context=" + contextDir,
			"--local=dockerfile=" + dockerfileDir,
			"--opt=filename=" + dockerfileName,
			"--output=" + outputValue(refs, o.Config.RegistryInsecure),
		},
		Env:          env,
		VolumeMounts: mounts,
		// rootlesskit runs newuidmap, a setuid binary, so escalation stays allowed.
		// SETUID and SETGID let it write the uid map. The default seccomp profile
		// blocks the namespace calls rootlesskit makes on standard runtimes, so
		// buildkit uses the Localhost profile unless a sandbox RuntimeClassName is set.
		SecurityContext: &corev1.SecurityContext{
			RunAsNonRoot:             new(true),
			RunAsUser:                new(int64(builderUID)),
			RunAsGroup:               new(int64(builderUID)),
			AllowPrivilegeEscalation: new(true),
			SeccompProfile:           o.Config.buildkitSeccompProfile(),
			Capabilities: &corev1.Capabilities{
				Drop: []corev1.Capability{capAll},
				Add:  []corev1.Capability{"SETUID", "SETGID"},
			},
		},
	}
}

func (c Config) buildkitSeccompProfile() *corev1.SeccompProfile {
	if c.RuntimeClassName != "" && c.SeccompProfile == "" {
		return &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault}
	}
	return &corev1.SeccompProfile{
		Type:             corev1.SeccompProfileTypeLocalhost,
		LocalhostProfile: new(c.seccompProfile()),
	}
}

// excludeNodes keeps a pod off the nodes with the given names, or returns nil
// when there are none.
func excludeNodes(nodes []string) *corev1.Affinity {
	if len(nodes) == 0 {
		return nil
	}
	return &corev1.Affinity{NodeAffinity: &corev1.NodeAffinity{
		RequiredDuringSchedulingIgnoredDuringExecution: &corev1.NodeSelector{
			NodeSelectorTerms: []corev1.NodeSelectorTerm{{
				MatchExpressions: []corev1.NodeSelectorRequirement{{
					Key: corev1.LabelHostname, Operator: corev1.NodeSelectorOpNotIn, Values: nodes,
				}},
			}},
		},
	}}
}
