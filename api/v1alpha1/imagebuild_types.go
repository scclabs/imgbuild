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

package v1alpha1

import (
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
)

// ImageBuild condition types.
const (
	ConditionReady            = "Ready"
	ConditionCredentialsReady = "CredentialsReady"
	ConditionQueued           = "Queued"
)

// ImageBuildSpec defines the desired state of ImageBuild. The spec is immutable:
// a different build is a new ImageBuild.
// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="spec is immutable"
// +kubebuilder:validation:XValidation:rule="!has(self.source.image) || (!has(self.build) && !has(self.cache))",message="source.image cannot be combined with spec.build or spec.cache"
// +kubebuilder:validation:XValidation:rule="!has(self.source.image) || !has(self.source.image.preserveAllPlatforms) || !self.source.image.preserveAllPlatforms || !has(self.platform)",message="source.image.preserveAllPlatforms cannot be combined with spec.platform"
type ImageBuildSpec struct {
	// source is the build context, Dockerfile, or external image to import.
	Source ImageBuildSource `json:"source"`
	// destination is the repository and the tags the image is pushed to.
	Destination ImageBuildDestination `json:"destination"`
	// build optionally configures Dockerfile build arguments, multi-stage target,
	// OCI labels/annotations, and read-only build secrets.
	// +optional
	Build *ImageBuildOptions `json:"build,omitempty"`
	// cache optionally configures OCI registry layer caching.
	// +optional
	Cache *ImageBuildCache `json:"cache,omitempty"`
	// platform optionally selects the target OCI platform ("linux/amd64" or "linux/arm64").
	// When omitted, builds run for the node's native platform.
	// +optional
	Platform ImageBuildPlatform `json:"platform,omitempty"`
	// timeout optionally overrides the default build timeout (1h), capped by operator --max-build-timeout.
	// +optional
	Timeout *metav1.Duration `json:"timeout,omitempty"`
	// resources optionally overrides the build container CPU/memory requests and limits,
	// capped by operator --max-build-cpu-limit and --max-build-memory-limit.
	// +optional
	Resources *corev1.ResourceRequirements `json:"resources,omitempty"`
	// storageLimit optionally overrides the scratch volume size limit,
	// capped by operator --max-build-storage-limit.
	// +optional
	StorageLimit *resource.Quantity `json:"storageLimit,omitempty"`
	// ttlSecondsAfterFinished optionally deletes this ImageBuild CR once it has been
	// in a terminal phase for the specified duration.
	// +optional
	// +kubebuilder:validation:Minimum=0
	TTLSecondsAfterFinished *int32 `json:"ttlSecondsAfterFinished,omitempty"`
}

// ImageBuildPlatform identifies an OCI build target platform ("linux/amd64" or "linux/arm64").
// +kubebuilder:validation:Pattern=`^linux/(amd64|arm64)$`
type ImageBuildPlatform string

// ImageBuildOptions customizes Dockerfile execution and OCI image metadata.
type ImageBuildOptions struct {
	// args passes Dockerfile ARG overrides (--build-arg K=V).
	// Do not pass secrets here; values may be visible in image history or spec.
	// +optional
	// +kubebuilder:validation:MaxProperties=64
	Args map[string]string `json:"args,omitempty"`
	// target stops a multi-stage Dockerfile build at the named stage (FROM ... AS <target>).
	// +optional
	// +kubebuilder:validation:MaxLength=128
	// +kubebuilder:validation:Pattern=`^[A-Za-z0-9_][A-Za-z0-9_.-]{0,127}$`
	Target string `json:"target,omitempty"`
	// labels adds or overrides OCI image config labels on the built image.
	// +optional
	// +kubebuilder:validation:MaxProperties=64
	Labels map[string]string `json:"labels,omitempty"`
	// annotations adds OCI image manifest annotations on the pushed image.
	// +optional
	// +kubebuilder:validation:MaxProperties=64
	Annotations map[string]string `json:"annotations,omitempty"`
	// secrets mounts read-only Secrets from <namespace>-build (which must carry label
	// imgbuild.scclabs.dev/build-secret=true) into RUN --mount=type=secret,id=<id> steps.
	// Secrets are never written into image layers.
	// +optional
	// +kubebuilder:validation:MaxItems=16
	Secrets []ImageBuildSecretRef `json:"secrets,omitempty"`
}

