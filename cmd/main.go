/*
Copyright 2025 The Flux authors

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
	"fmt"
	"os"
	"time"

	flag "github.com/spf13/pflag"
	"github.com/spiffe/go-spiffe/v2/workloadapi"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	_ "k8s.io/client-go/plugin/pkg/client/auth"
	"k8s.io/utils/ptr"
	ctrlruntime "sigs.k8s.io/controller-runtime"
	ctrlcache "sigs.k8s.io/controller-runtime/pkg/cache"
	ctrlclient "sigs.k8s.io/controller-runtime/pkg/client"
	ctrlcfg "sigs.k8s.io/controller-runtime/pkg/config"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	gotkconfig "github.com/fluxcd/pkg/artifact/config"
	gotkdigest "github.com/fluxcd/pkg/artifact/digest"
	gotkserver "github.com/fluxcd/pkg/artifact/server"
	gotkstorage "github.com/fluxcd/pkg/artifact/storage"
	gotkacl "github.com/fluxcd/pkg/runtime/acl"
	gotkclient "github.com/fluxcd/pkg/runtime/client"
	gotkctrl "github.com/fluxcd/pkg/runtime/controller"
	gotkevents "github.com/fluxcd/pkg/runtime/events"
	gotkfeatures "github.com/fluxcd/pkg/runtime/features"
	gotkjitter "github.com/fluxcd/pkg/runtime/jitter"
	gotkelection "github.com/fluxcd/pkg/runtime/leaderelection"
	gotklogger "github.com/fluxcd/pkg/runtime/logger"
	gotkpprof "github.com/fluxcd/pkg/runtime/pprof"
	gotkprobes "github.com/fluxcd/pkg/runtime/probes"
	fluxspiffe "github.com/fluxcd/pkg/spiffe"
	sourcev1 "github.com/fluxcd/source-controller/api/v1"

	swapi "github.com/fluxcd/source-watcher/api/v2/v1beta1"
	"github.com/fluxcd/source-watcher/v2/internal/controller"
	"github.com/fluxcd/source-watcher/v2/internal/features"
	// +kubebuilder:scaffold:imports
)

var (
	scheme   = runtime.NewScheme()
	setupLog = ctrlruntime.Log.WithName("setup")
)

func init() {
	utilruntime.Must(clientgoscheme.AddToScheme(scheme))
	utilruntime.Must(sourcev1.AddToScheme(scheme))
	utilruntime.Must(swapi.AddToScheme(scheme))
	// +kubebuilder:scaffold:scheme
}

func main() {
	const controllerName = "source-watcher"

	var (
		metricsAddr             string
		healthAddr              string
		eventsAddr              string
		concurrent              int
		httpRetry               int
		reconciliationTimeout   time.Duration
		requeueDependency       time.Duration
		defaultServiceAccount   string
		disallowedFieldManagers []string

		// GitOps Toolkit (gotk) runtime options.
		// https://pkg.go.dev/github.com/fluxcd/pkg/runtime

		aclOptions            gotkacl.Options
		artifactOptions       gotkconfig.Options
		clientOptions         gotkclient.Options
		featureGates          gotkfeatures.FeatureGates
		intervalJitterOptions gotkjitter.IntervalOptions
		leaderElectionOptions gotkelection.Options
		logOptions            gotklogger.Options
		rateLimiterOptions    gotkctrl.RateLimiterOptions
		watchOptions          gotkctrl.WatchOptions

		authorizedArtifactClients []string
		authorizedArtifactServers []string
		authorizedEventServers    []string
	)

	flag.IntVar(&concurrent, "concurrent", 10, "The number of concurrent resource reconciles.")
	flag.StringVar(&metricsAddr, "metrics-addr", ":8080", "The address the metric endpoint binds to.")
	flag.StringVar(&healthAddr, "health-addr", ":9440", "The address the health endpoint binds to.")
	flag.StringVar(&eventsAddr, "events-addr", "", "The address of the events receiver.")
	flag.IntVar(&httpRetry, "http-retry", 9,
		"The maximum number of retries when failing to fetch artifacts over HTTP.")
	flag.DurationVar(&reconciliationTimeout, "reconciliation-timeout", 10*time.Minute,
		"The maximum duration of a reconciliation.")
	flag.DurationVar(&requeueDependency, "requeue-dependency", 5*time.Second,
		"The interval at which failing dependencies are reevaluated.")
	flag.StringVar(&defaultServiceAccount, "default-service-account", "",
		"The default ServiceAccount used to reconcile cross-namespace artifacts and managed namespaces when .spec.serviceAccountName is not set.")
	flag.StringArrayVar(&disallowedFieldManagers, "override-manager", nil,
		"Field manager disallowed to perform changes on managed resources.")
	flag.StringArrayVar(&authorizedArtifactClients, fluxspiffe.ControllerFlagAuthorizedArtifactClientSPIFFEID, nil,
		"SPIFFE ID authorized to fetch artifacts from the artifact server. Can be repeated.")
	flag.StringArrayVar(&authorizedArtifactServers, fluxspiffe.ControllerFlagAuthorizedArtifactServerSPIFFEID, nil,
		"SPIFFE ID of an artifact server authorized to serve artifacts. Can be repeated.")
	flag.StringArrayVar(&authorizedEventServers, fluxspiffe.ControllerFlagAuthorizedEventServerSPIFFEID, nil,
		"SPIFFE ID of an event server authorized to receive events. Can be repeated.")

	aclOptions.BindFlags(flag.CommandLine)
	artifactOptions.BindFlags(flag.CommandLine)
	clientOptions.BindFlags(flag.CommandLine)
	featureGates.BindFlags(flag.CommandLine)
	intervalJitterOptions.BindFlags(flag.CommandLine)
	leaderElectionOptions.BindFlags(flag.CommandLine)
	logOptions.BindFlags(flag.CommandLine)
	rateLimiterOptions.BindFlags(flag.CommandLine)
	watchOptions.BindFlags(flag.CommandLine)

	flag.Parse()

	ctrlruntime.SetLogger(gotklogger.NewLogger(logOptions))

	if err := featureGates.WithLogger(setupLog).SupportedFeatures(features.FeatureGates()); err != nil {
		setupLog.Error(err, "unable to load feature gates")
		os.Exit(1)
	}

	digestAlgo, err := gotkdigest.AlgorithmForName(artifactOptions.ArtifactDigestAlgo)
	if err != nil {
		setupLog.Error(err, "unable to configure canonical digest algorithm")
		os.Exit(1)
	}
	gotkdigest.Canonical = digestAlgo

	artifactStorage, err := gotkstorage.New(&artifactOptions)
	if err != nil {
		setupLog.Error(err, "unable to configure artifact storage")
		os.Exit(1)
	}
	setupLog.Info("storage setup for " + artifactStorage.BasePath)

	if err := intervalJitterOptions.SetGlobalJitter(nil); err != nil {
		setupLog.Error(err, "unable to set global jitter")
		os.Exit(1)
	}

	// Configure the manager with the GitOps Toolkit runtime options.
	mgrConfig := ctrlruntime.Options{
		Scheme: scheme,
		Metrics: metricsserver.Options{
			BindAddress:   metricsAddr,
			ExtraHandlers: gotkpprof.GetHandlers(),
		},
		HealthProbeBindAddress:        healthAddr,
		LeaderElection:                leaderElectionOptions.Enable,
		LeaderElectionReleaseOnCancel: leaderElectionOptions.ReleaseOnCancel,
		LeaseDuration:                 &leaderElectionOptions.LeaseDuration,
		RenewDeadline:                 &leaderElectionOptions.RenewDeadline,
		RetryPeriod:                   &leaderElectionOptions.RetryPeriod,
		Logger:                        ctrlruntime.Log,
		Controller: ctrlcfg.Controller{
			MaxConcurrentReconciles: concurrent,
			RecoverPanic:            ptr.To(true),
			ReconciliationTimeout:   reconciliationTimeout,
		},
		Client: ctrlclient.Options{
			Cache: &ctrlclient.CacheOptions{
				// We don't cache Secrets and ConfigMaps
				// as it would lead to unnecessary memory consumption.
				DisableFor: []ctrlclient.Object{&corev1.Secret{}, &corev1.ConfigMap{}},
			},
		},
	}

	if err := applyWatchOptions(&mgrConfig, controllerName, watchOptions); err != nil {
		setupLog.Error(err, "unable to configure watch label selector for manager")
		os.Exit(1)
	}

	// Limit the watch scope to the runtime namespace if specified.
	if !watchOptions.AllNamespaces {
		mgrConfig.Cache.DefaultNamespaces = map[string]ctrlcache.Config{
			os.Getenv(gotkctrl.EnvRuntimeNamespace): ctrlcache.Config{},
		}
	}

	ctx := ctrlruntime.SetupSignalHandler()
	mgr, err := ctrlruntime.NewManager(ctrlruntime.GetConfigOrDie(), mgrConfig)
	if err != nil {
		setupLog.Error(err, "unable to create manager")
		os.Exit(1)
	}

	directSourceFetch, err := features.Enabled(gotkctrl.FeatureGateDirectSourceFetch)
	if err != nil {
		setupLog.Error(err, "unable to check feature gate "+gotkctrl.FeatureGateDirectSourceFetch)
		os.Exit(1)
	}
	if directSourceFetch {
		setupLog.Info("DirectSourceFetch feature gate is enabled, sources will be fetched directly from the API server bypassing the cache")
	}

	// Note that the liveness check will pass beyond this point, but the readiness
	// check will continue to fail until this controller instance is elected leader.
	gotkprobes.SetupChecks(mgr, setupLog)
	if err := mgr.AddReadyzCheck("leader-election", gotkprobes.LeaderElectedReadyz(mgr.Elected())); err != nil {
		setupLog.Error(err, "unable to create leader election readiness check")
		os.Exit(1)
	}

	var artifactServerTLSConfig, eventTLSConfig *tls.Config
	if len(authorizedArtifactClients) > 0 || len(authorizedArtifactServers) > 0 || len(authorizedEventServers) > 0 {
		source, err := workloadapi.NewX509Source(ctx)
		if err != nil {
			setupLog.Error(err, "unable to create SPIFFE X.509 source")
			os.Exit(1)
		}
		defer func() {
			if err := source.Close(); err != nil {
				setupLog.Error(err, "unable to close SPIFFE X.509 source")
			}
		}()

		if len(authorizedArtifactClients) > 0 {
			artifactTLSConfig, err := fluxspiffe.BuildTLSConfig(source, authorizedArtifactClients...)
			if err != nil {
				setupLog.Error(err, "unable to configure SPIFFE mTLS for the artifact server")
				os.Exit(1)
			}
			setupLog.Info("artifact server will use inter-controller mTLS via SPIFFE", "spiffeIDs", authorizedArtifactClients)
			artifactOptions.TLSConfig = artifactTLSConfig
		}

		if len(authorizedArtifactServers) > 0 {
			artifactServerTLSConfig, err = fluxspiffe.BuildTLSConfig(source, authorizedArtifactServers...)
			if err != nil {
				setupLog.Error(err, "unable to configure SPIFFE mTLS for the artifact fetcher")
				os.Exit(1)
			}
			setupLog.Info("artifact fetcher will use inter-controller mTLS via SPIFFE", "spiffeIDs", authorizedArtifactServers)
		}

		if len(authorizedEventServers) > 0 {
			eventTLSConfig, err = fluxspiffe.BuildTLSConfig(source, authorizedEventServers...)
			if err != nil {
				setupLog.Error(err, "unable to configure SPIFFE mTLS for the event server")
				os.Exit(1)
			}
			setupLog.Info("event server will use inter-controller mTLS via SPIFFE", "spiffeIDs", authorizedEventServers)
		}
	}

	eventRecorderOpts := []gotkevents.RecorderOption{gotkevents.WithManager(mgr)}
	if eventTLSConfig != nil {
		eventRecorderOpts = append(eventRecorderOpts, gotkevents.WithTLSConfig(eventTLSConfig))
	}
	eventRecorder, err := gotkevents.NewRecorder(ctrlruntime.Log, eventsAddr, controllerName,
		eventRecorderOpts...)
	if err != nil {
		setupLog.Error(err, "unable to create event recorder")
		os.Exit(1)
	}

	// Register the ArtifactGenerator controller with the manager.
	if err = (&controller.ArtifactGeneratorReconciler{
		ControllerName:            controllerName,
		Client:                    mgr.GetClient(),
		APIReader:                 mgr.GetAPIReader(),
		Scheme:                    mgr.GetScheme(),
		Recorder:                  eventRecorder,
		Storage:                   artifactStorage,
		ArtifactFetchRetries:      httpRetry,
		DependencyRequeueInterval: requeueDependency,
		DirectSourceFetch:         directSourceFetch,
		NoCrossNamespaceRefs:      aclOptions.NoCrossNamespaceRefs,
		DefaultServiceAccount:     defaultServiceAccount,
		DisallowedFieldManagers:   disallowedFieldManagers,
		ArtifactServerTLSConfig:   artifactServerTLSConfig,
	}).SetupWithManager(ctx, mgr, controller.ArtifactGeneratorReconcilerOptions{
		RateLimiter: gotkctrl.GetRateLimiter(rateLimiterOptions),
	}); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", swapi.ArtifactGeneratorKind)
		os.Exit(1)
	}
	// +kubebuilder:scaffold:builder

	go func() {
		// Block until our controller manager is elected leader.We presume our
		// entire process will terminate if we lose leadership, so we don't need
		// to handle that.
		<-mgr.Elected()

		// Start the artifact server if running as leader.
		// This will make the readiness check pass and Kubernetes will start
		// routing traffic from kustomize-controller and helm-controller to this instance.
		setupLog.Info("starting storage server on " + artifactOptions.StorageAddress)
		if err := gotkserver.Start(ctx, &artifactOptions); err != nil {
			setupLog.Error(err, "artifact server error")
			os.Exit(1)
		}
	}()

	setupLog.Info("starting manager")
	if err := mgr.Start(ctx); err != nil {
		setupLog.Error(err, "problem running manager")
		os.Exit(1)
	}
}

// applyWatchOptions configures the manager cache and leader election for watch selectors.
func applyWatchOptions(mgrConfig *ctrlruntime.Options, controllerName string, watchOptions gotkctrl.WatchOptions) error {
	watchSelector, err := gotkctrl.GetWatchSelector(watchOptions)
	if err != nil {
		return err
	}

	leaderElectionID := fmt.Sprintf("%s-%s", controllerName, "leader-election")
	if watchOptions.LabelSelector != "" {
		leaderElectionID = gotkelection.GenerateID(leaderElectionID, watchOptions.LabelSelector)
	}
	mgrConfig.LeaderElectionID = leaderElectionID

	if mgrConfig.Cache.ByObject == nil {
		mgrConfig.Cache.ByObject = make(map[ctrlclient.Object]ctrlcache.ByObject)
	}
	mgrConfig.Cache.ByObject[&swapi.ArtifactGenerator{}] = ctrlcache.ByObject{Label: watchSelector}

	return nil
}
