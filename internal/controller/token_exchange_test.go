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
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	v1 "github.com/scclabs/imgbuild/api/v1alpha1"
	"github.com/scclabs/imgbuild/pkg/imagebuild"
	"github.com/scclabs/imgbuild/pkg/naming"
	"github.com/scclabs/imgbuild/pkg/ocitoken"
)

type fakeTokenExchanger struct {
	mu    sync.Mutex
	calls [][]ocitoken.Scope
	err   error
	seq   int
}

func (f *fakeTokenExchanger) Exchange(_ context.Context, scopes []ocitoken.Scope) (*ocitoken.Token, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	copied := make([]ocitoken.Scope, len(scopes))
	copy(copied, scopes)
	f.calls = append(f.calls, copied)
	if f.err != nil {
		return nil, f.err
	}
	f.seq++
	return &ocitoken.Token{
		Value:     fmt.Sprintf("jwt-token-%d", f.seq),
		ExpiresIn: time.Hour,
		ExpiresAt: time.Now().Add(time.Hour),
	}, nil
}

func TestGuardedClientSecretBoundaries(t *testing.T) {
	ctx := context.Background()
	scheme := testScheme(t)

	// Default guard (build-namespace-secret mode) refuses ALL Secret writes everywhere.
	strictGuard := NewGuardedClient(fake.NewClientBuilder().WithScheme(scheme).Build(), "imgbuild-system")
	validEphemeral := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "imgbuild-job-1234567890abcdef-push",
			Namespace: "team-a-build",
			Labels:    ephemeralAuthSecretLabels("team-a", "b1"),
		},
	}
	if err := strictGuard.Create(ctx, validEphemeral.DeepCopy()); !errors.Is(err, ErrWriteOutsideBuildNamespace) {
		t.Fatalf("default guard allowed Secret create: %v", err)
	}
	if err := strictGuard.Delete(ctx, validEphemeral.DeepCopy()); !errors.Is(err, ErrWriteOutsideBuildNamespace) {
		t.Fatalf("default guard allowed Secret delete: %v", err)
	}

	// Token-exchange guard allows ONLY imgbuild-job-* Secrets with managed labels inside *-build.
	teGuard := NewGuardedClientWithOptions(fake.NewClientBuilder().WithScheme(scheme).Build(), "imgbuild-build", true)
	refused := []*corev1.Secret{
		// Tenant namespace (never allowed!)
		{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "imgbuild-job-1234567890abcdef-push",
				Namespace: "team-a",
				Labels:    ephemeralAuthSecretLabels("team-a", "b1"),
			},
		},
		// Operator namespace (even if named *-build!)
		{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "imgbuild-job-1234567890abcdef-push",
				Namespace: "imgbuild-build",
				Labels:    ephemeralAuthSecretLabels("imgbuild", "b1"),
			},
		},
		// Missing imgbuild-job- prefix inside *-build
		{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "imgbuild-registry",
				Namespace: "team-a-build",
				Labels:    ephemeralAuthSecretLabels("team-a", "b1"),
			},
		},
		// Missing job-auth label
		{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "imgbuild-job-1234567890abcdef-push",
				Namespace: "team-a-build",
				Labels:    map[string]string{naming.LabelManagedBy: naming.ManagedBy},
			},
		},
	}
	for _, sec := range refused {
		if err := teGuard.Create(ctx, sec.DeepCopy()); !errors.Is(err, ErrWriteOutsideBuildNamespace) {
			t.Errorf("teGuard allowed Create(%s/%s): %v", sec.Namespace, sec.Name, err)
		}
	}

	// Valid ephemeral Secret succeeds for Create and Delete.
	if err := teGuard.Create(ctx, validEphemeral.DeepCopy()); err != nil {
		t.Fatalf("teGuard refused valid ephemeral Secret Create: %v", err)
	}
	if err := teGuard.Delete(ctx, &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: validEphemeral.Name, Namespace: validEphemeral.Namespace},
	}); err != nil {
		t.Fatalf("teGuard refused valid ephemeral Secret Delete: %v", err)
	}
}