// ImageBuildSecretRef binds a labeled Secret in <namespace>-build to a RUN secret mount ID.
type ImageBuildSecretRef struct {
	// id matches the secret id in Dockerfile RUN --mount=type=secret,id=<id>.
	// +kubebuilder:validation:Pattern=`^[A-Za-z0-9_][A-Za-z0-9_.-]{0,63}$`
	ID string `json:"id"`
	// secretName names the Secret in <namespace>-build carrying imgbuild.scclabs.dev/build-secret=true.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	SecretName string `json:"secretName"`
	// key selects the data key inside the Secret. Defaults to id when omitted.
	// +optional
	// +kubebuilder:validation:MaxLength=253
	Key string `json:"key,omitempty"`
}

// ImageBuildCache configures remote OCI registry layer caching.
type ImageBuildCache struct {
	// enabled turns on remote OCI layer caching under the destination repository.
	// +optional
	Enabled bool `json:"enabled,omitempty"`
	// tag is the cache tag under the destination repository (defaults to "buildcache").
	// +optional
	// +kubebuilder:default=buildcache
	// +kubebuilder:validation:Pattern=`^[A-Za-z0-9_][A-Za-z0-9_.-]{0,127}$`
	Tag string `json:"tag,omitempty"`
	// extraSources lists additional read-only OCI cache image references to consult during build.
	// +optional
	// +kubebuilder:validation:MaxItems=4
	ExtraSources []string `json:"extraSources,omitempty"`
}

// ImageBuildSource is where the build context, Dockerfile, or imported image comes from.
// +kubebuilder:validation:XValidation:rule="has(self.git) || has(self.archive) || has(self.image) || has(self.dockerfile) || (has(self.baseImage) && (has(self.script) || has(self.packages)))",message="a git repository, an archive, an image, a Dockerfile, or baseImage with script/packages is required"
// +kubebuilder:validation:XValidation:rule="!(has(self.git) && has(self.archive))",message="git and archive cannot both be set"
// +kubebuilder:validation:XValidation:rule="!has(self.image) || (!has(self.git) && !has(self.archive) && !has(self.dockerfile) && !has(self.baseImage) && !has(self.script) && !has(self.packages) && !has(self.shell))",message="source.image cannot be combined with other source fields"
// +kubebuilder:validation:XValidation:rule="!has(self.dockerfile) || (!has(self.baseImage) && !has(self.script) && !has(self.packages) && !has(self.shell))",message="source.dockerfile cannot be combined with baseImage, script, packages, or shell"
// +kubebuilder:validation:XValidation:rule="(!has(self.script) && !has(self.packages) && !has(self.shell)) || has(self.baseImage)",message="baseImage is required when script, packages, or shell is set"
// +kubebuilder:validation:XValidation:rule="!has(self.baseImage) || has(self.script) || has(self.packages)",message="script or packages is required when baseImage is set"
type ImageBuildSource struct {
	// git is the repository the build context is cloned from. Without it (or archive),
	// the context is empty and the Dockerfile must not copy files from it.
	// +optional
	Git *GitSource `json:"git,omitempty"`
	// archive downloads and unpacks an HTTPS tar, tar.gz, or zip build context verified by sha256.
	// +optional
	Archive *ArchiveSource `json:"archive,omitempty"`
	// image imports an existing OCI image (or multi-platform index) directly from an external
	// registry into the destination repository without unpacking or executing user code.
	// +optional
	Image *ImageSource `json:"image,omitempty"`
	// dockerfile is the Dockerfile content. When set it is used instead of the
	// Dockerfile of the repository or archive.
	// +optional
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=65536
	Dockerfile string `json:"dockerfile,omitempty"`
	// baseImage is the base image reference used with script and/or packages when no Dockerfile is provided.
	// +optional
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=512
	BaseImage string `json:"baseImage,omitempty"`
	// script is a shell script run as root on top of baseImage when no Dockerfile is set.
	// The base image's original USER is restored on the resulting image.
	// +optional
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=65536
	Script string `json:"script,omitempty"`
	// packages installs structured apt, pip, and/or conda packages on top of baseImage
	// (before script when both are provided), automatically cleaning package caches.
	// +optional
	Packages *ImageBuildPackages `json:"packages,omitempty"`
	// shell selects the interpreter for baseImage script/packages ("auto", "bash", or "sh").
	// Defaults to "auto" (prefers bash when present in the base image, falling back to sh).
	// +optional
	// +kubebuilder:validation:Enum=auto;bash;sh
	Shell string `json:"shell,omitempty"`
}

