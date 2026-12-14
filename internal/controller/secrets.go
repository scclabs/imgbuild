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

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	v1 "github.com/scclabs/imgbuild/api/v1alpha1"
	"github.com/scclabs/imgbuild/pkg/naming"
)

func sourceCredentialsSecretRef(src v1.ImageBuildSource) string {
	if src.Git != nil {
		return strings.TrimSpace(src.Git.CredentialsSecretRef)
	}
	if src.Archive != nil {
		return strings.TrimSpace(src.Archive.CredentialsSecretRef)
	}
	if src.Image != nil {
		return strings.TrimSpace(src.Image.CredentialsSecretRef)
	}
	return ""
}

func (r *ImageBuildReconciler) cachePVCExists(ctx context.Context, bns, claimName string) (bool, error) {
	if r.APIReader == nil || strings.TrimSpace(claimName) == "" {
		return false, nil
	}
	pvc := &metav1.PartialObjectMetadata{}
	pvc.SetGroupVersionKind(corev1.SchemeGroupVersion.WithKind("PersistentVolumeClaim"))
	err := r.APIReader.Get(ctx, types.NamespacedName{Namespace: bns, Name: claimName}, pvc)
	if apierrors.IsNotFound(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return pvc.DeletionTimestamp.IsZero(), nil
}

// pushSecretReady reports whether the named dockerconfigjson Secret is in the build namespace.
func (r *ImageBuildReconciler) pushSecretReady(ctx context.Context, bns, name string) (bool, error) {
	s := &corev1.Secret{}
	err := r.APIReader.Get(ctx, types.NamespacedName{Namespace: bns, Name: name}, s)
	if apierrors.IsNotFound(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return s.Type == corev1.SecretTypeDockerConfigJson && len(s.Data[corev1.DockerConfigJsonKey]) > 0, nil
}

func (r *ImageBuildReconciler) checkSourceSecret(
	ctx context.Context,
	bns, pushName, name string,
	expectDockerConfig bool,
) (waitMsg, failMsg string, err error) {
	if name == pushName || name == naming.DefaultPushSecretName || strings.HasPrefix(name, naming.JobAuthSecretPrefix) {
		return "", fmt.Sprintf("source credentials Secret %q cannot reference the push Secret", name), nil
	}
	s := &corev1.Secret{}
	gerr := r.APIReader.Get(ctx, types.NamespacedName{Namespace: bns, Name: name}, s)
	if apierrors.IsNotFound(gerr) {
		return "waiting for the source credentials Secret " + name + " in namespace " + bns, "", nil
	}
	if gerr != nil {
		return "", "", gerr
	}
	if s.Labels[naming.LabelSourceSecret] != labelTrue {
		return "", fmt.Sprintf("source credentials Secret %s in namespace %s must carry label %s=true",
			name, bns, naming.LabelSourceSecret), nil
	}
	if expectDockerConfig {
		if s.Type != corev1.SecretTypeDockerConfigJson || len(s.Data[corev1.DockerConfigJsonKey]) == 0 {
			return "waiting for the source credentials Secret " + name + " of type " +
				string(corev1.SecretTypeDockerConfigJson) + " in namespace " + bns, "", nil
		}
		return "", "", nil
	}
	if len(s.Data["password"]) == 0 && len(s.Data["token"]) == 0 {
		return "waiting for the source credentials Secret " + name +
			" (with password or token key) in namespace " + bns, "", nil
	}
	return "", "", nil
}

func (r *ImageBuildReconciler) checkBuildSecrets(
	ctx context.Context,
	bns, pushName string,
	refs []v1.ImageBuildSecretRef,
) (waitMsg, failMsg string, err error) {
	for _, ref := range refs {
		if ref.SecretName == pushName || ref.SecretName == naming.DefaultPushSecretName ||
			strings.HasPrefix(ref.SecretName, naming.JobAuthSecretPrefix) {
			return "", fmt.Sprintf("build secret %q cannot reference the push Secret", ref.SecretName), nil
		}
		s := &corev1.Secret{}
		gerr := r.APIReader.Get(ctx, types.NamespacedName{Namespace: bns, Name: ref.SecretName}, s)
		if apierrors.IsNotFound(gerr) {
			return fmt.Sprintf("waiting for build Secret %s in namespace %s", ref.SecretName, bns), "", nil
		}
		if gerr != nil {
			return "", "", gerr
		}
		if s.Labels[naming.LabelBuildSecret] != labelTrue {
			return "", fmt.Sprintf("build Secret %s in namespace %s must carry label %s=true",
				ref.SecretName, bns, naming.LabelBuildSecret), nil
		}
		key := strings.TrimSpace(ref.Key)
		if key == "" {
			key = ref.ID
		}
		if _, ok := s.Data[key]; !ok {
			return fmt.Sprintf("waiting for key %q in build Secret %s/%s", key, bns, ref.SecretName), "", nil
		}
	}
	return "", "", nil
}

// pullSecretNames lists, by metadata only, the shared pull Secrets of the build namespace,
// strictly excluding the push Secret, default push Secret, and ephemeral job-auth Secrets.
func (r *ImageBuildReconciler) pullSecretNames(ctx context.Context, bns, pushName string) ([]string, error) {
	list := &metav1.PartialObjectMetadataList{}
	list.SetGroupVersionKind(corev1.SchemeGroupVersion.WithKind("SecretList"))
	if err := r.APIReader.List(ctx, list,
		client.InNamespace(bns),
		client.MatchingLabels{naming.LabelPullSecret: labelTrue},
	); err != nil {
		return nil, err
	}
	names := make([]string, 0, len(list.Items))
	for i := range list.Items {
		n := list.Items[i].Name
		if n == pushName || n == naming.DefaultPushSecretName || strings.HasPrefix(n, naming.JobAuthSecretPrefix) {
			continue
		}
		names = append(names, n)
	}
	slices.Sort(names)
	return names, nil
}
