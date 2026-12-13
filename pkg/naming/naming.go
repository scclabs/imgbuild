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
	// to be mounted read-only into the clone container for Git or archive auth (value = "true").
	LabelSourceSecret = "imgbuild.scclabs.dev/source-secret"
	// LabelPlatform records the target platform slug on multi-arch platform sub-Jobs.
	LabelPlatform = "imgbuild.scclabs.dev/platform"
	// LabelJobRole distinguishes build jobs ("build", "platform", "index").
	LabelJobRole = "imgbuild.scclabs.dev/job-role"
	// LabelTemplate marks ImageBuilds instantiated by an ImageBuildTemplate.
	LabelTemplate = "imgbuild.scclabs.dev/template"
	// LabelRegistry opts a namespace into ("enabled") or out of ("disabled")
	// automatic ImageRegistry provisioning.
	LabelRegistry = "imgbuild.scclabs.dev/registry"
	// LabelAutoCreated marks an ImageRegistry created by RegistryAutoProvisionReconciler.
	LabelAutoCreated = "imgbuild.scclabs.dev/auto-created"

	// AnnotationRetainJob on an ImageBuild keeps its Job and pods after a
	// successful build for debugging (value = "true"). The Job TTL still applies.
	AnnotationRetainJob = "imgbuild.scclabs.dev/retain-job"
	// AnnotationCancel on an ImageBuild gracefully cancels an active or queued build (value = "true").
	AnnotationCancel = "imgbuild.scclabs.dev/cancel"
	// AnnotationRotateAt on an ImageRegistry triggers immediate dual-slot robot rotation when changed.
	AnnotationRotateAt = "imgbuild.scclabs.dev/rotate-at"
	// AnnotationTrigger on an ImageBuildTemplate triggers an immediate build run when changed.
	AnnotationTrigger = "imgbuild.scclabs.dev/trigger"
	// AnnotationDockerfile carries the inline Dockerfile on the build pod. It is
	// projected into the build container with the downward API, so no
	// ConfigMap has to be created and garbage collected.
	AnnotationDockerfile = "imgbuild.scclabs.dev/dockerfile"

	// Robot rotation metadata annotations stored on managed registry Secrets.
	AnnotationRobotSlot         = "imgbuild.scclabs.dev/robot-slot"
	AnnotationRobotName         = "imgbuild.scclabs.dev/robot-name"
	AnnotationRobotID           = "imgbuild.scclabs.dev/robot-id"
	AnnotationRobotExpiresAt    = "imgbuild.scclabs.dev/robot-expires-at"
	AnnotationRobotPrevID       = "imgbuild.scclabs.dev/robot-prev-id"
	AnnotationRobotPrevRetireAt = "imgbuild.scclabs.dev/robot-prev-retire-at"

	// FinalizerImageBuild keeps an ImageBuild until its Job in the build
	// namespace is deleted, since owner references cannot cross namespaces.
	FinalizerImageBuild = "imgbuild.scclabs.dev/finalizer"
	// FinalizerImageRegistry keeps an ImageRegistry until its Harbor robots,
	// Secrets, and optional project cleanup complete.
	FinalizerImageRegistry = "imgbuild.scclabs.dev/registry-finalizer"

	// DefaultPushSecretName is the push Secret used when an ImageBuild names none.
	DefaultPushSecretName = "imgbuild-registry"
	// DefaultPullSecretName is the pull Secret managed by ImageRegistryReconciler.
	DefaultPullSecretName = "imgbuild-registry-pull"
	// SingletonImageRegistryName is the required metadata.name of ImageRegistry.
	SingletonImageRegistryName = "default"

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

// IsProtectedNamespace reports whether ns is a system or reserved namespace
// that imgbuild must never mutate as a tenant namespace.
func IsProtectedNamespace(ns string) bool {
	if ns == "" || strings.HasPrefix(ns, "kube-") || IsBuildNamespace(ns) {
		return true
	}
	switch ns {
	case "default", "kube-system", "kube-public", "kube-node-lease", "imgbuild-system":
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
