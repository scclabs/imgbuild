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
	o.PullSecretNames = []string{"pull-a", "pull-b"}
	b.ReportAllocs()
	for b.Loop() {
		if _, err := Job(o); err != nil {
			b.Fatal(err)
		}
	}
}
