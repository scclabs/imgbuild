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
	"fmt"
	"slices"
	"strings"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"

	v1 "github.com/scclabs/imgbuild/api/v1alpha1"
	"github.com/scclabs/imgbuild/pkg/imagebuild"
	"github.com/scclabs/imgbuild/pkg/naming"
)

type multiArchPrereqs struct {
	pushName string
	pulls    []string
	loaded   bool
}

type platformStepOutcome struct {
	done       bool
	failed     bool
	active     bool
	waitDigest bool
	waitRes    *ctrl.Result
}

// reconcileMultiArchBuild orchestrates native per-platform sub-Jobs followed by
// a pure-Go OCI Image Index aggregation Job under restricted PSS.
func (r *ImageBuildReconciler) reconcileMultiArchBuild(
	ctx context.Context,
	b *v1.ImageBuild,
	bns string,
	baseOpts imagebuild.Options,
) (ctrl.Result, error) {
	if b.Status.PlatformDigests == nil {
		b.Status.PlatformDigests = map[string]string{}
	}

	var (
		prereqs    multiArchPrereqs
		allReady   = true
		anyActive  bool
		waitDigest bool
	)

	for _, plat := range b.Spec.Platforms {
		out, err := r.reconcilePlatformSubJob(ctx, b, bns, string(plat), baseOpts, &prereqs)
		if err != nil {
			return ctrl.Result{}, err
		}
		if out.waitRes != nil {
			return *out.waitRes, nil
		}
		if out.failed {
			return ctrl.Result{}, nil
		}
		if !out.done {
			allReady = false
		}
		anyActive = anyActive || out.active
		waitDigest = waitDigest || out.waitDigest
	}

	if !allReady {
		if anyActive {
			b.Status.Phase = v1.ImageBuildRunning
			setBuildCondition(&b.Status.Conditions, b.Generation, v1.ConditionReady,
				metav1.ConditionFalse, "Running", "platform builds are running")
		} else if b.Status.Phase != v1.ImageBuildRunning {
			b.Status.Phase = v1.ImageBuildPending
		}
		if waitDigest {
			return ctrl.Result{RequeueAfter: digestWait}, nil
		}
		return ctrl.Result{}, nil
	}

	return r.reconcileIndexJob(ctx, b, bns, prereqs.pushName)
}

func (r *ImageBuildReconciler) reconcilePlatformSubJob(
	ctx context.Context,
	b *v1.ImageBuild,
	bns, pStr string,
	baseOpts imagebuild.Options,
	prereqs *multiArchPrereqs,
) (platformStepOutcome, error) {
	jobName := imagebuild.PlatformJobName(b.Name, pStr)
	job := &batchv1.Job{}
	err := r.Get(ctx, types.NamespacedName{Namespace: bns, Name: jobName}, job)
	if apierrors.IsNotFound(err) {
		if b.Status.PlatformDigests[pStr] != "" {
			return platformStepOutcome{done: true}, nil
		}
		if b.Status.Phase == v1.ImageBuildRunning {
			now := metav1.Now()
			b.Status.CompletionTime = &now
			failBuildWithReason(b, "JobRemoved",
				fmt.Sprintf("platform %s build job %s/%s was deleted before completion", pStr, bns, jobName))
			return platformStepOutcome{failed: true}, nil
		}
		return r.createPlatformSubJob(ctx, b, bns, pStr, jobName, baseOpts, prereqs)
	}
	if err != nil {
		return platformStepOutcome{}, err
	}
	return r.observePlatformSubJob(ctx, b, bns, pStr, jobName, job), nil
}

