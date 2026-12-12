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
	"archive/tar"
	"bytes"
	"os"
	"path"
	"path/filepath"
	"strings"
	"testing"
	"time"

	v1 "github.com/google/go-containerregistry/pkg/v1"
)

func FuzzPlanDockerfile(f *testing.F) {
	for _, seed := range []string{
		"FROM scratch\nCOPY a /b\n",
		"ARG X=1\nFROM alpine:${X} AS b\nRUN echo\nFROM scratch\nCOPY --from=${X} /a /b\n",
		"FROM scratch\nADD --unpack=true http://example.com/a.tgz /\n",
		"# escape=`\nFROM scratch\nENV A=`$B\n",
		"FROM base AS a\nFROM a\nCOPY --from=a / /\nONBUILD RUN x\n",
	} {
		f.Add([]byte(seed))
	}
	ctxDir := f.TempDir()
	if err := os.WriteFile(filepath.Join(ctxDir, "a"), []byte("x"), 0o644); err != nil {
		f.Fatal(err)
	}
	platform := v1.Platform{OS: "linux", Architecture: "amd64"}
	f.Fuzz(func(t *testing.T, data []byte) {
		plan, err := planDockerfile(bytes.NewReader(data), "Dockerfile", ctxDir, platform, map[string]string{"X": "y"}, PlanOptions{})
		if err != nil {
			return
		}
		if len(plan.Stages) == 0 {
			t.Fatalf("plan without stages and without error")
		}
	})
}

func FuzzSandboxGlob(f *testing.F) {
	for _, seed := range []string{"*", "abs/*", "rel/*", "dir/../../*", "**/x", "[a-z]*/f", "dir/\\*", "../*", "/etc/*"} {
		f.Add(seed)
	}
	tmp := f.TempDir()
	outside := filepath.Join(tmp, "outside")
	root := filepath.Join(tmp, "x", "root")
	for _, d := range []string{outside, filepath.Join(root, "dir", "sub")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			f.Fatal(err)
		}
	}
	for p, body := range map[string]string{
		filepath.Join(outside, "secret"):       "s",
		filepath.Join(root, "dir", "f"):        "f",
		filepath.Join(root, "dir", "sub", "g"): "g",
		filepath.Join(root, "top"):             "t",
	} {
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			f.Fatal(err)
		}
	}
	for name, target := range map[string]string{
		"abs":          outside,
		"rel":          "../../outside",
		"dir/up":       "../..",
		"dir/sub/loop": "../sub/loop",
		"root-link":    "/",
	} {
		if err := os.Symlink(target, filepath.Join(root, filepath.FromSlash(name))); err != nil {
			f.Fatal(err)
		}
	}
	f.Fuzz(func(t *testing.T, pattern string) {
		matches, err := sandboxGlob(root, pattern)
		if err != nil {
			return
		}
		for _, m := range matches {
			if m.rootRel != "" && (path.Clean(m.rootRel) != m.rootRel || strings.HasPrefix(m.rootRel, "../") ||
				m.rootRel == ".." || path.IsAbs(m.rootRel)) {
				t.Fatalf("pattern %q: rootRel %q is not a clean in-root path", pattern, m.rootRel)
			}
			// Every directory on the way must be a real directory inside root.
			if dir := path.Dir(m.rootRel); dir != "." && dir != "" {
				info, err := os.Lstat(hostPath(root, dir))
				if err == nil && !info.IsDir() {
					t.Fatalf("pattern %q: parent %q of %q is not a directory", pattern, dir, m.rootRel)
				}
			}
		}
	})
}

func FuzzUnpackLayerTar(f *testing.F) {
	f.Add(makeTarStream(f, []tarSpecEntry{
		{name: "a/", typeflag: tar.TypeDir},
		{name: "a/b", body: "x"},
		{name: "a/.wh.b"},
		{name: "l", typeflag: tar.TypeSymlink, linkname: "../../.."},
		{name: "l/escape", body: "e"},
		{name: "h", typeflag: tar.TypeLink, linkname: "a/b"},
	}))
	f.Add(makeTarStream(f, []tarSpecEntry{{name: "../../etc/x", body: "y"}, {name: "/abs", body: "z"}}))
	f.Fuzz(func(t *testing.T, data []byte) {
		base := t.TempDir()
		rootfs := filepath.Join(base, "rootfs")
		sentinel := filepath.Join(base, "outside")
		for _, d := range []string{rootfs, sentinel} {
			if err := os.Mkdir(d, 0o755); err != nil {
				t.Fatal(err)
			}
		}
		lim := Limits{MaxFileBytes: 1 << 16, MaxLayerBytes: 1 << 18, MaxLayerEntries: 256}
		done := make(chan struct{})
		go func() {
			defer close(done)
			_ = unpackLayerTar(bytes.NewReader(data), rootfs, NewMetaStore(), lim, true)
		}()
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			t.Fatalf("unpack hung on %q", data)
		}
		entries, err := os.ReadDir(base)
		if err != nil {
			t.Fatal(err)
		}
		if len(entries) != 2 {
			t.Fatalf("unpack wrote outside the rootfs: %v", entries)
		}
		if inside, _ := os.ReadDir(sentinel); len(inside) != 0 {
			t.Fatalf("unpack wrote into a sibling directory: %v", inside)
		}
	})
}
