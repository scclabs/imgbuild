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
	// LabelBuildSecret marks a Secret in a build namespace explicitly allowed
	// to be mounted read-only into the build container via spec.build.secrets (value = "true").
	LabelBuildSecret = "imgbuild.scclabs.dev/build-secret"
	// LabelSourceSecret marks a Secret in a build namespace explicitly allowed
	// to be mounted read-only into clone/copy containers for Git, archive, or source image auth (value = "true").
	LabelSourceSecret = "imgbuild.scclabs.dev/source-secret"
	// LabelPlatform records the target platform slug on build Jobs when spec.platform is set.
	LabelPlatform = "imgbuild.scclabs.dev/platform"
	// LabelJobRole distinguishes build jobs ("build", "copy").
	LabelJobRole = "imgbuild.scclabs.dev/job-role"
	// LabelJobAuth marks ephemeral per-Job OCI bearer token Secrets created in
	// <ns>-build under token-exchange push auth mode (value = "true").
	LabelJobAuth = "imgbuild.scclabs.dev/job-auth"

	// AnnotationRetainJob on an ImageBuild keeps its Job and pods after a
	// successful build for debugging (value = "true"). The Job TTL still applies.
	AnnotationRetainJob = "imgbuild.scclabs.dev/retain-job"
	// AnnotationCancel on an ImageBuild gracefully cancels an active or queued build (value = "true").
	AnnotationCancel = "imgbuild.scclabs.dev/cancel"
	// AnnotationDockerfile carries the inline Dockerfile on the build pod. It is
	// projected into the build container with the downward API, so no
	// ConfigMap has to be created and garbage collected.
	AnnotationDockerfile = "imgbuild.scclabs.dev/dockerfile"

	// FinalizerImageBuild keeps an ImageBuild until its Job in the build
	// namespace is deleted, since owner references cannot cross namespaces.
	FinalizerImageBuild = "imgbuild.scclabs.dev/finalizer"

	// DefaultPushSecretName is the push Secret used when an ImageBuild names none
	// under build-namespace-secret mode.
	DefaultPushSecretName = "imgbuild-registry"
	// JobAuthSecretPrefix prefixes ephemeral per-Job OCI bearer token Secrets
	// written into <ns>-build under token-exchange mode.
	JobAuthSecretPrefix = "imgbuild-job-"

	// BuildViewRole is the ClusterRole that grants read access to the Jobs, pods
	// and logs of the builds in a build namespace, without registry credentials.
	BuildViewRole = "imgbuild-build-view"
	// BuildNamespaceSuffix names the build namespace of a namespace.
	BuildNamespaceSuffix = "-build"
	// MaxNamespaceLength is the Kubernetes DNS-1123 label length limit for namespaces.
	MaxNamespaceLength = 63
)

// TerminationResult is the structured JSON payload written to /dev/termination-log
// by push/copy containers and parsed by the controller.
type TerminationResult struct {
	Digest     string   `json:"digest"`
	SizeBytes  int64    `json:"sizeBytes,omitempty"`
	LayerCount int32    `json:"layerCount,omitempty"`
	Warnings   []string `json:"warnings,omitempty"`
}

// BuildNamespace is the namespace where the image builds of namespace run.
// It enforces the restricted Pod Security level.
func BuildNamespace(namespace string) string { return namespace + BuildNamespaceSuffix }

// BuildNamespaceValid reports whether BuildNamespace(namespace) fits within the
// Kubernetes 63-character DNS-1123 label limit.
func BuildNamespaceValid(namespace string) bool {
	return namespace != "" && len(namespace)+len(BuildNamespaceSuffix) <= MaxNamespaceLength
}

// SourceOfBuildNamespace is the namespace whose builds run in buildNamespace.
func SourceOfBuildNamespace(buildNamespace string) string {
	return strings.TrimSuffix(buildNamespace, BuildNamespaceSuffix)
}

// IsBuildNamespace reports whether ns is named like a build namespace.
func IsBuildNamespace(ns string) bool {
	return strings.HasSuffix(ns, BuildNamespaceSuffix) && len(ns) > len(BuildNamespaceSuffix)
}

// IsProtectedNamespace reports whether ns is a system, reserved, or operator
// namespace (or the derived *-build namespace of one) that imgbuild must never
// mutate. Tenant build namespaces (<tenant>-build) remain writable.
func IsProtectedNamespace(ns, operatorNamespace string) bool {
	if isBaseProtectedNamespace(ns, operatorNamespace) {
		return true
	}
	if IsBuildNamespace(ns) {
		return isBaseProtectedNamespace(SourceOfBuildNamespace(ns), operatorNamespace)
	}
	return false
}

func isBaseProtectedNamespace(ns, operatorNamespace string) bool {
	if ns == "" || strings.HasPrefix(ns, "kube-") || ns == "default" {
		return true
	}
	if operatorNamespace != "" && ns == operatorNamespace {
		return true
	}
	return false
}

// SanitizeName converts an arbitrary identifier into a lowercase alphanumeric-and-hyphen slug.
func SanitizeName(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	prevDash := false
	for _, r := range strings.ToLower(strings.TrimSpace(s)) {
		switch {
		case (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9'):
			b.WriteRune(r)
			prevDash = false
		default:
			if !prevDash && b.Len() > 0 {
				b.WriteByte('-')
				prevDash = true
			}
		}
	}
	return strings.TrimRight(b.String(), "-")
}
