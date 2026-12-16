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
	"context"
	"strings"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	v1 "github.com/scclabs/imgbuild/api/v1alpha1"
	"github.com/scclabs/imgbuild/pkg/imagebuild"
	"github.com/scclabs/imgbuild/pkg/metrics"
)

// observeBuild maps the Job, and the pod it ran, to the phase and stage of the build.
func (r *ImageBuildReconciler) observeBuild(ctx context.Context, b *v1.ImageBuild, job *batchv1.Job, opts imagebuild.Options) ctrl.Result {
	if job.Status.StartTime != nil {
		b.Status.StartTime = job.Status.StartTime
	}
	pod, _ := r.buildPod(ctx, opts.Namespace(), b.Name)
	if pod != nil {
		if commit := extractCloneCommit(pod); commit != "" {
			b.Status.Commit = commit
		}
		if stage := deriveBuildStage(pod); stage != "" {
			b.Status.Stage = stage
		}
	}
	if c := jobCondition(job, batchv1.JobComplete); c != nil || job.Status.Succeeded > 0 {
		var result imagebuild.TerminationResult
		mainContainer := imagebuild.ContainerPush
		if b.Spec.Source.Image != nil {
			mainContainer = imagebuild.ContainerCopy
		}
		var t *corev1.ContainerStateTerminated
		if pod != nil {
			t = containerTerminated(pod, mainContainer)
		}
		if (pod == nil || t == nil) && time.Since(completionRefTime(c, job, b)) < 10*digestWait {
			// The pod informer lags the Job informer; wait briefly for the digest.
			return ctrl.Result{RequeueAfter: digestWait}
		}
		if pod != nil {
			if t != nil && t.ExitCode == 0 {
				result = imagebuild.ParseTerminationResult(t.Message)
			}
			if durs := extractStageDurations(pod); len(durs) > 0 {
				b.Status.StageDurations = durs
			}
		}
		b.Status.Phase = v1.ImageBuildSucceeded
		b.Status.Stage = v1.ImageBuildStageCompleted
		b.Status.Message = ""
		b.Status.Images = opts.Config.ImageRefsFor(b.Namespace, b.Spec.Destination)
		b.Status.Digest = result.Digest
		b.Status.SizeBytes = result.SizeBytes
		b.Status.LayerCount = result.LayerCount
		b.Status.Warnings = result.Warnings
		b.Status.CompletionTime = resolveJobCompletionTime(job, c)
		readyMsg := "image built and pushed successfully"
		if b.Spec.Source.Image != nil {
			readyMsg = "image imported and pushed successfully"
		}
		setBuildCondition(&b.Status.Conditions, b.Generation, v1.ConditionReady,
			metav1.ConditionTrue, "BuildSucceeded", readyMsg)
		return ctrl.Result{}
	}
	if c := jobCondition(job, batchv1.JobFailed); c != nil {
		msg := c.Message
		if msg == "" {
			msg = c.Reason
		}
		reason := reasonBuildFailed
		if pod != nil {
			if durs := extractStageDurations(pod); len(durs) > 0 {
				b.Status.StageDurations = durs
			}
			if detail, failContainer := failureDetailWithContainer(pod); detail != "" {
				msg += ", " + detail
				reason = failureReasonForContainer(failContainer)
			}
		}
		if c.Reason == "DeadlineExceeded" {
			reason = "Timeout"
		}
		msg = withoutExitStatusNote(msg, pod)
		b.Status.CompletionTime = resolveJobCompletionTime(job, c)
		failBuildWithReason(b, reason, truncate(msg, maxMessageBytes))
		return ctrl.Result{}
	}
	if job.Status.Active > 0 {
		b.Status.Phase = v1.ImageBuildRunning
		r.setBuildPending(opts.Namespace(), b.Name, false)
		setBuildCondition(&b.Status.Conditions, b.Generation, v1.ConditionReady,
			metav1.ConditionFalse, "Running", "build pod is running")
	} else if b.Status.Phase != v1.ImageBuildRunning {
		b.Status.Phase = v1.ImageBuildPending
		r.setBuildPending(opts.Namespace(), b.Name, true)
	}
	b.Status.Message = ""
	if pod != nil {
		if msg := startProblem(pod); msg != "" {
			b.Status.Message = msg
		}
	}
	return ctrl.Result{}
}

