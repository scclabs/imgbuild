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

package main

import (
	"crypto/tls"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"strings"
	"time"

	// Import all Kubernetes client auth plugins (e.g. Azure, GCP, OIDC, etc.)
	// to ensure that exec-entrypoint and run can make use of them.
	_ "k8s.io/client-go/plugin/pkg/client/auth"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	"sigs.k8s.io/controller-runtime/pkg/metrics/filters"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	imgbuildv1alpha1 "github.com/scclabs/imgbuild/api/v1alpha1"
	"github.com/scclabs/imgbuild/internal/controller"
	"github.com/scclabs/imgbuild/pkg/harbor"
	"github.com/scclabs/imgbuild/pkg/imagebuild"
	"github.com/scclabs/imgbuild/pkg/netguard"
	// +kubebuilder:scaffold:imports
)

var (
	scheme   = runtime.NewScheme()
	setupLog = ctrl.Log.WithName("setup")
)

func init() {
	utilruntime.Must(clientgoscheme.AddToScheme(scheme))

	utilruntime.Must(imgbuildv1alpha1.AddToScheme(scheme))
	// +kubebuilder:scaffold:scheme
}

// stringList is a flag that can be repeated.
type stringList []string

func (l *stringList) String() string { return strings.Join(*l, ",") }

func (l *stringList) Set(v string) error {
	*l = append(*l, v)
	return nil
}

// managerFlags are the flags of the manager that configure the builds.
type managerFlags struct {
	executorImage, runtimeClassName, registry, repositoryPrefix string
	registryInsecure                                            bool
	registryMirrors, allowedHosts, allowedCIDRs, nodeSelector   stringList
	tolerations                                                 string
	cpuRequest, memoryRequest, cpuLimit, memoryLimit, storage   string
	customCAConfigMap                                           string
	httpProxy, httpsProxy, noProxy                              string
	allowedBaseImagePrefixes                                    stringList
	jobTTL                                                      time.Duration
	succeededJobTTL                                             time.Duration
	completedBuildTTL                                           time.Duration
	maxConcurrentBuilds                                         int
	maxConcurrentBuildsPerNamespace                             int
	maxBuildTimeout                                             time.Duration
	maxBuildCPULimit, maxBuildMemoryLimit, maxBuildStorageLimit string
	cacheClaimName                                              string
	cacheMaxBytes                                               int64
	networkPolicy                                               bool
	deniedCIDRs                                                 stringList
	allowedNamespaces                                           stringList
	maxConcurrentReconciles                                     int
	shardIndex                                                  int
	shardTotal                                                  int
	qps                                                         float64
	burst                                                       int
	enableRegistryController                                    bool
	harborURL                                                   string
	harborCAFile                                                string
	harborInsecure                                              bool
	harborAllowInsecureHTTP                                     bool
	harborClusterName                                           string
	harborProjectPrefix                                         string
	harborPublicProject                                         string
	harborStorageQuotaBytes                                     int64
	harborRobotTTL                                              time.Duration
	harborRotationGracePeriod                                   time.Duration
	harborRotationThreshold                                     float64
	registryAutoProvisionSelector                               string
	registryAutoProvisionPushSecret                             string
	registryReservedNamespaces                                  stringList
	registryReservedProjects                                    stringList
	registryAllowSameNamespacePush                              bool
}

