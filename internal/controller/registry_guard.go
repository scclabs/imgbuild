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
	networkingv1 "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	v1 "github.com/scclabs/imgbuild/api/v1alpha1"
	"github.com/scclabs/imgbuild/pkg/naming"
)

// ErrRegistryWriteDenied is returned when registryGuardedClient refuses a write.
var ErrRegistryWriteDenied = fmt.Errorf("imgbuild registry controller is not permitted to write this object")

// RegistryGuardConfig configures the write boundary of registryGuardedClient.
type RegistryGuardConfig struct {
	// OperatorNamespace, when set, is added to the protected namespace list.
	OperatorNamespace string
	// ReservedNamespaces lists additional namespaces where tenant writes are refused.
	ReservedNamespaces []string
	// AllowSameNamespacePush permits writing the push Secret (imgbuild-registry)
	// directly inside non-protected tenant namespaces when spec.pushSecret=SameNamespace.
	AllowSameNamespacePush bool
}

// registryGuardedClient enforces the second-tier write boundary for
// ImageRegistryReconciler and RegistryAutoProvisionReconciler. It ONLY allows:
//   - ImageRegistry objects (and their status/finalizers);
//   - *-build Namespace, its imgbuild-build NetworkPolicy, and Secrets
//     imgbuild-registry / imgbuild-registry-pull inside *-build;
//   - In non-protected tenant namespaces (rejecting kube-system, kube-public,
//     kube-node-lease, default, *-build, operator namespace, and configured
//     reserved namespaces): ONLY the managed pull Secret (imgbuild-registry-pull),
//     optional push Secret (imgbuild-registry) when AllowSameNamespacePush is true,
//     and patching ServiceAccount/default (for imagePullSecrets).
type registryGuardedClient struct {
	client.Client
	protected              []string
	allowSameNamespacePush bool
}

// NewRegistryGuardedClient wraps c with the ImageRegistry write guard.
func NewRegistryGuardedClient(c client.Client, cfg RegistryGuardConfig) client.Client {
	p := slices.Clone(protectedNamespaces)
	if ns := strings.TrimSpace(cfg.OperatorNamespace); ns != "" && !slices.Contains(p, ns) {
		p = append(p, ns)
	}
	for _, raw := range cfg.ReservedNamespaces {
		if ns := strings.TrimSpace(raw); ns != "" && !slices.Contains(p, ns) {
			p = append(p, ns)
		}
	}
	return &registryGuardedClient{
		Client:                 c,
		protected:              p,
		allowSameNamespacePush: cfg.AllowSameNamespacePush,
	}
}

type writeVerb string

const (
	verbCreate writeVerb = "create"
	verbUpdate writeVerb = "update"
	verbPatch  writeVerb = "patch"
	verbDelete writeVerb = "delete"
)

func (g *registryGuardedClient) isProtected(ns string) bool {
	return ns == "" || slices.Contains(g.protected, ns)
}

func (g *registryGuardedClient) allowBuildNamespaceName(verb writeVerb, name string) bool {
	return (verb == verbCreate || verb == verbPatch) && naming.IsBuildNamespace(name) && !g.isProtected(name)
}

func (g *registryGuardedClient) allowSecret(verb writeVerb, ns, name string) bool {
	if g.isProtected(ns) {
		return false
	}
	if naming.IsBuildNamespace(ns) {
		return name == naming.DefaultPushSecretName || name == naming.DefaultPullSecretName
	}
	if name == naming.DefaultPullSecretName {
		return true
	}
	if name == naming.DefaultPushSecretName {
		// Always allow deleting a legacy tenant-namespace push Secret during cleanup,
		// even after --registry-allow-same-namespace-push is turned off.
		return g.allowSameNamespacePush || verb == verbDelete
	}
	return false
}

func (g *registryGuardedClient) check(verb writeVerb, obj client.Object) error {
	switch o := obj.(type) {
	case *v1.ImageRegistry:
		// Auto-provisioner may only create in non-protected, non-build tenant namespaces.
		if verb == verbCreate && (g.isProtected(o.GetNamespace()) || naming.IsBuildNamespace(o.GetNamespace())) {
			return fmt.Errorf("%w: %s %T %s/%s", ErrRegistryWriteDenied, verb, obj, o.GetNamespace(), o.GetName())
		}
		return nil

	case *corev1.Namespace:
		if g.allowBuildNamespaceName(verb, o.GetName()) {
			return nil
		}

	case *metav1.PartialObjectMetadata:
		if o.GetObjectKind().GroupVersionKind().Kind == "Namespace" && g.allowBuildNamespaceName(verb, o.GetName()) {
			return nil
		}

	case *networkingv1.NetworkPolicy:
		if verb != verbDelete && naming.IsBuildNamespace(o.GetNamespace()) && !g.isProtected(o.GetNamespace()) && o.GetName() == NetworkPolicyName {
			return nil
		}

	case *corev1.Secret:
		if g.allowSecret(verb, o.GetNamespace(), o.GetName()) {
			return nil
		}

	case *corev1.ServiceAccount:
		// Only Patch of ServiceAccount/default in non-protected tenant namespaces is allowed.
		ns := o.GetNamespace()
		if verb == verbPatch && !g.isProtected(ns) && !naming.IsBuildNamespace(ns) && o.GetName() == defaultServiceAccountName {
			return nil
		}
	}
	return fmt.Errorf("%w: %s %T %s/%s", ErrRegistryWriteDenied, verb, obj, obj.GetNamespace(), obj.GetName())
}