func deriveBuildStage(pod *corev1.Pod) v1.ImageBuildStage {
	if pod == nil {
		return ""
	}
	var last v1.ImageBuildStage
	for _, s := range allStatuses(pod) {
		var stage v1.ImageBuildStage
		switch s.Name {
		case imagebuild.ContainerClone:
			stage = v1.ImageBuildStageCloning
		case imagebuild.ContainerBuild:
			stage = v1.ImageBuildStageBuilding
		case imagebuild.ContainerPush:
			stage = v1.ImageBuildStagePushing
		case imagebuild.ContainerCopy:
			stage = v1.ImageBuildStageCopying
		default:
			continue
		}
		if s.State.Running != nil {
			return stage
		}
		if s.State.Terminated != nil {
			last = stage
		}
	}
	return last
}

func extractCloneCommit(pod *corev1.Pod) string {
	if t := containerTerminated(pod, imagebuild.ContainerClone); t != nil && t.ExitCode == 0 {
		return imagebuild.ParseCommit(t.Message)
	}
	return ""
}

func extractStageDurations(pod *corev1.Pod) map[string]string {
	if pod == nil {
		return nil
	}
	var out map[string]string
	for _, s := range allStatuses(pod) {
		t := s.State.Terminated
		if t == nil || t.StartedAt.IsZero() || t.FinishedAt.IsZero() {
			continue
		}
		if dur := t.FinishedAt.Sub(t.StartedAt.Time); dur >= 0 {
			if out == nil {
				out = map[string]string{}
			}
			out[s.Name] = dur.Round(time.Millisecond).String()
		}
	}
	return out
}

func resolveJobCompletionTime(job *batchv1.Job, cond *batchv1.JobCondition) *metav1.Time {
	if job != nil && job.Status.CompletionTime != nil && !job.Status.CompletionTime.IsZero() {
		t := *job.Status.CompletionTime
		return &t
	}
	if cond != nil && !cond.LastTransitionTime.IsZero() {
		t := cond.LastTransitionTime
		return &t
	}
	now := metav1.Now()
	return &now
}

func (r *ImageBuildReconciler) recordTerminalMetrics(b *v1.ImageBuild) {
	for stage, rawDur := range b.Status.StageDurations {
		if dur, err := time.ParseDuration(rawDur); err == nil && dur > 0 {
			metrics.ObserveStageDuration(stage, dur)
		}
	}
	reason := "Completed"
	if c := meta.FindStatusCondition(b.Status.Conditions, v1.ConditionReady); c != nil && c.Reason != "" {
		reason = c.Reason
	}
	var dur time.Duration
	if b.Status.StartTime != nil && b.Status.CompletionTime != nil {
		dur = b.Status.CompletionTime.Sub(b.Status.StartTime.Time)
	} else if !b.CreationTimestamp.IsZero() {
		end := time.Now()
		if b.Status.CompletionTime != nil && !b.Status.CompletionTime.IsZero() {
			end = b.Status.CompletionTime.Time
		}
		dur = end.Sub(b.CreationTimestamp.Time)
	}
	metrics.ObserveBuildCompleted(string(b.Status.Phase), reason, dur)
}

func failureReasonForContainer(container string) string {
	switch container {
	case imagebuild.ContainerClone:
		return "CloneFailed"
	case imagebuild.ContainerBuild:
		return reasonBuildFailed
	case imagebuild.ContainerPush:
		return "PushFailed"
	case imagebuild.ContainerCopy:
		return "CopyFailed"
	default:
		return reasonBuildFailed
	}
}

