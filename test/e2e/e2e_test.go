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
	"encoding/base64"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/scclabs/imgbuild/test/utils"
)

const buildTimeout = 10 * time.Minute

var digestRE = regexp.MustCompile(`^sha256:[a-f0-9]{64}$`)

func kubectl(args ...string) (string, error) {
	if kubeContext != "" {
		args = append([]string{"--context", kubeContext}, args...)
	}
	return utils.Run(exec.Command("kubectl", args...))
}

func mustKubectl(args ...string) string {
	out, err := kubectl(args...)
	ExpectWithOffset(1, err).NotTo(HaveOccurred())
	return out
}

func apply(manifest string) {
	args := []string{"apply", "-f", "-"}
	if kubeContext != "" {
		args = append([]string{"--context", kubeContext}, args...)
	}
	cmd := exec.Command("kubectl", args...)
	cmd.Stdin = strings.NewReader(manifest)
	_, err := utils.Run(cmd)
	ExpectWithOffset(1, err).NotTo(HaveOccurred())
}

func jsonpath(ns, kind, name, path string) string {
	out, _ := kubectl("-n", ns, "get", kind, name, "-o", "jsonpath="+path)
	return strings.TrimSpace(out)
}

// imageBuild renders an ImageBuild with an inline Dockerfile.
func imageBuild(ns, name, dockerfile string, tags ...string) string {
	if len(tags) == 0 {
		tags = []string{"v1"}
	}
	spec := map[string]any{
		"apiVersion": "imgbuild.scclabs.dev/v1alpha1",
		"kind":       "ImageBuild",
		"metadata":   map[string]any{"name": name, "namespace": ns},
		"spec": map[string]any{
			"source":      map[string]any{"dockerfile": dockerfile},
			"destination": map[string]any{"repository": "e2e/" + name, "tags": tags},
		},
	}
	b, _ := json.Marshal(spec)
	return string(b)
}

// waitPhase waits for a terminal phase and returns it with the status message.
func waitPhase(ns, name string) (string, string) {
	var phase string
	EventuallyWithOffset(1, func() string {
		phase = jsonpath(ns, "imagebuild", name, "{.status.phase}")
		return phase
	}, buildTimeout, 2*time.Second).Should(BeElementOf("Succeeded", "Failed"))
	return phase, jsonpath(ns, "imagebuild", name, "{.status.message}")
}

func expectSucceeded(ns, name string) {
	phase, msg := waitPhase(ns, name)
	if phase != "Succeeded" {
		logs, _ := kubectl("-n", ns+"-build", "logs", "-l", "imgbuild.scclabs.dev/image-build="+name,
			"--all-containers", "--tail=50")
		Fail(fmt.Sprintf("ImageBuild %s/%s failed: %s\n%s", ns, name, msg, logs), 1)
	}
	ExpectWithOffset(1, jsonpath(ns, "imagebuild", name, "{.status.digest}")).To(MatchRegexp(digestRE.String()))
}

