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

package executor

import (
	"path"
	"slices"
	"strings"
	"testing"
)

// bindArgs returns the values of every "-b" option in a PRoot argument vector.
func bindArgs(args []string) []string {
	var binds []string
	for i := 0; i+1 < len(args); i++ {
		if args[i] == "-b" {
			binds = append(binds, args[i+1])
		}
	}
	return binds
}

// TestBuildPRootArgsDefaultBindSurface states the bind set imgbuild always hands
// to PRoot. proot_test.go already compares the whole argument vector; this test
// names the bind surface on its own so that a change to it is legible, and adds
// the property that comparison cannot carry: no bind may name the container root
// ("/") or the guest rootfs. A bind of either would hand RUN code container files
// it must never see, the pull credentials among them.
func TestBuildPRootArgsDefaultBindSurface(t *testing.T) {
	spec := PRootExecSpec{
		Rootfs:  "/guest",
		UID:     1000,
		GID:     1000,
		WorkDir: "/",
		Command: []string{"/bin/sh", "-c", "true"},
	}
	args, err := BuildPRootArgs(spec)
	if err != nil {
		t.Fatalf("BuildPRootArgs: %v", err)
	}
	want := []string{"/dev", "/proc", "/sys", "/etc/resolv.conf", "/etc/hosts"}
	got := bindArgs(args)
	if !slices.Equal(got, want) {
		t.Fatalf("default binds = %v, want %v", got, want)
	}
	for _, b := range got {
		src, _, _ := strings.Cut(b, ":")
		if src = path.Clean(src); src == "/" || src == spec.Rootfs {
			t.Fatalf("default bind %q exposes the container root", b)
		}
	}
	for _, a := range args {
		if a == "-0" {
			t.Fatalf("non-root spec passed to BuildPRootArgs emitted -0: %v", args)
		}
	}
}

// TestBuildPRootArgsPassesMountBindsAfterDefaults documents who owns bind safety:
// the cache/secret/bind mount preparation validates each source, and BuildPRootArgs
// only forwards them in order. Every extra bind must stay after the runtime binds
// so an operator can read the fixed surface first.
func TestBuildPRootArgsPassesMountBindsAfterDefaults(t *testing.T) {
	spec := PRootExecSpec{
		Rootfs:     "/guest",
		UID:        1000,
		GID:        1000,
		WorkDir:    "/",
		ExtraBinds: []string{"/workspace/cache/mounts/0123456789abcdef:/root/.cache", "   "},
		Command:    []string{"/bin/sh", "-c", "true"},
	}
	args, err := BuildPRootArgs(spec)
	if err != nil {
		t.Fatalf("BuildPRootArgs: %v", err)
	}
	got := bindArgs(args)
	if len(got) != 6 {
		t.Fatalf("binds = %v, want 6 (5 runtime binds plus the non-blank extra bind)", got)
	}
	if !slices.Equal(got[:5], []string{"/dev", "/proc", "/sys", "/etc/resolv.conf", "/etc/hosts"}) {
		t.Fatalf("runtime binds = %v, want them first", got[:5])
	}
	if got[5] != spec.ExtraBinds[0] {
		t.Fatalf("extra bind = %q, want %q", got[5], spec.ExtraBinds[0])
	}
}