func TestImageBuildTokenExchangeSingleArchLifecycle(t *testing.T) {
	ctx := context.Background()
	scheme := testScheme(t)
	build := &v1.ImageBuild{
		ObjectMeta: metav1.ObjectMeta{
			Name:        "demo-build",
			Namespace:   "team-a",
			Annotations: map[string]string{naming.AnnotationRetainJob: labelTrue},
		},
		Spec: v1.ImageBuildSpec{
			Source: v1.ImageBuildSource{
				Dockerfile: strings.Join([]string{
					"FROM cr.example.com/team-a/base:v1 AS builder",
					"FROM cr.example.com/public/python:3.12",
					"FROM cr.example.com/team-b/secret-victim:latest",
					"RUN echo ok",
				}, "\n"),
			},
			Destination: v1.ImageBuildDestination{
				Repository: "myapp",
				Tags:       []v1.ImageBuildTag{"v1"},
			},
		},
	}

	rawClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&v1.ImageBuild{}).
		WithIndex(&corev1.Pod{}, indexPodBuildKey, func(o client.Object) []string {
			if n := o.GetLabels()[naming.LabelImageBuild]; n != "" {
				return []string{podBuildKey(o.GetNamespace(), n)}
			}
			return nil
		}).
		WithObjects(build).
		Build()
	ex := &fakeTokenExchanger{}
	rec := &ImageBuildReconciler{
		Client:         NewGuardedClientWithOptions(rawClient, "imgbuild-system", true),
		APIReader:      rawClient,
		TokenExchanger: ex,
		Config: imagebuild.Config{
			Registry:                  "cr.example.com",
			PushAuthMode:              imagebuild.PushAuthModeTokenExchange,
			TokenExchangePublicPrefix: "public/",
			TokenExchangeMaxTTL:       time.Hour,
		},
	}

	req := ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "team-a", Name: "demo-build"}}
	if _, err := rec.Reconcile(ctx, req); err != nil {
		t.Fatalf("Reconcile start: %v", err)
	}

	// Verify two Exchange calls: push token (with target repo pull+push + allowed base pull)
	// and read-only pull token (allowed base pull ONLY), NEVER mentioning team-b/secret-victim!
	if len(ex.calls) != 2 {
		t.Fatalf("expected 2 token exchanges (push + pull), got %d: %+v", len(ex.calls), ex.calls)
	}
	for i, call := range ex.calls {
		for _, sc := range call {
			if strings.HasPrefix(sc.Repository, "team-b/") {
				t.Fatalf("call %d leaked cross-tenant scope: %+v", i, sc)
			}
		}
	}
	for _, sc := range ex.calls[1] {
		if slices.Contains(sc.Actions, ocitoken.ActionPush) {
			t.Fatalf("pull token unexpectedly requested push action: %+v", sc)
		}
	}

	// Verify Job created in team-a-build with ephemeral push & pull Secrets.
	job := &batchv1.Job{}
	if err := rawClient.Get(ctx, types.NamespacedName{Namespace: "team-a-build", Name: "demo-build"}, job); err != nil {
		t.Fatalf("expected Job in team-a-build: %v", err)
	}
	pushSecName := ephemeralAuthSecretName("demo-build", "push")
	pullSecName := ephemeralAuthSecretName("demo-build", "pull")
	pushSec := &corev1.Secret{}
	if err := rawClient.Get(ctx, types.NamespacedName{Namespace: "team-a-build", Name: pushSecName}, pushSec); err != nil {
		t.Fatalf("expected ephemeral push Secret %s: %v", pushSecName, err)
	}
	pullSec := &corev1.Secret{}
	if err := rawClient.Get(ctx, types.NamespacedName{Namespace: "team-a-build", Name: pullSecName}, pullSec); err != nil {
		t.Fatalf("expected ephemeral pull Secret %s: %v", pullSecName, err)
	}
	if pullSec.Labels[naming.LabelPullSecret] != "" {
		t.Fatal("ephemeral pull Secret must not carry shared pull-secret label")
	}
	var pushDockerCfg struct {
		Auths map[string]struct {
			RegistryToken string `json:"registrytoken"`
		} `json:"auths"`
	}
	if err := json.Unmarshal(pushSec.Data[corev1.DockerConfigJsonKey], &pushDockerCfg); err != nil {
		t.Fatal(err)
	}
	if pushDockerCfg.Auths["cr.example.com"].RegistryToken != "jwt-token-1" {
		t.Fatalf("unexpected push dockerconfigjson: %+v", pushDockerCfg)
	}

	// Mark Job complete (with terminated push pod) and reconcile -> ephemeral Secrets MUST be deleted even with retain-job=true!
	now := metav1.Now()
	job.Status.Succeeded = 1
	job.Status.CompletionTime = &now
	job.Status.Conditions = []batchv1.JobCondition{{Type: batchv1.JobComplete, Status: corev1.ConditionTrue}}
	if err := rawClient.Status().Update(ctx, job); err != nil {
		t.Fatal(err)
	}
	if err := rawClient.Create(ctx, &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "demo-build-pod",
			Namespace: "team-a-build",
			Labels:    map[string]string{naming.LabelImageBuild: "demo-build"},
		},
		Status: corev1.PodStatus{
			ContainerStatuses: []corev1.ContainerStatus{{
				Name:  imagebuild.ContainerPush,
				State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 0, Message: testDigest}},
			}},
		},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := rec.Reconcile(ctx, req); err != nil {
		t.Fatalf("Reconcile complete: %v", err)
	}
	if err := rawClient.Get(ctx, types.NamespacedName{Namespace: "team-a-build", Name: pushSecName}, &corev1.Secret{}); !apierrors.IsNotFound(err) {
		t.Fatalf("expected ephemeral push Secret deleted on terminal phase, got err=%v", err)
	}
	if err := rawClient.Get(ctx, types.NamespacedName{Namespace: "team-a-build", Name: pullSecName}, &corev1.Secret{}); !apierrors.IsNotFound(err) {
		t.Fatalf("expected ephemeral pull Secret deleted on terminal phase, got err=%v", err)
	}
	// Job itself should remain because retain-job=true was set.
	if err := rawClient.Get(ctx, types.NamespacedName{Namespace: "team-a-build", Name: "demo-build"}, &batchv1.Job{}); err != nil {
		t.Fatalf("expected Job retained with retain-job=true: %v", err)
	}
}

