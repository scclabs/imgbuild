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

package controller

import (
	"testing"

	corev1 "k8s.io/api/core/v1"

	v1 "github.com/scclabs/imgbuild/api/v1alpha1"
	"github.com/scclabs/imgbuild/pkg/imagebuild"
)

// The failure Event reason must match the Ready condition reason, so a failed
// build reports the same cause in both places.
func TestFailureEventReasonMatchesReadyCondition(t *testing.T) {
	b := &v1.ImageBuild{}
	failBuildWithReason(b, "ValidationFailed", "registry override rejected")
	if got := failureEventReason(b); got != "ValidationFailed" {
		t.Fatalf("expected ValidationFailed event reason, got %q", got)
	}

	timeout := &v1.ImageBuild{}
	failBuildWithReason(timeout, "Timeout", "deadline exceeded")
	if got := failureEventReason(timeout); got != "Timeout" {
		t.Fatalf("expected Timeout event reason, got %q", got)
	}

	none := &v1.ImageBuild{}
	if got := failureEventReason(none); got != reasonBuildFailed {
		t.Fatalf("expected fallback %q, got %q", reasonBuildFailed, got)
	}
}

// A failed Job whose pod left no exit status must say why, not only "backoff limit".
func TestWithoutExitStatusNoteExplainsMissingExitStatus(t *testing.T) {
	const base = "Job has reached the specified backoff limit"
	if got := withoutExitStatusNote(base, nil); got == base {
		t.Fatalf("expected a note when the pod is gone, got %q", got)
	}
	exited := &corev1.Pod{Status: corev1.PodStatus{ContainerStatuses: []corev1.ContainerStatus{{
		Name:  imagebuild.ContainerBuild,
		State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 1}},
	}}}}
	if got := withoutExitStatusNote(base, exited); got != base {
		t.Fatalf("expected no note when a container exited, got %q", got)
	}
}
