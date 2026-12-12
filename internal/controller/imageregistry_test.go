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
	"bytes"
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	v1 "github.com/scclabs/imgbuild/api/v1alpha1"
	"github.com/scclabs/imgbuild/pkg/naming"
	"github.com/scclabs/imgbuild/pkg/registry"
)

func testRegistryScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	s := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(s); err != nil {
		t.Fatalf("clientgoscheme.AddToScheme: %v", err)
	}
	if err := v1.AddToScheme(s); err != nil {
		t.Fatalf("v1.AddToScheme: %v", err)
	}
	return s
}

type fakeRegistryProvider struct {
	mu           sync.Mutex
	cfg          registry.Config
	projects     map[string]registry.Project
	robots       map[int64]registry.RobotAccount
	deletedRobot []int64
	oidcGroups   map[string][]string
	nonEmpty     map[string]bool
	usedBytes    map[string]int64
	now          func() time.Time
	nextID       int64
}

func newFakeRegistryProvider(now func() time.Time) *fakeRegistryProvider {
	return &fakeRegistryProvider{
		cfg: registry.Config{
			URL:                 "https://harbor.example.com",
			ClusterName:         "dev1",
			PublicProject:       "public",
			StorageQuotaBytes:   10 << 30,
			RobotTTL:            30 * 24 * time.Hour,
			RotationGracePeriod: 10 * time.Minute,
			RotationThreshold:   0.2,
		},
		projects:   map[string]registry.Project{},
		robots:     map[int64]registry.RobotAccount{},
		oidcGroups: map[string][]string{},
		nonEmpty:   map[string]bool{},
		usedBytes:  map[string]int64{},
		now:        now,
	}
}

func (f *fakeRegistryProvider) Config() registry.Config      { return f.cfg }
func (f *fakeRegistryProvider) RegistryHost() string         { return "harbor.example.com" }
func (f *fakeRegistryProvider) ProjectName(ns string) string { return f.cfg.ProjectPrefix + ns }
func (f *fakeRegistryProvider) OCIPrefix(project string) string {
	return "harbor.example.com/" + project
}
func (f *fakeRegistryProvider) PublicOCIPrefix() string {
	return "harbor.example.com/" + f.cfg.PublicProject
}
func (f *fakeRegistryProvider) ConsoleURL(id int64) string {
	return fmt.Sprintf("https://harbor.example.com/harbor/projects/%d/repositories", id)
}
func (f *fakeRegistryProvider) ProjectAPIURL(project string) string {
	return "https://harbor.example.com/api/v2.0/projects/" + project
}

func (f *fakeRegistryProvider) EnsureProject(_ context.Context, req registry.EnsureProjectRequest) (*registry.Project, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if p, ok := f.projects[req.Name]; ok {
		if req.Owner != "" && p.Owner != req.Owner && !req.AllowAdopt {
			return nil, fmt.Errorf("%w: owned by %s", registry.ErrProjectConflict, p.Owner)
		}
		if u, ok := f.usedBytes[req.Name]; ok {
			uCopy := u
			p.StorageUsedBytes = &uCopy
		}
		return &p, nil
	}
	f.nextID++
	p := registry.Project{
		ProjectID: f.nextID,
		Name:      req.Name,
		Owner:     req.Owner,
		Created:   true,
	}
	if u, ok := f.usedBytes[req.Name]; ok {
		uCopy := u
		p.StorageUsedBytes = &uCopy
	}
	f.projects[req.Name] = p
	return &p, nil
}

func (f *fakeRegistryProvider) ProjectOwner(_ context.Context, name string) (string, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	p, ok := f.projects[name]
	if !ok {
		return "", false, nil
	}
	return p.Owner, true, nil
}

func (f *fakeRegistryProvider) EnsureOIDCGroupMember(_ context.Context, projectName, groupName string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.oidcGroups[projectName] = append(f.oidcGroups[projectName], groupName)
	return nil
}

func (f *fakeRegistryProvider) DeleteProject(_ context.Context, name string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.nonEmpty[name] {
		return registry.ErrProjectNotEmpty
	}
	delete(f.projects, name)
	return nil
}

func (f *fakeRegistryProvider) CreateRobot(_ context.Context, req registry.CreateRobotRequest) (*registry.RobotAccount, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.nextID++
	now := time.Now().UTC()
	if f.now != nil {
		now = f.now()
	}
	r := registry.RobotAccount{
		ID:        f.nextID,
		Name:      "robot$" + req.Name,
		Secret:    fmt.Sprintf("sec-%d", f.nextID),
		ExpiresAt: now.Add(f.cfg.RobotTTL),
	}
	f.robots[r.ID] = r
	return &r, nil
}

