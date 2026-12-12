// Package metrics registers Prometheus metrics exported by imgbuild controllers.
package metrics

import (
	"time"

	"github.com/prometheus/client_golang/prometheus"
	ctrlmetrics "sigs.k8s.io/controller-runtime/pkg/metrics"
)

const labelPhase = "phase"

var (
	buildsTotal = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name: "imgbuild_builds_total",
			Help: "Total number of terminal ImageBuild executions partitioned by phase and reason.",
		},
		[]string{labelPhase, "reason"},
	)

	buildDurationSeconds = prometheus.NewHistogramVec(
		prometheus.HistogramOpts{
			Name:    "imgbuild_build_duration_seconds",
			Help:    "End-to-end duration of completed ImageBuilds in seconds.",
			Buckets: []float64{5, 15, 30, 60, 180, 300, 600, 1800, 3600},
		},
		[]string{labelPhase},
	)

	stageDurationSeconds = prometheus.NewHistogramVec(
		prometheus.HistogramOpts{
			Name:    "imgbuild_stage_duration_seconds",
			Help:    "Per-container stage duration (clone, build, push, index) in seconds.",
			Buckets: []float64{1, 5, 15, 30, 60, 180, 300, 600, 1800},
		},
		[]string{"stage"},
	)

	activeBuilds = prometheus.NewGaugeVec(
		prometheus.GaugeOpts{
			Name: "imgbuild_active_builds",
			Help: "Current number of active ImageBuilds by phase (Pending, Running, Queued).",
		},
		[]string{labelPhase},
	)
)

func init() {
	ctrlmetrics.Registry.MustRegister(
		buildsTotal,
		buildDurationSeconds,
		stageDurationSeconds,
		activeBuilds,
	)
}

// ObserveBuildCompleted records a terminal ImageBuild transition and its duration.
func ObserveBuildCompleted(phase, reason string, duration time.Duration) {
	if phase == "" {
		return
	}
	if reason == "" {
		reason = "Unknown"
	}
	buildsTotal.WithLabelValues(phase, reason).Inc()
	if duration > 0 {
		buildDurationSeconds.WithLabelValues(phase).Observe(duration.Seconds())
	}
}

// ObserveStageDuration records the execution duration of a build container stage.
func ObserveStageDuration(stage string, duration time.Duration) {
	if stage == "" || duration <= 0 {
		return
	}
	stageDurationSeconds.WithLabelValues(stage).Observe(duration.Seconds())
}

// SetActiveBuilds updates the active build gauge for the given phase.
func SetActiveBuilds(phase string, count int) {
	if phase == "" {
		return
	}
	if count < 0 {
		count = 0
	}
	activeBuilds.WithLabelValues(phase).Set(float64(count))
}