func (g *registryGuardedClient) checkSubResource(obj client.Object) error {
	if _, ok := obj.(*v1.ImageRegistry); ok {
		return nil
	}
	return fmt.Errorf("%w: subresource write on %T %s/%s", ErrRegistryWriteDenied, obj, obj.GetNamespace(), obj.GetName())
}

func (g *registryGuardedClient) Create(ctx context.Context, obj client.Object, opts ...client.CreateOption) error {
	if err := g.check(verbCreate, obj); err != nil {
		return err
	}
	return g.Client.Create(ctx, obj, opts...)
}

func (g *registryGuardedClient) Update(ctx context.Context, obj client.Object, opts ...client.UpdateOption) error {
	if err := g.check(verbUpdate, obj); err != nil {
		return err
	}
	return g.Client.Update(ctx, obj, opts...)
}

func (g *registryGuardedClient) Patch(ctx context.Context, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
	if err := g.check(verbPatch, obj); err != nil {
		return err
	}
	return g.Client.Patch(ctx, obj, patch, opts...)
}

func (g *registryGuardedClient) Apply(_ context.Context, _ runtime.ApplyConfiguration, _ ...client.ApplyOption) error {
	return fmt.Errorf("%w: server-side apply is not used", ErrRegistryWriteDenied)
}

func (g *registryGuardedClient) Delete(ctx context.Context, obj client.Object, opts ...client.DeleteOption) error {
	if err := g.check(verbDelete, obj); err != nil {
		return err
	}
	return g.Client.Delete(ctx, obj, opts...)
}

func (g *registryGuardedClient) DeleteAllOf(_ context.Context, obj client.Object, _ ...client.DeleteAllOfOption) error {
	return fmt.Errorf("%w: DeleteAllOf is not permitted for %T", ErrRegistryWriteDenied, obj)
}

func (g *registryGuardedClient) Status() client.SubResourceWriter {
	return &registryGuardedSubResourceWriter{SubResourceWriter: g.Client.Status(), guard: g}
}

func (g *registryGuardedClient) SubResource(subResource string) client.SubResourceClient {
	return &registryGuardedSubResourceClient{SubResourceClient: g.Client.SubResource(subResource), guard: g}
}

type registryGuardedSubResourceWriter struct {
	client.SubResourceWriter
	guard *registryGuardedClient
}

func (w *registryGuardedSubResourceWriter) Create(ctx context.Context, obj client.Object, subResource client.Object, opts ...client.SubResourceCreateOption) error {
	if err := w.guard.checkSubResource(obj); err != nil {
		return err
	}
	return w.SubResourceWriter.Create(ctx, obj, subResource, opts...)
}

func (w *registryGuardedSubResourceWriter) Update(ctx context.Context, obj client.Object, opts ...client.SubResourceUpdateOption) error {
	if err := w.guard.checkSubResource(obj); err != nil {
		return err
	}
	return w.SubResourceWriter.Update(ctx, obj, opts...)
}

func (w *registryGuardedSubResourceWriter) Patch(ctx context.Context, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
	if err := w.guard.checkSubResource(obj); err != nil {
		return err
	}
	return w.SubResourceWriter.Patch(ctx, obj, patch, opts...)
}

func (w *registryGuardedSubResourceWriter) Apply(_ context.Context, _ runtime.ApplyConfiguration, _ ...client.SubResourceApplyOption) error {
	return fmt.Errorf("%w: server-side apply is not used", ErrRegistryWriteDenied)
}

type registryGuardedSubResourceClient struct {
	client.SubResourceClient
	guard *registryGuardedClient
}

func (c *registryGuardedSubResourceClient) Create(ctx context.Context, obj client.Object, subResource client.Object, opts ...client.SubResourceCreateOption) error {
	if err := c.guard.checkSubResource(obj); err != nil {
		return err
	}
	return c.SubResourceClient.Create(ctx, obj, subResource, opts...)
}

func (c *registryGuardedSubResourceClient) Update(ctx context.Context, obj client.Object, opts ...client.SubResourceUpdateOption) error {
	if err := c.guard.checkSubResource(obj); err != nil {
		return err
	}
	return c.SubResourceClient.Update(ctx, obj, opts...)
}

func (c *registryGuardedSubResourceClient) Patch(ctx context.Context, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
	if err := c.guard.checkSubResource(obj); err != nil {
		return err
	}
	return c.SubResourceClient.Patch(ctx, obj, patch, opts...)
}

func (c *registryGuardedSubResourceClient) Apply(_ context.Context, _ runtime.ApplyConfiguration, _ ...client.SubResourceApplyOption) error {
	return fmt.Errorf("%w: server-side apply is not used", ErrRegistryWriteDenied)
}
