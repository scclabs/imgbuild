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
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	v1 "github.com/scclabs/imgbuild/api/v1alpha1"
	"github.com/scclabs/imgbuild/pkg/imagebuild"
	"github.com/scclabs/imgbuild/pkg/naming"
	"github.com/scclabs/imgbuild/pkg/ocitoken"
)

// TokenExchanger exchanges a controller-local System Robot credential for
// short-lived single-repository OCI Bearer tokens.
type TokenExchanger interface {
	Exchange(ctx context.Context, scopes []ocitoken.Scope) (*ocitoken.Token, error)
}

func (r *ImageBuildReconciler) usesTokenExchange(b *v1.ImageBuild) bool {
	if r.Config.EffectivePushAuthMode() != imagebuild.PushAuthModeTokenExchange {
		return false
	}
	// Explicit per-build credentials or custom destination registry always fall
	// back to static Secrets in <ns>-build so System Robot credentials are never
	// used against untrusted registries or arbitrary project overrides.
	return strings.TrimSpace(b.Spec.Destination.CredentialsSecretRef) == "" &&
		strings.TrimSpace(b.Spec.Destination.Registry) == ""
}

func ephemeralAuthSecretName(jobName, kind string) string {
	sum := sha256.Sum256([]byte(jobName))
	return naming.JobAuthSecretPrefix + hex.EncodeToString(sum[:8]) + "-" + kind
}

func ephemeralAuthSecretLabels(sourceNS, buildName string) map[string]string {
	return map[string]string{
		naming.LabelManagedBy:       naming.ManagedBy,
		naming.LabelSourceNamespace: sourceNS,
		naming.LabelImageBuild:      buildName,
		naming.LabelJobAuth:         labelTrue,
	}
}

func (r *ImageBuildReconciler) collectBuildPullRepos(b *v1.ImageBuild) []string {
	tenantPrefix := r.Config.TenantRepositoryPrefix(b.Namespace)
	publicPrefix := strings.TrimSpace(r.Config.TokenExchangePublicPrefix)
	var buildArgs map[string]string
	if b.Spec.Build != nil {
		buildArgs = b.Spec.Build.Args
	}
	seen := map[string]bool{}
	var repos []string
	add := func(list []string) {
		for _, repo := range list {
			if repo != "" && !seen[repo] {
				seen[repo] = true
				repos = append(repos, repo)
			}
		}
	}
	if b.Spec.Source.Image != nil {
		add(ocitoken.FilterAllowedReposWithMirrors(
			r.Config.Registry, tenantPrefix, publicPrefix, []string{b.Spec.Source.Image.Ref}, r.Config.RegistryMirrors,
		))
	}
	if df := imagebuild.EffectiveDockerfile(b.Spec.Source); df != "" {
		add(ocitoken.ExtractAllowedBaseReposWithMirrors(
			r.Config.Registry, tenantPrefix, publicPrefix, df, buildArgs, r.Config.RegistryMirrors,
		))
	}
	if b.Spec.Cache != nil && b.Spec.Cache.Enabled {
		add([]string{r.Config.TargetRepositoryPath(b.Namespace, b.Spec.Destination)})
		add(ocitoken.FilterAllowedRepos(r.Config.Registry, tenantPrefix, publicPrefix, b.Spec.Cache.ExtraSources))
	}
	slices.Sort(repos)
	return repos
}

// prepareJobAuthSecrets mints short-lived scoped OCI Bearer token(s) for one Job
// and writes them into ephemeral Secrets in bns. Callers must attach the Job's
// OwnerReference after creating the Job (or delete the Secrets on Job creation failure).
func (r *ImageBuildReconciler) prepareJobAuthSecrets(
	ctx context.Context,
	b *v1.ImageBuild,
	bns, jobName string,
	includePull bool,
) (pushSecretName, pullSecretName string, waitRes *ctrl.Result, err error) {
	if r.TokenExchanger == nil {
		failBuildWithReason(b, "TokenExchangeUnconfigured",
			"push-auth-mode=token-exchange is enabled but no token exchanger is configured")
		res := ctrl.Result{}
		return "", "", &res, nil
	}

	targetRepo := r.Config.TargetRepositoryPath(b.Namespace, b.Spec.Destination)
	var pullRepos []string
	if includePull {
		pullRepos = r.collectBuildPullRepos(b)
	}

	pushScopes := make([]ocitoken.Scope, 0, 1+len(pullRepos))
	pushScopes = append(pushScopes, ocitoken.Scope{
		Repository: targetRepo,
		Actions:    []string{ocitoken.ActionPull, ocitoken.ActionPush},
	})
	for _, pr := range pullRepos {
		pushScopes = append(pushScopes, ocitoken.Scope{
			Repository: pr,
			Actions:    []string{ocitoken.ActionPull},
		})
	}

	pushTok, exErr := r.TokenExchanger.Exchange(ctx, pushScopes)
	if exErr != nil {
		return "", "", r.handleTokenExchangeError(b, targetRepo, exErr), nil
	}
	pushCfg, err := ocitoken.DockerConfigJSON(r.Config.Registry, pushTok.Value)
	if err != nil {
		return "", "", nil, err
	}

	pushSecretName = ephemeralAuthSecretName(jobName, "push")
	if err := r.upsertEphemeralAuthSecret(ctx, b, bns, pushSecretName, pushCfg); err != nil {
		return "", "", nil, err
	}

	if includePull && len(pullRepos) > 0 {
		pullScopes := make([]ocitoken.Scope, 0, len(pullRepos))
		for _, pr := range pullRepos {
			pullScopes = append(pullScopes, ocitoken.Scope{
				Repository: pr,
				Actions:    []string{ocitoken.ActionPull},
			})
		}
		pullTok, perr := r.TokenExchanger.Exchange(ctx, pullScopes)
		if perr != nil {
			r.deleteJobAuthSecretsByNames(ctx, bns, pushSecretName)
			return "", "", r.handleTokenExchangeError(b, targetRepo, perr), nil
		}
		pullCfg, err := ocitoken.DockerConfigJSON(r.Config.Registry, pullTok.Value)
		if err != nil {
			r.deleteJobAuthSecretsByNames(ctx, bns, pushSecretName)
			return "", "", nil, err
		}
		pullSecretName = ephemeralAuthSecretName(jobName, "pull")
		if err := r.upsertEphemeralAuthSecret(ctx, b, bns, pullSecretName, pullCfg); err != nil {
			r.deleteJobAuthSecretsByNames(ctx, bns, pushSecretName)
			return "", "", nil, err
		}
	}

	setBuildCondition(&b.Status.Conditions, b.Generation, v1.ConditionCredentialsReady,
		metav1.ConditionTrue, "Ready", "short-lived OCI bearer token minted")
	return pushSecretName, pullSecretName, nil, nil
}