func TestImageBuildTokenExchangeDeniedAndCustomRegistryFallback(t *testing.T) {
	ctx := context.Background()
	scheme := testScheme(t)

	// 1. Missing Harbor project -> ErrScopeDenied -> TokenExchangeDenied condition, no Job created.
	deniedBuild := &v1.ImageBuild{
		ObjectMeta: metav1.ObjectMeta{Name: "missing-proj", Namespace: "team-x"},
		Spec: v1.ImageBuildSpec{
			Source: v1.ImageBuildSource{Dockerfile: "FROM alpine:3.20"},
			Destination: v1.ImageBuildDestination{
				Repository: "app",
				Tags:       []v1.ImageBuildTag{"v1"},
			},
		},
	}
	// 2. Custom destination.registry override -> MUST NOT use System Robot token exchange!
	customRegBuild := &v1.ImageBuild{
		ObjectMeta: metav1.ObjectMeta{Name: "custom-reg", Namespace: "team-x"},
		Spec: v1.ImageBuildSpec{
			Source: v1.ImageBuildSource{Dockerfile: "FROM alpine:3.20"},
			Destination: v1.ImageBuildDestination{
				Registry:   "cr.example.com/other-tenant",
				Repository: "app",
				Tags:       []v1.ImageBuildTag{"v1"},
			},
		},
	}
	// 3. Timeout exceeding TokenExchangeMaxTTL -> ValidationFailed.
	longBuild := &v1.ImageBuild{
		ObjectMeta: metav1.ObjectMeta{Name: "too-long", Namespace: "team-x"},
		Spec: v1.ImageBuildSpec{
			Source:  v1.ImageBuildSource{Dockerfile: "FROM alpine:3.20"},
			Timeout: &metav1.Duration{Duration: 2 * time.Hour},
			Destination: v1.ImageBuildDestination{
				Repository: "app",
				Tags:       []v1.ImageBuildTag{"v1"},
			},
		},
	}

	rawClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&v1.ImageBuild{}).
		WithObjects(deniedBuild, customRegBuild, longBuild).
		Build()
	ex := &fakeTokenExchanger{err: fmt.Errorf("%w for repository %q", ocitoken.ErrScopeDenied, "team-x/app")}
	rec := &ImageBuildReconciler{
		Client:         NewGuardedClientWithOptions(rawClient, "imgbuild-system", true),
		APIReader:      rawClient,
		TokenExchanger: ex,
		Config: imagebuild.Config{
			Registry:                       "cr.example.com",
			AllowCustomDestinationRegistry: true,
			PushAuthMode:                   imagebuild.PushAuthModeTokenExchange,
			TokenExchangeMaxTTL:            time.Hour,
		},
	}

	// Case 1: missing project
	if _, err := rec.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "team-x", Name: "missing-proj"}}); err != nil {
		t.Fatal(err)
	}
	gotDenied := &v1.ImageBuild{}
	if err := rawClient.Get(ctx, types.NamespacedName{Namespace: "team-x", Name: "missing-proj"}, gotDenied); err != nil {
		t.Fatal(err)
	}
	cond := meta.FindStatusCondition(gotDenied.Status.Conditions, v1.ConditionCredentialsReady)
	if cond == nil || cond.Reason != "TokenExchangeDenied" {
		t.Fatalf("expected TokenExchangeDenied condition, got %+v", cond)
	}
	if err := rawClient.Get(ctx, types.NamespacedName{Namespace: "team-x-build", Name: "missing-proj"}, &batchv1.Job{}); !apierrors.IsNotFound(err) {
		t.Fatalf("expected no Job on denied token exchange, err=%v", err)
	}

	// Case 2: custom registry must bypass token exchanger and wait for static Secret
	callsBefore := len(ex.calls)
	if _, err := rec.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "team-x", Name: "custom-reg"}}); err != nil {
		t.Fatal(err)
	}
	if len(ex.calls) != callsBefore {
		t.Fatal("custom destination.registry unexpectedly called System Robot TokenExchanger")
	}
	gotCustom := &v1.ImageBuild{}
	if err := rawClient.Get(ctx, types.NamespacedName{Namespace: "team-x", Name: "custom-reg"}, gotCustom); err != nil {
		t.Fatal(err)
	}
	condCustom := meta.FindStatusCondition(gotCustom.Status.Conditions, v1.ConditionCredentialsReady)
	if condCustom == nil || condCustom.Reason != "MissingPushSecret" {
		t.Fatalf("expected MissingPushSecret fallback for custom registry, got %+v", condCustom)
	}

	// Case 3: timeout exceeding TokenExchangeMaxTTL fails validation
	if _, err := rec.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "team-x", Name: "too-long"}}); err != nil {
		t.Fatal(err)
	}
	gotLong := &v1.ImageBuild{}
	if err := rawClient.Get(ctx, types.NamespacedName{Namespace: "team-x", Name: "too-long"}, gotLong); err != nil {
		t.Fatal(err)
	}
	if gotLong.Status.Phase != v1.ImageBuildFailed || !strings.Contains(gotLong.Status.Message, "token-exchange max TTL") {
		t.Fatalf("expected ValidationFailed for timeout > maxTTL, got phase=%s msg=%q", gotLong.Status.Phase, gotLong.Status.Message)
	}
}