func (r *ImageBuildReconciler) createPlatformSubJob(
	ctx context.Context,
	b *v1.ImageBuild,
	bns, pStr, jobName string,
	baseOpts imagebuild.Options,
	prereqs *multiArchPrereqs,
) (platformStepOutcome, error) {
	if !prereqs.loaded {
		pushName, pulls, waitRes, err := r.prepareBuildPrerequisites(ctx, b, bns)
		if err != nil {
			return platformStepOutcome{}, err
		}
		if waitRes != nil {
			return platformStepOutcome{waitRes: waitRes}, nil
		}
		prereqs.pushName = pushName
		prereqs.pulls = pulls
		prereqs.loaded = true
	}
	subOpts := baseOpts
	subOpts.JobName = jobName
	subOpts.JobRole = imagebuild.JobRolePlatform
	subOpts.Platform = pStr
	subOpts.PushSecretName = prereqs.pushName
	subOpts.PullSecretNames = slices.Clone(prereqs.pulls)
	var ephPush, ephPull string
	if r.usesTokenExchange(b) {
		var waitRes *ctrl.Result
		var terr error
		ephPush, ephPull, waitRes, terr = r.prepareJobAuthSecrets(ctx, b, bns, jobName, true)
		if terr != nil {
			return platformStepOutcome{}, terr
		}
		if waitRes != nil {
			return platformStepOutcome{waitRes: waitRes}, nil
		}
		subOpts.PushSecretName = ephPush
		if ephPull != "" {
			subOpts.PullSecretNames = append(subOpts.PullSecretNames, ephPull)
		}
	}
	subOpts.DestinationOverride = []string{
		imagebuild.PlatformTempRef(r.Config, b.Namespace, b.Name, b.Spec.Destination, pStr),
	}
	subJob, err := imagebuild.Job(subOpts)
	if err != nil {
		r.deleteJobAuthSecretsByNames(ctx, bns, ephPush, ephPull)
		failBuildWithReason(b, "RenderFailed", err.Error())
		return platformStepOutcome{failed: true}, nil
	}
	if cerr := r.Create(ctx, subJob); cerr != nil {
		if !apierrors.IsAlreadyExists(cerr) {
			r.deleteJobAuthSecretsByNames(ctx, bns, ephPush, ephPull)
			return platformStepOutcome{}, cerr
		}
		_ = r.Get(ctx, types.NamespacedName{Namespace: bns, Name: subJob.Name}, subJob)
	}
	if ephPush != "" || ephPull != "" {
		if oerr := r.attachJobOwnerRef(ctx, b, bns, subJob, ephPush, ephPull); oerr != nil {
			return platformStepOutcome{}, oerr
		}
	}
	return platformStepOutcome{}, nil
}

func (r *ImageBuildReconciler) observePlatformSubJob(
	ctx context.Context,
	b *v1.ImageBuild,
	bns, pStr, jobName string,
	job *batchv1.Job,
) platformStepOutcome {
	if job.Status.StartTime != nil && (b.Status.StartTime == nil || job.Status.StartTime.Before(b.Status.StartTime)) {
		b.Status.StartTime = job.Status.StartTime
	}
	pod, _ := r.jobPod(ctx, bns, b.Name, jobName)
	if pod != nil && b.Status.Commit == "" {
		if commit := extractCloneCommit(pod); commit != "" {
			b.Status.Commit = commit
		}
	}
	if c := jobCondition(job, batchv1.JobFailed); c != nil {
		r.deleteJobAuthSecretsByNames(ctx, bns, ephemeralAuthSecretName(jobName, "push"), ephemeralAuthSecretName(jobName, "pull"))
		msg := fmt.Sprintf("platform %s build failed: %s", pStr, c.Message)
		if pod != nil {
			observePodStageMetrics(pod)
			if detail := failureDetail(pod); detail != "" {
				msg += ", " + detail
			}
		}
		// Keep failed platform Job for log inspection (matching single-arch behavior),
		// unless retain-job is explicitly false. Cancel sibling active Jobs via collectJob/delete.
		failBuildWithReason(b, "PlatformBuildFailed", truncate(msg, maxMessageBytes))
		if job.Status.CompletionTime != nil {
			b.Status.CompletionTime = job.Status.CompletionTime
		} else {
			now := metav1.Now()
			b.Status.CompletionTime = &now
		}
		return platformStepOutcome{failed: true}
	}
	if c := jobCondition(job, batchv1.JobComplete); c != nil || job.Status.Succeeded > 0 {
		out := observeCompletedPlatformSubJob(b, pStr, c, job, pod)
		if out.done || out.failed {
			r.deleteJobAuthSecretsByNames(ctx, bns, ephemeralAuthSecretName(jobName, "push"), ephemeralAuthSecretName(jobName, "pull"))
		}
		return out
	}
	if job.Status.Active > 0 {
		if pod != nil {
			if st := deriveBuildStage(pod); st != "" {
				b.Status.Stage = st
			}
		}
		return platformStepOutcome{active: true}
	}
	return platformStepOutcome{}
}

func observeCompletedPlatformSubJob(
	b *v1.ImageBuild,
	pStr string,
	c *batchv1.JobCondition,
	job *batchv1.Job,
	pod *corev1.Pod,
) platformStepOutcome {
	if b.Status.PlatformDigests[pStr] != "" {
		return platformStepOutcome{done: true}
	}
	if pod != nil {
		t := containerTerminated(pod, imagebuild.ContainerPush)
		if t == nil && time.Since(completionRefTime(c, job, b)) < 10*digestWait {
			return platformStepOutcome{waitDigest: true}
		}
		if t != nil && t.ExitCode == 0 {
			if d := imagebuild.ParseDigest(t.Message); d != "" {
				b.Status.PlatformDigests[pStr] = d
			}
		}
		observePodStageMetrics(pod)
	}
	if b.Status.PlatformDigests[pStr] == "" {
		now := metav1.Now()
		b.Status.CompletionTime = &now
		failBuildWithReason(b, "MissingPlatformDigest",
			fmt.Sprintf("platform %s build succeeded without reporting a manifest digest", pStr))
		return platformStepOutcome{failed: true}
	}
	return platformStepOutcome{done: true}
}

