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
	"flag"
	"fmt"
	"os"
	"time"

	// Import all Kubernetes client auth plugins (e.g. Azure, GCP, OIDC, etc.)
	// to ensure that exec-entrypoint and run can make use of them.
	_ "k8s.io/client-go/plugin/pkg/client/auth"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	crmetrics "sigs.k8s.io/controller-runtime/pkg/metrics"
	"sigs.k8s.io/controller-runtime/pkg/metrics/filters"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
	"sigs.k8s.io/controller-runtime/pkg/webhook"

	servingv1alpha1 "github.com/sahidhossen/hafen/api/v1alpha1"
	"github.com/sahidhossen/hafen/internal/controller"
	"github.com/sahidhossen/hafen/internal/logging"
	"github.com/sahidhossen/hafen/internal/modelmetrics"
	hafenruntime "github.com/sahidhossen/hafen/internal/runtime"
	"github.com/sahidhossen/hafen/internal/scaler"
	// +kubebuilder:scaffold:imports
)

var (
	scheme   = runtime.NewScheme()
	setupLog = ctrl.Log.WithName("setup")
)

func init() {
	utilruntime.Must(clientgoscheme.AddToScheme(scheme))

	utilruntime.Must(servingv1alpha1.AddToScheme(scheme))
	// +kubebuilder:scaffold:scheme
}