// withoutExitStatusNote adds an explanation when the Job failed but no build
// container reported an exit status. This happens when the build pod was deleted,
// evicted, or preempted, and the Job only reports "backoff limit".
func withoutExitStatusNote(msg string, pod *corev1.Pod) string {
	if pod != nil {
		if _, container := failureDetailWithContainer(pod); container != "" {
			return msg
		}
	}
	return msg + "; the build pod ended without a container exit status (deleted, evicted, or preempted)"
}

// completionRefTime picks the most accurate timestamp for when a Job finished
// so the digest wait window always converges even when the JobComplete
// condition has not been recorded yet.
func completionRefTime(c *batchv1.JobCondition, job *batchv1.Job, b *v1.ImageBuild) time.Time {
	if c != nil && !c.LastTransitionTime.IsZero() {
		return c.LastTransitionTime.Time
	}
	if job != nil && job.Status.CompletionTime != nil && !job.Status.CompletionTime.IsZero() {
		return job.Status.CompletionTime.Time
	}
	if b != nil && b.Status.StartTime != nil && !b.Status.StartTime.IsZero() {
		return b.Status.StartTime.Time
	}
	if b != nil && !b.CreationTimestamp.IsZero() {
		return b.CreationTimestamp.Time
	}
	return time.Time{}
}

func failureDetailWithContainer(pod *corev1.Pod) (string, string) {
	for _, s := range allStatuses(pod) {
		t := s.State.Terminated
		if t == nil || t.ExitCode == 0 {
			continue
		}
		msg := imagebuild.ExitMessage(s.Name, t.ExitCode)
		if m := strings.TrimSpace(t.Message); m != "" {
			msg += ": " + tail(m, maxMessageBytes/2)
		}
		return msg, s.Name
	}
	return "", ""
}

func allStatuses(pod *corev1.Pod) []corev1.ContainerStatus {
	out := make([]corev1.ContainerStatus, 0, len(pod.Status.InitContainerStatuses)+len(pod.Status.ContainerStatuses))
	out = append(out, pod.Status.InitContainerStatuses...)
	return append(out, pod.Status.ContainerStatuses...)
}

// startProblem describes why a container of the pod cannot start, or returns "".
func startProblem(pod *corev1.Pod) string {
	for _, s := range allStatuses(pod) {
		w := s.State.Waiting
		if w == nil {
			continue
		}
		switch w.Reason {
		case "CreateContainerConfigError", "CreateContainerError", "RunContainerError",
			"ErrImagePull", "ImagePullBackOff", "InvalidImageName":
			msg := "the " + s.Name + " container cannot start on node " + pod.Spec.NodeName + ": " + w.Reason
			if w.Message != "" {
				msg += ": " + w.Message
			}
			return truncate(msg, maxMessageBytes)
		}
	}
	return ""
}

// buildPod returns the newest pod of the build, or nil when there is none.
func (r *ImageBuildReconciler) buildPod(ctx context.Context, bns, buildName string) (*corev1.Pod, error) {
	pods := &corev1.PodList{}
	if err := r.List(ctx, pods, client.MatchingFields{indexPodBuildKey: podBuildKey(bns, buildName)}); err != nil {
		return nil, err
	}
	var newest *corev1.Pod
	for i := range pods.Items {
		p := &pods.Items[i]
		if newest == nil || p.CreationTimestamp.After(newest.CreationTimestamp.Time) {
			newest = p
		}
	}
	return newest, nil
}

// containerTerminated is the terminated state of the named container, or nil.
func containerTerminated(pod *corev1.Pod, name string) *corev1.ContainerStateTerminated {
	for _, s := range allStatuses(pod) {
		if s.Name == name && s.State.Terminated != nil {
			return s.State.Terminated
		}
	}
	return nil
}

func jobCondition(job *batchv1.Job, t batchv1.JobConditionType) *batchv1.JobCondition {
	for i := range job.Status.Conditions {
		if c := &job.Status.Conditions[i]; c.Type == t && c.Status == corev1.ConditionTrue {
			return c
		}
	}
	return nil
}
