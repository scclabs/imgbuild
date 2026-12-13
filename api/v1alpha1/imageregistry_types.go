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
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
)

// PushSecretMode controls whether ImageRegistry provisions a Harbor push Secret and where it is placed.
// +kubebuilder:validation:Enum=BuildNamespace;None;SameNamespace
type PushSecretMode string

const (
	// PushSecretBuildNamespace provisions the push Secret and pull Secret in the
	// isolated companion build Namespace (<ns>-build) (default).
	PushSecretBuildNamespace PushSecretMode = "BuildNamespace"
	// PushSecretNone provisions only a pull Secret in the tenant Namespace.
	PushSecretNone PushSecretMode = "None"
	// PushSecretSameNamespace also provisions a push Secret in the tenant Namespace.
	PushSecretSameNamespace PushSecretMode = "SameNamespace"
)

// DeletionPolicy controls what happens to the backing Harbor project when ImageRegistry is deleted.
// +kubebuilder:validation:Enum=Retain;Delete
type DeletionPolicy string

const (
	// DeletionRetain revokes robot credentials and Secrets but retains the Harbor project (default).
	DeletionRetain DeletionPolicy = "Retain"
	// DeletionDelete also deletes the Harbor project when it is empty and owned by this Namespace.
	DeletionDelete DeletionPolicy = "Delete"
)

// ConditionReady is the standard readiness condition type for ImageRegistry.
const ConditionReady = "Ready"

// ImageRegistrySpec configures Harbor project and credential provisioning for
// the Namespace containing this singleton resource (metadata.name == "default").
// +kubebuilder:validation:XValidation:rule="has(oldSelf.project) == has(self.project) && (!has(self.project) || oldSelf.project == self.project)",message="spec.project is immutable"
type ImageRegistrySpec struct {
	// enabled toggles Harbor project and credential provisioning for this namespace.
	// Defaults to true when omitted.
	// +optional
	Enabled *bool `json:"enabled,omitempty"`
	// project optionally overrides the Harbor project name.
	// Empty defaults to the operator projectPrefix + metadata.namespace.
	// Immutable once set or left empty.
	// +optional
	// +kubebuilder:validation:MinLength=2
	// +kubebuilder:validation:MaxLength=255
	// +kubebuilder:validation:Pattern="^[a-z0-9]([-a-z0-9._]*[a-z0-9])?$"
	// +kubebuilder:validation:XValidation:rule="self != 'library'",message="spec.project must not use the reserved name library"
	Project string `json:"project,omitempty"`
	// storageQuota optionally caps Harbor project storage usage (e.g. "200Gi").
	// Empty uses the operator default (--harbor-storage-quota-bytes).
	// +optional
	StorageQuota *resource.Quantity `json:"storageQuota,omitempty"`
	// allowAdopt permits binding to an existing Harbor project that does not carry
	// this namespace's ownership label.
	// +optional
	AllowAdopt bool `json:"allowAdopt,omitempty"`
	// oidcAdminGroup optionally names a Harbor OIDC user group to grant ProjectAdmin
	// access on this Harbor project.
	// +optional
	// +kubebuilder:validation:MaxLength=255
	OIDCAdminGroup string `json:"oidcAdminGroup,omitempty"`
	// attachToDefaultSA appends the managed pull Secret to the Namespace's default
	// ServiceAccount imagePullSecrets (defaults to true when omitted).
	// +optional
	AttachToDefaultSA *bool `json:"attachToDefaultSA,omitempty"`
	// pushSecret controls whether a push robot Secret is provisioned and where it is placed.
	// Defaults to BuildNamespace.
	// +kubebuilder:default=BuildNamespace
	// +optional
	PushSecret PushSecretMode `json:"pushSecret,omitempty"`
	// deletionPolicy controls whether deleting this resource deletes the Harbor project
	// when empty and owned by this Namespace. Defaults to Retain.
	// +kubebuilder:default=Retain
	// +optional
	DeletionPolicy DeletionPolicy `json:"deletionPolicy,omitempty"`
	// tagRetention optionally configures Harbor project tag retention cleanup rules.
	// +optional
	TagRetention *TagRetentionPolicy `json:"tagRetention,omitempty"`
	// immutableTagPatterns optionally configures Harbor immutable tag patterns (e.g. "v*").
	// +optional
	// +kubebuilder:validation:MaxItems=16
	ImmutableTagPatterns []string `json:"immutableTagPatterns,omitempty"`
	// autoScan optionally toggles automatic Harbor vulnerability scanning on image push.
	// +optional
	AutoScan *bool `json:"autoScan,omitempty"`
}

