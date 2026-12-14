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
type ImageBuildSpec struct {
	// source is the build context and the Dockerfile.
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
	// platforms optionally selects one or more target platforms (e.g. "linux/amd64", "linux/arm64").
	// When omitted, builds run for the node's native platform.
	// +optional
	// +kubebuilder:validation:MaxItems=4
	// +listType=set
	Platforms []ImageBuildPlatform `json:"platforms,omitempty"`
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

// ImageBuildPlatform identifies an OCI build target platform such as linux/amd64 or linux/arm64.
// +kubebuilder:validation:Pattern=`^linux/(amd64|arm64|arm/v7|ppc64le|s390x|riscv64)$`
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

// ImageBuildSource is where the build context and the Dockerfile come from.
// +kubebuilder:validation:XValidation:rule="has(self.git) || has(self.archive) || has(self.dockerfile) || (has(self.baseImage) && has(self.script))",message="a git repository, an archive, a Dockerfile, or baseImage with script is required"
// +kubebuilder:validation:XValidation:rule="!(has(self.git) && has(self.archive))",message="git and archive cannot both be set"
// +kubebuilder:validation:XValidation:rule="has(self.baseImage) == has(self.script)",message="baseImage and script must be set together"
type ImageBuildSource struct {
	// git is the repository the build context is cloned from. Without it (or archive),
	// the context is empty and the Dockerfile must not copy files from it.
	// +optional
	Git *GitSource `json:"git,omitempty"`
	// archive downloads and unpacks an HTTPS tar/tar.gz build context verified by sha256.
	// +optional
	Archive *ArchiveSource `json:"archive,omitempty"`
	// dockerfile is the Dockerfile content. When set it is used instead of the
	// Dockerfile of the repository or archive.
	// +optional
	// +kubebuilder:validation:MaxLength=65536
	Dockerfile string `json:"dockerfile,omitempty"`
	// baseImage is the base image reference used with script when no Dockerfile is provided.
	// +optional
	// +kubebuilder:validation:MaxLength=512
	BaseImage string `json:"baseImage,omitempty"`
	// script is a POSIX shell script run as root on top of baseImage when no Dockerfile is set.
	// +optional
	// +kubebuilder:validation:MaxLength=65536
	Script string `json:"script,omitempty"`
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

// ArchiveSource fetches a SHA-256 verified tar/tar.gz build context over HTTPS.
// +kubebuilder:validation:XValidation:rule="!self.url.contains('@')",message="archive url must not contain embedded credentials"
// +kubebuilder:validation:XValidation:rule="!has(self.contextPath) || (!self.contextPath.startsWith('/') && !self.contextPath.split('/').exists(s, s == '..'))",message="contextPath must be a relative path without '..'"
// +kubebuilder:validation:XValidation:rule="!has(self.dockerfilePath) || (!self.dockerfilePath.startsWith('/') && !self.dockerfilePath.split('/').exists(s, s == '..'))",message="dockerfilePath must be a relative path without '..'"
type ArchiveSource struct {
	// url is the HTTPS address of the tar or tar.gz archive.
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
// +kubebuilder:validation:Enum=Cloning;Building;Pushing;Indexing;Completed
type ImageBuildStage string

const (
	ImageBuildStageCloning   ImageBuildStage = "Cloning"
	ImageBuildStageBuilding  ImageBuildStage = "Building"
	ImageBuildStagePushing   ImageBuildStage = "Pushing"
	ImageBuildStageIndexing  ImageBuildStage = "Indexing"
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
	// digest is the digest of the pushed image (or OCI Image Index for multi-arch builds).
	// +optional
	Digest string `json:"digest,omitempty"`
	// commit is the resolved 40-char Git commit SHA when built from source.git.
	// +optional
	Commit string `json:"commit,omitempty"`
	// platformDigests maps each built platform (e.g. "linux/amd64") to its manifest digest
	// for multi-platform builds.
	// +optional
	PlatformDigests map[string]string `json:"platformDigests,omitempty"`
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