func (f *fakeRegistryProvider) DeleteRobot(_ context.Context, id int64) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.robots, id)
	f.deletedRobot = append(f.deletedRobot, id)
	return nil
}

func TestRegistryGuardedClient(t *testing.T) {
	ctx := context.Background()
	s := testRegistryScheme(t)
	base := fake.NewClientBuilder().WithScheme(s).WithObjects(
		&corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: "default", Namespace: "team-a"}},
		&corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: "other", Namespace: "team-a"}},
		&corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: "default", Namespace: "kube-system"}},
		&corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: "default", Namespace: "reserved-ns"}},
	).Build()

	gc := NewRegistryGuardedClient(base, RegistryGuardConfig{
		OperatorNamespace:  "imgbuild-system",
		ReservedNamespaces: []string{"reserved-ns"},
	})

	// Allowed: ImageRegistry in tenant namespace.
	ir := &v1.ImageRegistry{ObjectMeta: metav1.ObjectMeta{Name: "default", Namespace: "team-a"}}
	if err := gc.Create(ctx, ir); err != nil {
		t.Fatalf("Create ImageRegistry in team-a: %v", err)
	}
	// Denied: Create ImageRegistry in protected or build namespace.
	for _, ns := range []string{"kube-system", "default", "imgbuild-system", "reserved-ns", "team-a-build"} {
		badIR := &v1.ImageRegistry{ObjectMeta: metav1.ObjectMeta{Name: "default", Namespace: ns}}
		if err := gc.Create(ctx, badIR); !errors.Is(err, ErrRegistryWriteDenied) {
			t.Fatalf("Create ImageRegistry in %s = %v, want ErrRegistryWriteDenied", ns, err)
		}
	}

	// Allowed: *-build Namespace, imgbuild-build NetworkPolicy, imgbuild-registry & imgbuild-registry-pull Secrets.
	if err := gc.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "team-a-build"}}); err != nil {
		t.Fatalf("Create build namespace: %v", err)
	}
	if err := gc.Create(ctx, &networkingv1.NetworkPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: NetworkPolicyName, Namespace: "team-a-build"},
	}); err != nil {
		t.Fatalf("Create build NetworkPolicy: %v", err)
	}
	if err := gc.Create(ctx, &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: naming.DefaultPushSecretName, Namespace: "team-a-build"},
	}); err != nil {
		t.Fatalf("Create build push Secret: %v", err)
	}
	if err := gc.Create(ctx, &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: naming.DefaultPullSecretName, Namespace: "team-a-build"},
	}); err != nil {
		t.Fatalf("Create build pull Secret: %v", err)
	}

	// Denied: arbitrary Secret or NetworkPolicy in *-build, or Job/Pod anywhere.
	if err := gc.Create(ctx, &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "other-secret", Namespace: "team-a-build"},
	}); !errors.Is(err, ErrRegistryWriteDenied) {
		t.Fatalf("arbitrary Secret in build ns = %v, want ErrRegistryWriteDenied", err)
	}
	if err := gc.Create(ctx, &networkingv1.NetworkPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "other-np", Namespace: "team-a-build"},
	}); !errors.Is(err, ErrRegistryWriteDenied) {
		t.Fatalf("arbitrary NetworkPolicy in build ns = %v, want ErrRegistryWriteDenied", err)
	}
	if err := gc.Create(ctx, &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{Name: "j1", Namespace: "team-a-build"},
	}); !errors.Is(err, ErrRegistryWriteDenied) {
		t.Fatalf("Job in build ns = %v, want ErrRegistryWriteDenied", err)
	}

	// Allowed in tenant ns: pull Secret and Patch of ServiceAccount/default.
	if err := gc.Create(ctx, &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: naming.DefaultPullSecretName, Namespace: "team-a"},
	}); err != nil {
		t.Fatalf("Create tenant pull Secret: %v", err)
	}
	sa := &corev1.ServiceAccount{}
	if err := gc.Get(ctx, types.NamespacedName{Namespace: "team-a", Name: "default"}, sa); err != nil {
		t.Fatalf("Get default SA: %v", err)
	}
	origSA := sa.DeepCopy()
	sa.ImagePullSecrets = append(sa.ImagePullSecrets, corev1.LocalObjectReference{Name: naming.DefaultPullSecretName})
	if err := gc.Patch(ctx, sa, client.MergeFrom(origSA)); err != nil {
		t.Fatalf("Patch default SA: %v", err)
	}

	// Denied in tenant ns: push Secret when AllowSameNamespacePush=false, arbitrary Secrets,
	// Create/Update/Delete on default SA, Patch on non-default SA, writes in protected namespaces.
	if err := gc.Create(ctx, &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: naming.DefaultPushSecretName, Namespace: "team-a"},
	}); !errors.Is(err, ErrRegistryWriteDenied) {
		t.Fatalf("tenant push Secret with AllowSameNamespacePush=false = %v, want ErrRegistryWriteDenied", err)
	}
	if err := gc.Create(ctx, &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "my-secret", Namespace: "team-a"},
	}); !errors.Is(err, ErrRegistryWriteDenied) {
		t.Fatalf("arbitrary tenant Secret = %v, want ErrRegistryWriteDenied", err)
	}
	if err := gc.Update(ctx, sa); !errors.Is(err, ErrRegistryWriteDenied) {
		t.Fatalf("Update default SA = %v, want ErrRegistryWriteDenied", err)
	}
	if err := gc.Delete(ctx, sa); !errors.Is(err, ErrRegistryWriteDenied) {
		t.Fatalf("Delete default SA = %v, want ErrRegistryWriteDenied", err)
	}
	otherSA := &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: "other", Namespace: "team-a"}}
	if err := gc.Patch(ctx, otherSA, client.MergeFrom(otherSA.DeepCopy())); !errors.Is(err, ErrRegistryWriteDenied) {
		t.Fatalf("Patch non-default SA = %v, want ErrRegistryWriteDenied", err)
	}
	for _, ns := range []string{"kube-system", "default", "imgbuild-system", "reserved-ns"} {
		if err := gc.Create(ctx, &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: naming.DefaultPullSecretName, Namespace: ns},
		}); !errors.Is(err, ErrRegistryWriteDenied) {
			t.Fatalf("pull Secret in protected ns %s = %v, want ErrRegistryWriteDenied", ns, err)
		}
	}
	if err := gc.DeleteAllOf(ctx, &corev1.Secret{}); !errors.Is(err, ErrRegistryWriteDenied) {
		t.Fatalf("DeleteAllOf = %v, want ErrRegistryWriteDenied", err)
	}

	// Verify AllowSameNamespacePush=true permits push Secret in tenant ns.
	gcSame := NewRegistryGuardedClient(base, RegistryGuardConfig{
		OperatorNamespace:      "imgbuild-system",
		AllowSameNamespacePush: true,
	})
	if err := gcSame.Create(ctx, &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: naming.DefaultPushSecretName, Namespace: "team-a"},
	}); err != nil {
		t.Fatalf("tenant push Secret with AllowSameNamespacePush=true: %v", err)
	}
}