// ImageSource imports an existing OCI image directly into the destination registry.
type ImageSource struct {
	// ref is the source OCI image reference (for example "nvcr.io/nvidia/pytorch:24.08-py3").
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=512
	Ref string `json:"ref"`
	// credentialsSecretRef optionally names a kubernetes.io/dockerconfigjson Secret in
	// <namespace>-build carrying label imgbuild.scclabs.dev/source-secret=true, used only
	// to pull the source image.
	// +optional
	// +kubebuilder:validation:MaxLength=253
	CredentialsSecretRef string `json:"credentialsSecretRef,omitempty"`
	// preserveAllPlatforms copies a multi-platform OCI Image Index / Docker Manifest List
	// verbatim instead of selecting a single platform. Cannot be combined with spec.platform.
	// +optional
	PreserveAllPlatforms bool `json:"preserveAllPlatforms,omitempty"`
}

// ImageBuildPackages declares structured system and Python packages installed on top of baseImage.
// +kubebuilder:validation:XValidation:rule="(has(self.apt) && size(self.apt) > 0) || (has(self.pip) && size(self.pip) > 0) || (has(self.conda) && size(self.conda) > 0)",message="at least one apt, pip, or conda package is required"
type ImageBuildPackages struct {
	// apt lists Debian/Ubuntu packages installed via apt-get with cache cleanup.
	// +optional
	// +kubebuilder:validation:MaxItems=128
	Apt []string `json:"apt,omitempty"`
	// pip lists Python packages installed via pip (--no-cache-dir).
	// +optional
	// +kubebuilder:validation:MaxItems=128
	Pip []string `json:"pip,omitempty"`
	// conda lists Conda packages installed via conda install with cache cleanup.
	// +optional
	// +kubebuilder:validation:MaxItems=128
	Conda []string `json:"conda,omitempty"`
}

// GitSource is a repository cloned over HTTPS for the build.
// +kubebuilder:validation:XValidation:rule="!self.url.contains('@')",message="git url must not contain embedded credentials"
// +kubebuilder:validation:XValidation:rule="!has(self.contextPath) || (!self.contextPath.startsWith('/') && !self.contextPath.split('/').exists(s, s == '..'))",message="contextPath must be a relative path without '..'"
// +kubebuilder:validation:XValidation:rule="!has(self.dockerfilePath) || (!self.dockerfilePath.startsWith('/') && !self.dockerfilePath.split('/').exists(s, s == '..'))",message="dockerfilePath must be a relative path without '..'"
type GitSource struct {
	// url is the HTTPS address of the repository.
	// +kubebuilder:validation:Pattern=`^https://[^\s]+$`
	// +kubebuilder:validation:MaxLength=512
	URL string `json:"url"`
	// revision is a branch, a tag or a commit.
	// +kubebuilder:default=HEAD
	// +kubebuilder:validation:MaxLength=255
	// +optional
	Revision string `json:"revision,omitempty"`
	// contextPath is the directory of the repository used as the build context,
	// relative to its root.
	// +kubebuilder:default="."
	// +kubebuilder:validation:MaxLength=255
	// +optional
	ContextPath string `json:"contextPath,omitempty"`
	// dockerfilePath is the Dockerfile in the repository, relative to its root.
	// +kubebuilder:default=Dockerfile
	// +kubebuilder:validation:MaxLength=255
	// +optional
	DockerfilePath string `json:"dockerfilePath,omitempty"`
	// credentialsSecretRef optionally names a Secret in <namespace>-build
	// (kubernetes.io/basic-auth or Opaque with password/token) mounted read-only
	// into the clone container only for HTTPS git authentication.
	// +optional
	// +kubebuilder:validation:MaxLength=253
	CredentialsSecretRef string `json:"credentialsSecretRef,omitempty"`
	// depth controls shallow clone history depth (--depth). Defaults to 1;
	// set 0 to fetch full commit/tag history.
	// +optional
	// +kubebuilder:default=1
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Maximum=10000
	Depth *int32 `json:"depth,omitempty"`
	// submodules enables recursive HTTPS-only submodule checkout validated by netguard.
	// +optional
	Submodules bool `json:"submodules,omitempty"`
}

