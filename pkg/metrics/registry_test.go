package metrics

import (
	"testing"
	"time"

	ctrlmetrics "sigs.k8s.io/controller-runtime/pkg/metrics"
)

func TestRegistryMetrics(t *testing.T) {
	exp := time.Date(2026, time.December, 12, 0, 0, 0, 0, time.UTC)
	ObserveRegistryRobotExpiryAt("team-a", "imgbuild-registry-pull", exp)
	IncRegistryRotationFailure("team-a", "imgbuild-registry-pull")
	IncRegistryRotationFailure("team-a", "imgbuild-registry-pull")

	families, err := ctrlmetrics.Registry.Gather()
	if err != nil {
		t.Fatalf("Gather: %v", err)
	}
	var gotExpiry, gotFailures float64
	var foundExpiry, foundFailures bool
	for _, f := range families {
		switch f.GetName() {
		case "imgbuild_registry_robot_expiry_timestamp_seconds":
			for _, m := range f.GetMetric() {
				gotExpiry = m.GetGauge().GetValue()
				foundExpiry = true
			}
		case "imgbuild_registry_rotation_failures_total":
			for _, m := range f.GetMetric() {
				gotFailures = m.GetCounter().GetValue()
				foundFailures = true
			}
		}
	}
	if !foundExpiry || gotExpiry != float64(exp.Unix()) {
		t.Fatalf("expiry metric = (%v, %v), want (%v, true)", gotExpiry, foundExpiry, float64(exp.Unix()))
	}
	if !foundFailures || gotFailures != 2 {
		t.Fatalf("failures metric = (%v, %v), want (2, true)", gotFailures, foundFailures)
	}

	DeleteRegistryRobotMetrics("team-a", "imgbuild-registry-pull")
}