func TestImageRegistryReconcilerLifecycleAndRotation(t *testing.T) {
	ctx := context.Background()
	s := testRegistryScheme(t)
	now := time.Date(2026, time.June, 1, 0, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }

	fakeHarbor := newFakeRegistryProvider(clock)
	fakeHarbor.usedBytes["team-a"] = 2048

	nsObj := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "team-a", UID: "uid-team-a"}}
	saObj := &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: "default", Namespace: "team-a"}}
	irObj := &v1.ImageRegistry{
		ObjectMeta: metav1.ObjectMeta{Name: "default", Namespace: "team-a", Generation: 1},
		Spec: v1.ImageRegistrySpec{
			OIDCAdminGroup: "team-a-admins",
			PushSecret:     v1.PushSecretBuildNamespace,
			DeletionPolicy: v1.DeletionDelete,
		},
	}

	base := fake.NewClientBuilder().WithScheme(s).
		WithStatusSubresource(&v1.ImageRegistry{}).
		WithObjects(nsObj, saObj, irObj).
		Build()
	gc := NewRegistryGuardedClient(base, RegistryGuardConfig{OperatorNamespace: "imgbuild-system"})

	reconciler := &ImageRegistryReconciler{
		Client:            gc,
		APIReader:         base,
		Harbor:            fakeHarbor,
		NetworkPolicy:     &NetworkPolicyConfig{DeniedCIDRs: DefaultDeniedCIDRs},
		OperatorNamespace: "imgbuild-system",
		Now:               clock,
	}

	req := ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "team-a", Name: "default"}}
	res, err := reconciler.Reconcile(ctx, req)
	if err != nil {
		t.Fatalf("Reconcile 1: %v", err)
	}
	if res.RequeueAfter <= 0 {
		t.Fatalf("expected positive RequeueAfter for robot rotation, got %v", res.RequeueAfter)
	}

	// Verify ImageRegistry status.
	gotIR := &v1.ImageRegistry{}
	if err := base.Get(ctx, req.NamespacedName, gotIR); err != nil {
		t.Fatalf("Get ImageRegistry: %v", err)
	}
	if gotIR.Status.Phase != registryPhaseReady || !meta.IsStatusConditionTrue(gotIR.Status.Conditions, v1.ConditionReady) {
		t.Fatalf("unexpected status: %+v", gotIR.Status)
	}
	if gotIR.Status.Project != "team-a" || gotIR.Status.OCIPrefix != "harbor.example.com/team-a" {
		t.Fatalf("unexpected project/ociPrefix: %+v", gotIR.Status)
	}
	if gotIR.Status.PullSecret != naming.DefaultPullSecretName || gotIR.Status.PushSecret != naming.DefaultPushSecretName {
		t.Fatalf("unexpected secret names: %+v", gotIR.Status)
	}
	if gotIR.Status.StorageUsed == nil || gotIR.Status.StorageUsed.Value() != 2048 {
		t.Fatalf("unexpected storageUsed: %+v", gotIR.Status.StorageUsed)
	}
	if len(fakeHarbor.oidcGroups["team-a"]) != 1 || fakeHarbor.oidcGroups["team-a"][0] != "team-a-admins" {
		t.Fatalf("expected OIDC group bound, got %v", fakeHarbor.oidcGroups)
	}

	// Verify tenant pull Secret + default SA attachment.
	pullSec := &corev1.Secret{}
	if err := base.Get(ctx, types.NamespacedName{Namespace: "team-a", Name: naming.DefaultPullSecretName}, pullSec); err != nil {
		t.Fatalf("Get tenant pull Secret: %v", err)
	}
	if pullSec.Labels[naming.LabelManagedBy] != naming.ManagedBy {
		t.Fatalf("tenant pull Secret missing managed-by label: %v", pullSec.Labels)
	}
	if pullSec.Annotations[naming.AnnotationRobotSlot] != robotSlotA {
		t.Fatalf("expected initial robot slot a, got %q", pullSec.Annotations[naming.AnnotationRobotSlot])
	}
	gotSA := &corev1.ServiceAccount{}
	if err := base.Get(ctx, types.NamespacedName{Namespace: "team-a", Name: "default"}, gotSA); err != nil {
		t.Fatalf("Get default SA: %v", err)
	}
	if len(gotSA.ImagePullSecrets) != 1 || gotSA.ImagePullSecrets[0].Name != naming.DefaultPullSecretName {
		t.Fatalf("default SA imagePullSecrets = %+v", gotSA.ImagePullSecrets)
	}

	// Verify <ns>-build Namespace, NetworkPolicy, push Secret, and mirrored pull Secret.
	bns := &corev1.Namespace{}
	if err := base.Get(ctx, types.NamespacedName{Name: "team-a-build"}, bns); err != nil {
		t.Fatalf("Get build namespace: %v", err)
	}
	if bns.Labels[naming.LabelManagedBy] != naming.ManagedBy ||
		bns.Labels[naming.LabelSourceNamespace] != "team-a" ||
		bns.Labels[podSecurityEnforce] != "restricted" {
		t.Fatalf("unexpected build namespace labels: %v", bns.Labels)
	}
	np := &networkingv1.NetworkPolicy{}
	if err := base.Get(ctx, types.NamespacedName{Namespace: "team-a-build", Name: NetworkPolicyName}, np); err != nil {
		t.Fatalf("Get build NetworkPolicy: %v", err)
	}
	pushSec := &corev1.Secret{}
	if err := base.Get(ctx, types.NamespacedName{Namespace: "team-a-build", Name: naming.DefaultPushSecretName}, pushSec); err != nil {
		t.Fatalf("Get build push Secret: %v", err)
	}
	buildPullSec := &corev1.Secret{}
	if err := base.Get(ctx, types.NamespacedName{Namespace: "team-a-build", Name: naming.DefaultPullSecretName}, buildPullSec); err != nil {
		t.Fatalf("Get build mirrored pull Secret: %v", err)
	}
	if buildPullSec.Labels[naming.LabelPullSecret] != labelTrue {
		t.Fatalf("mirrored pull Secret missing pull-secret=true label: %v", buildPullSec.Labels)
	}
	if string(buildPullSec.Data[corev1.DockerConfigJsonKey]) != string(pullSec.Data[corev1.DockerConfigJsonKey]) {
		t.Fatal("mirrored pull Secret data does not match tenant pull Secret")
	}

	// Advance clock into rotation window (25 days of 30d TTL -> <20% remaining).
	now = now.Add(25 * 24 * time.Hour)
	if _, err := reconciler.Reconcile(ctx, req); err != nil {
		t.Fatalf("Reconcile rotate: %v", err)
	}
	if err := base.Get(ctx, types.NamespacedName{Namespace: "team-a", Name: naming.DefaultPullSecretName}, pullSec); err != nil {
		t.Fatalf("Get rotated pull Secret: %v", err)
	}
	if pullSec.Annotations[naming.AnnotationRobotSlot] != robotSlotB {
		t.Fatalf("expected rotated slot b, got %q", pullSec.Annotations[naming.AnnotationRobotSlot])
	}
	if pullSec.Annotations[naming.AnnotationRobotPrevID] == "" {
		t.Fatal("expected prev robot ID annotation during grace period")
	}
	if err := base.Get(ctx, types.NamespacedName{Namespace: "team-a-build", Name: naming.DefaultPullSecretName}, buildPullSec); err != nil {
		t.Fatalf("Get rotated mirrored pull Secret: %v", err)
	}
	if string(buildPullSec.Data[corev1.DockerConfigJsonKey]) != string(pullSec.Data[corev1.DockerConfigJsonKey]) {
		t.Fatal("mirrored pull Secret was not updated after rotation")
	}

	// Advance clock past grace period -> old slot retired and prev annotations cleared.
	now = now.Add(15 * time.Minute)
	if _, err := reconciler.Reconcile(ctx, req); err != nil {
		t.Fatalf("Reconcile retire: %v", err)
	}
	if err := base.Get(ctx, types.NamespacedName{Namespace: "team-a", Name: naming.DefaultPullSecretName}, pullSec); err != nil {
		t.Fatalf("Get retired pull Secret: %v", err)
	}
	if pullSec.Annotations[naming.AnnotationRobotPrevID] != "" {
		t.Fatalf("expected prev robot ID cleared after grace period, got %q", pullSec.Annotations[naming.AnnotationRobotPrevID])
	}
	if len(fakeHarbor.deletedRobot) < 2 {
		t.Fatalf("expected pull and push previous robots retired, got %v", fakeHarbor.deletedRobot)
	}

	// Delete ImageRegistry -> robots revoked, Secrets deleted, SA cleaned, empty Harbor project deleted.
	if err := base.Delete(ctx, gotIR); err != nil {
		t.Fatalf("Delete ImageRegistry: %v", err)
	}
	if _, err := reconciler.Reconcile(ctx, req); err != nil {
		t.Fatalf("Reconcile finalize: %v", err)
	}
	if err := base.Get(ctx, types.NamespacedName{Namespace: "team-a", Name: naming.DefaultPullSecretName}, &corev1.Secret{}); !apierrors.IsNotFound(err) {
		t.Fatalf("expected tenant pull Secret deleted, got %v", err)
	}
	if err := base.Get(ctx, types.NamespacedName{Namespace: "team-a-build", Name: naming.DefaultPushSecretName}, &corev1.Secret{}); !apierrors.IsNotFound(err) {
		t.Fatalf("expected build push Secret deleted, got %v", err)
	}
	if err := base.Get(ctx, types.NamespacedName{Namespace: "team-a-build", Name: naming.DefaultPullSecretName}, &corev1.Secret{}); !apierrors.IsNotFound(err) {
		t.Fatalf("expected build mirrored pull Secret deleted, got %v", err)
	}
	if _, exists := fakeHarbor.projects["team-a"]; exists {
		t.Fatal("expected empty owned Harbor project deleted on DeletionDelete")
	}
}