// ArchiveSource fetches a SHA-256 verified tar, tar.gz, or zip build context over HTTPS.
// +kubebuilder:validation:XValidation:rule="!self.url.contains('@')",message="archive url must not contain embedded credentials"
// +kubebuilder:validation:XValidation:rule="!has(self.contextPath) || (!self.contextPath.startsWith('/') && !self.contextPath.split('/').exists(s, s == '..'))",message="contextPath must be a relative path without '..'"
// +kubebuilder:validation:XValidation:rule="!has(self.dockerfilePath) || (!self.dockerfilePath.startsWith('/') && !self.dockerfilePath.split('/').exists(s, s == '..'))",message="dockerfilePath must be a relative path without '..'"
type ArchiveSource struct {
	// url is the HTTPS address of the tar, tar.gz, or zip archive.
	// +kubebuilder:validation:Pattern=`^https://[^\s]+$`
	// +kubebuilder:validation:MaxLength=1024
	URL string `json:"url"`
	// sha256 is the required lowercase hex SHA-256 digest of the archive payload.
	// +kubebuilder:validation:Pattern=`^[a-f0-9]{64}$`
	SHA256 string `json:"sha256"`
	// credentialsSecretRef optionally names a Secret in <namespace>-build
	// mounted read-only into the clone container only for HTTPS archive authentication.
	// +optional
	// +kubebuilder:validation:MaxLength=253
	CredentialsSecretRef string `json:"credentialsSecretRef,omitempty"`
	// stripComponents strips the specified number of leading path components on extraction.
	// +optional
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Maximum=16
	StripComponents int32 `json:"stripComponents,omitempty"`
	// contextPath is the directory inside the archive used as the build context.
	// +kubebuilder:default="."
	// +kubebuilder:validation:MaxLength=255
	// +optional
	ContextPath string `json:"contextPath,omitempty"`
	// dockerfilePath is the Dockerfile inside the archive, relative to its root.
	// +kubebuilder:default=Dockerfile
	// +kubebuilder:validation:MaxLength=255
	// +optional
	DockerfilePath string `json:"dockerfilePath,omitempty"`
}

// ImageBuildDestination is the image repository and its tags.
type ImageBuildDestination struct {
	// registry optionally overrides the operator --registry domain/prefix for this build.
	// +optional
	// +kubebuilder:validation:MaxLength=256
	Registry string `json:"registry,omitempty"`
	// credentialsSecretRef optionally names the kubernetes.io/dockerconfigjson Secret
	// in the build namespace (<namespace>-build) used to push this image. It
	// defaults to imgbuild-registry. Only the push container mounts it.
	// +optional
	// +kubebuilder:validation:MaxLength=253
	CredentialsSecretRef string `json:"credentialsSecretRef,omitempty"`
	// repository is the image repository, below <registry>/<prefix><namespace>.
	// +kubebuilder:validation:Pattern=`^[a-z0-9]+([._-][a-z0-9]+)*(/[a-z0-9]+([._-][a-z0-9]+)*)*$`
	// +kubebuilder:validation:MaxLength=200
	Repository string `json:"repository"`
	// tags are pushed for the image.
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=8
	// +listType=set
	Tags []ImageBuildTag `json:"tags"`
}

// ImageBuildTag is a tag of the pushed image.
// +kubebuilder:validation:Pattern=`^[A-Za-z0-9_][A-Za-z0-9_.-]{0,127}$`
type ImageBuildTag string

// ImageBuildPhase summarises the build.
// +kubebuilder:validation:Enum=Pending;Running;Succeeded;Failed
type ImageBuildPhase string

const (
	ImageBuildPending   ImageBuildPhase = "Pending"
	ImageBuildRunning   ImageBuildPhase = "Running"
	ImageBuildSucceeded ImageBuildPhase = "Succeeded"
	// ImageBuildFailed means the build or the push failed, or the spec cannot be built.
	ImageBuildFailed ImageBuildPhase = "Failed"
)