func bindManagerFlags(fs *flag.FlagSet, f *managerFlags) {
	fs.StringVar(&f.executorImage, "executor-image", imagebuild.DefaultExecutorImage,
		"The imgbuild-executor image, with its tag, that clones, builds and pushes.")
	fs.StringVar(&f.runtimeClassName, "runtime-class-name", "",
		"Optional Pod RuntimeClassName for build Pods (e.g. gvisor or kata).")
	fs.StringVar(&f.registry, "registry", "",
		"The registry, as a domain with an optional path, the builds push to. Builds fail without it.")
	fs.StringVar(&f.repositoryPrefix, "default-repository-prefix", "",
		"Optional prefix prepended to the namespace in the default repository path "+
			"<registry>/<prefix><namespace>/<repository>.")
	fs.BoolVar(&f.registryInsecure, "registry-insecure", false,
		"Reach the --registry host over plain HTTP or unverified TLS. Other registries always use verified TLS.")
	fs.Var(&f.registryMirrors, "registry-mirror",
		"A registry mirror for the pulls of the builds, as <registry>=<mirror>, "+
			"e.g. docker.io=mirror.example.com/docker.io. Can be repeated.")
	fs.Var(&f.allowedHosts, "allowed-host",
		"A host builds may reach at a private address, besides the registry and mirrors. Can be repeated.")
	fs.Var(&f.allowedCIDRs, "allowed-cidr", "An address range builds may always reach. Can be repeated.")
	fs.Var(&f.nodeSelector, "build-node-selector",
		"A node label, as <key>=<value>, build pods must run on. Can be repeated.")
	fs.StringVar(&f.tolerations, "build-tolerations", "", "The tolerations of the build pods, as a JSON list.")
	fs.StringVar(&f.cpuRequest, "build-cpu-request", "100m", "The CPU request of the build container.")
	fs.StringVar(&f.memoryRequest, "build-memory-request", "256Mi", "The memory request of the build container.")
	fs.StringVar(&f.cpuLimit, "build-cpu-limit", "4", "The CPU limit of the build container. Empty for none.")
	fs.StringVar(&f.memoryLimit, "build-memory-limit", "4Gi", "The memory limit of the build container. Empty for none.")
	fs.StringVar(&f.storage, "build-storage-limit", "10Gi",
		"The size limit of each scratch volume of a build pod (source, root file system, OCI layout). Empty for none.")
	fs.StringVar(&f.customCAConfigMap, "custom-ca-configmap", "",
		"Optional ConfigMap in each <ns>-build holding ca-certificates.crt mounted read-only into build pods.")
	fs.StringVar(&f.httpProxy, "http-proxy", "", "Optional HTTP proxy URL for builds.")
	fs.StringVar(&f.httpsProxy, "https-proxy", "", "Optional HTTPS proxy URL for builds.")
	fs.StringVar(&f.noProxy, "no-proxy", "", "Optional comma-separated NO_PROXY list for builds.")
	fs.Var(&f.allowedBaseImagePrefixes, "allowed-base-image-prefix",
		"Allowed FROM base image prefix (e.g. harbor.example.com/base/). Can be repeated.")
	fs.DurationVar(&f.jobTTL, "job-ttl", imagebuild.DefaultJobTTL,
		"How long a failed build Job is kept for logs. Successful Jobs are deleted right away unless --succeeded-job-ttl>0.")
	fs.DurationVar(&f.succeededJobTTL, "succeeded-job-ttl", 0,
		"How long a successful build Job is retained for logs before deletion (0 deletes immediately).")
	fs.DurationVar(&f.completedBuildTTL, "completed-build-ttl", 0,
		"Default TTL after which terminal ImageBuild CRs are deleted (0 disables automatic CR deletion).")
	fs.IntVar(&f.maxConcurrentBuilds, "max-concurrent-builds", 0,
		"Maximum cluster-wide concurrent active builds (0 disables limiting).")
	fs.IntVar(&f.maxConcurrentBuildsPerNamespace, "max-concurrent-builds-per-namespace", 0,
		"Maximum concurrent active builds per source namespace (0 disables limiting).")
	fs.DurationVar(&f.maxBuildTimeout, "max-build-timeout", imagebuild.DefaultMaxBuildTimeout,
		"Upper bound for per-build spec.timeout overrides.")
	fs.StringVar(&f.maxBuildCPULimit, "max-build-cpu-limit", "",
		"Optional upper bound for per-build spec.resources CPU requests/limits.")
	fs.StringVar(&f.maxBuildMemoryLimit, "max-build-memory-limit", "",
		"Optional upper bound for per-build spec.resources memory requests/limits.")
	fs.StringVar(&f.maxBuildStorageLimit, "max-build-storage-limit", "",
		"Optional upper bound for per-build spec.storageLimit overrides.")
	fs.StringVar(&f.cacheClaimName, "build-cache-claim-name", "",
		"Optional PersistentVolumeClaim, in each build namespace, that caches base image layers across builds.")
	fs.Int64Var(&f.cacheMaxBytes, "build-cache-max-bytes", 0,
		"Optional byte cap for LRU eviction in --build-cache-claim-name (0 disables eviction).")
	fs.BoolVar(&f.networkPolicy, "build-network-policy", false,
		"Create a NetworkPolicy in every build namespace that denies ingress and egress to --build-denied-cidr.")
	fs.Var(&f.deniedCIDRs, "build-denied-cidr",
		"An egress range the build NetworkPolicy denies. Can be repeated. Defaults to "+
			strings.Join(controller.DefaultDeniedCIDRs, ",")+".")
	fs.Var(&f.allowedNamespaces, "build-allowed-namespace",
		"A cluster namespace whose pods the build NetworkPolicy allows egress to "+
			"(for example an in-cluster registry). Can be repeated.")
	fs.IntVar(&f.maxConcurrentReconciles, "max-concurrent-reconciles", controller.DefaultMaxConcurrentReconciles,
		"Maximum number of concurrent ImageBuild reconciles.")
	fs.IntVar(&f.shardIndex, "shard-index", 0,
		"Zero-based shard index when horizontally partitioning reconciliation across replicas.")
	fs.IntVar(&f.shardTotal, "shard-total", 0,
		"Total number of horizontal shards (<=1 disables sharding).")
	fs.Float64Var(&f.qps, "kube-api-qps", 200, "The queries per second to the Kubernetes API.")
	fs.IntVar(&f.burst, "kube-api-burst", 400, "The burst of queries to the Kubernetes API.")

	fs.BoolVar(&f.enableRegistryController, "enable-registry-controller", false,
		"Enable the ImageRegistry controller and optional namespace auto-provisioning.")
	fs.StringVar(&f.harborURL, "harbor-url", "",
		"Harbor base URL (e.g. https://harbor.example.com). Required when --enable-registry-controller=true.")
	fs.StringVar(&f.harborCAFile, "harbor-ca-file", "",
		"Optional PEM CA certificate bundle path for verifying Harbor API TLS certificates.")
	fs.BoolVar(&f.harborInsecure, "harbor-insecure", false,
		"Skip TLS certificate verification for Harbor API calls.")
	fs.BoolVar(&f.harborAllowInsecureHTTP, "harbor-allow-insecure-http", false,
		"Permit plain http:// Harbor URLs (intended for local tests only).")
	fs.StringVar(&f.harborClusterName, "harbor-cluster-name", "",
		"Cluster identifier recorded in Harbor project ownership labels and robot names.")
	fs.StringVar(&f.harborProjectPrefix, "harbor-project-prefix", harbor.DefaultProjectPrefix,
		"Optional prefix prepended to namespace names when deriving Harbor project names.")
	fs.StringVar(&f.harborPublicProject, "harbor-public-project", harbor.DefaultPublicProject,
		"Shared public Harbor project granted pull access to managed pull robots.")
	fs.Int64Var(&f.harborStorageQuotaBytes, "harbor-storage-quota-bytes", 0,
		"Default Harbor project storage quota in bytes (-1 for unlimited, 0 for Harbor default).")
	fs.DurationVar(&f.harborRobotTTL, "harbor-robot-ttl", harbor.DefaultRobotTTL,
		"Lifetime of provisioned Harbor robot accounts.")
	fs.DurationVar(&f.harborRotationGracePeriod, "harbor-rotation-grace-period", harbor.DefaultRotationGracePeriod,
		"Grace period before retiring the previous Harbor robot slot after rotation.")
	fs.Float64Var(&f.harborRotationThreshold, "harbor-rotation-threshold", harbor.DefaultRotationThreshold,
		"Remaining TTL fraction that triggers proactive Harbor robot rotation.")
	fs.StringVar(&f.registryAutoProvisionSelector, "registry-auto-provision-selector", "",
		"Optional label selector for namespaces to auto-provision ImageRegistry/default "+
			"(e.g. team.example.com/registry=enabled).")
	fs.StringVar(&f.registryAutoProvisionPushSecret, "registry-auto-provision-push-secret",
		string(imgbuildv1alpha1.PushSecretBuildNamespace),
		"Default spec.pushSecret mode for auto-provisioned ImageRegistry resources (BuildNamespace, SameNamespace, None).")
	fs.Var(&f.registryReservedNamespaces, "registry-reserved-namespace",
		"Additional namespace reserved from ImageRegistry provisioning. Can be repeated.")
	fs.Var(&f.registryReservedProjects, "registry-reserved-project",
		"Additional Harbor project name reserved from ImageRegistry provisioning. Can be repeated.")
	fs.BoolVar(&f.registryAllowSameNamespacePush, "registry-allow-same-namespace-push", false,
		"Permit spec.pushSecret=SameNamespace to write the push Secret into tenant namespaces.")
}