func TestImageRegistryReconcilerConflictsAndModes(t *testing.T) {
	ctx := context.Background()
	s := testRegistryScheme(t)
	now := time.Date(2026, time.June, 1, 0, 0, 0, 0, time.UTC)
	fakeHarbor := newFakeRegistryProvider(func() time.Time { return now })
	// Pre-populate project owned by another cluster.
	fakeHarbor.projects["team-b"] = registry.Project{ProjectID: 99, Name: "team-b", Owner: "other-cluster/uid-x"}

	falseVal := false
	quota := resource.MustParse("50Gi")
	base := fake.NewClientBuilder().WithScheme(s).
		WithStatusSubresource(&v1.ImageRegistry{}).
		WithObjects(
			&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "kube-system", UID: "uid-ks"}},
			&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "team-b", UID: "uid-b"}},
			&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "team-c", UID: "uid-c"}},
			&corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: "default", Namespace: "team-b"}},
			&corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: "default", Namespace: "team-c"}},
			&v1.ImageRegistry{ObjectMeta: metav1.ObjectMeta{Name: "default", Namespace: "kube-system", Generation: 1}},
			&v1.ImageRegistry{ObjectMeta: metav1.ObjectMeta{Name: "default", Namespace: "team-b", Generation: 1}},
			&v1.ImageRegistry{
				ObjectMeta: metav1.ObjectMeta{Name: "default", Namespace: "team-c", Generation: 1},
				Spec: v1.ImageRegistrySpec{
					Enabled:      &falseVal,
					StorageQuota: &quota,
				},
			},
		).Build()
	gc := NewRegistryGuardedClient(base, RegistryGuardConfig{OperatorNamespace: "imgbuild-system"})
	r := &ImageRegistryReconciler{
		Client:            gc,
		APIReader:         base,
		Harbor:            fakeHarbor,
		OperatorNamespace: "imgbuild-system",
		Now:               func() time.Time { return now },
	}

	// Reserved namespace -> Conflict.
	if _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "kube-system", Name: "default"}}); err != nil {
		t.Fatalf("Reconcile kube-system: %v", err)
	}
	ksIR := &v1.ImageRegistry{}
	_ = base.Get(ctx, types.NamespacedName{Namespace: "kube-system", Name: "default"}, ksIR)
	if ksIR.Status.Phase != registryPhaseConflict || readyConditionReason(ksIR.Status.Conditions) != reasonReservedNamespace {
		t.Fatalf("expected ReservedNamespace conflict, got %+v", ksIR.Status)
	}

	// Foreign project conflict -> Conflict + requeue.
	res, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "team-b", Name: "default"}})
	if err != nil {
		t.Fatalf("Reconcile team-b: %v", err)
	}
	if res.RequeueAfter != registryConflictRetry {
		t.Fatalf("RequeueAfter = %v, want %v", res.RequeueAfter, registryConflictRetry)
	}
	tbIR := &v1.ImageRegistry{}
	_ = base.Get(ctx, types.NamespacedName{Namespace: "team-b", Name: "default"}, tbIR)
	if tbIR.Status.Phase != registryPhaseConflict {
		t.Fatalf("expected Conflict phase, got %+v", tbIR.Status)
	}

	// Disabled spec.enabled=false -> Disabled + Ready=True.
	if _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "team-c", Name: "default"}}); err != nil {
		t.Fatalf("Reconcile team-c: %v", err)
	}
	tcIR := &v1.ImageRegistry{}
	_ = base.Get(ctx, types.NamespacedName{Namespace: "team-c", Name: "default"}, tcIR)
	if tcIR.Status.Phase != registryPhaseDisabled || !meta.IsStatusConditionTrue(tcIR.Status.Conditions, v1.ConditionReady) {
		t.Fatalf("expected Disabled + Ready=True, got %+v", tcIR.Status)
	}
}

