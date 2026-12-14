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

package naming

import (
	"strings"
	"testing"
)

func TestIsProtectedNamespace(t *testing.T) {
	cases := []struct {
		ns, opNS string
		want     bool
	}{
		{"", "", true},
		{"default", "", true},
		{"kube-system", "", true},
		{"kube-public", "", true},
		{"kube-node-lease", "", true},
		{"kube-system-build", "", true},
		{"custom-op", "custom-op", true},
		{"imgbuild-build", "imgbuild-build", true},
		{"imgbuild-system", "custom-op", false},
		{"team-a", "imgbuild-system", false},
		{"team-a-build", "imgbuild-system", false},
	}
	for _, tc := range cases {
		if got := IsProtectedNamespace(tc.ns, tc.opNS); got != tc.want {
			t.Errorf("IsProtectedNamespace(%q, %q) = %v, want %v", tc.ns, tc.opNS, got, tc.want)
		}
	}
}

func TestBuildNamespaceValid(t *testing.T) {
	if BuildNamespaceValid("") {
		t.Error("empty namespace must be invalid")
	}
	if !BuildNamespaceValid(strings.Repeat("a", 57)) {
		t.Error("57-char namespace (+6 = 63) must be valid")
	}
	if BuildNamespaceValid(strings.Repeat("a", 58)) {
		t.Error("58-char namespace (+6 = 64) must be invalid")
	}
}