var _ = Describe("imgbuild", Ordered, func() {
	ns := fmt.Sprintf("imgbuild-e2e-%d", time.Now().Unix()%100000)
	bns := ns + "-build"
	var registry string

	BeforeAll(func() {
		By("checking that the operator is running")
		Eventually(func() int {
			raw := strings.TrimSpace(jsonpath(operatorNS, "deployment", "imgbuild", "{.status.availableReplicas}"))
			n, _ := strconv.Atoi(raw)
			return n
		}, 2*time.Minute, 2*time.Second).Should(BeNumerically(">=", 1))
		args := jsonpath(operatorNS, "deployment", "imgbuild", "{.spec.template.spec.containers[0].args}")
		m := regexp.MustCompile(`--registry=([^",]+)`).FindStringSubmatch(args)
		Expect(m).NotTo(BeNil(), "the operator has no --registry")
		registry = m[1]
		if registryHost == "" {
			registryHost = strings.SplitN(registry, "/", 2)[0]
		}
		// The deletion assertion in the inline-build case expects successful
		// Jobs to be removed at once. That is --succeeded-job-ttl=0s; the chart
		// default is 5m, so fail here with a clear cause instead of a timeout.
		ttl := regexp.MustCompile(`--succeeded-job-ttl=([^",]+)`).FindStringSubmatch(args)
		Expect(ttl).NotTo(BeNil(),
			"the operator must run with --succeeded-job-ttl=0s for this suite (deploy with config.succeededJobTTL=0s)")
		Expect(ttl[1]).To(Equal("0s"),
			"the operator must run with --succeeded-job-ttl=0s for this suite (deploy with config.succeededJobTTL=0s)")
		mustKubectl("create", "namespace", ns)
	})

	AfterAll(func() {
		_, _ = kubectl("delete", "namespace", ns, "--ignore-not-found", "--wait=false")
	})

	It("creates a restricted build namespace and waits for the push Secret", func() {
		apply(imageBuild(ns, "inline", "ARG STAGE=builder\nFROM alpine:3.20 AS builder\n"+
			"RUN mkdir -p /out && echo imgbuild-e2e > /out/hello\n"+
			"FROM alpine:3.20\nARG STAGE\nCOPY --from=${STAGE} /out/hello /hello\nRUN test \"$(cat /hello)\" = imgbuild-e2e\n",
			"v1", "latest"))
		Eventually(func() string { return jsonpath(ns, "imagebuild", "inline", "{.status.message}") },
			time.Minute, time.Second).Should(ContainSubstring("waiting for the push Secret imgbuild-registry"))
		Expect(jsonpath("", "namespace", bns, `{.metadata.labels.pod-security\.kubernetes\.io/enforce}`)).To(Equal("restricted"))
		Expect(jsonpath("", "namespace", bns, `{.metadata.labels.imgbuild\.scclabs\.dev/source-namespace}`)).To(Equal(ns))
	})

	It("builds a multi-stage inline Dockerfile and pushes every tag", func() {
		// Defaults match the local test registry; set E2E_REGISTRY_USER and
		// E2E_REGISTRY_PASSWORD to push to a real registry such as Harbor.
		user, pass := envOr("E2E_REGISTRY_USER", "e2e"), envOr("E2E_REGISTRY_PASSWORD", "e2e")
		auth := base64.StdEncoding.EncodeToString([]byte(user + ":" + pass))
		cfg := fmt.Sprintf(`{"auths":{%q:{"auth":%q}}}`, registryHost, auth)
		apply(fmt.Sprintf(`{"apiVersion":"v1","kind":"Secret","type":"kubernetes.io/dockerconfigjson",
			"metadata":{"name":"imgbuild-registry","namespace":%q},"data":{".dockerconfigjson":%q}}`,
			bns, base64.StdEncoding.EncodeToString([]byte(cfg))))
		expectSucceeded(ns, "inline")
		Expect(jsonpath(ns, "imagebuild", "inline", "{.status.images}")).To(And(
			ContainSubstring(registry+"/"+ns+"/e2e/inline:v1"), ContainSubstring(registry+"/"+ns+"/e2e/inline:latest")))
		By("deleting the Job of the successful build")
		Eventually(func() string {
			out, _ := kubectl("-n", bns, "get", "job", "inline", "--ignore-not-found", "-o", "name")
			return out
		}, time.Minute, time.Second).Should(BeEmpty())
	})

	It("pulls the pushed image back as a base image", func() {
		apply(imageBuild(ns, "reuse", fmt.Sprintf("FROM %s/%s/e2e/inline:latest\nRUN test \"$(cat /hello)\" = imgbuild-e2e\n", registry, ns)))
		expectSucceeded(ns, "reuse")
	})

	It("runs and copies into a merged-/usr base image", func() {
		apply(imageBuild(ns, "mergedusr", "FROM alpine:3.20 AS src\nRUN echo merged > /f\n"+
			"FROM debian:bookworm-slim\nCOPY --from=src /f /bin/merged-file\n"+
			"RUN test -L /bin && test \"$(cat /usr/bin/merged-file)\" = merged && echo ok > /bin/run-file\n"+
			"RUN test -f /usr/bin/run-file\n"))
		expectSucceeded(ns, "mergedusr")
	})

	It("builds from baseImage and script", func() {
		apply(fmt.Sprintf(`{"apiVersion":"imgbuild.scclabs.dev/v1alpha1","kind":"ImageBuild",
			"metadata":{"name":"script","namespace":%q},
			"spec":{"source":{"baseImage":"alpine:3.20","script":"echo script-ok > /script-ok\n"},"destination":{"repository":"e2e/script","tags":["v1"]}}}`,
			ns))
		expectSucceeded(ns, "script")
		Expect(jsonpath(ns, "imagebuild", "script", "{.status.images}")).To(ContainSubstring(registry + "/" + ns + "/e2e/script:v1"))
	})

	It("retains the Job when imgbuild.scclabs.dev/retain-job is true", func() {
		apply(fmt.Sprintf(`{"apiVersion":"imgbuild.scclabs.dev/v1alpha1","kind":"ImageBuild",
			"metadata":{"name":"retained","namespace":%q,"annotations":{"imgbuild.scclabs.dev/retain-job":"true"}},
			"spec":{"source":{"dockerfile":"FROM alpine:3.20\nENV RETAINED=1\n"},"destination":{"repository":"e2e/retained","tags":["v1"]}}}`,
			ns))
		expectSucceeded(ns, "retained")
		Consistently(func() string {
			return jsonpath(bns, "job", "retained", "{.metadata.name}")
		}, 5*time.Second, time.Second).Should(Equal("retained"))
	})

	It("builds from a Git repository", func() {
		src := map[string]any{"git": map[string]any{"url": gitURL, "revision": "main"}}
		if os.Getenv("E2E_GIT_USE_REPO_DOCKERFILE") != "true" {
			src["dockerfile"] = "FROM alpine:3.20\nCOPY go.mod /repo/go.mod\nRUN test -s /repo/go.mod && grep -q '^module ' /repo/go.mod\n"
		}
		spec, err := json.Marshal(map[string]any{
			"apiVersion": "imgbuild.scclabs.dev/v1alpha1",
			"kind":       "ImageBuild",
			"metadata":   map[string]any{"name": "git", "namespace": ns},
			"spec": map[string]any{
				"source":      src,
				"destination": map[string]any{"repository": "e2e/git", "tags": []string{"v1"}},
			},
		})
		Expect(err).NotTo(HaveOccurred())
		apply(string(spec))
		expectSucceeded(ns, "git")
	})

	It("reports the failing container and keeps the failed Job", func() {
		apply(imageBuild(ns, "fails", "FROM alpine:3.20\nRUN echo about-to-fail && exit 3\n"))
		phase, msg := waitPhase(ns, "fails")
		Expect(phase).To(Equal("Failed"))
		Expect(msg).To(ContainSubstring("the build container exited with code"))
		Expect(jsonpath(bns, "job", "fails", "{.metadata.name}")).To(Equal("fails"))
	})

	It("blocks SSRF to the metadata service", func() {
		apply(imageBuild(ns, "ssrf", "FROM alpine:3.20\nADD http://169.254.169.254/latest/meta-data/ /meta\n"))
		phase, msg := waitPhase(ns, "ssrf")
		Expect(phase).To(Equal("Failed"))
		Expect(msg).To(ContainSubstring("blocked"))

		apply(fmt.Sprintf(`{"apiVersion":"imgbuild.scclabs.dev/v1alpha1","kind":"ImageBuild",
			"metadata":{"name":"ssrf-git","namespace":%q},
			"spec":{"source":{"git":{"url":"https://localhost/repo.git"}},"destination":{"repository":"e2e/x","tags":["v1"]}}}`, ns))
		phase, msg = waitPhase(ns, "ssrf-git")
		Expect(phase).To(Equal("Failed"))
		Expect(msg).To(ContainSubstring("not allowed"))
	})

	It("deletes the build namespace with its source namespace", func() {
		mustKubectl("delete", "namespace", ns, "--wait=false")
		Eventually(func() string {
			out, _ := kubectl("get", "namespace", bns, "--ignore-not-found", "-o", "jsonpath={.status.phase}")
			return strings.TrimSpace(out)
		}, 3*time.Minute, 2*time.Second).Should(BeElementOf("", "Terminating"))
	})
})
