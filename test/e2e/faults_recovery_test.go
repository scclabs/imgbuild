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
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("imgbuild faults and recovery e2e", Ordered, ContinueOnFailure, func() {
	var ctx *e2eSuiteContext

	BeforeAll(func() {
		ctx = newE2ESuiteContext("fault")
		ctx.setupNamespace()
		if ctx.ownNamespace {
			// Ensure build namespace exists before creating push Secret in build-namespace-secret mode.
			// The trigger must yield an image with at least one layer: a bare "FROM scratch" produces a
			// zero-layer image, which expectSucceeded rejects (LayerCount >= 1). Embed the content in the
			// Dockerfile with a heredoc COPY so no build context is needed.
			triggerName := ctx.name("init-ns")
			ctx.applyBuild(triggerName, ctx.inlineSpec("init-ns", "FROM scratch\nCOPY <<EOF /init-ns\nok\nEOF\n", "v1"), nil)
			Eventually(func() string {
				return jsonpath("", "namespace", ctx.bns, "{.metadata.name}")
			}, shortTimeout, time.Second).Should(Equal(ctx.bns))
			ctx.ensurePushSecretIfNeeded()
			ctx.expectSucceeded(triggerName)
		} else {
			ctx.ensurePushSecretIfNeeded()
		}
	})

	AfterAll(func() {
		if ctx != nil {
			ctx.cleanupAndVerifyZeroOrphans()
		}
	})

	It("rejects invalid ImageBuild specs via API-server CRD CEL validation", func() {
		badCases := []struct {
			name        string
			spec        map[string]any
			expectMatch string
		}{
			{
				name: "cel-df-base",
				spec: map[string]any{
					"source": map[string]any{
						"dockerfile": "FROM scratch\n",
						"baseImage":  "alpine:3.20",
						"script":     "echo bad",
					},
					"destination": map[string]any{"repository": ctx.repo("bad1"), "tags": []string{"v1"}},
				},
				expectMatch: "source.dockerfile cannot be combined",
			},
			{
				name: "cel-empty-src",
				spec: map[string]any{
					"source":      map[string]any{},
					"destination": map[string]any{"repository": ctx.repo("bad2"), "tags": []string{"v1"}},
				},
				expectMatch: "required",
			},
			{
				name: "cel-img-git",
				spec: map[string]any{
					"source": map[string]any{
						"image": map[string]any{"ref": "alpine:3.20"},
						"git":   map[string]any{"url": "https://example.com/org/repo.git"},
					},
					"destination": map[string]any{"repository": ctx.repo("bad3"), "tags": []string{"v1"}},
				},
				expectMatch: "source.image cannot be combined",
			},
			{
				name: "cel-no-tags",
				spec: map[string]any{
					"source":      map[string]any{"dockerfile": "FROM scratch\n"},
					"destination": map[string]any{"repository": ctx.repo("bad4"), "tags": []string{}},
				},
				expectMatch: "tags",
			},
		}

		for _, tc := range badCases {
			doc, err := json.Marshal(map[string]any{
				"apiVersion": "imgbuild.scclabs.dev/v1alpha1",
				"kind":       "ImageBuild",
				"metadata":   map[string]any{"name": ctx.name(tc.name), "namespace": ctx.ns},
				"spec":       tc.spec,
			})
			Expect(err).NotTo(HaveOccurred())
			out := applyExpectError(string(doc))
			Expect(strings.ToLower(out)).To(ContainSubstring(strings.ToLower(tc.expectMatch)),
				"case %s unexpected apiserver error: %s", tc.name, out)
		}
	})

	It("rejects SSRF URLs, push-Secret credential theft, policy cap violations, and unlabeled build secrets without creating Jobs", func() {
		// Create an UNLABELED Secret in <ns>-build to prove build.secrets enforces opt-in labeling.
		unlabeledSec := ctx.name("unlabeled-sec")
		ctx.trackSecret(unlabeledSec)
		secDoc, err := json.Marshal(map[string]any{
			"apiVersion": "v1",
			"kind":       "Secret",
			"metadata":   map[string]any{"name": unlabeledSec, "namespace": ctx.bns},
			"data":       map[string]string{"k": base64.StdEncoding.EncodeToString([]byte("nope"))},
		})
		Expect(err).NotTo(HaveOccurred())
		applyManifest(string(secDoc))

		type invalidCase struct {
			suffix    string
			spec      map[string]any
			reason    string
			msgSubstr string
		}
		cases := []invalidCase{
			{
				suffix: "ssrf-meta-git",
				spec: map[string]any{
					"source":      map[string]any{"git": map[string]any{"url": "https://169.254.169.254/latest/meta-data.git"}},
					"destination": map[string]any{"repository": ctx.repo("ssrf1"), "tags": []string{"v1"}},
				},
				reason:    "ValidationFailed",
				msgSubstr: "not allowed",
			},
			{
				suffix: "ssrf-localhost-git",
				spec: map[string]any{
					"source":      map[string]any{"git": map[string]any{"url": "https://localhost/org/repo.git"}},
					"destination": map[string]any{"repository": ctx.repo("ssrf2"), "tags": []string{"v1"}},
				},
				reason:    "ValidationFailed",
				msgSubstr: "not allowed",
			},
			{
				suffix: "steal-push-sec",
				spec: map[string]any{
					"source": map[string]any{
						"git": map[string]any{
							"url":                  "https://example.com/org/repo.git",
							"credentialsSecretRef": "imgbuild-registry",
						},
					},
					"destination": map[string]any{"repository": ctx.repo("steal"), "tags": []string{"v1"}},
				},
				reason:    "ValidationFailed",
				msgSubstr: "cannot reference a push",
			},
			{
				suffix: "unlabeled-bsec",
				spec: map[string]any{
					"source": map[string]any{"dockerfile": "FROM alpine:3.20\nRUN true\n"},
					"build": map[string]any{
						"secrets": []map[string]string{
							{"id": "stolen", "secretName": unlabeledSec, "key": "k"},
						},
					},
					"destination": map[string]any{"repository": ctx.repo("unlabeled"), "tags": []string{"v1"}},
				},
				reason:    "InvalidBuildSecret",
				msgSubstr: "imgbuild.scclabs.dev/build-secret=true",
			},
		}
		if ctx.op.maxBuildTimeout > 0 {
			overTimeout := (ctx.op.maxBuildTimeout + time.Hour).String()
			cases = append(cases, invalidCase{
				suffix: "over-timeout",
				spec: map[string]any{
					"source":      map[string]any{"dockerfile": "FROM scratch\n"},
					"timeout":     overTimeout,
					"destination": map[string]any{"repository": ctx.repo("overt"), "tags": []string{"v1"}},
				},
				reason:    "ValidationFailed",
				msgSubstr: "exceeds",
			})
		}
		if ctx.op.maxBuildCPUCores > 0 {
			overCPU := fmt.Sprintf("%d", ctx.op.maxBuildCPUCores*2)
			cases = append(cases, invalidCase{
				suffix: "over-cpu",
				spec: map[string]any{
					"source": map[string]any{"dockerfile": "FROM scratch\n"},
					"resources": map[string]any{
						"limits": map[string]string{"cpu": overCPU},
					},
					"destination": map[string]any{"repository": ctx.repo("overcpu"), "tags": []string{"v1"}},
				},
				reason:    "ValidationFailed",
				msgSubstr: "exceeds",
			})
		}

		for _, tc := range cases {
			name := ctx.name(tc.suffix)
			ctx.applyBuild(name, tc.spec, nil)
		}
		for _, tc := range cases {
			name := ctx.name(tc.suffix)
			ctx.expectFailed(name, tc.reason, tc.msgSubstr)
			Expect(jsonpath(ctx.bns, "job", name, "{.metadata.name}")).To(BeEmpty(),
				"invalid build %s must not create a Job", name)
		}
	})

	It("handles runtime build failures, runtime SSRF blocking, and checksum mismatches with clean secret teardown", func() {
		failName := ctx.name("run-exit42")
		ctx.applyBuild(failName, ctx.inlineSpec("run-exit42", "FROM alpine:3.20\nRUN echo fail-marker && exit 42\n", "v1"), nil)

		ssrfName := ctx.name("rt-ssrf")
		ctx.applyBuild(ssrfName, ctx.inlineSpec("rt-ssrf", "FROM alpine:3.20\nADD http://169.254.169.254/latest/meta-data/ /meta\n", "v1"), nil)

		arcBadName := ctx.name("arc-badsum")
		ctx.applyBuild(arcBadName, map[string]any{
			"source": map[string]any{
				"archive": map[string]any{
					"url":    archiveURL,
					"sha256": strings.Repeat("0", 64),
				},
				"dockerfile": "FROM scratch\n",
			},
			"destination": map[string]any{"repository": ctx.repo("arc-badsum"), "tags": []string{"v1"}},
		}, nil)

		addBadSumName := ctx.name("add-badsum")
		addBadDF := "FROM scratch\nCOPY <<EOF /data.txt\nhello\nEOF\nFROM alpine:3.20\n" +
			"ADD --checksum=sha256:" + strings.Repeat("0", 64) + " " + archiveURL + " /tmp/arc.tgz\n"
		ctx.applyBuild(addBadSumName, ctx.inlineSpec("add-badsum", addBadDF, "v1"), nil)

		// Verify failure messages, CompletionTime, retained Job, and Event reason alignment.
		stFail := ctx.expectFailed(failName, "BuildFailed", "exit status 42")
		Expect(stFail.Message).To(ContainSubstring("the build container exited with code"))
		Expect(jsonpath(ctx.bns, "job", failName, "{.metadata.name}")).To(Equal(failName),
			"failed Job should remain for debugging until jobTTL expires")
		eventsOut, _ := kubectl("-n", ctx.ns, "get", "events",
			"--field-selector", "involvedObject.name="+failName,
			"-o", "jsonpath={.items[*].reason}")
		Expect(eventsOut).To(ContainSubstring("BuildFailed"))

		ctx.expectFailed(ssrfName, "BuildFailed", "blocked")
		ctx.expectFailed(arcBadName, "CloneFailed", "sha256")
		ctx.expectFailed(addBadSumName, "BuildFailed", "checksum mismatch")
	})

	It("enforces per-namespace concurrency limits, queues overflow builds, tolerates concurrent metadata patches, and auto-wakes queued builds", func() {
		limit := ctx.op.maxConcurrentPerNS
		if limit <= 0 || limit > 8 {
			limit = 4
		}
		total := limit + 2
		names := make([]string, 0, total)

		By(fmt.Sprintf("submitting %d concurrent builds (per-namespace limit=%d)", total, ctx.op.maxConcurrentPerNS))
		for i := range total {
			name := ctx.name(fmt.Sprintf("conc-%d", i))
			names = append(names, name)
			df := "FROM alpine:3.20\nRUN sleep 18 && echo conc-done > /done\n"
			if i >= limit {
				df = "FROM alpine:3.20\nRUN echo queued-fast-done > /done\n"
			}
			ctx.applyBuild(name, ctx.inlineSpec(fmt.Sprintf("conc-%d", i), df, "v1"), nil)
		}

		if ctx.op.maxConcurrentPerNS > 0 && ctx.op.maxConcurrentPerNS <= 8 {
			By("verifying overflow builds enter Queued=True and active Jobs never exceed the namespace cap")
			Eventually(func() bool {
				for _, n := range names {
					st := getImageBuildStatus(ctx.ns, n)
					q := findCondition(st, "Queued")
					if q != nil && q.Status == "True" {
						return true
					}
				}
				return false
			}, shortTimeout, time.Second).Should(BeTrue(), "expected at least one overflow build to be queued")

			// Count active Jobs belonging to this batch; must never exceed maxConcurrentPerNS.
			out, err := kubectl("-n", ctx.bns, "get", "jobs", "-o", "json")
			Expect(err).NotTo(HaveOccurred())
			var jobList struct {
				Items []struct {
					Metadata struct {
						Name string `json:"name"`
					} `json:"metadata"`
					Status struct {
						Active int `json:"active"`
					} `json:"status"`
				} `json:"items"`
			}
			Expect(json.Unmarshal([]byte(out), &jobList)).To(Succeed())
			activeBatchJobs := 0
			for _, j := range jobList.Items {
				if strings.HasPrefix(j.Metadata.Name, ctx.prefix+"conc-") && j.Status.Active > 0 {
					activeBatchJobs++
				}
			}
			Expect(activeBatchJobs).To(BeNumerically("<=", ctx.op.maxConcurrentPerNS),
				"active Jobs in batch exceeded maxConcurrentPerNS")
		}

		By("patching a non-spec annotation on an in-flight build to verify optimistic-lock status reconciliation stays healthy")
		mustKubectl("-n", ctx.ns, "annotate", "imagebuild", names[0], "e2e.scclabs.dev/touch=1", "--overwrite")

		By("verifying all builds—including queued overflow builds—wake automatically and succeed")
		for _, n := range names {
			st := ctx.expectSucceeded(n)
			q := findCondition(st, "Queued")
			if q != nil {
				Expect(q.Status).To(Equal("False"))
			}
		}
	})

	It("handles build timeout (activeDeadlineSeconds) and unreachable base image dependency with full cleanup", func() {
		timeoutName := ctx.name("timeout")
		timeoutSpec := ctx.inlineSpec("timeout", "FROM alpine:3.20\nRUN sleep 120\n", "v1")
		timeoutSpec["timeout"] = "15s"
		ctx.applyBuild(timeoutName, timeoutSpec, nil)

		missingDepName := ctx.name("missing-dep")
		ctx.applyBuild(missingDepName, ctx.inlineSpec(
			"missing-dep", fmt.Sprintf("FROM %s\nRUN true\n", ctx.fullRef("nonexistent-dep", "no-such-tag")), "v1",
		), nil)

		ctx.expectFailed(timeoutName, "Timeout", "deadline")
		ctx.expectFailed(missingDepName, "BuildFailed", "pull image")
	})

	It("reclaims Jobs, Pods, and ephemeral Secrets on graceful cancellation, mid-flight deletion, and rapid create-delete races", func() {
		By("1. Graceful cancellation via imgbuild.scclabs.dev/cancel=true")
		cancelName := ctx.name("cancel")
		ctx.applyBuild(cancelName, ctx.inlineSpec("cancel", "FROM alpine:3.20\nRUN sleep 120\n", "v1"), nil)
		ctx.waitJobExists(cancelName)
		Eventually(func() string {
			return getImageBuildStatus(ctx.ns, cancelName).Phase
		}, shortTimeout, time.Second).Should(Equal("Running"))

		mustKubectl("-n", ctx.ns, "annotate", "imagebuild", cancelName, "imgbuild.scclabs.dev/cancel=true", "--overwrite")
		ctx.expectFailed(cancelName, "Cancelled", "cancelled")
		ctx.waitJobAndPodsGone(cancelName)

		By("2. Abrupt CR deletion while build Pod is actively running")
		delName := ctx.name("abrupt-del")
		ctx.applyBuild(delName, ctx.inlineSpec("abrupt-del", "FROM alpine:3.20\nRUN sleep 120\n", "v1"), nil)
		ctx.waitJobExists(delName)
		Eventually(func() string {
			out, _ := kubectl("-n", ctx.bns, "get", "pods",
				"-l", "imgbuild.scclabs.dev/image-build="+delName,
				"-o", "jsonpath={.items[*].metadata.name}")
			return strings.TrimSpace(out)
		}, shortTimeout, time.Second).ShouldNot(BeEmpty())

		mustKubectl("-n", ctx.ns, "delete", "imagebuild", delName, "--wait=true", "--timeout=90s")
		ctx.waitJobAndPodsGone(delName)
		ctx.assertNoJobAuthSecretsFor(delName)

		By("3. Rapid create-then-delete race (deleting CR before informer cache settles)")
		raceName := ctx.name("rapid-del")
		ctx.applyBuild(raceName, ctx.inlineSpec("rapid-del", "FROM alpine:3.20\nRUN sleep 90\n", "v1"), nil)
		time.Sleep(500 * time.Millisecond)
		mustKubectl("-n", ctx.ns, "delete", "imagebuild", raceName, "--wait=true", "--timeout=90s")
		// Wait briefly and verify no delayed Job/Pod/Secret leaks after rapid deletion.
		time.Sleep(3 * time.Second)
		ctx.waitJobAndPodsGone(raceName)
		ctx.assertNoJobAuthSecretsFor(raceName)
	})

	It("recovers in-flight builds and re-seeds concurrency slots cleanly across operator process restart", func() {
		if skipRestart {
			Skip("operator restart test skipped via E2E_SKIP_RESTART=true")
		}
		name := ctx.name("survive-restart")
		ctx.applyBuild(name, ctx.inlineSpec(
			"survive-restart",
			"FROM alpine:3.20\nRUN sleep 30 && echo survived-operator-restart > /ok\n",
			"v1",
		), nil)

		By("waiting for the build Pod to actively start running")
		ctx.waitJobExists(name)
		Eventually(func() string {
			return getImageBuildStatus(ctx.ns, name).Phase
		}, shortTimeout, time.Second).Should(Equal("Running"))
		Eventually(func() string {
			out, _ := kubectl("-n", ctx.bns, "get", "pods",
				"-l", "imgbuild.scclabs.dev/image-build="+name,
				"-o", "jsonpath={.items[0].status.initContainerStatuses[0].state.running.startedAt}")
			return strings.TrimSpace(out)
		}, shortTimeout, time.Second).ShouldNot(BeEmpty(), "build container did not start running before restart")

		By("force-restarting all operator Pods while the build is in flight")
		mustKubectl("-n", operatorNS, "delete", "pods", "-l", "app.kubernetes.io/name=imgbuild", "--wait=false")

		By("waiting for operator Deployment to recover to full availability")
		Eventually(func() int {
			raw := jsonpath(operatorNS, "deployment", "imgbuild", "{.status.availableReplicas}")
			var n int
			_, _ = fmt.Sscanf(raw, "%d", &n)
			return n
		}, 3*time.Minute, pollInterval).Should(BeNumerically(">=", ctx.op.desiredReplicas),
			"operator Deployment did not recover after restart")

		By("verifying the restarted operator re-attaches and completes the in-flight build")
		ctx.expectSucceeded(name)

		By("verifying a subsequent build succeeds immediately with cleanly re-seeded concurrency slots")
		afterName := ctx.name("after-restart")
		ctx.applyBuild(afterName, ctx.inlineSpec("after-restart", "FROM scratch\nCOPY <<EOF /ok\nyes\nEOF\n", "v1"), nil)
		ctx.expectSucceeded(afterName)
	})

	It("creates a restricted build namespace, self-heals NetworkPolicy drift, and garbage-collects it when source namespace is deleted", func() {
		gcNS := fmt.Sprintf("imgbuild-e2e-gc-%s", ctx.runID)
		gcBNS := gcNS + "-build"
		ctx.trackNamespace(gcNS)

		mustKubectl("create", "namespace", gcNS)
		trigger1, err := json.Marshal(map[string]any{
			"apiVersion": "imgbuild.scclabs.dev/v1alpha1",
			"kind":       "ImageBuild",
			"metadata":   map[string]any{"name": "gc-trigger-1", "namespace": gcNS},
			"spec": map[string]any{
				"source":      map[string]any{"dockerfile": "FROM scratch\n"},
				"destination": map[string]any{"repository": "gc/test", "tags": []string{"v1"}},
			},
		})
		Expect(err).NotTo(HaveOccurred())
		applyManifest(string(trigger1))

		By("verifying build namespace creation with restricted PSS and managed labels")
		Eventually(func() string {
			return jsonpath("", "namespace", gcBNS, `{.metadata.labels.pod-security\.kubernetes\.io/enforce}`)
		}, shortTimeout, time.Second).Should(Equal("restricted"))
		Expect(jsonpath("", "namespace", gcBNS, `{.metadata.labels.app\.kubernetes\.io/managed-by}`)).To(Equal("imgbuild"))
		Expect(jsonpath("", "namespace", gcBNS, `{.metadata.labels.imgbuild\.scclabs\.dev/source-namespace}`)).To(Equal(gcNS))

		if ctx.op.networkPolicyEnabled {
			By("deleting NetworkPolicy/imgbuild-build and verifying operator self-healing")
			Eventually(func() string {
				return jsonpath(gcBNS, "networkpolicy", "imgbuild-build", "{.metadata.name}")
			}, shortTimeout, time.Second).Should(Equal("imgbuild-build"))

			mustKubectl("-n", gcBNS, "delete", "networkpolicy", "imgbuild-build")
			trigger2, merr := json.Marshal(map[string]any{
				"apiVersion": "imgbuild.scclabs.dev/v1alpha1",
				"kind":       "ImageBuild",
				"metadata":   map[string]any{"name": "gc-trigger-2", "namespace": gcNS},
				"spec": map[string]any{
					"source":      map[string]any{"dockerfile": "FROM scratch\n"},
					"destination": map[string]any{"repository": "gc/test", "tags": []string{"v2"}},
				},
			})
			Expect(merr).NotTo(HaveOccurred())
			applyManifest(string(trigger2))

			Eventually(func() string {
				return jsonpath(gcBNS, "networkpolicy", "imgbuild-build", "{.metadata.name}")
			}, shortTimeout, time.Second).Should(Equal("imgbuild-build"),
				"operator failed to self-heal deleted NetworkPolicy/imgbuild-build")
		}

		By("deleting the source namespace and verifying automatic GC of the build namespace")
		mustKubectl("delete", "namespace", gcNS, "--wait=false")
		Eventually(func() string {
			out, _ := kubectl("get", "namespace", gcBNS, "--ignore-not-found", "-o", "jsonpath={.status.phase}")
			return strings.TrimSpace(out)
		}, cleanupTimeout, pollInterval).Should(BeElementOf("", "Terminating"),
			"build namespace %s was not garbage-collected after deleting %s", gcBNS, gcNS)
	})
})
