// Package naming holds the label keys, finalizer and object names that the
// imagebuild operator and its clients share.
package naming

import (
	"strings"

	corev1 "k8s.io/api/core/v1"
)

const (
	// LabelManagedBy is set on every object the operator creates.
	LabelManagedBy = "app.kubernetes.io/managed-by"
	// ManagedBy is the LabelManagedBy value of every object the operator creates.
	ManagedBy = "imgbuild"

	// LabelWorkspace is the canonical Workspace label set on workspace namespaces and build objects.
	LabelWorkspace = "workspace.scclabs.dev/name"
	// LabelProject is the legacy project label set on project namespaces by older workspace operators.
	LabelProject = "workspace.scclabs.dev/project"
	// LabelMember is set on member bindings by the workspace operator.
	LabelMember = "workspace.scclabs.dev/member"
	// LabelAggregateToMember aggregates a ClusterRole into the project-edit or
	// project-view role of the workspace operator (value = edit or view).
	LabelAggregateToMember = "workspace.scclabs.dev/aggregate-to-member"

	// LabelImageBuild is set on the Job, the pods and the Dockerfile ConfigMap of
	// an ImageBuild (value = ImageBuild name).
	LabelImageBuild = "imgbuild.scclabs.dev/image-build"
	// LabelPullSecret marks a kubernetes.io/dockerconfigjson Secret in a project
	// namespace whose pull credentials are merged into BuildKit's runtime Docker
	// config so builds can pull private base images (value = "true").
	LabelPullSecret = "imgbuild.scclabs.dev/pull-secret"
	// LabelMemberBinding marks the RoleBindings the operator copies into a build
	// namespace for the members of its project.
	LabelMemberBinding = "imgbuild.scclabs.dev/member-binding"
	// LabelBuildWorkspace identifies the workspace or project of a <ns>-build
	// Namespace without using workspace.scclabs.dev/* labels restricted by
	// workspace-namespace-label-guard.
	LabelBuildWorkspace = "imgbuild.scclabs.dev/workspace"
	// FinalizerImageBuild keeps an ImageBuild until its build objects in the
	// build namespace are deleted, since owner references cannot cross namespaces.
	FinalizerImageBuild = "imgbuild.scclabs.dev/finalizer"

	// DefaultRegistrySecretName is the standalone imagebuild registry Secret name probed first.
	DefaultRegistrySecretName = "imgbuild-registry"
	// RegistrySecretName is the registry robot Secret copied into the build namespace.
	RegistrySecretName = "workspace-registry"
	// LegacyRegistrySecretName is the legacy project registry Secret name kept for compatibility.
	LegacyRegistrySecretName = "project-registry"

	// ProjectMemberBindingPrefix starts the name of the RoleBinding that the workspace operator
	// creates for each member in the project namespace.
	ProjectMemberBindingPrefix = "project-member-"
	// BuildViewRole is the ClusterRole that members get in a build namespace: read
	// access to the builds' Jobs, pods and logs, without the registry credentials.
	BuildViewRole = "imgbuild-build-view"
	// BuildNamespaceSuffix names the build namespace of a project namespace.
	BuildNamespaceSuffix = "-build"
)

// BuildNamespace is the namespace where the image builds of a project run.
// In the default userspace mode the namespace enforces the restricted Pod
// Security level; in buildkit mode it enforces baseline for Localhost seccomp
// and setuid newuidmap.
func BuildNamespace(namespace string) string { return namespace + BuildNamespaceSuffix }

// ProjectOfBuildNamespace is the project namespace of a build namespace.
func ProjectOfBuildNamespace(buildNamespace string) string {
	return strings.TrimSuffix(buildNamespace, BuildNamespaceSuffix)
}

// MemberBinding is the build-namespace RoleBinding of a project member.
func MemberBinding(member string) string { return "imgbuild-member-" + member }

// BuildRegistrySecret is the per-build runtime Docker config Secret created in
// the build namespace for one ImageBuild.
func BuildRegistrySecret(buildName string) string { return buildName + "-registry" }

// WorkspaceOfNamespace resolves the workspace or project identifier for ns,
// falling back to ns.Name so builds also run in unlabeled standalone namespaces.
func WorkspaceOfNamespace(ns *corev1.Namespace) string {
	if ns == nil {
		return ""
	}
	if ws := strings.TrimSpace(ns.Labels[LabelWorkspace]); ws != "" {
		return ws
	}
	if proj := strings.TrimSpace(ns.Labels[LabelProject]); proj != "" {
		return proj
	}
	return ns.Name
}
