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
	"fmt"
	"maps"
	"net/netip"
	"slices"
	"strings"

	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/scclabs/imgbuild/pkg/naming"
)

// NetworkPolicyName is the NetworkPolicy the operator manages in every build namespace.
const NetworkPolicyName = "imgbuild-build"

// DefaultDeniedCIDRs are denied to build pods by the build NetworkPolicy:
// link-local (including cloud metadata endpoints), RFC1918 private ranges,
// CGNAT, and IPv6 ULA so untrusted RUN steps cannot laterally scan cluster
// pods/services by IP. In-cluster registries are allowed explicitly via
// AllowedNamespaces.
var DefaultDeniedCIDRs = []string{
	"169.254.0.0/16",
	"fe80::/10",
	"10.0.0.0/8",
	"172.16.0.0/12",
	"192.168.0.0/16",
	"100.64.0.0/10",
	"fc00::/7",
}

// NetworkPolicyConfig configures the NetworkPolicy of the build namespaces.
// It is a network-level backstop for the executor's own address checks.
type NetworkPolicyConfig struct {
	// DeniedCIDRs are the egress destinations denied to build pods.
	DeniedCIDRs []string
	// AllowedNamespaces are cluster namespaces whose pods build pods may reach
	// directly (for example the namespace running an in-cluster registry).
	// When empty, in-cluster pod-to-pod egress is denied by default so untrusted
	// RUN steps cannot laterally scan arbitrary tenant pods.
	AllowedNamespaces []string
}

// Validate checks that every configured DeniedCIDR parses cleanly.
func (c NetworkPolicyConfig) Validate() error {
	for _, s := range c.DeniedCIDRs {
		if _, err := netip.ParsePrefix(strings.TrimSpace(s)); err != nil {
			return fmt.Errorf("invalid build-denied-cidr %q: %w", s, err)
		}
	}
	return nil
}

// NetworkPolicy renders the NetworkPolicy of build namespace bns. Build pods
// accept no ingress, may query DNS, may reach pods only in AllowedNamespaces
// and may reach external addresses except DeniedCIDRs.
func (c NetworkPolicyConfig) NetworkPolicy(source, bns string) *networkingv1.NetworkPolicy {
	var v4, v6 []string
	for _, s := range c.DeniedCIDRs {
		p, err := netip.ParsePrefix(s)
		if err != nil {
			continue
		}
		if p.Addr().Is4() {
			v4 = append(v4, p.Masked().String())
		} else {
			v6 = append(v6, p.Masked().String())
		}
	}
	peers := make([]networkingv1.NetworkPolicyPeer, 0, len(c.AllowedNamespaces)+2)
	allowedNS := make([]string, 0, len(c.AllowedNamespaces))
	for _, ns := range c.AllowedNamespaces {
		if trimmed := strings.TrimSpace(ns); trimmed != "" {
			allowedNS = append(allowedNS, trimmed)
		}
	}
	slices.Sort(allowedNS)
	allowedNS = slices.Compact(allowedNS)
	for _, ns := range allowedNS {
		peers = append(peers, networkingv1.NetworkPolicyPeer{
			NamespaceSelector: &metav1.LabelSelector{
				MatchLabels: map[string]string{corev1.LabelMetadataName: ns},
			},
		})
	}
	peers = append(peers,
		networkingv1.NetworkPolicyPeer{IPBlock: &networkingv1.IPBlock{CIDR: "0.0.0.0/0", Except: v4}},
		networkingv1.NetworkPolicyPeer{IPBlock: &networkingv1.IPBlock{CIDR: "::/0", Except: v6}},
	)
	udp, tcp := corev1.ProtocolUDP, corev1.ProtocolTCP
	dns := intstr.FromInt32(53)
	return &networkingv1.NetworkPolicy{
		ObjectMeta: metav1.ObjectMeta{
			Name:      NetworkPolicyName,
			Namespace: bns,
			Labels: map[string]string{
				naming.LabelManagedBy:       naming.ManagedBy,
				naming.LabelSourceNamespace: source,
			},
		},
		Spec: networkingv1.NetworkPolicySpec{
			PodSelector: metav1.LabelSelector{},
			PolicyTypes: []networkingv1.PolicyType{networkingv1.PolicyTypeIngress, networkingv1.PolicyTypeEgress},
			Egress: []networkingv1.NetworkPolicyEgressRule{
				// Allow DNS (UDP/TCP 53) without a `to` peer so both in-cluster CoreDNS
				// and host-networked NodeLocal DNSCache (e.g. Cilium reserved:host) work.
				{
					Ports: []networkingv1.NetworkPolicyPort{
						{Protocol: &udp, Port: &dns},
						{Protocol: &tcp, Port: &dns},
					},
				},
				{To: peers},
			},
		},
	}
}

// ensureNetworkPolicy creates or corrects the NetworkPolicy of a build namespace.
func (r *ImageBuildReconciler) ensureNetworkPolicy(ctx context.Context, source, bns string) error {
	return ensureBuildNetworkPolicy(ctx, r.Client, r.NetworkPolicy, source, bns)
}

// ensureBuildNetworkPolicy creates or corrects the imgbuild-build NetworkPolicy in bns.
func ensureBuildNetworkPolicy(ctx context.Context, c client.Client, cfg *NetworkPolicyConfig, source, bns string) error {
	if cfg == nil {
		return nil
	}
	want := cfg.NetworkPolicy(source, bns)
	have := &networkingv1.NetworkPolicy{}
	err := c.Get(ctx, types.NamespacedName{Namespace: bns, Name: NetworkPolicyName}, have)
	switch {
	case apierrors.IsNotFound(err):
		cerr := c.Create(ctx, want)
		if cerr == nil {
			return nil
		}
		if !apierrors.IsAlreadyExists(cerr) {
			return cerr
		}
		// An unlabeled NetworkPolicy with the same name exists outside our label-filtered
		// cache (or just raced into existence); enforce our labels and spec via merge patch.
		patchBytes, merr := json.Marshal(map[string]any{
			patchKeyMetadata: map[string]any{
				patchKeyLabels: want.Labels,
			},
			"spec": want.Spec,
		})
		if merr != nil {
			return merr
		}
		target := &networkingv1.NetworkPolicy{
			ObjectMeta: metav1.ObjectMeta{
				Name:      NetworkPolicyName,
				Namespace: bns,
			},
		}
		return c.Patch(ctx, target, client.RawPatch(types.MergePatchType, patchBytes))
	case err != nil:
		return err
	}
	if equality.Semantic.DeepEqual(have.Spec, want.Spec) &&
		have.Labels[naming.LabelManagedBy] == naming.ManagedBy {
		return nil
	}
	base := have.DeepCopy()
	have.Spec = want.Spec
	if have.Labels == nil {
		have.Labels = map[string]string{}
	}
	maps.Copy(have.Labels, want.Labels)
	return c.Patch(ctx, have, client.MergeFrom(base))
}