func TestRegistryAutoProvisionReconciler(t *testing.T) {
	ctx := context.Background()
	s := testRegistryScheme(t)
	sel, err := labels.Parse("workspace.scclabs.dev/name")
	if err != nil {
		t.Fatalf("labels.Parse: %v", err)
	}

	base := fake.NewClientBuilder().WithScheme(s).WithObjects(
		&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{
			Name:   "ws-alpha",
			Labels: map[string]string{"workspace.scclabs.dev/name": "alpha"},
		}},
		&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{
			Name:   "opt-in",
			Labels: map[string]string{naming.LabelRegistry: "enabled"},
		}},
		&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{
			Name: "opt-out",
			Labels: map[string]string{
				"workspace.scclabs.dev/name": "opt-out",
				naming.LabelRegistry:         "disabled",
			},
		}},
		&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{
			Name:   "plain-ns",
			Labels: map[string]string{"env": "dev"},
		}},
		&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{
			Name:   "ws-alpha-build",
			Labels: map[string]string{naming.LabelRegistry: "enabled"},
		}},
		&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{
			Name:   "kube-system",
			Labels: map[string]string{naming.LabelRegistry: "enabled"},
		}},
	).Build()

	gc := NewRegistryGuardedClient(base, RegistryGuardConfig{OperatorNamespace: "imgbuild-system"})
	r := &RegistryAutoProvisionReconciler{
		Client:            gc,
		Selector:          sel,
		OperatorNamespace: "imgbuild-system",
	}

	for _, name := range []string{"ws-alpha", "opt-in", "opt-out", "plain-ns", "ws-alpha-build", "kube-system"} {
		if _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: name}}); err != nil {
			t.Fatalf("Reconcile(%s): %v", name, err)
		}
	}

	for _, wantCreated := range []string{"ws-alpha", "opt-in"} {
		got := &v1.ImageRegistry{}
		if err := base.Get(ctx, types.NamespacedName{Namespace: wantCreated, Name: naming.SingletonImageRegistryName}, got); err != nil {
			t.Fatalf("expected ImageRegistry/default in %s: %v", wantCreated, err)
		}
		if got.Labels[naming.LabelAutoCreated] != labelTrue ||
			got.Spec.PushSecret != v1.PushSecretBuildNamespace ||
			got.Spec.DeletionPolicy != v1.DeletionRetain {
			t.Fatalf("unexpected auto-created ImageRegistry in %s: %+v", wantCreated, got)
		}
	}
	for _, wantSkipped := range []string{"opt-out", "plain-ns", "ws-alpha-build", "kube-system"} {
		got := &v1.ImageRegistry{}
		err := base.Get(ctx, types.NamespacedName{Namespace: wantSkipped, Name: naming.SingletonImageRegistryName}, got)
		if !apierrors.IsNotFound(err) {
			t.Fatalf("expected no ImageRegistry in %s, got err=%v", wantSkipped, err)
		}
	}

	// Verify DefaultPushSecret override propagates to newly auto-provisioned ImageRegistry.
	sameNSBase := fake.NewClientBuilder().WithScheme(s).WithObjects(
		&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{
			Name:   "ws-beta",
			Labels: map[string]string{"workspace.scclabs.dev/name": "beta"},
		}},
	).Build()
	sameNSR := &RegistryAutoProvisionReconciler{
		Client:            NewRegistryGuardedClient(sameNSBase, RegistryGuardConfig{OperatorNamespace: "imgbuild-system", AllowSameNamespacePush: true}),
		Selector:          sel,
		OperatorNamespace: "imgbuild-system",
		DefaultPushSecret: v1.PushSecretSameNamespace,
	}
	if _, err := sameNSR.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: "ws-beta"}}); err != nil {
		t.Fatalf("Reconcile(ws-beta): %v", err)
	}
	gotBeta := &v1.ImageRegistry{}
	if err := sameNSBase.Get(ctx, types.NamespacedName{Namespace: "ws-beta", Name: naming.SingletonImageRegistryName}, gotBeta); err != nil {
		t.Fatalf("expected ImageRegistry/default in ws-beta: %v", err)
	}
	if gotBeta.Spec.PushSecret != v1.PushSecretSameNamespace {
		t.Fatalf("ws-beta pushSecret = %q, want %q", gotBeta.Spec.PushSecret, v1.PushSecretSameNamespace)
	}
}