func TestImageBuildTokenExchangeExternalImageImportWithMirror(t *testing.T) {
	ctx := context.Background()
	scheme := testScheme(t)
	build := &v1.ImageBuild{
		ObjectMeta: metav1.ObjectMeta{Name: "import-alpine", Namespace: "team-a"},
		Spec: v1.ImageBuildSpec{
			Source: v1.ImageBuildSource{
				Image: &v1.ImageSource{Ref: "alpine:3.20"},
			},
			Destination: v1.ImageBuildDestination{
				Repository: "mirrors/alpine",
				Tags:       []v1.ImageBuildTag{"3.20"},
			},
		},
	}

	rawClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&v1.ImageBuild{}).
		WithIndex(&corev1.Pod{}, indexPodBuildKey, func(o client.Object) []string {
			if n := o.GetLabels()[naming.LabelImageBuild]; n != "" {
				return []string{podBuildKey(o.GetNamespace(), n)}
			}
			return nil
		}).
		WithObjects(build).
		Build()
	ex := &fakeTokenExchanger{}
	rec := &ImageBuildReconciler{
		Client:         NewGuardedClientWithOptions(rawClient, "imgbuild-system", true),
		APIReader:      rawClient,
		TokenExchanger: ex,
		Config: imagebuild.Config{
			Registry:                  "cr.example.com",
			PushAuthMode:              imagebuild.PushAuthModeTokenExchange,
			TokenExchangePublicPrefix: "public/,proxy/",
			RegistryMirrors:           map[string]string{"docker.io": "cr.example.com/proxy/docker.io"},
		},
	}
	req := ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "team-a", Name: "import-alpine"}}
	if _, err := rec.Reconcile(ctx, req); err != nil {
		t.Fatalf("Reconcile start import: %v", err)
	}
	// Expect 2 token exchanges: push token (target + mirrored pull) and read-only pull token (proxy/docker.io/library/alpine).
	if len(ex.calls) != 2 {
		t.Fatalf("expected 2 token exchanges (push + pull), got %d: %+v", len(ex.calls), ex.calls)
	}
	if len(ex.calls[1]) != 1 || ex.calls[1][0].Repository != "proxy/docker.io/library/alpine" {
		t.Fatalf("expected read-only pull token for mirrored source image, got %+v", ex.calls[1])
	}
	j := &batchv1.Job{}
	if err := rawClient.Get(ctx, types.NamespacedName{Namespace: "team-a-build", Name: "import-alpine"}, j); err != nil {
		t.Fatalf("missing copy Job: %v", err)
	}
	// Simulate completion and verify ephemeral Secrets are deleted immediately.
	j.Status.Succeeded = 1
	j.Status.Conditions = []batchv1.JobCondition{{Type: batchv1.JobComplete, Status: corev1.ConditionTrue}}
	if err := rawClient.Status().Update(ctx, j); err != nil {
		t.Fatal(err)
	}
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "import-alpine-pod",
			Namespace: "team-a-build",
			Labels:    map[string]string{naming.LabelImageBuild: "import-alpine", "job-name": "import-alpine"},
		},
		Status: corev1.PodStatus{
			ContainerStatuses: []corev1.ContainerStatus{{
				Name:  imagebuild.ContainerCopy,
				State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 0, Message: testDigest}},
			}},
		},
	}
	if err := rawClient.Create(ctx, pod); err != nil {
		t.Fatal(err)
	}
	if _, err := rec.Reconcile(ctx, req); err != nil {
		t.Fatalf("Reconcile finish: %v", err)
	}
	for _, kind := range []string{"push", "pull"} {
		secName := ephemeralAuthSecretName("import-alpine", kind)
		if err := rawClient.Get(ctx, types.NamespacedName{Namespace: "team-a-build", Name: secName}, &corev1.Secret{}); !apierrors.IsNotFound(err) {
			t.Fatalf("expected ephemeral %s Secret %s deleted, err=%v", kind, secName, err)
		}
	}
}