// ImageBuildStage reports the active or last container stage of a build.
// +kubebuilder:validation:Enum=Cloning;Building;Pushing;Copying;Completed
type ImageBuildStage string

const (
	ImageBuildStageCloning   ImageBuildStage = "Cloning"
	ImageBuildStageBuilding  ImageBuildStage = "Building"
	ImageBuildStagePushing   ImageBuildStage = "Pushing"
	ImageBuildStageCopying   ImageBuildStage = "Copying"
	ImageBuildStageCompleted ImageBuildStage = "Completed"
)

// ImageBuildStatus defines the observed state of ImageBuild.
type ImageBuildStatus struct {
	// observedGeneration is the most recent spec generation observed by the controller.
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`
	// +optional
	Phase ImageBuildPhase `json:"phase,omitempty"`
	// stage reports the active or last executed container stage.
	// +optional
	Stage ImageBuildStage `json:"stage,omitempty"`
	// message says why the build failed, or what it waits for.
	// +optional
	Message string `json:"message,omitempty"`
	// images are the pushed references, one per tag.
	// +optional
	Images []string `json:"images,omitempty"`
	// digest is the digest of the pushed image (or imported OCI Image Index).
	// +optional
	Digest string `json:"digest,omitempty"`
	// commit is the resolved 40-char Git commit SHA when built from source.git.
	// +optional
	Commit string `json:"commit,omitempty"`
	// sizeBytes is the total compressed byte size of the pushed OCI image (manifest, config, and layers).
	// +optional
	SizeBytes int64 `json:"sizeBytes,omitempty"`
	// layerCount is the number of layers in the pushed image (or manifests in an imported index).
	// +optional
	LayerCount int32 `json:"layerCount,omitempty"`
	// stageDurations records the observed wall-clock duration of each executed container stage.
	// +optional
	StageDurations map[string]string `json:"stageDurations,omitempty"`
	// warnings lists non-blocking advisories detected during build (for example bundled NVIDIA driver libraries).
	// +optional
	Warnings []string `json:"warnings,omitempty"`
	// startTime is when the build pod started.
	// +optional
	StartTime *metav1.Time `json:"startTime,omitempty"`
	// completionTime is when the build finished.
	// +optional
	CompletionTime *metav1.Time `json:"completionTime,omitempty"`
	// conditions represent standard Kubernetes observations of the build state.
	// +optional
	// +listType=map
	// +listMapKey=type
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:shortName=imb,categories=imgbuild
// +kubebuilder:printcolumn:name="Phase",type=string,JSONPath=`.status.phase`
// +kubebuilder:printcolumn:name="Stage",type=string,JSONPath=`.status.stage`
// +kubebuilder:printcolumn:name="Repository",type=string,JSONPath=`.spec.destination.repository`
// +kubebuilder:printcolumn:name="Size",type=integer,JSONPath=`.status.sizeBytes`,priority=1
// +kubebuilder:printcolumn:name="Digest",type=string,JSONPath=`.status.digest`,priority=1
// +kubebuilder:printcolumn:name="Commit",type=string,JSONPath=`.status.commit`,priority=1
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`

// ImageBuild builds an image from a Dockerfile with the zero-privilege
// imgbuild-executor in the build namespace of its namespace and pushes it to
// the registry.
type ImageBuild struct {
	metav1.TypeMeta `json:",inline"`

	// metadata is a standard object metadata
	// +optional
	metav1.ObjectMeta `json:"metadata,omitzero"`

	// spec defines the desired state of ImageBuild
	// +optional
	Spec ImageBuildSpec `json:"spec"`

	// status defines the observed state of ImageBuild
	// +optional
	Status ImageBuildStatus `json:"status,omitzero"`
}

// +kubebuilder:object:root=true

// ImageBuildList contains a list of ImageBuild
type ImageBuildList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitzero"`
	Items           []ImageBuild `json:"items"`
}

func init() {
	SchemeBuilder.Register(func(s *runtime.Scheme) error {
		s.AddKnownTypes(SchemeGroupVersion, &ImageBuild{}, &ImageBuildList{})
		return nil
	})
}
