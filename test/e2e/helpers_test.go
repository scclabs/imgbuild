//go:build e2e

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

package e2e

import (
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"maps"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/scclabs/imgbuild/test/utils"
)

const (
	buildTimeout   = 8 * time.Minute
	shortTimeout   = 90 * time.Second
	cleanupTimeout = 3 * time.Minute
	pollInterval   = 2 * time.Second
)

var (
	digestRE = regexp.MustCompile(`^sha256:[a-f0-9]{64}$`)
	commitRE = regexp.MustCompile(`^[a-f0-9]{40}$`)
)

type operatorRuntimeConfig struct {
	registry             string
	registryHost         string
	pushAuthMode         string
	succeededJobTTL      string
	maxConcurrentPerNS   int
	maxConcurrentCluster int
	maxBuildTimeout      time.Duration
	maxBuildCPUCores     int
	networkPolicyEnabled bool
	layerCompression     string
	desiredReplicas      int
}

type conditionView struct {
	Type               string `json:"type"`
	Status             string `json:"status"`
	Reason             string `json:"reason"`
	Message            string `json:"message"`
	ObservedGeneration int64  `json:"observedGeneration"`
}

type imageBuildStatus struct {
	Phase              string            `json:"phase"`
	Stage              string            `json:"stage"`
	Digest             string            `json:"digest"`
	Commit             string            `json:"commit"`
	Images             []string          `json:"images"`
	SizeBytes          int64             `json:"sizeBytes"`
	LayerCount         int32             `json:"layerCount"`
	Warnings           []string          `json:"warnings"`
	StageDurations     map[string]string `json:"stageDurations"`
	Message            string            `json:"message"`
	StartTime          string            `json:"startTime"`
	CompletionTime     string            `json:"completionTime"`
	ObservedGeneration int64             `json:"observedGeneration"`
	Conditions         []conditionView   `json:"conditions"`
}

type e2eSuiteContext struct {
	runID        string
	prefix       string
	ns           string
	bns          string
	ownNamespace bool
	op           operatorRuntimeConfig
	createdCRs   []string
	extraSecrets []string
	extraNS      []string
}

