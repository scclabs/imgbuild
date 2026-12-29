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

package main

import (
	"bufio"
	"errors"
	"flag"
	"io"
	"os"
	"os/exec"
	"regexp"
	"slices"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	utilyaml "k8s.io/apimachinery/pkg/util/yaml"
)

// TestHelmValuesAndCLIFlagsParity keeps the chart, the manager flags and the
// docs in step: every build flag is rendered by the chart and documented, and
// the chart passes no flag the manager does not know.
func TestHelmValuesAndCLIFlagsParity(t *testing.T) {
	fs := flag.NewFlagSet("manager", flag.ContinueOnError)
	var mf managerFlags
	bindManagerFlags(fs, &mf)

	tmpl, err := os.ReadFile("../charts/imgbuild/templates/deployment.yaml")
	if err != nil {
		t.Fatal(err)
	}
	docs, err := os.ReadFile("../docs/deployment.md")
	if err != nil {
		t.Fatal(err)
	}
	rendered := map[string]bool{}
	for _, m := range regexp.MustCompile(`- --([a-z0-9-]+)=`).FindAllStringSubmatch(string(tmpl), -1) {
		rendered[m[1]] = true
	}
	known := map[string]bool{
		"metrics-bind-address": true, "metrics-secure": true, "metrics-cert-path": true,
		"health-probe-bind-address": true, "leader-elect": true,
	}
	fs.VisitAll(func(f *flag.Flag) {
		known[f.Name] = true
		if !rendered[f.Name] {
			t.Errorf("flag --%s is not rendered by the chart", f.Name)
		}
		if !strings.Contains(string(docs), "--"+f.Name) {
			t.Errorf("flag --%s is not documented in docs/deployment.md", f.Name)
		}
	})
	for name := range rendered {
		if !known[name] {
			t.Errorf("the chart renders unknown flag --%s", name)
		}
	}
}

func TestBuildConfigFromFlags(t *testing.T) {
	fs := flag.NewFlagSet("manager", flag.ContinueOnError)
	var mf managerFlags
	bindManagerFlags(fs, &mf)
	if err := fs.Parse([]string{
		"--registry=registry.example.com/team",
		"--registry-mirror=docker.io=mirror.example.com/docker.io",
		"--build-node-selector=pool=build",
		`--build-tolerations=[{"key":"build","operator":"Exists","effect":"NoSchedule"}]`,
		"--build-cpu-limit=",
		"--max-image-size=",
		"--proxy-strict-dns=true",
		"--allowed-cidr=10.1.0.0/16",
	}); err != nil {
		t.Fatal(err)
	}
	c, err := mf.buildConfig()
	if err != nil {
		t.Fatal(err)
	}
	if c.RegistryMirrors["docker.io"] != "mirror.example.com/docker.io" || c.NodeSelector["pool"] != "build" {
		t.Fatalf("config = %+v", c)
	}
	if !c.ProxyStrictDNS {
		t.Fatal("expected ProxyStrictDNS=true")
	}
	if !c.MaxImageSize.IsZero() {
		t.Fatalf("empty --max-image-size should disable limit, got %s", c.MaxImageSize.String())
	}
	if len(c.Tolerations) != 1 || c.Tolerations[0].Effect != corev1.TaintEffectNoSchedule {
		t.Fatalf("tolerations = %+v", c.Tolerations)
	}
	if _, ok := c.Resources.Limits[corev1.ResourceCPU]; ok {
		t.Fatal("empty --build-cpu-limit set a limit")
	}
	if c.Resources.Limits.Memory().String() != "4Gi" || c.StorageLimit.String() != "10Gi" {
		t.Fatalf("resources = %+v storage = %s", c.Resources, c.StorageLimit.String())
	}

	for _, bad := range [][]string{
		{"--registry-mirror=docker.io"},
		{"--registry-mirror=docker.io=http://mirror.example.com"},
		{"--build-node-selector=pool"},
		{"--build-tolerations=nope"},
		{"--build-memory-limit=lots"},
		{"--allowed-cidr=nope"},
		{"--push-auth-mode=invalid"},
		{"--token-exchange-public-prefix=../escape"},
	} {
		fs := flag.NewFlagSet("manager", flag.ContinueOnError)
		var mf managerFlags
		bindManagerFlags(fs, &mf)
		if err := fs.Parse(bad); err != nil {
			t.Fatal(err)
		}
		if _, err := mf.buildConfig(); err == nil {
			t.Errorf("buildConfig(%v) = nil error", bad)
		}
	}
}