func (r *ImageBuildReconciler) handleTokenExchangeError(b *v1.ImageBuild, targetRepo string, err error) *ctrl.Result {
	reason := "TokenExchangeFailed"
	if errors.Is(err, ocitoken.ErrScopeDenied) || errors.Is(err, ocitoken.ErrProjectNotFound) {
		reason = "TokenExchangeDenied"
	}
	msg := fmt.Sprintf("waiting for registry token exchange for %s: %v", targetRepo, err)
	setBuildCondition(&b.Status.Conditions, b.Generation, v1.ConditionCredentialsReady,
		metav1.ConditionFalse, reason, msg)
	res := waitBuild(b, msg)
	return &res
}

func (r *ImageBuildReconciler) upsertEphemeralAuthSecret(
	ctx context.Context,
	b *v1.ImageBuild,
	bns, name string,
	dockerCfg []byte,
) error {
	sec := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: bns,
			Labels:    ephemeralAuthSecretLabels(b.Namespace, b.Name),
		},
		Type: corev1.SecretTypeDockerConfigJson,
		Data: map[string][]byte{
			corev1.DockerConfigJsonKey: dockerCfg,
		},
	}
	err := r.Create(ctx, sec)
	if apierrors.IsAlreadyExists(err) {
		// Replace an orphaned ephemeral Secret left by an earlier interrupted reconcile.
		if derr := client.IgnoreNotFound(r.Delete(ctx, &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: bns},
		})); derr != nil {
			return derr
		}
		return r.Create(ctx, sec)
	}
	return err
}

func (r *ImageBuildReconciler) attachJobOwnerRef(
	ctx context.Context,
	b *v1.ImageBuild,
	bns string,
	job *batchv1.Job,
	secretNames ...string,
) error {
	if job == nil || job.UID == "" {
		return nil
	}
	patchBytes, err := json.Marshal(map[string]any{
		"metadata": map[string]any{
			"ownerReferences": []metav1.OwnerReference{{
				APIVersion:         batchv1.SchemeGroupVersion.String(),
				Kind:               "Job",
				Name:               job.Name,
				UID:                job.UID,
				Controller:         new(true),
				BlockOwnerDeletion: new(false),
			}},
		},
	})
	if err != nil {
		return err
	}
	for _, name := range secretNames {
		if name == "" {
			continue
		}
		sec := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:      name,
				Namespace: bns,
				Labels:    ephemeralAuthSecretLabels(b.Namespace, b.Name),
			},
		}
		if err := client.IgnoreNotFound(r.Patch(ctx, sec, client.RawPatch(types.MergePatchType, patchBytes))); err != nil {
			return err
		}
	}
	return nil
}

func (r *ImageBuildReconciler) deleteJobAuthSecretsByNames(ctx context.Context, bns string, names ...string) {
	if r.Config.EffectivePushAuthMode() != imagebuild.PushAuthModeTokenExchange {
		return
	}
	for _, name := range names {
		if name == "" {
			continue
		}
		_ = client.IgnoreNotFound(r.Delete(ctx, &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: bns},
		}))
	}
}

func (r *ImageBuildReconciler) deleteBuildJobAuthSecrets(ctx context.Context, buildName, bns string) error {
	if r.Config.EffectivePushAuthMode() != imagebuild.PushAuthModeTokenExchange {
		return nil
	}
	if r.APIReader == nil {
		return nil
	}
	list := &metav1.PartialObjectMetadataList{}
	list.SetGroupVersionKind(corev1.SchemeGroupVersion.WithKind("SecretList"))
	if err := r.APIReader.List(ctx, list,
		client.InNamespace(bns),
		client.MatchingLabels{
			naming.LabelManagedBy:  naming.ManagedBy,
			naming.LabelImageBuild: buildName,
			naming.LabelJobAuth:    labelTrue,
		},
	); err != nil {
		if apierrors.IsNotFound(err) {
			return nil
		}
		return err
	}
	for i := range list.Items {
		name := list.Items[i].Name
		if !strings.HasPrefix(name, naming.JobAuthSecretPrefix) {
			continue
		}
		if err := client.IgnoreNotFound(r.Delete(ctx, &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: bns},
		})); err != nil {
			return err
		}
	}
	return nil
}