func TestImageRegistryReconcilerSameNamespaceSharedPushSecret(t *testing.T) {
	ctx := context.Background()
	s := testRegistryScheme(t)
	now := time.Date(2026, 4, 1, 0, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }
	fh := newFakeRegistryProvider(clock)

	nsObj := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "team-a", UID: "uid-team-a"}}
	saObj := &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: "default", Namespace: "team-a"}}
	irObj := &v1.ImageRegistry{
		ObjectMeta: metav1.ObjectMeta{Name: naming.SingletonImageRegistryName, Namespace: "team-a"},
		Spec: v1.ImageRegistrySpec{
			PushSecret: v1.PushSecretSameNamespace,
		},
	}

	base := fake.NewClientBuilder().WithScheme(s).
		WithStatusSubresource(&v1.ImageRegistry{}).
		WithObjects(nsObj, saObj, irObj).
		Build()

	req := ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "team-a", Name: naming.SingletonImageRegistryName}}

	// 1. When AllowSameNamespacePush is false, controller rejects clearly without provisioning Harbor.
	rDisabled := &ImageRegistryReconciler{
		Client:            NewRegistryGuardedClient(base, RegistryGuardConfig{OperatorNamespace: "imgbuild-system"}),
		APIReader:         base,
		Harbor:            fh,
		OperatorNamespace: "imgbuild-system",
		Now:               clock,
	}
	if _, err := rDisabled.Reconcile(ctx, req); err != nil {
		t.Fatalf("Reconcile(disabled): %v", err)
	}
	gotIR := &v1.ImageRegistry{}
	_ = base.Get(ctx, req.NamespacedName, gotIR)
	if gotIR.Status.Phase != registryPhaseError || readyConditionReason(gotIR.Status.Conditions) != reasonSameNamespacePushDisabled {
		t.Fatalf("expected SameNamespacePushDisabled error status, got %+v", gotIR.Status)
	}
	if len(fh.robots) != 0 {
		t.Fatalf("expected 0 robots created when disabled, got %d", len(fh.robots))
	}

	// 2. When AllowSameNamespacePush is true, SameNamespace mirrors the single push robot Secret to both <ns>-build and <ns>.
	r := &ImageRegistryReconciler{
		Client:                 NewRegistryGuardedClient(base, RegistryGuardConfig{OperatorNamespace: "imgbuild-system", AllowSameNamespacePush: true}),
		APIReader:              base,
		Harbor:                 fh,
		OperatorNamespace:      "imgbuild-system",
		AllowSameNamespacePush: true,
		Now:                    clock,
	}
	if _, err := r.Reconcile(ctx, req); err != nil {
		t.Fatalf("Reconcile(enabled): %v", err)
	}

	buildPush := &corev1.Secret{}
	if err := base.Get(ctx, types.NamespacedName{Namespace: "team-a-build", Name: naming.DefaultPushSecretName}, buildPush); err != nil {
		t.Fatalf("expected push Secret in team-a-build: %v", err)
	}
	tenantPush := &corev1.Secret{}
	if err := base.Get(ctx, types.NamespacedName{Namespace: "team-a", Name: naming.DefaultPushSecretName}, tenantPush); err != nil {
		t.Fatalf("expected mirrored push Secret in team-a: %v", err)
	}
	if !bytes.Equal(buildPush.Data[corev1.DockerConfigJsonKey], tenantPush.Data[corev1.DockerConfigJsonKey]) {
		t.Fatalf("expected identical dockerconfigjson in build and tenant push Secrets")
	}
	if tenantPush.Annotations[naming.AnnotationRobotExpiresAt] == "" ||
		tenantPush.Annotations[naming.AnnotationRobotSlot] != robotSlotA ||
		tenantPush.Annotations[naming.AnnotationRobotID] != "" {
		t.Fatalf("unexpected mirrored push Secret annotations: %+v", tenantPush.Annotations)
	}
	if len(fh.robots) != 2 {
		t.Fatalf("expected exactly 2 Harbor robots (1 pull + 1 shared push), got %d", len(fh.robots))
	}
	buildPull := &corev1.Secret{}
	if err := base.Get(ctx, types.NamespacedName{Namespace: "team-a-build", Name: naming.DefaultPullSecretName}, buildPull); err != nil {
		t.Fatalf("expected mirrored pull Secret in team-a-build: %v", err)
	}

	// 3. Rotation updates both <ns>-build/imgbuild-registry and mirrored <ns>/imgbuild-registry together.
	now = now.Add(25 * 24 * time.Hour)
	if _, err := r.Reconcile(ctx, req); err != nil {
		t.Fatalf("Reconcile(rotate): %v", err)
	}
	_ = base.Get(ctx, types.NamespacedName{Namespace: "team-a-build", Name: naming.DefaultPushSecretName}, buildPush)
	_ = base.Get(ctx, types.NamespacedName{Namespace: "team-a", Name: naming.DefaultPushSecretName}, tenantPush)
	if buildPush.Annotations[naming.AnnotationRobotSlot] != robotSlotB ||
		tenantPush.Annotations[naming.AnnotationRobotSlot] != robotSlotB ||
		!bytes.Equal(buildPush.Data[corev1.DockerConfigJsonKey], tenantPush.Data[corev1.DockerConfigJsonKey]) {
		t.Fatalf("expected rotated push Secret to mirror slot b to tenant ns; build=%+v tenant=%+v", buildPush.Annotations, tenantPush.Annotations)
	}

	// 4. Switching back to BuildNamespace deletes the tenant mirror without revoking the active build push robot.
	_ = base.Get(ctx, req.NamespacedName, gotIR)
	gotIR.Spec.PushSecret = v1.PushSecretBuildNamespace
	if err := base.Update(ctx, gotIR); err != nil {
		t.Fatalf("Update PushSecret=BuildNamespace: %v", err)
	}
	if _, err := r.Reconcile(ctx, req); err != nil {
		t.Fatalf("Reconcile(switch to BuildNamespace): %v", err)
	}
	if err := base.Get(ctx, types.NamespacedName{Namespace: "team-a", Name: naming.DefaultPushSecretName}, &corev1.Secret{}); !apierrors.IsNotFound(err) {
		t.Fatalf("expected tenant push Secret deleted after switching to BuildNamespace, got err=%v", err)
	}
	if err := base.Get(ctx, types.NamespacedName{Namespace: "team-a-build", Name: naming.DefaultPushSecretName}, buildPush); err != nil {
		t.Fatalf("expected build push Secret retained: %v", err)
	}
	activePushID := buildPush.Annotations[naming.AnnotationRobotID]
	if activePushID == "" {
		t.Fatalf("expected active push robot ID annotation")
	}
	var stillActive bool
	for id := range fh.robots {
		if fmt.Sprintf("%d", id) == activePushID {
			stillActive = true
		}
	}
	if !stillActive {
		t.Fatalf("active build push robot %s was unexpectedly revoked when deleting tenant mirror", activePushID)
	}
}