func parseAutoProvisionPushSecret(raw string, allowSameNamespacePush bool) (imgbuildv1alpha1.PushSecretMode, error) {
	switch mode := imgbuildv1alpha1.PushSecretMode(strings.TrimSpace(raw)); mode {
	case "", imgbuildv1alpha1.PushSecretBuildNamespace:
		return imgbuildv1alpha1.PushSecretBuildNamespace, nil
	case imgbuildv1alpha1.PushSecretNone:
		return imgbuildv1alpha1.PushSecretNone, nil
	case imgbuildv1alpha1.PushSecretSameNamespace:
		if !allowSameNamespacePush {
			return "", fmt.Errorf(
				"--registry-auto-provision-push-secret=SameNamespace requires --registry-allow-same-namespace-push=true",
			)
		}
		return imgbuildv1alpha1.PushSecretSameNamespace, nil
	default:
		return "", fmt.Errorf(
			"--registry-auto-provision-push-secret=%q must be one of BuildNamespace, SameNamespace, None",
			raw,
		)
	}
}

func parseQuantity(flagName, v string) (resource.Quantity, error) {
	if strings.TrimSpace(v) == "" {
		return resource.Quantity{}, nil
	}
	q, err := resource.ParseQuantity(v)
	if err != nil {
		return q, fmt.Errorf("--%s: %w", flagName, err)
	}
	return q, nil
}