func TestHelmChartTemplateModes(t *testing.T) {
	helmBin, err := exec.LookPath("helm")
	if err != nil {
		t.Skip("helm binary not in PATH")
	}
	render := func(setArgs ...string) string {
		t.Helper()
		args := append([]string{"template", "imgbuild", "../charts/imgbuild", "--namespace", "imgbuild-system"}, setArgs...)
		out, err := exec.Command(helmBin, args...).CombinedOutput()
		if err != nil {
			t.Fatalf("helm template %v failed: %v\n%s", setArgs, err, string(out))
		}
		return string(out)
	}

	t.Run("default mode keeps secrets read-only and omits optional RBAC", func(t *testing.T) {
		out := render()
		if strings.Contains(out, "imgbuild-token-exchange") {
			t.Fatal("default mode must not render token-exchange ClusterRole")
		}
		if strings.Contains(out, "imgbuild-metrics-auth") {
			t.Fatal("default mode must not render metrics-auth ClusterRole")
		}
		if !strings.Contains(out, "--max-image-size=50Gi") {
			t.Fatal("default mode must pass --max-image-size=50Gi")
		}
	})

	t.Run("empty maxImageSize disables limit explicitly", func(t *testing.T) {
		out := render("--set", "config.limits.maxImageSize=")
		if !strings.Contains(out, "- --max-image-size=\n") {
			t.Fatalf("expected explicit empty --max-image-size= flag when maxImageSize is empty")
		}
	})

	t.Run("token-exchange renders secret RBAC and single-key items projection", func(t *testing.T) {
		out := render(
			"--set", "config.registry=registry.example.com",
			"--set", "config.pushAuthMode=token-exchange",
			"--set", "config.systemPushCredentialsSecret=sys-push",
			"--set", "config.proxy.strictDNS=true",
		)
		for _, want := range []string{
			"name: imgbuild-token-exchange",
			"--system-push-credentials-file=/etc/imgbuild/system-push/.dockerconfigjson",
			"--proxy-strict-dns=true",
			"items:",
			"key: .dockerconfigjson",
		} {
			if !strings.Contains(out, want) {
				t.Errorf("token-exchange manifest missing %q", want)
			}
		}
	})

	t.Run("secure metrics renders metrics-auth RBAC, TLS mount, and https ServiceMonitor", func(t *testing.T) {
		out := render(
			"--set", "metrics.enabled=true",
			"--set", "metrics.secure=true",
			"--set", "metrics.tlsSecret=metrics-tls",
			"--set", "metrics.serviceMonitor.enabled=true",
		)
		for _, want := range []string{
			"name: imgbuild-metrics-auth",
			"tokenreviews",
			"subjectaccessreviews",
			"--metrics-cert-path=/etc/imgbuild/metrics-certs",
			"scheme: https",
			"bearerTokenFile:",
		} {
			if !strings.Contains(out, want) {
				t.Errorf("secure metrics manifest missing %q", want)
			}
		}
	})

	t.Run("operatorNetworkPolicy avoids wide-open egress", func(t *testing.T) {
		out := render("--set", "operatorNetworkPolicy.enabled=true")
		if strings.Contains(out, "egress:\n    - {}") {
			t.Fatal("operatorNetworkPolicy must not default to wide-open egress [{}]")
		}
		if !strings.Contains(out, "port: 6443") {
			t.Fatal("operatorNetworkPolicy default egress should allow Kubernetes API port 6443")
		}
	})

	t.Run("buildCacheMaxBytes renders decimal integer and metrics Service matches ServiceMonitor selector", func(t *testing.T) {
		out := render(
			"--set", "config.buildCacheClaimName=imgbuild-cache",
			"--set", "config.buildCacheMaxBytes=21474836480",
			"--set", "metrics.enabled=true",
			"--set", "metrics.serviceMonitor.enabled=true",
		)
		if !strings.Contains(out, "--build-cache-max-bytes=21474836480\n") {
			t.Fatalf("expected decimal integer for --build-cache-max-bytes, got scientific or missing flag")
		}
		svcIdx := strings.Index(out, "kind: Service\n")
		if svcIdx < 0 {
			t.Fatal("missing metrics Service")
		}
		svcBlock := out[svcIdx:]
		if sep := strings.Index(svcBlock, "\n---"); sep > 0 {
			svcBlock = svcBlock[:sep]
		}
		if !strings.Contains(svcBlock, "control-plane: controller-manager") {
			t.Fatalf("metrics Service must carry control-plane: controller-manager label to match ServiceMonitor selector:\n%s", svcBlock)
		}
	})

	t.Run("renders zero tenant member ClusterRoles and zero aggregate-to labels", func(t *testing.T) {
		type manifestMeta struct {
			Kind     string `json:"kind"`
			Metadata struct {
				Name   string            `json:"name"`
				Labels map[string]string `json:"labels"`
			} `json:"metadata"`
		}
		parseClusterRoles := func(rendered string) ([]string, map[string]string) {
			t.Helper()
			var roles []string
			aggLabels := map[string]string{}
			reader := utilyaml.NewYAMLReader(bufio.NewReader(strings.NewReader(rendered)))
			for {
				doc, err := reader.Read()
				if errors.Is(err, io.EOF) {
					break
				}
				if err != nil {
					t.Fatalf("read YAML document: %v", err)
				}
				if strings.TrimSpace(string(doc)) == "" {
					continue
				}
				var m manifestMeta
				if err := utilyaml.Unmarshal(doc, &m); err != nil {
					t.Fatalf("unmarshal YAML document: %v\n%s", err, string(doc))
				}
				if m.Kind == "ClusterRole" {
					roles = append(roles, m.Metadata.Name)
				}
				for k, v := range m.Metadata.Labels {
					if strings.Contains(k, "aggregate-to-") {
						aggLabels[m.Metadata.Name+"/"+k] = v
					}
				}
			}
			slices.Sort(roles)
			return roles, aggLabels
		}

		cases := []struct {
			name      string
			setArgs   []string
			wantRoles []string
		}{
			{
				name:      "default",
				wantRoles: []string{"imgbuild"},
			},
			{
				name: "all optional operator features enabled",
				setArgs: []string{
					"--set", "config.registry=registry.example.com",
					"--set", "config.pushAuthMode=token-exchange",
					"--set", "config.systemPushCredentialsSecret=sys-push",
					"--set", "metrics.enabled=true",
					"--set", "metrics.secure=true",
					"--set", "leaderElection=true",
					"--set", "operatorNetworkPolicy.enabled=true",
				},
				wantRoles: []string{"imgbuild", "imgbuild-metrics-auth", "imgbuild-token-exchange"},
			},
		}

		for _, tc := range cases {
			out := render(tc.setArgs...)
			for _, forbidden := range []string{"imgbuild-edit", "imgbuild-view", "imgbuild-build-view", "aggregate-to-"} {
				if strings.Contains(out, forbidden) {
					t.Errorf("%s: rendered chart must not contain %q", tc.name, forbidden)
				}
			}
			gotRoles, aggLabels := parseClusterRoles(out)
			if !slices.Equal(gotRoles, tc.wantRoles) {
				t.Errorf("%s: rendered ClusterRoles = %v, want %v", tc.name, gotRoles, tc.wantRoles)
			}
			if len(aggLabels) != 0 {
				t.Errorf("%s: unexpected RBAC aggregation labels: %v", tc.name, aggLabels)
			}
		}
	})
}
