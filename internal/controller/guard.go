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
	"strings"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	v1 "github.com/scclabs/imgbuild/api/v1alpha1"
	"github.com/scclabs/imgbuild/pkg/naming"
)

// guardedClient refuses every write outside the build namespaces, except to
// ImageBuild objects. The operator holds cluster-wide write verbs for Jobs and
// namespaces, so this is a second line of defence against a logic error
// turning it into a confused deputy.
type guardedClient struct {
	client.Client
	operatorNamespace            string
	allowEphemeralJobAuthSecrets bool
}

// NewGuardedClient wraps c so writes can only reach build namespaces and
// Secret writes are refused everywhere. operatorNamespace, when set, is
// protected as well.
func NewGuardedClient(c client.Client, operatorNamespace string) client.Client {
	return NewGuardedClientWithOptions(c, operatorNamespace, false)
}

// NewGuardedClientWithOptions wraps c with optional support for ephemeral
// per-Job OCI Bearer token Secrets (prefix imgbuild-job- with managed labels)
// inside *-build namespaces only.
func NewGuardedClientWithOptions(c client.Client, operatorNamespace string, allowEphemeralJobAuthSecrets bool) client.Client {
	return &guardedClient{
		Client:                       c,
		operatorNamespace:            operatorNamespace,
		allowEphemeralJobAuthSecrets: allowEphemeralJobAuthSecrets,
	}
}

// ErrWriteOutsideBuildNamespace is returned for a write the guard refuses.
var ErrWriteOutsideBuildNamespace = fmt.Errorf("imgbuild only writes to build namespaces")

func (g *guardedClient) check(obj client.Object) error {
	return g.checkOp(obj, false)
}

func (g *guardedClient) isProtected(ns string) bool {
	return naming.IsProtectedNamespace(ns, g.operatorNamespace)
}

func (g *guardedClient) objectKind(obj client.Object) string {
	if gvk := obj.GetObjectKind().GroupVersionKind(); gvk.Kind != "" {
		return gvk.Kind
	}
	if g.Client != nil && g.Scheme() != nil {
		if gvks, _, err := g.Scheme().ObjectKinds(obj); err == nil && len(gvks) > 0 {
			return gvks[0].Kind
		}
	}
	return ""
}

func (g *guardedClient) checkOp(obj client.Object, isDelete bool) error {
	if _, isUnstructured := obj.(*unstructured.Unstructured); isUnstructured {
		return fmt.Errorf("%w: unstructured writes are not permitted", ErrWriteOutsideBuildNamespace)
	}
	switch obj.(type) {
	case *v1.ImageBuild:
		if g.isProtected(obj.GetNamespace()) {
			return fmt.Errorf("%w: protected namespace %s", ErrWriteOutsideBuildNamespace, obj.GetNamespace())
		}
		return nil
	case *corev1.Namespace:
		ns := obj.GetName()
		if !naming.IsBuildNamespace(ns) || g.isProtected(ns) {
			return fmt.Errorf("%w: %T %s", ErrWriteOutsideBuildNamespace, obj, ns)
		}
		return nil
	case *corev1.Secret:
		return g.checkSecret(obj, isDelete)
	}
	switch g.objectKind(obj) {
	case "ImageBuild":
		if g.isProtected(obj.GetNamespace()) {
			return fmt.Errorf("%w: protected namespace %s", ErrWriteOutsideBuildNamespace, obj.GetNamespace())
		}
		return nil
	case "Namespace":
		ns := obj.GetName()
		if !naming.IsBuildNamespace(ns) || g.isProtected(ns) {
			return fmt.Errorf("%w: %T %s", ErrWriteOutsideBuildNamespace, obj, ns)
		}
		return nil
	case "Secret":
		return g.checkSecret(obj, isDelete)
	}
	ns := obj.GetNamespace()
	if ns == "" || !naming.IsBuildNamespace(ns) || g.isProtected(ns) {
		return fmt.Errorf("%w: %T %s/%s", ErrWriteOutsideBuildNamespace, obj, obj.GetNamespace(), obj.GetName())
	}
	return nil
}

func (g *guardedClient) checkSecret(obj client.Object, isDelete bool) error {
	if !g.allowEphemeralJobAuthSecrets {
		return fmt.Errorf("%w: Secret writes are disabled: %s/%s",
			ErrWriteOutsideBuildNamespace, obj.GetNamespace(), obj.GetName())
	}
	ns := obj.GetNamespace()
	name := obj.GetName()
	if ns == "" || !naming.IsBuildNamespace(ns) || g.isProtected(ns) {
		return fmt.Errorf("%w: Secret %s/%s", ErrWriteOutsideBuildNamespace, ns, name)
	}
	if !strings.HasPrefix(name, naming.JobAuthSecretPrefix) {
		return fmt.Errorf("%w: Secret %s/%s does not have prefix %s",
			ErrWriteOutsideBuildNamespace, ns, name, naming.JobAuthSecretPrefix)
	}
	if !isDelete {
		labels := obj.GetLabels()
		if labels[naming.LabelManagedBy] != naming.ManagedBy || labels[naming.LabelJobAuth] != labelTrue {
			return fmt.Errorf("%w: Secret %s/%s missing required managed job-auth labels",
				ErrWriteOutsideBuildNamespace, ns, name)
		}
	}
	return nil
}

