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
// (make deploy). Builds push to the operator --registry; E2E_REGISTRY_HOST is
// the host:port the push Secret is created for (default: the operator registry).
var (
	kubeContext  = os.Getenv("E2E_KUBE_CONTEXT")
	operatorNS   = envOr("E2E_OPERATOR_NAMESPACE", "imgbuild-system")
	registryHost = os.Getenv("E2E_REGISTRY_HOST")
	gitURL       = envOr("E2E_GIT_URL", "https://github.com/scclabs/fileserver.git")
)

func envOr(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

// TestE2E runs the end-to-end build scenarios against a live cluster.
func TestE2E(t *testing.T) {
	RegisterFailHandler(Fail)
	_, _ = fmt.Fprintf(GinkgoWriter, "Starting imgbuild e2e test suite\n")
	RunSpecs(t, "e2e suite")
}