func (r *ImageBuildReconciler) reconcileIndexJob(
	ctx context.Context,
	b *v1.ImageBuild,
	bns, pushName string,
) (ctrl.Result, error) {
	indexJobName := imagebuild.IndexJobName(b.Name)
	job := &batchv1.Job{}
	err := r.Get(ctx, types.NamespacedName{Namespace: bns, Name: indexJobName}, job)
	if apierrors.IsNotFound(err) {
		var ephPush string
		if r.usesTokenExchange(b) {
			var waitRes *ctrl.Result
			var terr error
			ephPush, _, waitRes, terr = r.prepareJobAuthSecrets(ctx, b, bns, indexJobName, false)
			if terr != nil {
				return ctrl.Result{}, terr
			}
			if waitRes != nil {
				return *waitRes, nil
			}
			pushName = ephPush
		} else if pushName == "" {
			pushName = strings.TrimSpace(b.Spec.Destination.CredentialsSecretRef)
			if pushName == "" {
				pushName = naming.DefaultPushSecretName
			}
		}
		idxJob, rerr := imagebuild.IndexJob(imagebuild.IndexJobOptions{
			Name:            b.Name,
			SourceNamespace: b.Namespace,
			PushSecretName:  pushName,
			PlatformDigests: b.Status.PlatformDigests,
			Destination:     b.Spec.Destination,
			Config:          r.Config,
		})
		if rerr != nil {
			r.deleteJobAuthSecretsByNames(ctx, bns, ephPush)
			failBuildWithReason(b, "IndexRenderFailed", rerr.Error())
			return ctrl.Result{}, nil
		}
		if cerr := r.Create(ctx, idxJob); cerr != nil {
			if !apierrors.IsAlreadyExists(cerr) {
				r.deleteJobAuthSecretsByNames(ctx, bns, ephPush)
				return ctrl.Result{}, cerr
			}
			_ = r.Get(ctx, types.NamespacedName{Namespace: bns, Name: idxJob.Name}, idxJob)
		}
		if ephPush != "" {
			if oerr := r.attachJobOwnerRef(ctx, b, bns, idxJob, ephPush); oerr != nil {
				return ctrl.Result{}, oerr
			}
		}
		b.Status.Phase = v1.ImageBuildRunning
		b.Status.Stage = v1.ImageBuildStageIndexing
		setBuildCondition(&b.Status.Conditions, b.Generation, v1.ConditionReady,
			metav1.ConditionFalse, "Indexing", "assembling multi-platform OCI image index")
		return ctrl.Result{}, nil
	}
	if err != nil {
		return ctrl.Result{}, err
	}

	pod, _ := r.jobPod(ctx, bns, b.Name, indexJobName)
	if c := jobCondition(job, batchv1.JobComplete); c != nil || job.Status.Succeeded > 0 {
		digest := ""
		if pod != nil {
			t := containerTerminated(pod, imagebuild.ContainerIndex)
			if t == nil && time.Since(completionRefTime(c, job, b)) < 10*digestWait {
				return ctrl.Result{RequeueAfter: digestWait}, nil
			}
			if t != nil && t.ExitCode == 0 {
				digest = imagebuild.ParseDigest(t.Message)
			}
			observePodStageMetrics(pod)
		}
		b.Status.Phase = v1.ImageBuildSucceeded
		b.Status.Stage = v1.ImageBuildStageCompleted
		b.Status.Message = ""
		b.Status.Images = r.Config.ImageRefsFor(b.Namespace, b.Spec.Destination)
		b.Status.Digest = digest
		b.Status.CompletionTime = job.Status.CompletionTime
		setBuildCondition(&b.Status.Conditions, b.Generation, v1.ConditionReady,
			metav1.ConditionTrue, "BuildSucceeded", "multi-platform OCI image index pushed")
		return ctrl.Result{}, nil
	}
	if c := jobCondition(job, batchv1.JobFailed); c != nil {
		msg := "index aggregation failed: " + c.Message
		if pod != nil {
			observePodStageMetrics(pod)
			if detail := failureDetail(pod); detail != "" {
				msg += ", " + detail
			}
		}
		failBuildWithReason(b, "IndexFailed", truncate(msg, maxMessageBytes))
		b.Status.CompletionTime = job.Status.CompletionTime
		return ctrl.Result{}, nil
	}
	b.Status.Phase = v1.ImageBuildRunning
	b.Status.Stage = v1.ImageBuildStageIndexing
	return ctrl.Result{}, nil
}