// TagRetentionPolicy declares a Harbor project tag retention rule.
type TagRetentionPolicy struct {
	// keepLastCount retains the most recently pushed N tags per repository.
	// +optional
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=1000
	KeepLastCount *int32 `json:"keepLastCount,omitempty"`
	// keepDays retains tags pushed within the last N days.
	// +optional
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=3650
	KeepDays *int32 `json:"keepDays,omitempty"`
	// excludeTagPattern protects matching tags (e.g. "v*") from retention deletion.
	// +optional
	// +kubebuilder:validation:MaxLength=128
	ExcludeTagPattern string `json:"excludeTagPattern,omitempty"`
	// schedule is the Harbor retention cron schedule (defaults to "0 0 2 * * *").
	// +optional
	// +kubebuilder:validation:MaxLength=64
	Schedule string `json:"schedule,omitempty"`
}

// ImageRegistryStatus defines the observed state of ImageRegistry.
type ImageRegistryStatus struct {
	// observedGeneration is the most recent spec generation observed by the controller.
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`
	// phase is Ready | Conflict | Error | Disabled.
	// +optional
	// +kubebuilder:validation:Enum=Ready;Conflict;Error;Disabled
	Phase string `json:"phase,omitempty"`
	// project is the Harbor project name backing this namespace.
	// +optional
	Project string `json:"project,omitempty"`
	// projectID is Harbor's numeric project identifier.
	// +optional
	ProjectID int64 `json:"projectID,omitempty"`
	// projectURL is the direct Harbor Web UI URL for this project.
	// +optional
	ProjectURL string `json:"projectURL,omitempty"`
	// ociPrefix is the full OCI image prefix for this namespace (e.g. "registry.example.com/team-a").
	// +optional
	OCIPrefix string `json:"ociPrefix,omitempty"`
	// publicOciPrefix is the OCI image prefix for shared platform public images.
	// +optional
	PublicOCIPrefix string `json:"publicOciPrefix,omitempty"`
	// pullSecret is the pull Secret name provisioned in the tenant namespace.
	// +optional
	PullSecret string `json:"pullSecret,omitempty"`
	// pushSecret is the push Secret name provisioned (in <ns>-build or <ns>).
	// +optional
	PushSecret string `json:"pushSecret,omitempty"`
	// storageQuota is the effective Harbor project storage quota.
	// +optional
	StorageQuota *resource.Quantity `json:"storageQuota,omitempty"`
	// storageUsed is the observed Harbor project storage usage, when reported by Harbor.
	// +optional
	StorageUsed *resource.Quantity `json:"storageUsed,omitempty"`
	// message explains conflict, disabled, or error states.
	// +optional
	Message string `json:"message,omitempty"`
	// lastRotatedNonce records the most recently honored imgbuild.scclabs.dev/rotate-at annotation value.
	// +optional
	LastRotatedNonce string `json:"lastRotatedNonce,omitempty"`
	// conditions represent the latest available observations of the ImageRegistry state.
	// +listType=map
	// +listMapKey=type
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:scope=Namespaced,shortName=imr,categories=imgbuild
// +kubebuilder:printcolumn:name="Phase",type=string,JSONPath=`.status.phase`
// +kubebuilder:printcolumn:name="Project",type=string,JSONPath=`.status.project`
// +kubebuilder:printcolumn:name="OCI",type=string,JSONPath=`.status.ociPrefix`
// +kubebuilder:printcolumn:name="Ready",type=string,JSONPath=`.status.conditions[?(@.type=="Ready")].status`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
// +kubebuilder:validation:XValidation:rule="self.metadata.name == 'default'",message="ImageRegistry is a per-namespace singleton whose metadata.name must be 'default'"

// ImageRegistry provisions a Harbor project and dual-slot rotating pull/push
// robot credentials for a tenant Namespace.
type ImageRegistry struct {
	metav1.TypeMeta `json:",inline"`

	// +optional
	metav1.ObjectMeta `json:"metadata,omitzero"`

	// +optional
	Spec ImageRegistrySpec `json:"spec"`

	// +optional
	Status ImageRegistryStatus `json:"status,omitzero"`
}

// +kubebuilder:object:root=true

// ImageRegistryList contains a list of ImageRegistry.
type ImageRegistryList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitzero"`
	Items           []ImageRegistry `json:"items"`
}

func init() {
	SchemeBuilder.Register(func(s *runtime.Scheme) error {
		s.AddKnownTypes(SchemeGroupVersion, &ImageRegistry{}, &ImageRegistryList{})
		return nil
	})
}
