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

	batchv1 "k8s.io/api/batch/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/event"

	v1 "github.com/scclabs/imgbuild/api/v1alpha1"
	"github.com/scclabs/imgbuild/pkg/metrics"
	"github.com/scclabs/imgbuild/pkg/naming"
)

const wakeChannelBuffer = 1024

func (r *ImageBuildReconciler) ensureWakeChannel() <-chan event.GenericEvent {
	r.concurrencyMu.Lock()
	defer r.concurrencyMu.Unlock()
	if r.wakeCh == nil {
		r.wakeCh = make(chan event.GenericEvent, wakeChannelBuffer)
	}
	return r.wakeCh
}

func (r *ImageBuildReconciler) ensureActiveSeeded(ctx context.Context) error {
	r.concurrencyMu.Lock()
	seeded := r.activeSeeded
	r.concurrencyMu.Unlock()
	if seeded {
		return nil
	}

	// Perform cache/API list OUTSIDE concurrencyMu so we never stall other workers.
	jobs := &batchv1.JobList{}
	if err := r.List(ctx, jobs); err != nil {
		return err
	}
	builds := &v1.ImageBuildList{}
	if err := r.List(ctx, builds); err != nil {
		return err
	}
	terminalBuilds := make(map[string]bool, len(builds.Items))
	for i := range builds.Items {
		ib := &builds.Items[i]
		if !ib.DeletionTimestamp.IsZero() || isTerminalPhase(ib.Status.Phase) {
			terminalBuilds[naming.BuildNamespace(ib.Namespace)+"/"+ib.Name] = true
		}
	}

	r.concurrencyMu.Lock()
	defer r.concurrencyMu.Unlock()
	if r.activeSeeded {
		return nil
	}
	if r.activeBuilds == nil {
		r.activeBuilds = make(map[string]string)
	}
	if r.activeByNS == nil {
		r.activeByNS = make(map[string]int)
	}
	for i := range jobs.Items {
		j := &jobs.Items[i]
		bn := j.Labels[naming.LabelImageBuild]
		if bn == "" || !j.DeletionTimestamp.IsZero() {
			continue
		}
		if !inShard(naming.SourceOfBuildNamespace(j.Namespace), r.ShardIndex, r.ShardTotal) {
			continue
		}
		if jobCondition(j, batchv1.JobComplete) != nil || jobCondition(j, batchv1.JobFailed) != nil || j.Status.Succeeded > 0 {
			continue
		}
		key := j.Namespace + "/" + bn
		if terminalBuilds[key] {
			continue
		}
		if r.releasedBeforeSeed != nil {
			if _, released := r.releasedBeforeSeed[key]; released {
				continue
			}
		}
		if _, exists := r.activeBuilds[key]; !exists {
			r.activeBuilds[key] = j.Namespace
			r.activeByNS[j.Namespace]++
		}
	}
	r.releasedBeforeSeed = nil
	r.activeSeeded = true
	metrics.SetActiveBuilds(string(v1.ImageBuildRunning), len(r.activeBuilds))
	return nil
}

func (r *ImageBuildReconciler) tryAcquireConcurrencySlot(ctx context.Context, bns, buildName string) (bool, string, error) {
	limitsEnabled := r.Config.MaxConcurrentBuilds > 0 || r.Config.MaxConcurrentBuildsPerNamespace > 0
	if limitsEnabled {
		if err := r.ensureActiveSeeded(ctx); err != nil {
			return false, "", err
		}
	}

	r.concurrencyMu.Lock()
	defer r.concurrencyMu.Unlock()

	if r.activeBuilds == nil {
		r.activeBuilds = make(map[string]string)
	}
	if r.activeByNS == nil {
		r.activeByNS = make(map[string]int)
	}

	key := bns + "/" + buildName
	nn := types.NamespacedName{Namespace: naming.SourceOfBuildNamespace(bns), Name: buildName}
	if _, already := r.activeBuilds[key]; already {
		r.dequeueLocked(nn)
		return false, "", nil
	}
	if r.Config.MaxConcurrentBuildsPerNamespace > 0 && r.activeByNS[bns] >= r.Config.MaxConcurrentBuildsPerNamespace {
		r.enqueueLocked(nn)
		return true, fmt.Sprintf("queued: namespace active build limit (%d) reached",
			r.Config.MaxConcurrentBuildsPerNamespace), nil
	}
	if r.Config.MaxConcurrentBuilds > 0 && len(r.activeBuilds) >= r.Config.MaxConcurrentBuilds {
		r.enqueueLocked(nn)
		return true, fmt.Sprintf("queued: cluster active build limit (%d) reached",
			r.Config.MaxConcurrentBuilds), nil
	}

	r.activeBuilds[key] = bns
	r.activeByNS[bns]++
	r.dequeueLocked(nn)
	metrics.SetActiveBuilds(string(v1.ImageBuildRunning), len(r.activeBuilds))
	return false, "", nil
}