func newRunID() string {
	var b [4]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

func newE2ESuiteContext(suiteTag string) *e2eSuiteContext {
	id := newRunID()
	prefix := fmt.Sprintf("e2e-%s-%s-", suiteTag, id)
	ctx := &e2eSuiteContext{
		runID:  id,
		prefix: prefix,
	}
	if strings.TrimSpace(targetNS) != "" {
		ctx.ns = strings.TrimSpace(targetNS)
		ctx.ownNamespace = false
	} else {
		ctx.ns = fmt.Sprintf("imgbuild-e2e-%s-%s", suiteTag, id)
		ctx.ownNamespace = true
	}
	ctx.bns = ctx.ns + "-build"
	return ctx
}

func (c *e2eSuiteContext) name(suffix string) string {
	return c.prefix + suffix
}

func (c *e2eSuiteContext) repo(suffix string) string {
	return "e2e/" + c.runID + "/" + suffix
}

func (c *e2eSuiteContext) fullRef(suffix, tag string) string {
	return fmt.Sprintf("%s/%s/%s:%s", c.op.registry, c.ns, c.repo(suffix), tag)
}

func (c *e2eSuiteContext) trackCR(name string) {
	c.createdCRs = append(c.createdCRs, name)
}

func (c *e2eSuiteContext) trackSecret(name string) {
	c.extraSecrets = append(c.extraSecrets, name)
}

func (c *e2eSuiteContext) trackNamespace(ns string) {
	c.extraNS = append(c.extraNS, ns)
}

func kubectl(args ...string) (string, error) {
	if kubeContext != "" {
		args = append([]string{"--context", kubeContext}, args...)
	}
	return utils.Run(exec.Command("kubectl", args...))
}

func mustKubectl(args ...string) string {
	out, err := kubectl(args...)
	ExpectWithOffset(1, err).NotTo(HaveOccurred(), out)
	return out
}

func applyManifest(manifest string) {
	args := []string{"apply", "-f", "-"}
	if kubeContext != "" {
		args = append([]string{"--context", kubeContext}, args...)
	}
	cmd := exec.Command("kubectl", args...)
	cmd.Stdin = strings.NewReader(manifest)
	out, err := utils.Run(cmd)
	ExpectWithOffset(1, err).NotTo(HaveOccurred(), out)
}

func applyExpectError(manifest string) string {
	args := []string{"apply", "-f", "-"}
	if kubeContext != "" {
		args = append([]string{"--context", kubeContext}, args...)
	}
	cmd := exec.Command("kubectl", args...)
	cmd.Stdin = strings.NewReader(manifest)
	out, err := utils.Run(cmd)
	ExpectWithOffset(1, err).To(HaveOccurred(), "expected kubectl apply to fail, but it succeeded: %s", out)
	return out
}

func jsonpath(ns, kind, name, path string) string {
	var args []string
	if ns != "" {
		args = append(args, "-n", ns)
	}
	args = append(args, "get", kind, name, "-o", "jsonpath="+path)
	out, err := kubectl(args...)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(out)
}

func discoverOperatorConfig() operatorRuntimeConfig {
	EventuallyWithOffset(1, func() int {
		raw := jsonpath(operatorNS, "deployment", "imgbuild", "{.status.availableReplicas}")
		n, _ := strconv.Atoi(raw)
		return n
	}, 2*time.Minute, pollInterval).Should(BeNumerically(">=", 1), "operator deployment/imgbuild is not available")

	rawArgs := mustKubectl("-n", operatorNS, "get", "deployment", "imgbuild",
		"-o", "jsonpath={.spec.template.spec.containers[0].args}")
	var args []string
	ExpectWithOffset(1, json.Unmarshal([]byte(rawArgs), &args)).To(Succeed(), "parse operator args: %s", rawArgs)

	flagMap := make(map[string]string, len(args))
	for _, a := range args {
		a = strings.TrimPrefix(a, "--")
		k, v, ok := strings.Cut(a, "=")
		if ok {
			flagMap[k] = v
		} else {
			flagMap[k] = "true"
		}
	}

	cfg := operatorRuntimeConfig{
		registry:             flagMap["registry"],
		pushAuthMode:         flagMap["push-auth-mode"],
		succeededJobTTL:      flagMap["succeeded-job-ttl"],
		networkPolicyEnabled: flagMap["build-network-policy"] == "true",
		layerCompression:     flagMap["layer-compression"],
	}
	ExpectWithOffset(1, cfg.registry).NotTo(BeEmpty(), "operator must have --registry configured")
	if cfg.pushAuthMode == "" {
		cfg.pushAuthMode = "build-namespace-secret"
	}
	if cfg.succeededJobTTL == "" {
		cfg.succeededJobTTL = "5m"
	}
	if registryHost != "" {
		cfg.registryHost = registryHost
	} else {
		cfg.registryHost = strings.SplitN(cfg.registry, "/", 2)[0]
	}
	cfg.maxConcurrentPerNS, _ = strconv.Atoi(flagMap["max-concurrent-builds-per-namespace"])
	cfg.maxConcurrentCluster, _ = strconv.Atoi(flagMap["max-concurrent-builds"])
	if d, err := time.ParseDuration(flagMap["max-build-timeout"]); err == nil {
		cfg.maxBuildTimeout = d
	}
	if rawCPU := flagMap["max-build-cpu-limit"]; rawCPU != "" {
		if n, err := strconv.Atoi(strings.TrimSuffix(rawCPU, "m")); err == nil {
			if strings.HasSuffix(rawCPU, "m") {
				cfg.maxBuildCPUCores = max(n/1000, 1)
			} else {
				cfg.maxBuildCPUCores = n
			}
		}
	}
	desiredRaw := jsonpath(operatorNS, "deployment", "imgbuild", "{.spec.replicas}")
	if n, err := strconv.Atoi(desiredRaw); err == nil && n > 0 {
		cfg.desiredReplicas = n
	} else {
		cfg.desiredReplicas = 1
	}

	_, _ = fmt.Fprintf(GinkgoWriter,
		"Discovered operator config: registry=%s authMode=%s succeededJobTTL=%s maxPerNS=%d maxCluster=%d netpol=%t compression=%s replicas=%d\n",
		cfg.registry, cfg.pushAuthMode, cfg.succeededJobTTL,
		cfg.maxConcurrentPerNS, cfg.maxConcurrentCluster,
		cfg.networkPolicyEnabled, cfg.layerCompression, cfg.desiredReplicas,
	)
	return cfg
}

func (c *e2eSuiteContext) setupNamespace() {
	c.op = discoverOperatorConfig()
	if c.ownNamespace {
		mustKubectl("create", "namespace", c.ns)
	} else {
		_, err := kubectl("get", "namespace", c.ns)
		ExpectWithOffset(1, err).NotTo(HaveOccurred(), "E2E_NAMESPACE %q must already exist", c.ns)
	}
}

func (c *e2eSuiteContext) ensurePushSecretIfNeeded() {
	if c.op.pushAuthMode == "token-exchange" {
		return
	}
	user, pass := envOr("E2E_REGISTRY_USER", "e2e"), envOr("E2E_REGISTRY_PASSWORD", "e2e")
	auth := base64.StdEncoding.EncodeToString([]byte(user + ":" + pass))
	cfg := fmt.Sprintf(`{"auths":{%q:{"auth":%q}}}`, c.op.registryHost, auth)
	manifest, err := json.Marshal(map[string]any{
		"apiVersion": "v1",
		"kind":       "Secret",
		"type":       "kubernetes.io/dockerconfigjson",
		"metadata": map[string]any{
			"name":      "imgbuild-registry",
			"namespace": c.bns,
		},
		"data": map[string]string{
			".dockerconfigjson": base64.StdEncoding.EncodeToString([]byte(cfg)),
		},
	})
	ExpectWithOffset(1, err).NotTo(HaveOccurred())
	applyManifest(string(manifest))
}

func (c *e2eSuiteContext) applyBuild(name string, spec map[string]any, annotations map[string]string) {
	c.trackCR(name)
	metaObj := map[string]any{
		"name":      name,
		"namespace": c.ns,
	}
	if len(annotations) > 0 {
		metaObj["annotations"] = maps.Clone(annotations)
	}
	doc := map[string]any{
		"apiVersion": "imgbuild.scclabs.dev/v1alpha1",
		"kind":       "ImageBuild",
		"metadata":   metaObj,
		"spec":       spec,
	}
	b, err := json.Marshal(doc)
	ExpectWithOffset(1, err).NotTo(HaveOccurred())
	applyManifest(string(b))
}

func (c *e2eSuiteContext) inlineSpec(repoSuffix, dockerfile string, tags ...string) map[string]any {
	if len(tags) == 0 {
		tags = []string{"v1"}
	}
	return map[string]any{
		"source": map[string]any{
			"dockerfile": dockerfile,
		},
		"destination": map[string]any{
			"repository": c.repo(repoSuffix),
			"tags":       tags,
		},
	}
}

func getImageBuildStatus(ns, name string) imageBuildStatus {
	out, err := kubectl("-n", ns, "get", "imagebuild", name, "-o", "jsonpath={.status}")
	if err != nil || strings.TrimSpace(out) == "" {
		return imageBuildStatus{}
	}
	var st imageBuildStatus
	_ = json.Unmarshal([]byte(out), &st)
	return st
}

func findCondition(st imageBuildStatus, condType string) *conditionView {
	for i := range st.Conditions {
		if st.Conditions[i].Type == condType {
			return &st.Conditions[i]
		}
	}
	return nil
}

func waitPhase(ns, name string, timeout time.Duration) imageBuildStatus {
	var st imageBuildStatus
	EventuallyWithOffset(1, func() string {
		st = getImageBuildStatus(ns, name)
		return st.Phase
	}, timeout, pollInterval).Should(BeElementOf("Succeeded", "Failed"),
		"ImageBuild %s/%s did not reach terminal phase (last status: %+v)", ns, name, st)
	return st
}

func (c *e2eSuiteContext) dumpBuildDiagnostics(name string) string {
	var b strings.Builder
	if desc, err := kubectl("-n", c.ns, "describe", "imagebuild", name); err == nil {
		b.WriteString("=== ImageBuild ===\n")
		b.WriteString(desc)
		b.WriteByte('\n')
	}
	if logs, err := kubectl("-n", c.bns, "logs", "-l", "imgbuild.scclabs.dev/image-build="+name,
		"--all-containers", "--tail=80"); err == nil {
		b.WriteString("=== Pod Logs ===\n")
		b.WriteString(logs)
		b.WriteByte('\n')
	}
	return b.String()
}

func (c *e2eSuiteContext) expectSucceeded(name string) imageBuildStatus {
	st := waitPhase(c.ns, name, buildTimeout)
	if st.Phase != "Succeeded" {
		Fail(fmt.Sprintf("ImageBuild %s/%s failed: %s\n%s",
			c.ns, name, st.Message, c.dumpBuildDiagnostics(name)), 1)
	}
	ExpectWithOffset(1, st.Stage).To(Equal("Completed"))
	ExpectWithOffset(1, st.Digest).To(MatchRegexp(digestRE.String()))
	ExpectWithOffset(1, st.SizeBytes).To(BeNumerically(">", 0))
	ExpectWithOffset(1, st.LayerCount).To(BeNumerically(">=", 1))
	ExpectWithOffset(1, st.StartTime).NotTo(BeEmpty())
	ExpectWithOffset(1, st.CompletionTime).NotTo(BeEmpty())
	ExpectWithOffset(1, st.ObservedGeneration).To(BeNumerically(">=", 1))

	ready := findCondition(st, "Ready")
	ExpectWithOffset(1, ready).NotTo(BeNil())
	ExpectWithOffset(1, ready.Status).To(Equal("True"))
	ExpectWithOffset(1, ready.Reason).To(Equal("BuildSucceeded"))

	c.assertNoJobAuthSecretsFor(name)
	return st
}

func (c *e2eSuiteContext) expectFailed(name, expectedReason, msgSubstr string) imageBuildStatus {
	st := waitPhase(c.ns, name, buildTimeout)
	ExpectWithOffset(1, st.Phase).To(Equal("Failed"),
		"expected ImageBuild %s/%s to fail, got status=%+v", c.ns, name, st)
	ExpectWithOffset(1, st.CompletionTime).NotTo(BeEmpty(),
		"failed ImageBuild %s/%s must populate status.completionTime", c.ns, name)
	if msgSubstr != "" {
		ExpectWithOffset(1, strings.ToLower(st.Message)).To(ContainSubstring(strings.ToLower(msgSubstr)),
			"unexpected failure message for %s/%s: %q", c.ns, name, st.Message)
	}
	ready := findCondition(st, "Ready")
	ExpectWithOffset(1, ready).NotTo(BeNil())
	ExpectWithOffset(1, ready.Status).To(Equal("False"))
	if expectedReason != "" {
		ExpectWithOffset(1, ready.Reason).To(Equal(expectedReason))
	}
	c.assertNoJobAuthSecretsFor(name)
	return st
}

func (c *e2eSuiteContext) assertNoJobAuthSecretsFor(buildName string) {
	if c.op.pushAuthMode != "token-exchange" {
		return
	}
	EventuallyWithOffset(2, func() []string {
		out, _ := kubectl("-n", c.bns, "get", "secrets",
			"-l", "imgbuild.scclabs.dev/job-auth=true",
			"-o", "jsonpath={.items[*].metadata.name}")
		var matched []string
		for n := range strings.FieldsSeq(out) {
			if strings.HasPrefix(n, "imgbuild-job-"+buildName+"-") {
				matched = append(matched, n)
			}
		}
		return matched
	}, 30*time.Second, time.Second).Should(BeEmpty(),
		"ephemeral imgbuild-job-* Secret leaked for %s in %s", buildName, c.bns)
}

func (c *e2eSuiteContext) getBuildContainerLogs(buildName, container string) string {
	out, err := kubectl("-n", c.bns, "logs",
		"-l", "imgbuild.scclabs.dev/image-build="+buildName,
		"-c", container, "--tail=200")
	ExpectWithOffset(1, err).NotTo(HaveOccurred(), out)
	return out
}

func (c *e2eSuiteContext) waitJobExists(buildName string) {
	EventuallyWithOffset(1, func() string {
		return jsonpath(c.bns, "job", buildName, "{.metadata.name}")
	}, shortTimeout, time.Second).Should(Equal(buildName),
		"expected Job %s/%s to be created", c.bns, buildName)
}

func (c *e2eSuiteContext) waitJobAndPodsGone(buildName string) {
	EventuallyWithOffset(1, func() string {
		out, _ := kubectl("-n", c.bns, "get", "job", buildName, "--ignore-not-found", "-o", "name")
		return strings.TrimSpace(out)
	}, cleanupTimeout, pollInterval).Should(BeEmpty(),
		"Job %s/%s was not cleaned up", c.bns, buildName)

	EventuallyWithOffset(1, func() string {
		out, _ := kubectl("-n", c.bns, "get", "pods",
			"-l", "imgbuild.scclabs.dev/image-build="+buildName,
			"-o", "jsonpath={.items[*].metadata.name}")
		return strings.TrimSpace(out)
	}, cleanupTimeout, pollInterval).Should(BeEmpty(),
		"Pods for %s/%s were not cleaned up", c.bns, buildName)
}

func (c *e2eSuiteContext) cleanupAndVerifyZeroOrphans() {
	By("cleaning up all ImageBuilds, Secrets, and ephemeral namespaces created by this E2E run")
	if len(c.createdCRs) > 0 {
		args := append([]string{"-n", c.ns, "delete", "imagebuild", "--ignore-not-found", "--wait=true", "--timeout=120s"}, c.createdCRs...)
		_, _ = kubectl(args...)
	}
	for _, sec := range c.extraSecrets {
		_, _ = kubectl("-n", c.bns, "delete", "secret", sec, "--ignore-not-found")
	}
	for _, ns := range c.extraNS {
		_, _ = kubectl("delete", "namespace", ns, "--ignore-not-found", "--wait=false")
	}

	if c.ownNamespace {
		_, _ = kubectl("delete", "namespace", c.ns, "--ignore-not-found", "--wait=false")
		EventuallyWithOffset(1, func() string {
			out, _ := kubectl("get", "namespace", c.bns, "--ignore-not-found", "-o", "jsonpath={.status.phase}")
			return strings.TrimSpace(out)
		}, cleanupTimeout, pollInterval).Should(BeElementOf("", "Terminating"),
			"build namespace %s was not garbage-collected with source namespace %s", c.bns, c.ns)
		return
	}

	// Shared tenant namespace (e.g. tests): strictly assert ZERO orphaned resources
	// with this run's prefix remain anywhere in ns or bns.
	By("verifying zero orphaned ImageBuilds, Jobs, Pods, and Secrets remain for run prefix " + c.prefix)
	EventuallyWithOffset(1, func() []string {
		out, _ := kubectl("-n", c.ns, "get", "imagebuilds", "-o", "jsonpath={.items[*].metadata.name}")
		return filterByPrefix(strings.Fields(out), c.prefix)
	}, cleanupTimeout, pollInterval).Should(BeEmpty(), "orphaned ImageBuilds remain in %s", c.ns)

	EventuallyWithOffset(1, func() []string {
		out, _ := kubectl("-n", c.bns, "get", "jobs", "-o", "jsonpath={.items[*].metadata.name}")
		return filterByPrefix(strings.Fields(out), c.prefix)
	}, cleanupTimeout, pollInterval).Should(BeEmpty(), "orphaned Jobs remain in %s", c.bns)

	EventuallyWithOffset(1, func() []string {
		out, _ := kubectl("-n", c.bns, "get", "pods", "-o", "jsonpath={.items[*].metadata.name}")
		return filterByPrefix(strings.Fields(out), c.prefix)
	}, cleanupTimeout, pollInterval).Should(BeEmpty(), "orphaned Pods remain in %s", c.bns)

	EventuallyWithOffset(1, func() []string {
		out, _ := kubectl("-n", c.bns, "get", "secrets", "-o", "jsonpath={.items[*].metadata.name}")
		var leaked []string
		for n := range strings.FieldsSeq(out) {
			if strings.HasPrefix(n, "imgbuild-job-"+c.prefix) || strings.HasPrefix(n, c.prefix) {
				leaked = append(leaked, n)
			}
		}
		return leaked
	}, cleanupTimeout, pollInterval).Should(BeEmpty(), "orphaned Secrets remain in %s", c.bns)

	for _, ns := range c.extraNS {
		bns := ns + "-build"
		EventuallyWithOffset(1, func() string {
			out, _ := kubectl("get", "namespace", bns, "--ignore-not-found", "-o", "jsonpath={.status.phase}")
			return strings.TrimSpace(out)
		}, cleanupTimeout, pollInterval).Should(BeElementOf("", "Terminating"),
			"ephemeral build namespace %s was not garbage-collected", bns)
	}
}

func filterByPrefix(items []string, prefix string) []string {
	var out []string
	for _, it := range items {
		if strings.HasPrefix(it, prefix) {
			out = append(out, it)
		}
	}
	return out
}
