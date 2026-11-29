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
	ManagedBy = "imagebuild"

	// LabelWorkspace is the canonical Workspace label set on workspace namespaces and build objects.
	LabelWorkspace = "workspace.wutz.dev/name"
	// LabelProject is the legacy project label set on project namespaces by older workspace operators.
	LabelProject = "workspace.wutz.dev/project"
	// LabelMember is set on member bindings by the workspace operator.
	LabelMember = "workspace.wutz.dev/member"
	// LabelAggregateToMember aggregates a ClusterRole into the project-edit or
	// project-view role of the workspace operator (value = edit or view).
	LabelAggregateToMember = "workspace.wutz.dev/aggregate-to-member"

	// LabelImageBuild is set on the Job, the pods and the Dockerfile ConfigMap of
	// an ImageBuild (value = ImageBuild name).
	LabelImageBuild = "imagebuild.wutz.dev/image-build"
	// LabelMemberBinding marks the RoleBindings the operator copies into a build
	// namespace for the members of its project.
	LabelMemberBinding = "imagebuild.wutz.dev/member-binding"
	// FinalizerImageBuild keeps an ImageBuild until its build objects in the
	// build namespace are deleted, since owner references cannot cross namespaces.
	FinalizerImageBuild = "imagebuild.wutz.dev/finalizer"

	// DefaultRegistrySecretName is the standalone imagebuild registry Secret name probed first.
	DefaultRegistrySecretName = "imagebuild-registry"
	// RegistrySecretName is the registry robot Secret copied into the build namespace.
	RegistrySecretName = "workspace-registry"
	// LegacyRegistrySecretName is the legacy project registry Secret name kept for compatibility.
	LegacyRegistrySecretName = "project-registry"

	// ProjectMemberBindingPrefix starts the name of the RoleBinding that the workspace operator
	// creates for each member in the project namespace.
	ProjectMemberBindingPrefix = "project-member-"
	// BuildViewRole is the ClusterRole that members get in a build namespace: read
	// access to the builds' Jobs, pods and logs, without the registry credentials.
	BuildViewRole = "imagebuild-build-view"
	// BuildNamespaceSuffix names the build namespace of a project namespace.
	BuildNamespaceSuffix = "-build"
)

// BuildNamespace is the namespace where the image builds of a project run. The
// BuildKit pods need a Localhost seccomp profile and the setuid newuidmap, so the
// namespace enforces the baseline Pod Security level, not restricted.
func BuildNamespace(namespace string) string { return namespace + BuildNamespaceSuffix }

// ProjectOfBuildNamespace is the project namespace of a build namespace.
func ProjectOfBuildNamespace(buildNamespace string) string {
	return strings.TrimSuffix(buildNamespace, BuildNamespaceSuffix)
}

// MemberBinding is the build-namespace RoleBinding of a project member.
func MemberBinding(member string) string { return "imagebuild-member-" + member }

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
