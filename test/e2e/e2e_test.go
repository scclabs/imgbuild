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
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("imgbuild functional e2e", Ordered, func() {
	var ctx *e2eSuiteContext

	BeforeAll(func() {
		ctx = newE2ESuiteContext("func")
		ctx.setupNamespace()
	})

	AfterAll(func() {
		if ctx != nil {
			ctx.cleanupAndVerifyZeroOrphans()
		}
	})

	It("enforces restricted build namespace isolation, credential boundaries, and builds a multi-stage heredoc image", func() {
		name := ctx.name("multistage")
		dockerfile := strings.Join([]string{
			"ARG STAGE=builder",
			"ARG BUILD_VAL=default-val",
			"FROM alpine:3.20 AS builder",
			"ARG BUILD_VAL",
			"ENV GREETING=hello-e2e",
			"COPY <<EOF /out/expanded.txt",
			`msg="${GREETING}:${BUILD_VAL}"`,
			"EOF",
			"COPY <<'EOF' /out/literal.txt",
			`msg="${GREETING}"`,
			"EOF",
			"RUN <<EOF",
			"set -eu",
			`test "$(cat /out/expanded.txt)" = 'msg="hello-e2e:custom-arg"'`,
			`test "$(cat /out/literal.txt)" = 'msg="${GREETING}"'`,
			`echo "imgbuild-e2e-ok" > /out/hello`,
			"EOF",
			"FROM alpine:3.20",
			"ARG STAGE",
			"USER 1000:1000",
			"WORKDIR /app",
			"COPY --from=${STAGE} --chown=1000:1000 /out/ /app/",
			`RUN test "$(cat /app/hello)" = "imgbuild-e2e-ok" && test "$(id -u)" = "1000" && test "$(pwd)" = "/app"`,
		}, "\n") + "\n"

		spec := map[string]any{
			"source": map[string]any{"dockerfile": dockerfile},
			"build": map[string]any{
				"args":        map[string]string{"BUILD_VAL": "custom-arg"},
				"labels":      map[string]string{"com.example.e2e": ctx.runID},
				"annotations": map[string]string{"com.example.e2e.suite": "functional"},
			},
			"destination": map[string]any{
				"repository": ctx.repo("multistage"),
				"tags":       []string{"v1", "latest"},
			},
		}

		// Retain Job on this first build so we can strictly inspect the Pod/Job security
		// template and volume mount isolation regardless of --succeeded-job-ttl.
		ctx.applyBuild(name, spec, map[string]string{"imgbuild.scclabs.dev/retain-job": "true"})

		if ctx.op.pushAuthMode != "token-exchange" {
			By("waiting for the missing push Secret in build-namespace-secret mode")
			Eventually(func() string {
				return getImageBuildStatus(ctx.ns, name).Message
			}, shortTimeout, time.Second).Should(ContainSubstring("waiting for the push Secret imgbuild-registry"))
			credCond := findCondition(getImageBuildStatus(ctx.ns, name), "CredentialsReady")
			Expect(credCond).NotTo(BeNil())
			Expect(credCond.Status).To(Equal("False"))
			ctx.ensurePushSecretIfNeeded()
		}

		st := ctx.expectSucceeded(name)
		Expect(st.Images).To(ContainElements(ctx.fullRef("multistage", "v1"), ctx.fullRef("multistage", "latest")))
		Expect(st.StageDurations).To(HaveKey("build"))
		Expect(st.StageDurations).To(HaveKey("push"))

		By("verifying build namespace Pod Security restricted labels and NetworkPolicy")
		Expect(jsonpath("", "namespace", ctx.bns, `{.metadata.labels.pod-security\.kubernetes\.io/enforce}`)).To(Equal("restricted"))
		Expect(jsonpath("", "namespace", ctx.bns, `{.metadata.labels.imgbuild\.scclabs\.dev/source-namespace}`)).To(Equal(ctx.ns))
		if ctx.op.networkPolicyEnabled {
			Expect(jsonpath(ctx.bns, "networkpolicy", "imgbuild-build", "{.metadata.name}")).To(Equal("imgbuild-build"))
		}

		By("verifying container SecurityContext and physical credential isolation on the Job template")
		rawJob := mustKubectl("-n", ctx.bns, "get", "job", name, "-o", "json")
		type containerSecCtx struct {
			RunAsUser                *int64 `json:"runAsUser"`
			RunAsGroup               *int64 `json:"runAsGroup"`
			RunAsNonRoot             *bool  `json:"runAsNonRoot"`
			ReadOnlyRootFilesystem   *bool  `json:"readOnlyRootFilesystem"`
			AllowPrivilegeEscalation *bool  `json:"allowPrivilegeEscalation"`
			SeccompProfile           struct {
				Type string `json:"type"`
			} `json:"seccompProfile"`
			Capabilities struct {
				Drop []string `json:"drop"`
			} `json:"capabilities"`
		}
		type containerView struct {
			Name            string          `json:"name"`
			SecurityContext containerSecCtx `json:"securityContext"`
			VolumeMounts    []struct {
				Name      string `json:"name"`
				MountPath string `json:"mountPath"`
			} `json:"volumeMounts"`
		}
		var jobDoc struct {
			Spec struct {
				Template struct {
					Spec struct {
						InitContainers []containerView `json:"initContainers"`
						Containers     []containerView `json:"containers"`
					} `json:"spec"`
				} `json:"template"`
			} `json:"spec"`
		}
		Expect(json.Unmarshal([]byte(rawJob), &jobDoc)).To(Succeed())
		podSpec := jobDoc.Spec.Template.Spec

		verifyRestrictedSC := func(cName string, sc containerSecCtx) {
			Expect(sc.RunAsNonRoot).NotTo(BeNil(), "container %s runAsNonRoot", cName)
			Expect(*sc.RunAsNonRoot).To(BeTrue(), "container %s runAsNonRoot", cName)
			Expect(sc.RunAsUser).NotTo(BeNil(), "container %s runAsUser", cName)
			Expect(*sc.RunAsUser).To(Equal(int64(1000)), "container %s runAsUser", cName)
			Expect(sc.RunAsGroup).NotTo(BeNil(), "container %s runAsGroup", cName)
			Expect(*sc.RunAsGroup).To(Equal(int64(1000)), "container %s runAsGroup", cName)
			Expect(sc.ReadOnlyRootFilesystem).NotTo(BeNil(), "container %s readOnlyRootFilesystem", cName)
			Expect(*sc.ReadOnlyRootFilesystem).To(BeTrue(), "container %s readOnlyRootFilesystem", cName)
			Expect(sc.AllowPrivilegeEscalation).NotTo(BeNil(), "container %s allowPrivilegeEscalation", cName)
			Expect(*sc.AllowPrivilegeEscalation).To(BeFalse(), "container %s allowPrivilegeEscalation", cName)
			Expect(sc.SeccompProfile.Type).To(Equal("RuntimeDefault"), "container %s seccompProfile", cName)
			Expect(sc.Capabilities.Drop).To(ContainElement("ALL"), "container %s capabilities.drop", cName)
		}

		var sawBuild, sawPush bool
		for _, ic := range podSpec.InitContainers {
			verifyRestrictedSC(ic.Name, ic.SecurityContext)
			if ic.Name == "build" {
				sawBuild = true
				for _, vm := range ic.VolumeMounts {
					Expect(vm.Name).NotTo(Equal("push-auth"), "build container must never mount push-auth credentials")
				}
			}
		}
		for _, cc := range podSpec.Containers {
			verifyRestrictedSC(cc.Name, cc.SecurityContext)
			if cc.Name == "push" {
				sawPush = true
				var hasPushAuth bool
				for _, vm := range cc.VolumeMounts {
					if vm.Name == "push-auth" {
						hasPushAuth = true
					}
				}
				Expect(hasPushAuth).To(BeTrue(), "push container must mount push-auth")
			}
		}
		Expect(sawBuild).To(BeTrue())
		Expect(sawPush).To(BeTrue())

		By("confirming retain-job keeps the completed Job")
		Consistently(func() string {
			return jsonpath(ctx.bns, "job", name, "{.metadata.name}")
		}, 4*time.Second, time.Second).Should(Equal(name))
	})

	It("supports build.target stage pruning and skips unreachable trailing stages", func() {
		name := ctx.name("target")
		dockerfile := strings.Join([]string{
			"FROM alpine:3.20 AS wanted",
			"RUN echo reached-target > /target.txt",
			"FROM alpine:3.20 AS broken",
			"RUN echo should-be-pruned && exit 99",
		}, "\n") + "\n"
		spec := map[string]any{
			"source": map[string]any{"dockerfile": dockerfile},
			"build":  map[string]any{"target": "wanted"},
			"destination": map[string]any{
				"repository": ctx.repo("target"),
				"tags":       []string{"v1"},
			},
		}
		ctx.applyBuild(name, spec, nil)
		ctx.expectSucceeded(name)

		if ctx.op.succeededJobTTL == "0s" {
			By("verifying immediate Job deletion when --succeeded-job-ttl=0s")
			ctx.waitJobAndPodsGone(name)
		}
	})

	It("pulls back the pushed image as a base image and handles merged-/usr rootfs semantics", func() {
		reuseName := ctx.name("reuse")
		reuseDF := fmt.Sprintf(
			"FROM %s\nRUN test \"$(id -u)\" = \"1000\" && test \"$(cat /app/hello)\" = \"imgbuild-e2e-ok\"\n",
			ctx.fullRef("multistage", "latest"),
		)
		ctx.applyBuild(reuseName, ctx.inlineSpec("reuse", reuseDF, "v1"), nil)
		ctx.expectSucceeded(reuseName)

		mergedName := ctx.name("mergedusr")
		mergedDF := strings.Join([]string{
			"FROM alpine:3.20 AS src",
			"RUN echo merged-content > /f",
			"FROM debian:bookworm-slim",
			"COPY --from=src /f /bin/merged-file",
			`RUN test -L /bin && test "$(cat /usr/bin/merged-file)" = "merged-content" && echo run-content > /bin/run-file`,
			`RUN test -f /usr/bin/run-file && test "$(cat /usr/bin/run-file)" = "run-content"`,
		}, "\n") + "\n"
		ctx.applyBuild(mergedName, ctx.inlineSpec("mergedusr", mergedDF, "v1"), nil)
		ctx.expectSucceeded(mergedName)
	})

	It("builds from baseImage+script, preserves base USER, and hits remote layer cache on rebuild", func() {
		coldName := ctx.name("cache-cold")
		baseRef := ctx.fullRef("multistage", "v1")
		script := "set -eu\ntest \"$(id -u)\" = \"0\"\necho script-ok > /etc/e2e-script\n"
		coldSpec := map[string]any{
			"source": map[string]any{
				"baseImage": baseRef,
				"script":    script,
			},
			"cache": map[string]any{"enabled": true},
			"destination": map[string]any{
				"repository": ctx.repo("base-cache"),
				"tags":       []string{"v1"},
			},
		}
		ctx.applyBuild(coldName, coldSpec, nil)
		ctx.expectSucceeded(coldName)

		warmName := ctx.name("cache-warm")
		warmSpec := map[string]any{
			"source": map[string]any{
				"baseImage": baseRef,
				"script":    script,
			},
			"cache": map[string]any{"enabled": true},
			"destination": map[string]any{
				"repository": ctx.repo("base-cache"),
				"tags":       []string{"v2"},
			},
		}
		ctx.applyBuild(warmName, warmSpec, map[string]string{"imgbuild.scclabs.dev/retain-job": "true"})
		ctx.expectSucceeded(warmName)

		By("confirming warm build achieved a zero-download stage cache hit")
		buildLogs := ctx.getBuildContainerLogs(warmName, "build")
		Expect(buildLogs).To(ContainSubstring("Stage cache hit"))
		Expect(buildLogs).To(ContainSubstring("localLayers=0"))

		By("confirming the cached output image preserved original USER 1000:1000 and script output")
		verifyName := ctx.name("preserve-user")
		verifyDF := fmt.Sprintf(
			"FROM %s\nRUN test \"$(id -u)\" = \"1000\" && test \"$(cat /etc/e2e-script)\" = \"script-ok\"\n",
			ctx.fullRef("base-cache", "v2"),
		)
		ctx.applyBuild(verifyName, ctx.inlineSpec("preserve-user", verifyDF, "v1"), nil)
		ctx.expectSucceeded(verifyName)
	})

	It("falls back cleanly from repo-scoped JWT to pull/anonymous auth on same registry host in token-exchange mode", func() {
		if ctx.op.pushAuthMode != "token-exchange" {
			Skip("JWT scope fallback applies to --push-auth-mode=token-exchange")
		}
		name := ctx.name("jwt-fallback")
		df := fmt.Sprintf(strings.Join([]string{
			"FROM %s",
			"USER root",
			"ENV EXT_IMG=alpine:3.20",
			"COPY --from=${EXT_IMG} /etc/alpine-release /tmp/alpine-release",
			"RUN test -s /tmp/alpine-release",
		}, "\n")+"\n", ctx.fullRef("multistage", "v1"))

		spec := map[string]any{
			"source": map[string]any{"dockerfile": df},
			"cache":  map[string]any{"enabled": true},
			"destination": map[string]any{
				"repository": ctx.repo("jwt-fallback"),
				"tags":       []string{"v1"},
			},
		}
		ctx.applyBuild(name, spec, nil)
		ctx.expectSucceeded(name)
	})

	It("imports an external image directly via source.image (copy mode)", func() {
		name := ctx.name("copy-import")
		spec := map[string]any{
			"source": map[string]any{
				"image": map[string]any{"ref": "alpine:3.20"},
			},
			"destination": map[string]any{
				"repository": ctx.repo("imported-alpine"),
				"tags":       []string{"3.20"},
			},
		}
		ctx.applyBuild(name, spec, map[string]string{"imgbuild.scclabs.dev/retain-job": "true"})
		st := ctx.expectSucceeded(name)
		Expect(st.StageDurations).To(HaveKey("copy"))
		ready := findCondition(st, "Ready")
		Expect(ready).NotTo(BeNil())
		Expect(ready.Message).To(Equal("image imported and pushed successfully"))

		// Copy mode must use 0 initContainers and 1 copy container.
		initCount := jsonpath(ctx.bns, "job", name, "{.spec.template.spec.initContainers[*].name}")
		Expect(initCount).To(BeEmpty())
		Expect(jsonpath(ctx.bns, "job", name, "{.spec.template.spec.containers[0].name}")).To(Equal("copy"))
	})

	It("builds from a Git repository and records the resolved commit SHA", func() {
		name := ctx.name("git-src")
		gitSrc := map[string]any{
			"url":   gitURL,
			"depth": 1,
		}
		if strings.TrimSpace(gitRevision) != "" {
			gitSrc["revision"] = strings.TrimSpace(gitRevision)
		}
		src := map[string]any{"git": gitSrc}
		if os.Getenv("E2E_GIT_USE_REPO_DOCKERFILE") != "true" {
			src["dockerfile"] = "FROM alpine:3.20\nCOPY . /repo/\nRUN test -n \"$(ls -A /repo)\"\n"
		}
		spec := map[string]any{
			"source": src,
			"destination": map[string]any{
				"repository": ctx.repo("git-src"),
				"tags":       []string{"v1"},
			},
		}
		ctx.applyBuild(name, spec, nil)
		st := ctx.expectSucceeded(name)
		Expect(st.Commit).To(MatchRegexp(commitRE.String()))
		Expect(st.StageDurations).To(HaveKey("clone"))
	})

	It("builds from a SHA-256 verified HTTPS archive with stripComponents and validates ADD --checksum", func() {
		name := ctx.name("archive-src")
		df := fmt.Sprintf(strings.Join([]string{
			"FROM alpine:3.20",
			"COPY PKG-INFO /fetched-pkg-info",
			"RUN test -s /fetched-pkg-info && grep -q '^Name: six$' /fetched-pkg-info",
			"ADD --checksum=sha256:%s %s /opt/six.tar.gz",
			"RUN test -s /opt/six.tar.gz",
		}, "\n")+"\n", archiveSHA256, archiveURL)
		spec := map[string]any{
			"source": map[string]any{
				"archive": map[string]any{
					"url":             archiveURL,
					"sha256":          archiveSHA256,
					"stripComponents": 1,
				},
				"dockerfile": df,
			},
			"destination": map[string]any{
				"repository": ctx.repo("archive-src"),
				"tags":       []string{"v1"},
			},
		}
		ctx.applyBuild(name, spec, nil)
		st := ctx.expectSucceeded(name)
		Expect(st.StageDurations).To(HaveKey("clone"))
	})

	It("mounts labeled build secrets only during RUN without leaking them into the final image", func() {
		secName := ctx.name("bsec")
		ctx.trackSecret(secName)
		secManifest, err := json.Marshal(map[string]any{
			"apiVersion": "v1",
			"kind":       "Secret",
			"metadata": map[string]any{
				"name":      secName,
				"namespace": ctx.bns,
				"labels": map[string]string{
					"imgbuild.scclabs.dev/build-secret": "true",
				},
			},
			"data": map[string]string{
				"token": base64.StdEncoding.EncodeToString([]byte("super-secret-e2e-val")),
			},
		})
		Expect(err).NotTo(HaveOccurred())
		applyManifest(string(secManifest))

		buildName := ctx.name("with-secret")
		df := strings.Join([]string{
			"FROM alpine:3.20",
			`RUN --mount=type=secret,id=e2e_tok test "$(cat /run/secrets/e2e_tok)" = "super-secret-e2e-val" && echo secret-verified > /verified.txt`,
		}, "\n") + "\n"
		spec := map[string]any{
			"source": map[string]any{"dockerfile": df},
			"build": map[string]any{
				"secrets": []map[string]string{
					{"id": "e2e_tok", "secretName": secName, "key": "token"},
				},
			},
			"destination": map[string]any{
				"repository": ctx.repo("with-secret"),
				"tags":       []string{"v1"},
			},
		}
		ctx.applyBuild(buildName, spec, nil)
		ctx.expectSucceeded(buildName)

		By("confirming the mounted secret file does not exist in the pushed image")
		checkName := ctx.name("secret-no-leak")
		checkDF := fmt.Sprintf(
			"FROM %s\nRUN test \"$(cat /verified.txt)\" = \"secret-verified\" && test ! -e /run/secrets/e2e_tok\n",
			ctx.fullRef("with-secret", "v1"),
		)
		ctx.applyBuild(checkName, ctx.inlineSpec("secret-no-leak", checkDF, "v1"), nil)
		ctx.expectSucceeded(checkName)
	})

	It("reclaims the ImageBuild CR, Job, and ephemeral auth Secrets immediately when ttlSecondsAfterFinished is 0", func() {
		name := ctx.name("ttl-zero")
		spec := ctx.inlineSpec("ttl-zero", "FROM scratch\nCOPY <<EOF /hi\nok\nEOF\n", "v1")
		spec["ttlSecondsAfterFinished"] = 0
		ctx.applyBuild(name, spec, nil)

		By("waiting for automatic deletion of the ImageBuild CR after completion")
		Eventually(func() string {
			out, _ := kubectl("-n", ctx.ns, "get", "imagebuild", name, "--ignore-not-found", "-o", "name")
			return strings.TrimSpace(out)
		}, buildTimeout, pollInterval).Should(BeEmpty(), "ImageBuild %s/%s with ttlSecondsAfterFinished=0 was not auto-deleted", ctx.ns, name)

		ctx.waitJobAndPodsGone(name)
		ctx.assertNoJobAuthSecretsFor(name)
	})
})