func main() {
	var metricsAddr string
	var metricsCertPath, metricsCertName, metricsCertKey string
	var webhookCertPath, webhookCertName, webhookCertKey string
	var webhookPort int
	var enableLeaderElection bool
	var probeAddr string
	var secureMetrics bool
	var enableHTTP2 bool
	var routerEndpoint string
	var routerNamespace, routerSelector string
	var routerMetricsPort int
	var scaleDownDelay time.Duration
	var weightDownloaderImage string
	var gpuPricePerHour float64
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
	flag.IntVar(&webhookPort, "webhook-port", 9443, "Port the webhook server listens on. "+
		"Defaults to 9443. Set -1 to disable the webhook server.")
	flag.StringVar(&metricsCertPath, "metrics-cert-path", "",
		"The directory that contains the metrics server certificate.")
	flag.StringVar(&metricsCertName, "metrics-cert-name", "tls.crt", "The name of the metrics server certificate file.")
	flag.StringVar(&metricsCertKey, "metrics-cert-key", "tls.key", "The name of the metrics server key file.")
	flag.BoolVar(&enableHTTP2, "enable-http2", false,
		"If set, HTTP/2 will be enabled for the metrics and webhook servers")
	opts := logging.Options()
	flag.StringVar(&routerEndpoint, "router-endpoint", "http://hafen-router.hafen-system.svc/v1",
		"The OpenAI-compatible URL of the shared router, reported as the endpoint of every ModelDeployment.")
	flag.StringVar(&routerNamespace, "router-namespace", controller.DefaultRouterNamespace,
		"The namespace of the router pods, scraped for the requests they hold while a model is at zero replicas.")
	flag.StringVar(&routerSelector, "router-selector", controller.DefaultRouterSelector,
		"The label selector of the router pods. They must also carry app.kubernetes.io/managed-by=hafen "+
			"to be in the operator's pod cache.")
	flag.IntVar(&routerMetricsPort, "router-metrics-port", controller.DefaultRouterMetricsPort,
		"The port the router pods serve /metrics on.")
	flag.DurationVar(&scaleDownDelay, "scale-down-delay", scaler.DefaultScaleDownDelay,
		"How long demand must stay below the current replica count before one stable pod is removed.")
	flag.StringVar(&weightDownloaderImage, "weight-downloader-image", hafenruntime.DefaultDownloaderImage,
		"The image of the init container that downloads model weights into the cache. It must have python3 "+
			"and huggingface_hub. Empty skips the download: vLLM and custom runtimes then load from "+
			"/models/hf/<org>/<name>/<revision> on the cache PVC, which must be filled ahead of time.")
	flag.Float64Var(&gpuPricePerHour, "gpu-price-per-hour", 0,
		"The price of one GPU for one hour, in any currency, for the cost estimate metrics. "+
			"0 leaves the cost metrics out.")
	opts.BindFlags(flag.CommandLine)
	flag.Parse()

	ctrl.SetLogger(zap.New(zap.UseFlagOptions(&opts)))
	if err := modelmetrics.ValidateGPUPrice(gpuPricePerHour); err != nil {
		setupLog.Error(err, "Invalid --gpu-price-per-hour")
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

	// Initial webhook TLS options
	webhookTLSOpts := tlsOpts
	webhookServerOptions := webhook.Options{
		TLSOpts: webhookTLSOpts,
		Port:    webhookPort,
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
		// can access the metrics endpoint. The RBAC are configured in 'config/rbac/kustomization.yaml'. More info:
		// https://pkg.go.dev/sigs.k8s.io/controller-runtime@v0.25.0/pkg/metrics/filters#WithAuthenticationAndAuthorization
		metricsServerOptions.FilterProvider = filters.WithAuthenticationAndAuthorization
	}

	// If the certificate is not specified, controller-runtime will automatically
	// generate self-signed certificates for the metrics server. While convenient for development and testing,
	// this setup is not recommended for production.
	if len(metricsCertPath) > 0 {
		setupLog.Info("Initializing metrics certificate watcher using provided certificates",
			"metrics-cert-path", metricsCertPath, "metrics-cert-name", metricsCertName, "metrics-cert-key", metricsCertKey)

		metricsServerOptions.CertDir = metricsCertPath
		metricsServerOptions.CertName = metricsCertName
		metricsServerOptions.KeyName = metricsCertKey
	}

	mgr, err := ctrl.NewManager(ctrl.GetConfigOrDie(), ctrl.Options{
		Scheme:                 scheme,
		Metrics:                metricsServerOptions,
		WebhookServer:          webhookServer,
		HealthProbeBindAddress: probeAddr,
		LeaderElection:         enableLeaderElection,
		LeaderElectionID:       "c85df080.hafen.dev",
		// Safe because the process exits as soon as Start returns, and the
		// manager stops every leader runnable before it releases the lease.
		// Upgrades then hand over at once instead of waiting for the lease to
		// expire.
		LeaderElectionReleaseOnCancel: true,
		// The scaler lists model pods; caching only Hafen's pods keeps the
		// operator from holding every pod of the cluster in memory.
		Cache: cache.Options{ByObject: map[client.Object]cache.ByObject{
			&corev1.Pod{}: {Label: controller.ManagedPodSelector()},
		}},
	})
	if err != nil {
		setupLog.Error(err, "Failed to start manager")
		os.Exit(1)
	}

	if scaleDownDelay <= 0 {
		setupLog.Error(fmt.Errorf("must be positive, got %s", scaleDownDelay), "Invalid scale down delay")
		os.Exit(1)
	}
	routerPods, err := labels.Parse(routerSelector)
	if err != nil {
		setupLog.Error(err, "Invalid router selector", "router-selector", routerSelector)
		os.Exit(1)
	}
	router := &controller.Router{
		Reader:    mgr.GetClient(),
		Namespace: routerNamespace,
		Selector:  routerPods,
		Port:      routerMetricsPort,
	}
	modelMetrics, err := modelmetrics.NewRecorder(crmetrics.Registry)
	if err != nil {
		setupLog.Error(err, "Failed to register model metrics")
		os.Exit(1)
	}
	if err := (&controller.ModelDeploymentReconciler{
		Client:                mgr.GetClient(),
		Scheme:                mgr.GetScheme(),
		Recorder:              mgr.GetEventRecorder("modeldeployment-controller"),
		RouterEndpoint:        routerEndpoint,
		ScaleDownDelay:        scaleDownDelay,
		WeightDownloaderImage: weightDownloaderImage,
		Pending:               router,
		RouterMetrics:         router,
		ModelMetrics:          modelMetrics,
	}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "Failed to create controller", "controller", "modeldeployment")
		os.Exit(1)
	}
	if err := mgr.Add(&controller.ModelMetricsCollector{
		Reader:          mgr.GetClient(),
		Recorder:        modelMetrics,
		RouterMetrics:   router,
		GPUPricePerHour: gpuPricePerHour,
	}); err != nil {
		setupLog.Error(err, "Failed to add model metrics collector")
		os.Exit(1)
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
