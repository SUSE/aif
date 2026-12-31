/*
Copyright 2025.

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
	"context"
	"crypto/tls"
	"flag"
	"net/http"
	"os"
	"strings"
	"time"

	// Import all Kubernetes client auth plugins (e.g. Azure, GCP, OIDC, etc.)
	// to ensure that exec-entrypoint and run can make use of them.
	_ "k8s.io/client-go/plugin/pkg/client/auth"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	ctrlmetrics "sigs.k8s.io/controller-runtime/pkg/metrics"
	"sigs.k8s.io/controller-runtime/pkg/metrics/filters"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
	"sigs.k8s.io/controller-runtime/pkg/webhook"

	aiplatformv1alpha1 "github.com/SUSE/aif-operator/api/v1alpha1"
	"github.com/SUSE/aif-operator/internal/aggregation"
	"github.com/SUSE/aif-operator/internal/api"
	"github.com/SUSE/aif-operator/internal/config"
	aiworkloadctrl "github.com/SUSE/aif-operator/internal/controller/aiworkload"
	aiextensionctrl "github.com/SUSE/aif-operator/internal/controller/installaiextension"
	settingsctrl "github.com/SUSE/aif-operator/internal/controller/settings"
	"github.com/SUSE/aif-operator/internal/infra/helm"
	"github.com/SUSE/aif-operator/internal/infra/rancher"
	"github.com/SUSE/aif-operator/internal/metrics"
	// +kubebuilder:scaffold:imports
)

// version and commit are set at build time via -ldflags.
var (
	version = "unknown"
	commit  = "unknown"
)

var (
	scheme   = runtime.NewScheme()
	setupLog = ctrl.Log.WithName("setup")
)

// The two halves of the operator's shutdown, which share the Pod's
// terminationGracePeriodSeconds. Their sum has to fit inside it, or the kubelet
// SIGKILLs the process partway through — see TestShutdownFitsInTheGracePeriod.
const (
	// managerGracefulShutdownTimeout is how long in-flight reconciles get to
	// wind down after SIGTERM.
	//
	// The controller-runtime default, kept rather than trimmed to make room for
	// the lease release: the Pod's grace period was widened instead. Trimming
	// it would have been the cheaper change and the wrong one, because this is
	// the only bound on an uninstall — action.Uninstall.Run takes no context,
	// so nothing else can stop it — and a kill partway through leaves the
	// release stuck in `uninstalling`, which is not one of the pending states
	// Helm's IsPending covers.
	//
	// It also has to outlast helm.ShutdownGrace, or a Helm write that overruns
	// is killed by the process exiting rather than cancelled cleanly.
	managerGracefulShutdownTimeout = 30 * time.Second

	// leaseReleaseBudget is what handing the leader lease back can cost.
	//
	// client-go's release() runs its lock Get and Update under a single context
	// bounded by RenewDeadline, so this is the number that decides how much of the grace
	// period the release can eat — and it eats the most exactly when the API
	// server is slow, which is also when the Pod is most likely being drained.
	//
	// Passed to the manager as RenewDeadline rather than left at the identical
	// default. Same value today, but agreeing by coincidence is not the same as
	// agreeing: as a bare constant it documented an assumption about
	// controller-runtime that nothing checked, and TestShutdownFitsInTheGracePeriod
	// would keep passing on a stale number after upstream changed its default.
	leaseReleaseBudget = 10 * time.Second

	// leaseDuration is how long a lease survives an operator that dies without
	// releasing it — a SIGKILL, an OOM, a node loss — and so how long the
	// extensions go unreconciled in that case.
	//
	// Set here only because leaseReleaseBudget is. client-go refuses a
	// RenewDeadline that is not shorter than the lease duration, and leaving
	// this one implicit would mean a future widening of the release budget
	// crashed the operator at startup instead of failing a test.
	leaseDuration = 15 * time.Second
)

// managerOptions is the manager's configuration, lifted out of main.
//
// Not for tidiness. Two of these fields are the shutdown behaviour the
// pending-release fix rests on, and neither of them fails visibly: flip
// LeaderElectionReleaseOnCancel back to false and the operator still works,
// just with every upgrade stalled for the lease expiry. Inside main() nothing
// could assert on them, because main() takes over the process. Out here they
// are an ordinary value a test can read.
func managerOptions(
	metrics metricsserver.Options,
	webhookServer webhook.Server,
	probeAddr string,
	enableLeaderElection bool,
) ctrl.Options {
	gracefulShutdownTimeout := managerGracefulShutdownTimeout
	renewDeadline := leaseReleaseBudget
	lease := leaseDuration

	return ctrl.Options{
		Scheme:                 scheme,
		Metrics:                metrics,
		WebhookServer:          webhookServer,
		HealthProbeBindAddress: probeAddr,
		LeaderElection:         enableLeaderElection,
		LeaderElectionID:       "77d8cb24.suse.com",
		Cache: cache.Options{
			ByObject: map[client.Object]cache.ByObject{
				// Watch secrets across all namespaces: settings controller needs
				// operatorNamespace secrets; aiworkload controller needs Helm
				// release secrets (owner=helm) from any target namespace.
				&corev1.Secret{}: {},
				// Restrict ConfigMap watch to the extension namespace — the namespaced
				// Role in cattle-ui-plugin-system grants watch; the ClusterRole does not.
				&corev1.ConfigMap{}: {
					Namespaces: map[string]cache.Config{
						config.GetExtensionNamespace(): {},
					},
				},
			},
		},
		// Hand the lease back on the way out instead of letting the incoming
		// operator wait out its ~15s expiry. That wait is dead time during every
		// operator upgrade: the surge Pod is running and healthy and doing
		// nothing, and any extension that needs reconciling sits untouched until
		// it starts.
		//
		// Safe here because nothing runs after the manager stops — main returns
		// straight into process exit, with no defers and no cleanup. The API
		// tunnel is not an exception: it is a manager runnable, stopped by the
		// same cancelled context alongside the drain, not after it.
		// controller-runtime orders the release after the drain — the
		// leader-election cancel is a defer in engageStopProcedure, so it runs
		// once the runnable groups have stopped. Ordered, not guaranteed: that
		// wait is itself bounded by GracefulShutdownTimeout, and when it expires
		// the release goes ahead with whatever is still in flight still in
		// flight. What keeps the ordering true in practice is the Helm grace
		// being well inside the drain, not this option; see helm.ShutdownGrace.
		//
		// Not free, though: the release is a live API call the manager blocks
		// on, so it has to be paid for out of the same grace period as the
		// drain. See managerGracefulShutdownTimeout.
		LeaderElectionReleaseOnCancel: true,
		GracefulShutdownTimeout:       &gracefulShutdownTimeout,
		// The other half of the shutdown budget, stated rather than inherited.
		// See leaseReleaseBudget.
		RenewDeadline: &renewDeadline,
		LeaseDuration: &lease,
	}
}

func init() {
	utilruntime.Must(clientgoscheme.AddToScheme(scheme))

	utilruntime.Must(aiplatformv1alpha1.AddToScheme(scheme))
	// +kubebuilder:scaffold:scheme
}

// nolint:gocyclo
func main() {
	var metricsAddr string
	var metricsCertPath, metricsCertName, metricsCertKey string
	var webhookCertPath, webhookCertName, webhookCertKey string
	var enableLeaderElection bool
	var probeAddr string
	var secureMetrics bool
	var enableHTTP2 bool
	var tlsOpts []func(*tls.Config)
	flag.StringVar(&metricsAddr, "metrics-bind-address", "0", "The address the metrics endpoint binds to. "+
		"Use :8443 for HTTPS or :8080 for HTTP, or leave as 0 to disable the metrics service.")
	flag.StringVar(&probeAddr, "health-probe-bind-address", ":8081", "The address the probe endpoint binds to.")
	flag.BoolVar(&enableLeaderElection, "leader-elect", false,
		"Enable leader election for controller manager. "+
			"Enabling this will ensure there is only one active controller manager.")
	flag.BoolVar(&secureMetrics, "metrics-secure", true,
		"If set, the metrics endpoint is served securely via HTTPS. Use --metrics-secure=false to use HTTP instead.")
	flag.StringVar(&webhookCertPath, "webhook-cert-path", "", "The directory that contains the webhook certificate.")
	flag.StringVar(&webhookCertName, "webhook-cert-name", "tls.crt", "The name of the webhook certificate file.")
	flag.StringVar(&webhookCertKey, "webhook-cert-key", "tls.key", "The name of the webhook key file.")
	flag.StringVar(&metricsCertPath, "metrics-cert-path", "",
		"The directory that contains the metrics server certificate.")
	flag.StringVar(&metricsCertName, "metrics-cert-name", "tls.crt", "The name of the metrics server certificate file.")
	flag.StringVar(&metricsCertKey, "metrics-cert-key", "tls.key", "The name of the metrics server key file.")
	flag.BoolVar(&enableHTTP2, "enable-http2", false,
		"If set, HTTP/2 will be enabled for the metrics and webhook servers")
	var deploymentReadinessTimeout time.Duration
	flag.DurationVar(&deploymentReadinessTimeout, "deployment-readiness-timeout",
		aiextensionctrl.DefaultReadinessTimeout,
		"Maximum time to wait for Helm-deployed extension pods to become ready.")
	var allowInsecureRegistryTLS bool
	flag.BoolVar(&allowInsecureRegistryTLS, "allow-insecure-registry-tls", false,
		"Allow InstallAIExtension resources to set spec.source.helm.tls.insecureSkipVerify, which disables "+
			"registry TLS certificate verification for the chart pull. Off by default; enable only for testing/eval.")
	var allowedRegistryHosts string
	flag.StringVar(&allowedRegistryHosts, "allowed-registry-hosts", "",
		"Comma-separated allowlist of registry hosts the operator may contact (and send credentials to) for "+
			"extension chart pulls, e.g. \"harbor.example.com,ghcr.io\". Empty (default) allows all hosts.")
	var factoryID string
	flag.StringVar(&factoryID, "factory-id", "",
		"Stable UUID identifying this AI Factory installation in the placement metric labels. Empty assigns "+
			"an identity once (seeded from the release namespace's Settings UID) and persists it in the extension "+
			"namespace. Set it to re-use a previously observed factory_id when restoring a backed-up installation. "+
			"A value different from the persisted identity is refused: delete that ConfigMap to deliberately "+
			"re-identify (which rekeys the metric's history).")
	opts := zap.Options{
		Development: true,
	}
	opts.BindFlags(flag.CommandLine)
	flag.Parse()

	ctrl.SetLogger(zap.New(zap.UseFlagOptions(&opts)))

	// if the enable-http2 flag is false (the default), http/2 should be disabled
	// due to its vulnerabilities. More specifically, disabling http/2 will
	// prevent from being vulnerable to the HTTP/2 Stream Cancellation and
	// Rapid Reset CVEs. For more information see:
	// - https://github.com/advisories/GHSA-qppj-fm5r-hxr3
	// - https://github.com/advisories/GHSA-4374-p667-p6c8
	disableHTTP2 := func(c *tls.Config) {
		setupLog.Info("disabling http/2")
		c.NextProtos = []string{"http/1.1"}
	}

	if !enableHTTP2 {
		tlsOpts = append(tlsOpts, disableHTTP2)
	}

	// Initial webhook TLS options
	webhookTLSOpts := tlsOpts
	webhookServerOptions := webhook.Options{
		TLSOpts: webhookTLSOpts,
	}

	if len(webhookCertPath) > 0 {
		setupLog.Info("Initializing webhook certificate watcher using provided certificates",
			"webhook-cert-path", webhookCertPath, "webhook-cert-name", webhookCertName, "webhook-cert-key", webhookCertKey)

		webhookServerOptions.CertDir = webhookCertPath
		webhookServerOptions.CertName = webhookCertName
		webhookServerOptions.KeyName = webhookCertKey
	}

	webhookServer := webhook.NewServer(webhookServerOptions)

	// Metrics endpoint is enabled in 'config/default/kustomization.yaml'. The Metrics options configure the server.
	// More info:
	// - https://pkg.go.dev/sigs.k8s.io/controller-runtime@v0.21.0/pkg/metrics/server
	// - https://book.kubebuilder.io/reference/metrics.html
	metricsServerOptions := metricsserver.Options{
		BindAddress:   metricsAddr,
		SecureServing: secureMetrics,
		TLSOpts:       tlsOpts,
	}

	if secureMetrics {
		// FilterProvider is used to protect the metrics endpoint with authn/authz.
		// These configurations ensure that only authorized users and service accounts
		// can access the metrics endpoint. The RBAC are configured in 'config/rbac/kustomization.yaml'. More info:
		// https://pkg.go.dev/sigs.k8s.io/controller-runtime@v0.21.0/pkg/metrics/filters#WithAuthenticationAndAuthorization
		metricsServerOptions.FilterProvider = filters.WithAuthenticationAndAuthorization
	}

	// If the certificate is not specified, controller-runtime will automatically
	// generate self-signed certificates for the metrics server. While convenient for development and testing,
	// this setup is not recommended for production.
	//
	// TODO(user): If you enable certManager, uncomment the following lines:
	// - [METRICS-WITH-CERTS] at config/default/kustomization.yaml to generate and use certificates
	// managed by cert-manager for the metrics server.
	// - [PROMETHEUS-WITH-CERTS] at config/prometheus/kustomization.yaml for TLS certification.
	if len(metricsCertPath) > 0 {
		setupLog.Info("Initializing metrics certificate watcher using provided certificates",
			"metrics-cert-path", metricsCertPath, "metrics-cert-name", metricsCertName, "metrics-cert-key", metricsCertKey)

		metricsServerOptions.CertDir = metricsCertPath
		metricsServerOptions.CertName = metricsCertName
		metricsServerOptions.KeyName = metricsCertKey
	}

	operatorNamespace := config.GetOperatorNamespace()

	restConfig := ctrl.GetConfigOrDie()
	// Bound how fast the operator can hit the API server. Left unset,
	// controller-runtime disables the client-side rate limiter (QPS=-1) and leans
	// entirely on server-side API Priority and Fairness; a finite QPS/Burst adds a
	// client-side brake so a busy reconcile loop — e.g. App/Helm workloads polling
	// pod readiness every 30s across many namespaces — cannot flood the apiserver.
	restConfig.QPS = 50
	restConfig.Burst = 100

	mgr, err := ctrl.NewManager(restConfig,
		managerOptions(metricsServerOptions, webhookServer, probeAddr, enableLeaderElection))
	if err != nil {
		setupLog.Error(err, "unable to start manager")
		os.Exit(1)
	}

	// The placement inventory is served from a read-only view of the manager's
	// shared AIWorkload informer (every replica serves identical scrapes; no
	// leader-gated writes, no delete-then-set windows), so it registers here —
	// before mgr.Start — on the same registry the authenticated :8443 server
	// serves. Identity resolution reads the API server directly: an informer
	// store that has not synced must never be mistaken for "nothing persisted".
	uncachedClient, err := client.New(restConfig, client.Options{Scheme: mgr.GetScheme()})
	if err != nil {
		setupLog.Error(err, "unable to construct the placement identity client")
		os.Exit(1)
	}
	resolver := metrics.NewFactoryIDResolver(uncachedClient, metrics.FactoryIDConfig{
		Namespace:          operatorNamespace,
		ExtensionNamespace: config.GetExtensionNamespace(),
		ExplicitID:         factoryID,
	})
	placementSourceCtx, cancelPlacementSource := context.WithTimeout(context.Background(), 30*time.Second)
	placementSource, err := metrics.NewInformerSource(placementSourceCtx, mgr.GetCache())
	cancelPlacementSource()
	if err != nil {
		// A metrics binding failure must not keep the operator from running:
		// controllers and the operator API proceed, the inventory is registered
		// by the next process start (and is loudly absent meanwhile — builds
		// without it show neither rows nor the cold_cache gauge).
		setupLog.Error(err, "continuing without the placement inventory: "+
			"binding aif_component_deployment_info to the manager cache failed")
	} else {
		ctrlmetrics.Registry.MustRegister(metrics.NewPlacementCollector(placementSource, resolver.FactoryID))
	}
	setupLog.Info("placement metric configured", "factory-id", factoryID)

	var allowedHosts []string
	for _, h := range strings.Split(allowedRegistryHosts, ",") {
		if h = strings.TrimSpace(h); h != "" {
			allowedHosts = append(allowedHosts, h)
		}
	}
	if len(allowedHosts) == 0 {
		setupLog.Info("WARNING: --allowed-registry-hosts is empty (allow-all): InstallAIExtension " +
			"chart pulls, including credentialed ones, are not restricted to specific registry hosts. " +
			"Set --allowed-registry-hosts / manager.allowedRegistryHosts to bound them.")
	}

	if err := (&aiextensionctrl.InstallAIExtensionReconciler{
		Client:                   mgr.GetClient(),
		Scheme:                   mgr.GetScheme(),
		ExtensionNamespace:       config.GetExtensionNamespace(),
		ReadinessTimeout:         deploymentReadinessTimeout,
		AllowInsecureRegistryTLS: allowInsecureRegistryTLS,
		AllowedRegistryHosts:     allowedHosts,
	}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", "InstallAIExtension")
		os.Exit(1)
	}

	if err := (&settingsctrl.SettingsReconciler{
		Client:            mgr.GetClient(),
		Scheme:            mgr.GetScheme(),
		OperatorNamespace: operatorNamespace,
	}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", "Settings")
		os.Exit(1)
	}
	if err := (&aiworkloadctrl.AIWorkloadReconciler{
		Client: mgr.GetClient(),
		// APIReader is wired by SetupWithManager (mgr.GetAPIReader()); see there.
		Scheme:            mgr.GetScheme(),
		OperatorNamespace: operatorNamespace,
		ChartFetcher:      rancher.NewGitChartFetcher(mgr.GetAPIReader()),
		Uninstaller:       helm.NewServiceAccountUninstaller(mgr.GetConfig()),
		Recorder:          mgr.GetEventRecorderFor("aiworkload-controller"),
	}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", "AIWorkload")
		os.Exit(1)
	}
	// +kubebuilder:scaffold:builder

	if err := mgr.AddHealthzCheck("healthz", healthz.Ping); err != nil {
		setupLog.Error(err, "unable to set up health check")
		os.Exit(1)
	}
	if err := mgr.AddReadyzCheck("readyz", healthz.Ping); err != nil {
		setupLog.Error(err, "unable to set up ready check")
		os.Exit(1)
	}

	// The operator API is served only over Rancher's APIService aggregation
	// tunnel; there is no listening port.
	// Every route is registered through the Authorizer, which is also the
	// handler served, so each request is checked with a SubjectAccessReview.
	authz := api.NewAuthorizer(mgr.GetClient(), api.DefaultRules(operatorNamespace))
	api.NewSettingsHandler(mgr.GetClient(), operatorNamespace).Register(authz)
	api.NewAIWorkloadHandler(mgr.GetClient()).WithAPIReader(mgr.GetAPIReader()).Register(authz)
	api.NewBlueprintHandler(mgr.GetClient()).Register(authz)
	api.NewVersionHandler(version, commit, os.Getenv("CHART_VERSION")).Register(authz)
	api.NewCatalogHandler(mgr.GetClient(), operatorNamespace).Register(authz)
	api.NewBlueprintCatalogHandler(mgr.GetClient()).Register(authz)
	api.NewCapabilitiesHandler().Register(authz)
	// The connection Secret is read from the environment, not a flag, so an
	// older operator image (helm upgrade --reuse-values) does not exit on an
	// unknown flag. It lives outside the operator namespace (cattle-system by
	// default): the Settings API resolves caller-supplied Secret refs in the
	// operator namespace and sends their values to caller-chosen URLs, so the
	// tunnel token must not be resolvable there.
	aggregationSecretName := config.GetAggregationSecretName()
	aggregationSecretNamespace := config.GetAggregationSecretNamespace()
	if aggregationSecretName != "" && aggregationSecretNamespace == operatorNamespace {
		setupLog.Info("WARNING: the aggregation Secret is in the operator namespace; validate-credentials "+
			"overrides can reference it. Set aggregation.secretNamespace to another namespace (default cattle-system)",
			"secret", aggregationSecretNamespace+"/"+aggregationSecretName)
	}
	if aggregationSecretName == "" {
		// Never fall back to a network listener: the handlers trust the
		// Impersonate-* headers, which is safe only behind Rancher's tunnel.
		setupLog.Error(nil, "operator API disabled: AGGREGATION_SECRET_NAME is empty "+
			"(chart value aggregation.enabled=false); the UI extension cannot reach the operator")
	} else {
		// The replica is ready only while its tunnel is connected, so a
		// rollout or `helm --wait` does not succeed with an unreachable API.
		// Liveness stays healthz.Ping: Rancher being down must not restart it.
		tunnel := &aggregation.Status{}
		if err := mgr.AddReadyzCheck("aggregation-tunnel", tunnel.Check); err != nil {
			setupLog.Error(err, "unable to set up the operator API ready check")
			os.Exit(1)
		}
		if err := mgr.Add(apiRunnable(mgr.GetClient(), aggregationSecretNamespace, aggregationSecretName,
			api.NewAggregatedHandler(authz), tunnel)); err != nil {
			setupLog.Error(err, "unable to set up the operator API")
			os.Exit(1)
		}
	}

	ctx := ctrl.SetupSignalHandler()

	setupLog.Info("starting manager")
	if err := mgr.Start(ctx); err != nil {
		setupLog.Error(err, "problem running manager")
		os.Exit(1)
	}
}

// everyReplica is a manager runnable that does not need leader election, so
// the manager starts it on every replica (and stops it on shutdown).
type everyReplica struct{ manager.RunnableFunc }

func (everyReplica) NeedLeaderElection() bool { return false }

// apiRunnable serves handler over Rancher's aggregation tunnel for the
// lifetime of the manager, reporting the tunnel state to status. It runs on
// every replica: they share the connection token and Rancher routes requests
// to any connected backend.
func apiRunnable(
	c client.Reader, namespace, secretName string, handler http.Handler, status *aggregation.Status,
) manager.Runnable {
	return everyReplica{RunnableFunc: func(ctx context.Context) error {
		setupLog.Info("serving operator API over Rancher aggregation", "secret", namespace+"/"+secretName)
		aggregation.Run(ctx, c, namespace, secretName, handler, status)
		return nil
	}}
}
