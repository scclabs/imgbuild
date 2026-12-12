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
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
)

// ImageBuildTemplateSpec defines a reusable template that spawns immutable ImageBuild runs
// on a cron schedule or on-demand via the imgbuild.scclabs.dev/trigger annotation.
type ImageBuildTemplateSpec struct {
	// template is the ImageBuildSpec stamped onto each created ImageBuild.
	Template ImageBuildSpec `json:"template"`
	// schedule is an optional 5-field UTC cron expression (e.g. "0 2 * * 0").
	// +optional
	// +kubebuilder:validation:MaxLength=64
	Schedule string `json:"schedule,omitempty"`
	// suspend pauses scheduled executions while still allowing manual annotation triggers.
	// +optional
	Suspend bool `json:"suspend,omitempty"`
	// successfulBuildsHistoryLimit caps retained succeeded ImageBuilds owned by this template.
	// +optional
	// +kubebuilder:default=5
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Maximum=100
	SuccessfulBuildsHistoryLimit *int32 `json:"successfulBuildsHistoryLimit,omitempty"`
	// failedBuildsHistoryLimit caps retained failed ImageBuilds owned by this template.
	// +optional
	// +kubebuilder:default=3
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Maximum=100
	FailedBuildsHistoryLimit *int32 `json:"failedBuildsHistoryLimit,omitempty"`
}

// ImageBuildTemplateStatus reports the observed state of ImageBuildTemplate.
type ImageBuildTemplateStatus struct {
	// observedGeneration is the most recent spec generation observed by the controller.
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`
	// lastScheduleTime is the last time a scheduled build was created.
	// +optional
	LastScheduleTime *metav1.Time `json:"lastScheduleTime,omitempty"`
	// lastBuildName is the name of the most recently created ImageBuild.
	// +optional
	LastBuildName string `json:"lastBuildName,omitempty"`
	// lastTriggerNonce is the most recently honored imgbuild.scclabs.dev/trigger annotation value.
	// +optional
	LastTriggerNonce string `json:"lastTriggerNonce,omitempty"`
	// conditions represent the latest available observations of the template state.
	// +optional
	// +listType=map
	// +listMapKey=type
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:shortName=imbt,categories=imgbuild
// +kubebuilder:printcolumn:name="Schedule",type=string,JSONPath=`.spec.schedule`
// +kubebuilder:printcolumn:name="Suspend",type=boolean,JSONPath=`.spec.suspend`
// +kubebuilder:printcolumn:name="LastBuild",type=string,JSONPath=`.status.lastBuildName`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`

// ImageBuildTemplate instantiates immutable ImageBuild objects on a cron schedule or manual trigger.
type ImageBuildTemplate struct {
	metav1.TypeMeta `json:",inline"`

	// +optional
	metav1.ObjectMeta `json:"metadata,omitzero"`

	// +optional
	Spec ImageBuildTemplateSpec `json:"spec"`

	// +optional
	Status ImageBuildTemplateStatus `json:"status,omitzero"`
}

// +kubebuilder:object:root=true

// ImageBuildTemplateList contains a list of ImageBuildTemplate.
type ImageBuildTemplateList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitzero"`
	Items           []ImageBuildTemplate `json:"items"`
}

func init() {
	SchemeBuilder.Register(func(s *runtime.Scheme) error {
		s.AddKnownTypes(SchemeGroupVersion, &ImageBuildTemplate{}, &ImageBuildTemplateList{})
		return nil
	})
}
