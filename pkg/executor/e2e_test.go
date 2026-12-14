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
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	v1 "github.com/google/go-containerregistry/pkg/v1"
)

// The e2e tests run the build and push steps of a build pod against
// in-process registries and verify the pushed image by pulling it.

func TestE2E_MultiTagPush(t *testing.T) {
	regHost := startTestRegistry(t)
	tmp := t.TempDir()
	writeTestFile(t, filepath.Join(tmp, "f.txt"), "multi", 0o644)
	dfPath := filepath.Join(tmp, "Dockerfile")
	writeTestFile(t, dfPath, "FROM scratch\nCOPY f.txt /f.txt\n", 0o644)
	termLog := filepath.Join(tmp, "term")

	dests := []string{
		regHost + "/team/app:v1",
		regHost + "/team/app:latest",
		regHost + "/other/app:v1",
	}
	res := buildAndPush(t, Options{ContextDir: tmp, DockerfilePath: dfPath}, nil, termLog, dests...)
	for _, d := range dests {
		got, err := pullTestImage(t, d).Digest()
		if err != nil || got.String() != res.Digest {
			t.Errorf("%s digest = %s (err=%v), want %s", d, got, err, res.Digest)
		}
	}
	var termRes TerminationResult
	if data, err := os.ReadFile(termLog); err != nil || json.Unmarshal(data, &termRes) != nil || termRes.Digest != res.Digest || termRes.SizeBytes <= 0 {
		t.Errorf("termination log = %q (err=%v, parsed=%+v)", data, err, termRes)
	}
}

// TestE2E_SparseFastPath: base layers stay in their source registry; the
// layout holds only the new layer and push copies the base from its source.
func TestE2E_SparseFastPath(t *testing.T) {
	srcHost := startTestRegistry(t)
	destHost := startTestRegistry(t)
	pushTestBaseImage(t, srcHost, "base/sparse:v1", v1.Config{Env: []string{"PATH=/bin"}}, []tarSpecEntry{
		{name: "base.txt", body: "from-base"},
	})
	tmp := t.TempDir()
	writeTestFile(t, filepath.Join(tmp, "app.txt"), "from-app", 0o644)
	dfPath := filepath.Join(tmp, "Dockerfile")
	writeTestFile(t, dfPath, "FROM "+srcHost+"/base/sparse:v1\nCOPY app.txt /app.txt\n", 0o644)
	layoutDir := filepath.Join(tmp, "oci")

	dest := destHost + "/out/sparse:v1"
	res := buildAndPush(t, Options{ContextDir: tmp, DockerfilePath: dfPath, OCILayout: layoutDir}, nil, "", dest)
	if !res.FastPath || res.LocalLayers != 1 || res.RemoteLayers != 1 {
		t.Errorf("result = %+v, want fast path with 1 local and 1 remote layer", res)
	}

	base := pullTestImage(t, srcHost+"/base/sparse:v1")
	baseLayers, err := base.Layers()
	if err != nil {
		t.Fatal(err)
	}
	baseDigest, err := baseLayers[0].Digest()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(blobDir(layoutDir), baseDigest.Hex)); !os.IsNotExist(err) {
		t.Errorf("base layer %s must not be copied into the layout (err=%v)", baseDigest, err)
	}
	if _, err := os.Stat(filepath.Join(layoutDir, SourcesFile)); err != nil {
		t.Errorf("layout misses %s: %v", SourcesFile, err)
	}

	entries := readAllImageEntries(t, pullTestImage(t, dest))
	if entries["base.txt"].body != "from-base" || entries["app.txt"].body != "from-app" {
		t.Errorf("pushed image entries = %v", keys(entries))
	}
}

func TestE2E_MultiStageCopyFromArg(t *testing.T) {
	regHost := startTestRegistry(t)
	pushTestBaseImage(t, regHost, "base/ms:v1", v1.Config{}, []tarSpecEntry{
		{name: "etc/", typeflag: tar.TypeDir},
	})
	tmp := t.TempDir()
	dfPath := filepath.Join(tmp, "Dockerfile")
	writeTestFile(t, dfPath, "ARG BUILDER=compile\n"+
		"FROM "+regHost+"/base/ms:v1 AS compile\n"+
		"RUN make\n"+
		"FROM scratch\n"+
		"ARG BUILDER\n"+
		"COPY --from=${BUILDER} /out/bin /app/bin\n"+
		"ENTRYPOINT [\"/app/bin\"]\n", 0o644)
	runner := &stubPRootRunner{fn: func(_ int, spec PRootExecSpec) error {
		if err := os.MkdirAll(filepath.Join(spec.Rootfs, "out"), 0o755); err != nil {
			return err
		}
		return os.WriteFile(filepath.Join(spec.Rootfs, "out/bin"), []byte("compiled"), 0o755)
	}}
	dest := regHost + "/out/ms:v1"
	buildAndPush(t, Options{ContextDir: tmp, DockerfilePath: dfPath}, runner, "", dest)
	img := pullTestImage(t, dest)
	entries := readAllImageEntries(t, img)
	if entries["app/bin"].body != "compiled" {
		t.Errorf("app/bin = %+v, entries %v", entries["app/bin"], keys(entries))
	}
	if layers, _ := img.Layers(); len(layers) != 1 {
		t.Errorf("final scratch stage must have 1 layer, got %d", len(layers))
	}
}

func TestE2E_AddUnpackFromURL(t *testing.T) {
	regHost := startTestRegistry(t)
	archive := gzipBytes(t, makeTarStream(t, []tarSpecEntry{
		{name: "sdk/", typeflag: tar.TypeDir},
		{name: "sdk/VERSION", body: "1.0"},
	}))
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write(archive)
	}))
	defer srv.Close()
	tmp := t.TempDir()
	dfPath := filepath.Join(tmp, "Dockerfile")
	writeTestFile(t, dfPath, "FROM scratch\nADD --unpack=true --chown=1000:1000 "+srv.URL+"/sdk.tgz /opt/\n", 0o644)
	dest := regHost + "/out/unpack:v1"
	buildAndPush(t, Options{ContextDir: tmp, DockerfilePath: dfPath}, nil, "", dest)
	v := readAllImageEntries(t, pullTestImage(t, dest))["opt/sdk/VERSION"]
	if v.body != "1.0" || v.uid != 1000 || v.gid != 1000 {
		t.Errorf("opt/sdk/VERSION = %+v", v)
	}
}
