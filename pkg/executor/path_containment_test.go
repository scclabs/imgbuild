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
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestResolveInRootfsNeverNamesAPathOutsideRootfs pins the containment property
// that makes /proc/<pid>/root-shaped untrusted input inert. A relative path taken
// from a Dockerfile or build context names something inside rootfs and never the
// container path of the same spelling: prepareBindMount resolves RUN
// --mount=type=bind sources through here with the context dir as rootfs, and this
// is what stops a source of "/proc/1/root/..." or an absolute "/etc/passwd" from
// reaching the container filesystem that holds the pull credentials.
func TestResolveInRootfsNeverNamesAPathOutsideRootfs(t *testing.T) {
	rootfs := t.TempDir()
	rels := []string{
		"/proc/1/root/etc/passwd",
		"proc/1/root/etc/passwd",
		"/proc/self/root",
		"/etc/passwd",
		"etc/passwd",
		"//proc//1//root",
		"/",
		"",
	}
	for _, rel := range rels {
		for _, followLast := range []bool{true, false} {
			_, hostPath, err := ResolveInRootfs(rootfs, rel, followLast)
			if err != nil {
				t.Fatalf("ResolveInRootfs(%q, followLast=%v) = %v, want no error", rel, followLast, err)
			}
			if !strings.HasPrefix(hostPath, rootfs) {
				t.Fatalf("ResolveInRootfs(%q, followLast=%v) = %q, want a path under %q",
					rel, followLast, hostPath, rootfs)
			}
		}
	}
}

// TestResolveInRootfsRejectsTraversalAndSymlinkCycles pins the two ways a caller's
// path is refused rather than contained: a path that climbs out of rootfs before
// resolution, and a symlink chain that never terminates.
func TestResolveInRootfsRejectsTraversalAndSymlinkCycles(t *testing.T) {
	rootfs := t.TempDir()
	for _, rel := range []string{"..", "../etc/passwd", "sub/../../../etc/passwd"} {
		if _, _, err := ResolveInRootfs(rootfs, rel, true); err == nil {
			t.Fatalf("ResolveInRootfs(%q) accepted a path with a traversal that escapes rootfs", rel)
		}
	}
	writeTestFile(t, filepath.Join(rootfs, "target"), "x", 0o644)
	mkSymlink(t, rootfs, "loop", "back")
	mkSymlink(t, rootfs, "back", "loop")
	_, _, err := ResolveInRootfs(rootfs, "loop", true)
	if err == nil {
		t.Fatal("ResolveInRootfs followed a symlink cycle to a result instead of refusing it")
	}
	if !strings.Contains(err.Error(), "symbolic links") {
		t.Fatalf("ResolveInRootfs(loop) = %v, want a symlink-cycle refusal", err)
	}
	// The final component is not dereferenced when the caller asks for the link itself.
	if _, hostPath, err := ResolveInRootfs(rootfs, "loop", false); err != nil || hostPath != filepath.Join(rootfs, "loop") {
		t.Fatalf("ResolveInRootfs(loop, followLast=false) = %q, %v, want the link path with no error", hostPath, err)
	}
}

// TestResolveInRootfsContainsSymlinkTargetsInsideRootfs pins the second escape
// shape: a symlink planted in an untrusted tree whose target is an absolute path
// (including /proc/<pid>/root, the guest's own view) or climbs out with ".." must
// still resolve to a path inside rootfs, so the read lands on the fixture file and
// not on the container file of the same name.
func TestResolveInRootfsContainsSymlinkTargetsInsideRootfs(t *testing.T) {
	rootfs := t.TempDir()
	guestSecret := filepath.Join(rootfs, "proc", "1", "root", "secret")
	guestPasswd := filepath.Join(rootfs, "etc", "passwd")
	writeTestFileContent(t, guestSecret, "GUEST-SECRET")
	writeTestFileContent(t, guestPasswd, "GUEST-PASSWD")
	mkSymlink(t, rootfs, "abs-proc-root", "/proc/1/root/secret")
	mkSymlink(t, rootfs, "abs-etc", "/etc/passwd")
	mkSymlink(t, rootfs, "climb", "../../../etc/passwd")

	cases := []struct {
		rel  string
		want string
		body string
	}{
		{"abs-proc-root", guestSecret, "GUEST-SECRET"},
		{"abs-etc", guestPasswd, "GUEST-PASSWD"},
		{"climb", guestPasswd, "GUEST-PASSWD"},
	}
	for _, tc := range cases {
		_, hostPath, err := ResolveInRootfs(rootfs, tc.rel, true)
		if err != nil {
			t.Fatalf("ResolveInRootfs(%q) = %v, want no error", tc.rel, err)
		}
		if hostPath != tc.want {
			t.Fatalf("ResolveInRootfs(%q) = %q, want %q (inside rootfs)", tc.rel, hostPath, tc.want)
		}
		body, err := os.ReadFile(hostPath)
		if err != nil {
			t.Fatal(err)
		}
		if string(body) != tc.body {
			t.Fatalf("ResolveInRootfs(%q) read %q from %q, want the rootfs fixture %q",
				tc.rel, body, hostPath, tc.body)
		}
	}
}

func writeTestFileContent(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, path, body, 0o644)
}

func mkSymlink(t *testing.T, dir, name, target string) {
	t.Helper()
	if err := os.Symlink(target, filepath.Join(dir, name)); err != nil {
		t.Fatal(err)
	}
}
