package main

import (
	"flag"
	"os"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	resourcev1 "k8s.io/api/resource/v1"
	"k8s.io/apimachinery/pkg/runtime"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	"github.com/bowei/gke-vm-vpc-span/api/v1alpha1"
	"github.com/bowei/gke-vm-vpc-span/pkg/controller"
	"github.com/bowei/gke-vm-vpc-span/pkg/gcp"
)

func main() {
	var (
		metricsAddr           string
		probeAddr             string
		enableLeaderElection  bool
		maxDynamicNICsPerNode int
		defaultIdleTimeout    time.Duration
		pollInterval          time.Duration
		gcInterval            time.Duration
		reapUntrackedNICs     bool
		dataplaneV2Mode       string
		secondaryParentNIC    string
		tcxFallback           bool
	)

	flag.StringVar(&metricsAddr, "metrics-bind-address", ":8080", "The address the metric endpoint binds to.")
	flag.StringVar(&probeAddr, "health-probe-bind-address", ":8081", "The address the probe endpoint binds to.")
	flag.BoolVar(&enableLeaderElection, "leader-elect", false, "Enable leader election for controller manager.")
	flag.IntVar(&maxDynamicNICsPerNode, "max-dynamic-nics-per-node", 10, "Maximum GCP Dynamic NICs attached per GKE node.")
	flag.DurationVar(&defaultIdleTimeout, "default-idle-timeout", 120*time.Second, "Idle cooldown before draining an unused DynamicNICAttachment.")
	flag.DurationVar(&pollInterval, "poll-interval", 15*time.Second, "Periodic reconciliation interval for DynamicNICAttachments.")
	flag.DurationVar(&gcInterval, "gc-interval", 5*time.Minute, "Periodic interval for orphan dynamic NIC GC.")
	flag.BoolVar(&reapUntrackedNICs, "reap-untracked-nics", false, "Delete GCE dynamic NICs on cluster nodes that have no matching DynamicNICAttachment CR.")
	flag.StringVar(&dataplaneV2Mode, "dataplane-v2-mode", controller.DPv2ModeAuto, "Dataplane V2 parent NIC mode: auto, secondary-nic, tcx-bypass, or disabled.")
	flag.StringVar(&secondaryParentNIC, "secondary-parent-nic", controller.DefaultSecondaryParentNIC, "Secondary parent vNIC name used on Dataplane V2 multi-NIC nodes (e.g. nic1).")
	flag.BoolVar(&tcxFallback, "tcx-fallback", false, "In dataplane-v2-mode=auto, fall back to nic0 (with node-agent TCX VLAN bypass) when no node has the secondary parent NIC.")

	opts := zap.Options{Development: false}
	opts.BindFlags(flag.CommandLine)
	flag.Parse()

	ctrl.SetLogger(zap.New(zap.UseFlagOptions(&opts)))
	setupLog := ctrl.Log.WithName("setup")

	scheme := runtime.NewScheme()
	if err := appsv1.AddToScheme(scheme); err != nil {
		setupLog.Error(err, "add appsv1 to scheme")
		os.Exit(1)
	}
	if err := corev1.AddToScheme(scheme); err != nil {
		setupLog.Error(err, "add corev1 to scheme")
		os.Exit(1)
	}
	if err := resourcev1.AddToScheme(scheme); err != nil {
		setupLog.Error(err, "add resourcev1 to scheme")
		os.Exit(1)
	}
	if err := v1alpha1.AddToScheme(scheme); err != nil {
		setupLog.Error(err, "add v1alpha1 to scheme")
		os.Exit(1)
	}

	ctx := ctrl.SetupSignalHandler()

	computeClient, err := gcp.NewGCEComputeClient(ctx)
	if err != nil {
		setupLog.Error(err, "initialize GCE Compute v1 client")
		os.Exit(1)
	}

	mgr, err := ctrl.NewManager(ctrl.GetConfigOrDie(), ctrl.Options{
		Scheme:                 scheme,
		Metrics:                metricsserver.Options{BindAddress: metricsAddr},
		HealthProbeBindAddress: probeAddr,
		LeaderElection:         enableLeaderElection,
		LeaderElectionID:       "vpc-span-controller.gke.io",
	})
	if err != nil {
		setupLog.Error(err, "unable to create manager")
		os.Exit(1)
	}

	if err := (&controller.ProvisionerReconciler{
		Client:                mgr.GetClient(),
		APIReader:             mgr.GetAPIReader(),
		Compute:               computeClient,
		MaxDynamicNICsPerNode: maxDynamicNICsPerNode,
		DataplaneV2Mode:       dataplaneV2Mode,
		SecondaryParentNIC:    secondaryParentNIC,
		TCXFallback:           tcxFallback,
	}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to setup ProvisionerReconciler")
		os.Exit(1)
	}

	if err := (&controller.AttachmentReconciler{
		Client:             mgr.GetClient(),
		Compute:            computeClient,
		DefaultIdleTimeout: defaultIdleTimeout,
		PollInterval:       pollInterval,
	}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to setup AttachmentReconciler")
		os.Exit(1)
	}

	if err := mgr.Add(&controller.OrphanGC{
		Client:            mgr.GetClient(),
		Compute:           computeClient,
		Interval:          gcInterval,
		ReapUntrackedNICs: reapUntrackedNICs,
	}); err != nil {
		setupLog.Error(err, "unable to add OrphanGC runnable")
		os.Exit(1)
	}

	if err := mgr.AddHealthzCheck("healthz", healthz.Ping); err != nil {
		setupLog.Error(err, "unable to set up health check")
		os.Exit(1)
	}
	if err := mgr.AddReadyzCheck("readyz", healthz.Ping); err != nil {
		setupLog.Error(err, "unable to set up ready check")
		os.Exit(1)
	}

	setupLog.Info("starting vpc-span controller manager")
	if err := mgr.Start(ctx); err != nil {
		setupLog.Error(err, "problem running manager")
		os.Exit(1)
	}
}