// buildConfig turns the flags into the build configuration.
func (f *managerFlags) buildConfig() (imagebuild.Config, error) {
	c := imagebuild.Config{
		ExecutorImage:                   f.executorImage,
		RuntimeClassName:                f.runtimeClassName,
		Registry:                        f.registry,
		RepositoryPrefix:                f.repositoryPrefix,
		RegistryInsecure:                f.registryInsecure,
		RegistryMirrors:                 map[string]string{},
		AllowedHosts:                    f.allowedHosts,
		AllowedCIDRs:                    f.allowedCIDRs,
		CustomCAConfigMapName:           f.customCAConfigMap,
		HTTPProxy:                       f.httpProxy,
		HTTPSProxy:                      f.httpsProxy,
		NoProxy:                         f.noProxy,
		AllowedBaseImagePrefixes:        f.allowedBaseImagePrefixes,
		JobTTL:                          f.jobTTL,
		SucceededJobTTL:                 f.succeededJobTTL,
		CompletedBuildTTL:               f.completedBuildTTL,
		MaxConcurrentBuilds:             f.maxConcurrentBuilds,
		MaxConcurrentBuildsPerNamespace: f.maxConcurrentBuildsPerNamespace,
		MaxBuildTimeout:                 f.maxBuildTimeout,
		CacheClaimName:                  f.cacheClaimName,
		CacheMaxBytes:                   f.cacheMaxBytes,
		Resources: corev1.ResourceRequirements{
			Requests: corev1.ResourceList{},
			Limits:   corev1.ResourceList{},
		},
	}
	for _, m := range f.registryMirrors {
		host, mirror, ok := strings.Cut(m, "=")
		if !ok {
			return c, fmt.Errorf("--registry-mirror %q is not <registry>=<mirror>", m)
		}
		c.RegistryMirrors[host] = mirror
	}
	for _, kv := range f.nodeSelector {
		k, v, ok := strings.Cut(kv, "=")
		if !ok {
			return c, fmt.Errorf("--build-node-selector %q is not <key>=<value>", kv)
		}
		if c.NodeSelector == nil {
			c.NodeSelector = map[string]string{}
		}
		c.NodeSelector[k] = v
	}
	if strings.TrimSpace(f.tolerations) != "" {
		if err := json.Unmarshal([]byte(f.tolerations), &c.Tolerations); err != nil {
			return c, fmt.Errorf("--build-tolerations: %w", err)
		}
	}
	for _, q := range []struct {
		flag, value string
		list        corev1.ResourceList
		name        corev1.ResourceName
	}{
		{"build-cpu-request", f.cpuRequest, c.Resources.Requests, corev1.ResourceCPU},
		{"build-memory-request", f.memoryRequest, c.Resources.Requests, corev1.ResourceMemory},
		{"build-cpu-limit", f.cpuLimit, c.Resources.Limits, corev1.ResourceCPU},
		{"build-memory-limit", f.memoryLimit, c.Resources.Limits, corev1.ResourceMemory},
	} {
		v, err := parseQuantity(q.flag, q.value)
		if err != nil {
			return c, err
		}
		if !v.IsZero() {
			q.list[q.name] = v
		}
	}
	storage, err := parseQuantity("build-storage-limit", f.storage)
	if err != nil {
		return c, err
	}
	c.StorageLimit = storage
	if c.MaxBuildCPULimit, err = parseQuantity("max-build-cpu-limit", f.maxBuildCPULimit); err != nil {
		return c, err
	}
	if c.MaxBuildMemoryLimit, err = parseQuantity("max-build-memory-limit", f.maxBuildMemoryLimit); err != nil {
		return c, err
	}
	if c.MaxBuildStorageLimit, err = parseQuantity("max-build-storage-limit", f.maxBuildStorageLimit); err != nil {
		return c, err
	}
	return c, c.Validate()
}

