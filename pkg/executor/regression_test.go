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
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	v1 "github.com/google/go-containerregistry/pkg/v1"
)

// TestRegression_FifoAndSocketInRunLayer: a FIFO created by RUN is committed
// as a FIFO without opening it (which used to block forever) and a socket is
// skipped.
func TestRegression_FifoAndSocketInRunLayer(t *testing.T) {
	regHost := startTestRegistry(t)
	pushTestBaseImage(t, regHost, "base/fifo:v1", v1.Config{}, []tarSpecEntry{
		{name: "etc/", typeflag: tar.TypeDir},
	})
	tmp := t.TempDir()
	dfPath := filepath.Join(tmp, "Dockerfile")
	writeTestFile(t, dfPath, "FROM "+regHost+"/base/fifo:v1\nRUN mkfifo /run.fifo\n", 0o644)

	var sockets []net.Listener
	t.Cleanup(func() {
		for _, l := range sockets {
			_ = l.Close()
		}
	})
	runner := &stubPRootRunner{fn: func(_ int, spec PRootExecSpec) error {
		if err := syscall.Mkfifo(filepath.Join(spec.Rootfs, "run.fifo"), 0o644); err != nil {
			return err
		}
		// Unix socket paths are short on macOS; skip the socket if the path is too long.
		if l, err := net.Listen("unix", filepath.Join(spec.Rootfs, "s.sock")); err == nil {
			sockets = append(sockets, l)
		} else {
			t.Logf("Skipping socket creation: %v", err)
		}
		return os.WriteFile(filepath.Join(spec.Rootfs, "marker"), []byte("m"), 0o644)
	}}

	done := make(chan struct{})
	var img v1.Image
	go func() {
		defer close(done)
		_, img = mustBuildLayout(t, Options{ContextDir: tmp, DockerfilePath: dfPath}, runner)
	}()
	select {
	case <-done:
	case <-time.After(60 * time.Second):
		t.Fatal("build hung on a FIFO in the rootfs")
	}
	if img == nil {
		t.FailNow()
	}
	entries := layerEntries(t, img, -1)
	fifo, ok := entries["run.fifo"]
	if !ok || fifo.typeflag != tar.TypeFifo {
		t.Errorf("run.fifo = %+v (ok=%v), want a FIFO entry", fifo, ok)
	}
	if _, ok := entries["s.sock"]; ok {
		t.Errorf("socket must not be committed to a layer")
	}
	if entries["marker"].body != "m" {
		t.Errorf("marker = %+v", entries["marker"])
	}
}

func mergedUsrBase(t *testing.T, regHost string) {
	t.Helper()
	pushTestBaseImage(t, regHost, "base/merged:v1", v1.Config{}, []tarSpecEntry{
		{name: "usr/", typeflag: tar.TypeDir},
		{name: "usr/bin/", typeflag: tar.TypeDir},
		{name: "usr/bin/sh", body: "#!sh", mode: 0o755},
		{name: "bin", typeflag: tar.TypeSymlink, linkname: "usr/bin"},
	})
}

// TestRegression_MergedUsrCopy: COPY into /bin of a merged-/usr base writes
// usr/bin/app and never a bin/ entry that would replace the bin symlink.
func TestRegression_MergedUsrCopy(t *testing.T) {
	regHost := startTestRegistry(t)
	mergedUsrBase(t, regHost)
	tmp := t.TempDir()
	writeTestFile(t, filepath.Join(tmp, "app"), "binary", 0o755)

	for name, df := range map[string]string{
		"fast":   "FROM " + regHost + "/base/merged:v1\nCOPY app /bin/app\n",
		"rootfs": "FROM " + regHost + "/base/merged:v1\nRUN true\nCOPY app /bin/app\n",
	} {
		t.Run(name, func(t *testing.T) {
			dfPath := filepath.Join(t.TempDir(), "Dockerfile")
			writeTestFile(t, dfPath, df, 0o644)
			res, img := mustBuildLayout(t, Options{ContextDir: tmp, DockerfilePath: dfPath},
				&stubPRootRunner{fn: func(int, PRootExecSpec) error { return nil }})
			if (name == "fast") != res.FastPath {
				t.Errorf("FastPath = %t", res.FastPath)
			}
			entries := layerEntries(t, img, -1)
			if entries["usr/bin/app"].body != "binary" {
				t.Errorf("usr/bin/app missing from top layer: %v", keys(entries))
			}
			for n := range entries {
				if n == "bin" || n == "bin/" || strings.HasPrefix(n, "bin/") {
					t.Errorf("top layer must not contain %q: %v", n, keys(entries))
				}
			}
		})
	}
}