func (r *ImageBuildReconciler) releaseConcurrencySlot(bns, buildName string) {
	r.releaseSlot(bns, buildName, true)
}

func (r *ImageBuildReconciler) releaseSlotKeepPending(bns, buildName string) {
	r.releaseSlot(bns, buildName, false)
}

func (r *ImageBuildReconciler) releaseSlot(bns, buildName string, clearPending bool) {
	r.concurrencyMu.Lock()
	key := bns + "/" + buildName
	if !r.activeSeeded {
		if r.releasedBeforeSeed == nil {
			r.releasedBeforeSeed = make(map[string]struct{})
		}
		r.releasedBeforeSeed[key] = struct{}{}
	}
	nn := types.NamespacedName{Namespace: naming.SourceOfBuildNamespace(bns), Name: buildName}
	r.dequeueLocked(nn)
	if clearPending {
		r.setPendingLocked(key, false)
	}

	var wakeTargets []types.NamespacedName
	if _, ok := r.activeBuilds[key]; ok {
		delete(r.activeBuilds, key)
		if r.activeByNS != nil {
			r.activeByNS[bns]--
			if r.activeByNS[bns] <= 0 {
				delete(r.activeByNS, bns)
			}
		}
		metrics.SetActiveBuilds(string(v1.ImageBuildRunning), len(r.activeBuilds))
		wakeTargets = r.pickWakeupsLocked(naming.SourceOfBuildNamespace(bns))
	}
	wakeCh := r.wakeCh
	r.concurrencyMu.Unlock()

	if wakeCh != nil {
		for _, target := range wakeTargets {
			select {
			case wakeCh <- event.GenericEvent{
				Object: &v1.ImageBuild{ObjectMeta: metav1.ObjectMeta{Namespace: target.Namespace, Name: target.Name}},
			}:
			default:
			}
		}
	}
}

func (r *ImageBuildReconciler) setBuildPending(bns, buildName string, pending bool) {
	r.concurrencyMu.Lock()
	defer r.concurrencyMu.Unlock()
	r.setPendingLocked(bns+"/"+buildName, pending)
}

func (r *ImageBuildReconciler) setPendingLocked(key string, pending bool) {
	if pending {
		if r.pendingBuilds == nil {
			r.pendingBuilds = make(map[string]struct{})
		}
		if _, exists := r.pendingBuilds[key]; !exists {
			r.pendingBuilds[key] = struct{}{}
			metrics.SetActiveBuilds(string(v1.ImageBuildPending), len(r.pendingBuilds))
		}
		return
	}
	if r.pendingBuilds != nil {
		if _, exists := r.pendingBuilds[key]; exists {
			delete(r.pendingBuilds, key)
			metrics.SetActiveBuilds(string(v1.ImageBuildPending), len(r.pendingBuilds))
		}
	}
}

func (r *ImageBuildReconciler) enqueueLocked(nn types.NamespacedName) {
	if r.queuedSet == nil {
		r.queuedSet = make(map[types.NamespacedName]struct{})
	}
	if _, exists := r.queuedSet[nn]; exists {
		return
	}
	r.queuedSet[nn] = struct{}{}
	r.queuedOrder = append(r.queuedOrder, nn)
	metrics.SetActiveBuilds("Queued", len(r.queuedSet))
}

func (r *ImageBuildReconciler) dequeueLocked(nn types.NamespacedName) {
	if r.queuedSet == nil {
		return
	}
	if _, exists := r.queuedSet[nn]; !exists {
		return
	}
	delete(r.queuedSet, nn)
	if idx := slices.Index(r.queuedOrder, nn); idx >= 0 {
		r.queuedOrder = slices.Delete(r.queuedOrder, idx, idx+1)
	}
	metrics.SetActiveBuilds("Queued", len(r.queuedSet))
}

// pickWakeupsLocked selects up to two queued builds to wake immediately when a
// slot opens: the oldest waiting build in the freed namespace (if any) and the
// globally oldest waiting build across all namespaces.
func (r *ImageBuildReconciler) pickWakeupsLocked(freedSourceNS string) []types.NamespacedName {
	if len(r.queuedOrder) == 0 {
		return nil
	}
	var out []types.NamespacedName
	for _, cand := range r.queuedOrder {
		if cand.Namespace == freedSourceNS {
			out = append(out, cand)
			break
		}
	}
	head := r.queuedOrder[0]
	if len(out) == 0 || out[0] != head {
		out = append(out, head)
	}
	return out
}