// nolint:gocyclo
func main() {
	var metricsAddr string
	var metricsCertPath, metricsCertName, metricsCertKey string
	var enableLeaderElection bool
	var probeAddr string
	var secureMetrics bool
	var enableHTTP2 bool
	var tlsOpts []func(*tls.Config)
	var mf managerFlags
	flag.StringVar(&metricsAddr, "metrics-bind-address", "0", "The address the metrics endpoint binds to. "+
		"Use :8443 for HTTPS or :8080 for HTTP, or leave as 0 to disable the metrics service.")
	flag.StringVar(&probeAddr, "health-probe-bind-address", ":8081", "The address the probe endpoint binds to.")
	flag.BoolVar(&enableLeaderElection, "leader-elect", false,
		"Enable leader election for controller manager. "+
			"Enabling this will ensure there is only one active controller manager.")
	flag.BoolVar(&secureMetrics, "metrics-secure", true,
		"If set, the metrics endpoint is served securely via HTTPS. Use --metrics-secure=false to use HTTP instead.")
	flag.StringVar(&metricsCertPath, "metrics-cert-path", "",
		"The directory that contains the metrics server certificate.")
	flag.StringVar(&metricsCertName, "metrics-cert-name", "tls.crt", "The name of the metrics server certificate file.")
	flag.StringVar(&metricsCertKey, "metrics-cert-key", "tls.key", "The name of the metrics server key file.")
	flag.BoolVar(&enableHTTP2, "enable-http2", false, "If set, HTTP/2 will be enabled for the metrics server")
	bindManagerFlags(flag.CommandLine, &mf)
	opts := zap.Options{
		Development: true,
	}
	opts.BindFlags(flag.CommandLine)
	flag.Parse()

	ctrl.SetLogger(zap.New(zap.UseFlagOptions(&opts)))

	buildConfig, err := mf.buildConfig()
	if err != nil {
		setupLog.Error(err, "Invalid build configuration")
		os.Exit(1)
	}
	var netpol *controller.NetworkPolicyConfig
	if mf.networkPolicy {
		denied := []string(mf.deniedCIDRs)
		if len(denied) == 0 {
			denied = controller.DefaultDeniedCIDRs
		}
		if _, err := netguard.ParseCIDRs(denied); err != nil {
			setupLog.Error(err, "Invalid flag", "flag", "build-denied-cidr")
			os.Exit(1)
		}
		netpol = &controller.NetworkPolicyConfig{
			DeniedCIDRs:       denied,
			AllowedNamespaces: []string(mf.allowedNamespaces),
		}
		if err := netpol.Validate(); err != nil {
			setupLog.Error(err, "Invalid build network policy configuration")
			os.Exit(1)
		}
	}
	if mf.shardTotal < 0 || (mf.shardTotal > 1 && (mf.shardIndex < 0 || mf.shardIndex >= mf.shardTotal)) {
		setupLog.Error(
			fmt.Errorf("invalid shard configuration index=%d total=%d", mf.shardIndex, mf.shardTotal),
			"Invalid flag",
		)
		os.Exit(1)
	}

	// if the enable-http2 flag is false (the default), http/2 should be disabled
	// due to its vulnerabilities. More specifically, disabling http/2 will
	// prevent from being vulnerable to the HTTP/2 Stream Cancellation and
	// Rapid Reset CVEs. For more information see:
	// - https://github.com/advisories/GHSA-qppj-fm5r-hxr3
	// - https://github.com/advisories/GHSA-4374-p667-p6c8
	disableHTTP2 := func(c *tls.Config) {
		setupLog.Info("Disabling HTTP/2")
		c.NextProtos = []string{"http/1.1"}
	}

	if !enableHTTP2 {
		tlsOpts = append(tlsOpts, disableHTTP2)
	}

	// The Metrics options configure the metrics server.
	// More info:
	// - https://pkg.go.dev/sigs.k8s.io/controller-runtime@v0.25.0/pkg/metrics/server
	// - https://book.kubebuilder.io/reference/metrics.html
	metricsServerOptions := metricsserver.Options{
		BindAddress:   metricsAddr,
		SecureServing: secureMetrics,
		TLSOpts:       tlsOpts,
	}

	if secureMetrics {
		// FilterProvider is used to protect the metrics endpoint with authn/authz.
		// These configurations ensure that only authorized users and service accounts
		// can access the metrics endpoint. More info:
		// https://pkg.go.dev/sigs.k8s.io/controller-runtime@v0.25.0/pkg/metrics/filters#WithAuthenticationAndAuthorization
		metricsServerOptions.FilterProvider = filters.WithAuthenticationAndAuthorization
	}

	// If the certificate is not specified, controller-runtime will automatically
	// generate self-signed certificates for the metrics server. While convenient for development and testing,
	// this setup is not recommended for production.
	//
	if len(metricsCertPath) > 0 {
		setupLog.Info("Initializing metrics certificate watcher using provided certificates",
			"metrics-cert-path", metricsCertPath, "metrics-cert-name", metricsCertName, "metrics-cert-key", metricsCertKey)

		metricsServerOptions.CertDir = metricsCertPath
		metricsServerOptions.CertName = metricsCertName
		metricsServerOptions.KeyName = metricsCertKey
	}

	restCfg := ctrl.GetConfigOrDie()
	restCfg.QPS = float32(mf.qps)
	restCfg.Burst = mf.burst

	mgr, err := ctrl.NewManager(restCfg, ctrl.Options{
		Scheme:                 scheme,
		Cache:                  controller.CacheOptions(),
		Metrics:                metricsServerOptions,
		HealthProbeBindAddress: probeAddr,
		LeaderElection:         enableLeaderElection,
		LeaderElectionID:       "imgbuild.scclabs.dev",
		// LeaderElectionReleaseOnCancel defines if the leader should step down voluntarily
		// when the Manager ends. This requires the binary to immediately end when the
		// Manager is stopped, otherwise, this setting is unsafe. Setting this significantly
		// speeds up voluntary leader transitions as the new leader don't have to wait
		// LeaseDuration time first.
		//
		// In the default scaffold provided, the program ends immediately after
		// the manager stops, so would be fine to enable this option. However,
		// if you are doing or is intended to do any operation such as perform cleanups
		// after the manager stops then its usage might be unsafe.
		// LeaderElectionReleaseOnCancel: true,
	})
	if err != nil {
		setupLog.Error(err, "Failed to start manager")
		os.Exit(1)
	}

	// Every write of the build controllers goes through the strict build guard,
	// so they can only change build namespaces and ImageBuilds.
	operatorNS := os.Getenv("POD_NAMESPACE")
	guarded := controller.NewGuardedClient(mgr.GetClient(), operatorNS)
	if err := (&controller.ImageBuildReconciler{
		Client:                  guarded,
		APIReader:               mgr.GetAPIReader(),
		Recorder:                mgr.GetEventRecorder("imgbuild"),
		Config:                  buildConfig,
		NetworkPolicy:           netpol,
		MaxConcurrentReconciles: mf.maxConcurrentReconciles,
		ShardIndex:              mf.shardIndex,
		ShardTotal:              mf.shardTotal,
	}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "Failed to create controller", "controller", "imgbuild")
		os.Exit(1)
	}
	if err := (&controller.BuildNamespaceGCReconciler{
		Client:     guarded,
		APIReader:  mgr.GetAPIReader(),
		ShardIndex: mf.shardIndex,
		ShardTotal: mf.shardTotal,
	}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "Failed to create controller", "controller", "imgbuild-namespace-gc")
		os.Exit(1)
	}
	if err := (&controller.ImageBuildTemplateReconciler{
		Client:     guarded,
		Scheme:     mgr.GetScheme(),
		Recorder:   mgr.GetEventRecorder("imgbuild-template"),
		ShardIndex: mf.shardIndex,
		ShardTotal: mf.shardTotal,
	}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "Failed to create controller", "controller", "imgbuild-template")
		os.Exit(1)
	}
	if mf.enableRegistryController {
		harborClient, err := harbor.NewClient(harbor.Config{
			URL:                 mf.harborURL,
			Username:            os.Getenv("HARBOR_USERNAME"),
			Password:            os.Getenv("HARBOR_PASSWORD"),
			Insecure:            mf.harborInsecure,
			AllowInsecureHTTP:   mf.harborAllowInsecureHTTP,
			CAFile:              mf.harborCAFile,
			ClusterName:         mf.harborClusterName,
			ProjectPrefix:       mf.harborProjectPrefix,
			PublicProject:       mf.harborPublicProject,
			StorageQuotaBytes:   mf.harborStorageQuotaBytes,
			RobotTTL:            mf.harborRobotTTL,
			RotationGracePeriod: mf.harborRotationGracePeriod,
			RotationThreshold:   mf.harborRotationThreshold,
		})
		if err != nil {
			setupLog.Error(err, "Invalid Harbor configuration")
			os.Exit(1)
		}
		var autoSel labels.Selector
		if sel := strings.TrimSpace(mf.registryAutoProvisionSelector); sel != "" {
			parsed, err := labels.Parse(sel)
			if err != nil {
				setupLog.Error(err, "Invalid flag", "flag", "registry-auto-provision-selector")
				os.Exit(1)
			}
			autoSel = parsed
		}
		autoPushMode, err := parseAutoProvisionPushSecret(
			mf.registryAutoProvisionPushSecret, mf.registryAllowSameNamespacePush,
		)
		if err != nil {
			setupLog.Error(err, "Invalid flag", "flag", "registry-auto-provision-push-secret")
			os.Exit(1)
		}
		registryGuarded := controller.NewRegistryGuardedClient(mgr.GetClient(), controller.RegistryGuardConfig{
			OperatorNamespace:      operatorNS,
			ReservedNamespaces:     []string(mf.registryReservedNamespaces),
			AllowSameNamespacePush: mf.registryAllowSameNamespacePush,
		})
		if err := (&controller.ImageRegistryReconciler{
			Client:                  registryGuarded,
			APIReader:               mgr.GetAPIReader(),
			Harbor:                  harborClient,
			Recorder:                mgr.GetEventRecorder("imageregistry"),
			NetworkPolicy:           netpol,
			OperatorNamespace:       operatorNS,
			ReservedNamespaces:      []string(mf.registryReservedNamespaces),
			ReservedProjects:        []string(mf.registryReservedProjects),
			AllowSameNamespacePush:  mf.registryAllowSameNamespacePush,
			MaxConcurrentReconciles: mf.maxConcurrentReconciles,
			ShardIndex:              mf.shardIndex,
			ShardTotal:              mf.shardTotal,
		}).SetupWithManager(mgr); err != nil {
			setupLog.Error(err, "Failed to create controller", "controller", "imageregistry")
			os.Exit(1)
		}
		if err := (&controller.RegistryAutoProvisionReconciler{
			Client:             registryGuarded,
			Selector:           autoSel,
			OperatorNamespace:  operatorNS,
			ReservedNamespaces: []string(mf.registryReservedNamespaces),
			DefaultPushSecret:  autoPushMode,
			ShardIndex:         mf.shardIndex,
			ShardTotal:         mf.shardTotal,
		}).SetupWithManager(mgr); err != nil {
			setupLog.Error(err, "Failed to create controller", "controller", "imageregistry-autoprovision")
			os.Exit(1)
		}
	}
	// +kubebuilder:scaffold:builder

	if err := mgr.AddHealthzCheck("healthz", healthz.Ping); err != nil {
		setupLog.Error(err, "Failed to set up health check")
		os.Exit(1)
	}
	if err := mgr.AddReadyzCheck("readyz", healthz.Ping); err != nil {
		setupLog.Error(err, "Failed to set up ready check")
		os.Exit(1)
	}

	setupLog.Info("Starting manager")
	if err := mgr.Start(ctrl.SetupSignalHandler()); err != nil {
		setupLog.Error(err, "Failed to run manager")
		os.Exit(1)
	}
}
