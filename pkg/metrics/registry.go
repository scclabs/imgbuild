// Package metrics registers Prometheus metrics exported by imgbuild controllers.
package metrics

import (
	"time"

	"github.com/prometheus/client_golang/prometheus"
	ctrlmetrics "sigs.k8s.io/controller-runtime/pkg/metrics"
)

var (
	registryRobotExpiryTimestamp = prometheus.NewGaugeVec(
		prometheus.GaugeOpts{
			Name: "imgbuild_registry_robot_expiry_timestamp_seconds",
			Help: "Unix timestamp in seconds when a managed Harbor robot credential expires.",
		},
		[]string{"namespace", "secret"},
	)

	registryRotationFailures = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name: "imgbuild_registry_rotation_failures_total",
			Help: "Total number of failures while provisioning, rotating, or retiring Harbor robot credentials.",
		},
		[]string{"namespace", "secret"},
	)
)

func init() {
	ctrlmetrics.Registry.MustRegister(
		registryRobotExpiryTimestamp,
		registryRotationFailures,
	)
}

// ObserveRegistryRobotExpiryAt records the exact Unix expiration timestamp for a managed robot Secret.
func ObserveRegistryRobotExpiryAt(namespace, secret string, expiry time.Time) {
	if expiry.IsZero() {
		return
	}
	registryRobotExpiryTimestamp.WithLabelValues(namespace, secret).Set(float64(expiry.UTC().Unix()))
}

// DeleteRegistryRobotMetrics removes robot expiry and rotation failure series for a Secret.
func DeleteRegistryRobotMetrics(namespace, secret string) {
	registryRobotExpiryTimestamp.DeleteLabelValues(namespace, secret)
	registryRotationFailures.DeleteLabelValues(namespace, secret)
}

// IncRegistryRotationFailure increments the rotation failure counter for a managed registry Secret.
func IncRegistryRotationFailure(namespace, secret string) {
	registryRotationFailures.WithLabelValues(namespace, secret).Inc()
}
