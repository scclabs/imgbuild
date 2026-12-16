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
	"fmt"
	"os"
	"testing"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// The suite runs against the cluster of the current kubeconfig context, or
// E2E_KUBE_CONTEXT, where the operator is deployed with the Helm chart
// (make deploy). It automatically adapts to both build-namespace-secret and
// token-exchange push auth modes, as well as any configured succeeded-job-ttl
// and concurrency limits.
//
// Environment variables:
//   - E2E_KUBE_CONTEXT: optional kubectl context name (e.g. bz1-dev1)
//   - E2E_OPERATOR_NAMESPACE: operator namespace (default: imgbuild-system)
//   - E2E_NAMESPACE: optional existing tenant namespace (e.g. tests for Harbor);
//     when empty, the suite creates and deletes an ephemeral namespace
//   - E2E_REGISTRY_HOST: registry host:port for build-namespace-secret mode (default: operator --registry)
//   - E2E_REGISTRY_USER: push Secret username in build-namespace-secret mode (default: e2e)
//   - E2E_REGISTRY_PASSWORD: push Secret password in build-namespace-secret mode (default: e2e)
//   - E2E_GIT_URL: HTTPS Git repo URL for source.git test
//   - E2E_GIT_REVISION: optional Git branch/tag/commit for source.git test
//   - E2E_ARCHIVE_URL: HTTPS tar.gz URL for source.archive test
//   - E2E_ARCHIVE_SHA256: expected SHA-256 hex digest of E2E_ARCHIVE_URL
//   - E2E_SKIP_RESTART: set to "true" to skip the operator pod restart recovery test
var (
	kubeContext   = os.Getenv("E2E_KUBE_CONTEXT")
	operatorNS    = envOr("E2E_OPERATOR_NAMESPACE", "imgbuild-system")
	targetNS      = os.Getenv("E2E_NAMESPACE")
	registryHost  = os.Getenv("E2E_REGISTRY_HOST")
	gitURL        = envOr("E2E_GIT_URL", "https://github.com/scclabs/fileserver.git")
	gitRevision   = os.Getenv("E2E_GIT_REVISION")
	archiveURL    = envOr("E2E_ARCHIVE_URL", "https://files.pythonhosted.org/packages/71/39/171f1c67cd00715f190ba0b100d606d440a28c93c7714febeca8b79af85e/six-1.16.0.tar.gz")
	archiveSHA256 = envOr("E2E_ARCHIVE_SHA256", "1e61c37477a1626458e36f7b1d82aa5c9b094fa4802892072e49de9c60c4c926")
	skipRestart   = os.Getenv("E2E_SKIP_RESTART") == "true"
)

func envOr(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

// TestE2E runs the full end-to-end functional, fault-injection, and recovery suite
// against a live Kubernetes cluster.
func TestE2E(t *testing.T) {
	RegisterFailHandler(Fail)
	_, _ = fmt.Fprintf(GinkgoWriter, "Starting imgbuild e2e test suite\n")
	RunSpecs(t, "imgbuild e2e suite")
}