// TestRegression_AddUnpackURL: ADD --unpack=true <url> extracts the archive.
func TestRegression_AddUnpackURL(t *testing.T) {
	archive := gzipBytes(t, makeTarStream(t, []tarSpecEntry{
		{name: "pkg/", typeflag: tar.TypeDir},
		{name: "pkg/tool", body: "tool-bin", mode: 0o755},
	}))
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write(archive)
	}))
	defer srv.Close()

	tmp := t.TempDir()
	dfPath := filepath.Join(tmp, "Dockerfile")
	writeTestFile(t, dfPath, "FROM scratch\nADD --unpack=true "+srv.URL+"/pkg.tar.gz /opt/\n"+
		"ADD "+srv.URL+"/raw.tar.gz /raw/\n", 0o644)
	_, img := mustBuildLayout(t, Options{ContextDir: tmp, DockerfilePath: dfPath}, nil)
	entries := readAllImageEntries(t, img)
	if entries["opt/pkg/tool"].body != "tool-bin" {
		t.Errorf("ADD --unpack=true did not extract the archive: %v", keys(entries))
	}
	if raw, ok := entries["raw/raw.tar.gz"]; !ok || raw.body != string(archive) {
		t.Errorf("ADD <url> without --unpack must keep the archive as is: %v", keys(entries))
	}
}

// TestRegression_CopyFromArg: COPY --from=${ARG} resolves the stage named by
// the global ARG and by a build-arg override.
func TestRegression_CopyFromArg(t *testing.T) {
	tmp := t.TempDir()
	writeTestFile(t, filepath.Join(tmp, "a.txt"), "from-a", 0o644)
	writeTestFile(t, filepath.Join(tmp, "b.txt"), "from-b", 0o644)
	dfPath := filepath.Join(tmp, "Dockerfile")
	writeTestFile(t, dfPath, `ARG SRC=stage-a
FROM scratch AS stage-a
COPY a.txt /out.txt
FROM scratch AS stage-b
COPY b.txt /out.txt
FROM scratch
ARG SRC
COPY --from=${SRC} /out.txt /result.txt
`, 0o644)

	for want, args := range map[string]map[string]string{
		"from-a": nil,
		"from-b": {"SRC": "stage-b"},
	} {
		_, img := mustBuildLayout(t, Options{ContextDir: tmp, DockerfilePath: dfPath, BuildArgs: args}, nil)
		if got := readAllImageEntries(t, img)["result.txt"].body; got != want {
			t.Errorf("build-args %v: result.txt = %q, want %q", args, got, want)
		}
	}
}

// TestRegression_DanglingResolvConfNoopRun: a dangling /etc/resolv.conf in
// the base, replaced during RUN and restored afterwards, does not show up in
// the layer of a RUN that changed nothing.
func TestRegression_DanglingResolvConfNoopRun(t *testing.T) {
	regHost := startTestRegistry(t)
	pushTestBaseImage(t, regHost, "base/resolv:v1", v1.Config{}, []tarSpecEntry{
		{name: "etc/", typeflag: tar.TypeDir},
		{name: "etc/resolv.conf", typeflag: tar.TypeSymlink, linkname: "../run/systemd/resolve/stub-resolv.conf"},
		{name: "tmp/", typeflag: tar.TypeDir, mode: 0o1777, hasMode: true},
	})
	tmp := t.TempDir()
	dfPath := filepath.Join(tmp, "Dockerfile")
	writeTestFile(t, dfPath, "FROM "+regHost+"/base/resolv:v1\nRUN true\nRUN touch /made\n", 0o644)
	runs := 0
	runner := &stubPRootRunner{fn: func(_ int, spec PRootExecSpec) error {
		runs++
		if runs == 2 {
			return os.WriteFile(filepath.Join(spec.Rootfs, "made"), nil, 0o644)
		}
		return nil
	}}
	_, img := mustBuildLayout(t, Options{ContextDir: tmp, DockerfilePath: dfPath}, runner)
	layers, err := img.Layers()
	if err != nil {
		t.Fatal(err)
	}
	if len(layers) != 2 {
		t.Fatalf("want base layer + one RUN layer, got %d layers", len(layers))
	}
	top := layerEntries(t, img, -1)
	if _, ok := top["made"]; !ok {
		t.Errorf("RUN layer misses /made: %v", keys(top))
	}
	for n := range top {
		if strings.Contains(n, "resolv.conf") || strings.Contains(n, "hosts") {
			t.Errorf("RUN layer must not contain %q: %v", n, keys(top))
		}
	}
	cf, err := img.ConfigFile()
	if err != nil {
		t.Fatal(err)
	}
	if len(cf.History) != 3 || !cf.History[1].EmptyLayer || cf.History[2].EmptyLayer {
		t.Errorf("history = %+v, want the no-op RUN as an empty layer", cf.History)
	}
}

func keys[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}
