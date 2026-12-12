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
	"flag"
	"os"
	"regexp"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"

	v1 "github.com/scclabs/imgbuild/api/v1alpha1"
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
		"metrics-bind-address": true, "metrics-secure": true,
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
		{"--build-node-selector=pool"},
		{"--build-tolerations=nope"},
		{"--build-memory-limit=lots"},
		{"--allowed-cidr=nope"},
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

func TestParseAutoProvisionPushSecret(t *testing.T) {
	if got, err := parseAutoProvisionPushSecret("", false); err != nil || got != v1.PushSecretBuildNamespace {
		t.Fatalf("empty = (%q, %v), want BuildNamespace", got, err)
	}
	if got, err := parseAutoProvisionPushSecret("None", false); err != nil || got != v1.PushSecretNone {
		t.Fatalf("None = (%q, %v), want None", got, err)
	}
	if _, err := parseAutoProvisionPushSecret("SameNamespace", false); err == nil {
		t.Fatalf("SameNamespace without AllowSameNamespacePush = nil, want error")
	}
	if got, err := parseAutoProvisionPushSecret("SameNamespace", true); err != nil || got != v1.PushSecretSameNamespace {
		t.Fatalf("SameNamespace with AllowSameNamespacePush = (%q, %v), want SameNamespace", got, err)
	}
	if _, err := parseAutoProvisionPushSecret("InvalidMode", true); err == nil {
		t.Fatalf("InvalidMode = nil, want error")
	}
}
