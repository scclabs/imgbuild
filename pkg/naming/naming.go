// Package naming holds the label keys, finalizer and object names that the
// imgbuild operator and its clients share.
package naming

import "strings"

const (
	// LabelManagedBy is set on every object the operator creates.
	LabelManagedBy = "app.kubernetes.io/managed-by"
	// ManagedBy is the LabelManagedBy value of every object the operator creates.
	ManagedBy = "imgbuild"

	// LabelImageBuild is set on the Job and the pods of an ImageBuild
	// (value = ImageBuild name).
	LabelImageBuild = "imgbuild.scclabs.dev/image-build"
	// LabelSourceNamespace is set on a <namespace>-build Namespace and the
	// objects in it (value = the namespace whose ImageBuilds run there).
	LabelSourceNamespace = "imgbuild.scclabs.dev/source-namespace"
	// LabelPullSecret marks a kubernetes.io/dockerconfigjson Secret in a build
	// namespace whose credentials are mounted read-only into the build and push
	// containers so builds can pull private base images (value = "true").
	LabelPullSecret = "imgbuild.scclabs.dev/pull-secret"

	// AnnotationRetainJob on an ImageBuild keeps its Job and pods after a
	// successful build for debugging (value = "true"). The Job TTL still applies.
	AnnotationRetainJob = "imgbuild.scclabs.dev/retain-job"
	// AnnotationDockerfile carries the inline Dockerfile on the build pod. It is
	// projected into the build container with the downward API, so no
	// ConfigMap has to be created and garbage collected.
	AnnotationDockerfile = "imgbuild.scclabs.dev/dockerfile"

	// FinalizerImageBuild keeps an ImageBuild until its Job in the build
	// namespace is deleted, since owner references cannot cross namespaces.
	FinalizerImageBuild = "imgbuild.scclabs.dev/finalizer"

	// DefaultPushSecretName is the push Secret used when an ImageBuild names none.
	DefaultPushSecretName = "imgbuild-registry"

	// BuildViewRole is the ClusterRole that grants read access to the Jobs, pods
	// and logs of the builds in a build namespace, without registry credentials.
	BuildViewRole = "imgbuild-build-view"
	// BuildNamespaceSuffix names the build namespace of a namespace.
	BuildNamespaceSuffix = "-build"
)

// BuildNamespace is the namespace where the image builds of namespace run.
// It enforces the restricted Pod Security level.
func BuildNamespace(namespace string) string { return namespace + BuildNamespaceSuffix }

// SourceOfBuildNamespace is the namespace whose builds run in buildNamespace.
func SourceOfBuildNamespace(buildNamespace string) string {
	return strings.TrimSuffix(buildNamespace, BuildNamespaceSuffix)
}

// IsBuildNamespace reports whether ns is named like a build namespace.
func IsBuildNamespace(ns string) bool {
	return strings.HasSuffix(ns, BuildNamespaceSuffix) && len(ns) > len(BuildNamespaceSuffix)
}
