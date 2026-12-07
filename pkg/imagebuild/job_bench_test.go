package imagebuild

import (
	"testing"

	v1 "github.com/scclabs/imgbuild/api/v1alpha1"
)

func BenchmarkJobRender(b *testing.B) {
	o := testOptions(v1.ImageBuildSpec{
		Source:      v1.ImageBuildSource{Git: gitSource("svc", "svc/Dockerfile")},
		Destination: dest("v1", "latest"),
	})
	o.Config.RegistryMirrors = map[string]string{
		"docker.io": "mirror.example.com/docker.io",
		"ghcr.io":   "mirror.example.com/ghcr.io",
	}
	b.ReportAllocs()
	for b.Loop() {
		job, err := Job(o)
		if err != nil || job == nil {
			b.Fatalf("Job() failed: %v", err)
		}
	}
}

func BenchmarkJobRenderBuildKit(b *testing.B) {
	o := testBuildKitOptions(v1.ImageBuildSpec{
		Source:      v1.ImageBuildSource{Git: gitSource("svc", "svc/Dockerfile")},
		Destination: dest("v1", "latest"),
	})
	o.Config.RegistryMirrors = map[string]string{
		"docker.io": "mirror.example.com/docker.io",
		"ghcr.io":   "mirror.example.com/ghcr.io",
	}
	b.ReportAllocs()
	for b.Loop() {
		job, err := Job(o)
		if err != nil || job == nil {
			b.Fatalf("Job() failed: %v", err)
		}
	}
}

func BenchmarkMergeDockerConfigJSON(b *testing.B) {
	push := []byte(`{"auths":{"harbor.example.com":{"auth":"cHVzaA=="}},"credHelpers":{"gcr.io":"gcr"}}`)
	pull1 := []byte(`{"auths":{"ghcr.io":{"auth":"cHVsbDE="},"harbor.example.com":{"auth":"b2xk"}}}`)
	pull2 := []byte(`{"auths":{"nvcr.io":{"auth":"cHVsbDI="}}}`)
	b.ReportAllocs()
	for b.Loop() {
		out, err := MergeDockerConfigJSON(push, pull1, pull2)
		if err != nil || len(out) == 0 {
			b.Fatalf("MergeDockerConfigJSON() failed: %v", err)
		}
	}
}