func (g *guardedClient) Create(ctx context.Context, obj client.Object, opts ...client.CreateOption) error {
	if err := g.check(obj); err != nil {
		return err
	}
	return g.Client.Create(ctx, obj, opts...)
}

func (g *guardedClient) Update(ctx context.Context, obj client.Object, opts ...client.UpdateOption) error {
	if err := g.check(obj); err != nil {
		return err
	}
	return g.Client.Update(ctx, obj, opts...)
}

func (g *guardedClient) Patch(ctx context.Context, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
	if err := g.check(obj); err != nil {
		return err
	}
	return g.Client.Patch(ctx, obj, patch, opts...)
}

func (g *guardedClient) Apply(_ context.Context, _ runtime.ApplyConfiguration, _ ...client.ApplyOption) error {
	return fmt.Errorf("%w: server-side apply is not used", ErrWriteOutsideBuildNamespace)
}

func (g *guardedClient) Delete(ctx context.Context, obj client.Object, opts ...client.DeleteOption) error {
	if err := g.checkOp(obj, true); err != nil {
		return err
	}
	return g.Client.Delete(ctx, obj, opts...)
}

func (g *guardedClient) DeleteAllOf(_ context.Context, obj client.Object, _ ...client.DeleteAllOfOption) error {
	return fmt.Errorf("%w: DeleteAllOf is not permitted for %T", ErrWriteOutsideBuildNamespace, obj)
}

func (g *guardedClient) Status() client.SubResourceWriter {
	return &guardedSubResourceWriter{SubResourceWriter: g.Client.Status(), guard: g}
}

func (g *guardedClient) SubResource(subResource string) client.SubResourceClient {
	return &guardedSubResourceClient{SubResourceClient: g.Client.SubResource(subResource), guard: g}
}

type guardedSubResourceWriter struct {
	client.SubResourceWriter
	guard *guardedClient
}

func (w *guardedSubResourceWriter) Create(ctx context.Context, obj client.Object, subResource client.Object, opts ...client.SubResourceCreateOption) error {
	if err := w.guard.check(obj); err != nil {
		return err
	}
	return w.SubResourceWriter.Create(ctx, obj, subResource, opts...)
}

func (w *guardedSubResourceWriter) Update(ctx context.Context, obj client.Object, opts ...client.SubResourceUpdateOption) error {
	if err := w.guard.check(obj); err != nil {
		return err
	}
	return w.SubResourceWriter.Update(ctx, obj, opts...)
}

func (w *guardedSubResourceWriter) Patch(ctx context.Context, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
	if err := w.guard.check(obj); err != nil {
		return err
	}
	return w.SubResourceWriter.Patch(ctx, obj, patch, opts...)
}

func (w *guardedSubResourceWriter) Apply(_ context.Context, _ runtime.ApplyConfiguration, _ ...client.SubResourceApplyOption) error {
	return fmt.Errorf("%w: server-side apply is not used", ErrWriteOutsideBuildNamespace)
}

type guardedSubResourceClient struct {
	client.SubResourceClient
	guard *guardedClient
}

func (c *guardedSubResourceClient) Create(ctx context.Context, obj client.Object, subResource client.Object, opts ...client.SubResourceCreateOption) error {
	if err := c.guard.check(obj); err != nil {
		return err
	}
	return c.SubResourceClient.Create(ctx, obj, subResource, opts...)
}

func (c *guardedSubResourceClient) Update(ctx context.Context, obj client.Object, opts ...client.SubResourceUpdateOption) error {
	if err := c.guard.check(obj); err != nil {
		return err
	}
	return c.SubResourceClient.Update(ctx, obj, opts...)
}

func (c *guardedSubResourceClient) Patch(ctx context.Context, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
	if err := c.guard.check(obj); err != nil {
		return err
	}
	return c.SubResourceClient.Patch(ctx, obj, patch, opts...)
}

func (c *guardedSubResourceClient) Apply(_ context.Context, _ runtime.ApplyConfiguration, _ ...client.SubResourceApplyOption) error {
	return fmt.Errorf("%w: server-side apply is not used", ErrWriteOutsideBuildNamespace)
}
