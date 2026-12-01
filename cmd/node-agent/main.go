package main

import (
	"context"
	"flag"
	"os"
	"time"

	corev1 "k8s.io/api/core/v1"
	resourcev1 "k8s.io/api/resource/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes"
	"k8s.io/dynamic-resource-allocation/kubeletplugin"
	"k8s.io/klog/v2"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	"github.com/bowei/gke-vm-vpc-span/api/v1alpha1"
	"github.com/bowei/gke-vm-vpc-span/pkg/dra"
	"github.com/bowei/gke-vm-vpc-span/pkg/gcp"
	"github.com/bowei/gke-vm-vpc-span/pkg/netns"
	"github.com/bowei/gke-vm-vpc-span/pkg/nri"
	"github.com/bowei/gke-vm-vpc-span/pkg/tcx"
)

type nodeSliceReconciler struct {
	client.Client
	nodeName   string
	helper     *kubeletplugin.Helper
	plumber    netns.Plumber
	metadata   *gcp.MetadataClient
	tcxManager tcx.Manager
}

func (r *nodeSliceReconciler) Reconcile(ctx context.Context, _ ctrl.Request) (ctrl.Result, error) {
	var attList v1alpha1.DynamicNICAttachmentList
	if err := r.List(ctx, &attList); err != nil {
		return ctrl.Result{}, err
	}

	activeByParent := make(map[string]*tcx.ParentVLANSet)

	// Clean up host VLAN links for detaching attachments and collect active VLANs for TCX bypass.
	for i := range attList.Items {
		att := &attList.Items[i]
		if att.Spec.NodeName != r.nodeName {
			continue
		}
		parentNIC := att.Spec.ParentNIC
		if parentNIC == "" {
			parentNIC = v1alpha1.DefaultParentNIC
		}
		parentMAC := ""
		if r.metadata != nil {
			if p, _, err := r.metadata.LookupDynamicNIC(ctx, parentNIC, att.Spec.VLANID); err == nil && p != nil {
				parentMAC = p.MAC
			}
		}

		if att.Status.Phase == v1alpha1.PhaseDetaching || att.DeletionTimestamp != nil {
			_ = r.plumber.DeleteHostVLAN(parentNIC, parentMAC, att.Spec.VLANID)
			continue
		}
		if att.Status.Phase == v1alpha1.PhaseReady || att.Status.Phase == v1alpha1.PhaseDraining {
			set := activeByParent[parentNIC]
			if set == nil {
				set = &tcx.ParentVLANSet{ParentNIC: parentNIC, ParentMAC: parentMAC}
				activeByParent[parentNIC] = set
			}
			set.VLANIDs = append(set.VLANIDs, att.Spec.VLANID)
		}
	}

	if r.tcxManager != nil {
		sets := make([]tcx.ParentVLANSet, 0, len(activeByParent))
		for _, s := range activeByParent {
			sets = append(sets, *s)
		}
		if err := r.tcxManager.Sync(sets); err != nil {
			klog.Errorf("TCX VLAN bypass sync failed: %v", err)
		}
	}

	driverRes, err := dra.BuildDriverResources(r.nodeName, attList.Items)
	if err != nil {
		return ctrl.Result{}, err
	}
	if err := r.helper.PublishResources(ctx, driverRes); err != nil {
		return ctrl.Result{}, err
	}
	return ctrl.Result{}, nil
}

func main() {
	var (
		nodeName      string
		stateDBPath   string
		nriSocketPath string
		pluginDataDir string
		registrarDir  string
		tcxBypassMode string
		bpfPinDir     string
	)

	flag.StringVar(&nodeName, "node-name", os.Getenv("NODE_NAME"), "Kubernetes Node name this agent runs on.")
	flag.StringVar(&stateDBPath, "state-db", "/var/lib/vpc-span/state.db", "Path to bbolt state database.")
	flag.StringVar(&nriSocketPath, "nri-socket", "/var/run/nri/nri.sock", "Path to containerd NRI socket.")
	flag.StringVar(&pluginDataDir, "plugin-data-dir", "/var/lib/kubelet/plugins/"+v1alpha1.DriverName, "DRA kubelet plugin data directory.")
	flag.StringVar(&registrarDir, "registrar-dir", "/var/lib/kubelet/plugins_registry", "Kubelet plugin registrar directory.")
	flag.StringVar(&tcxBypassMode, "tcx-vlan-bypass", tcx.ModeOff, "Optional eBPF TCX VLAN bypass fallback for Dataplane V2: off, auto, or on.")
	flag.StringVar(&bpfPinDir, "bpf-pin-dir", tcx.DefaultPinDir, "bpffs directory for pinning the VLAN bypass map and TCX links (empty disables pinning).")

	klog.InitFlags(nil)
	opts := zap.Options{Development: false}
	opts.BindFlags(flag.CommandLine)
	flag.Parse()

	if nodeName == "" {
		klog.Fatalf("--node-name or NODE_NAME must be set")
	}

	tcxMgr, err := tcx.NewManager(tcxBypassMode, bpfPinDir)
	if err != nil {
		klog.Fatalf("initialize TCX VLAN bypass manager: %v", err)
	}
	defer tcxMgr.Close()

	ctrl.SetLogger(zap.New(zap.UseFlagOptions(&opts)))
	ctx, cancel := context.WithCancel(ctrl.SetupSignalHandler())
	defer cancel()

	restCfg := ctrl.GetConfigOrDie()
	clientset, err := kubernetes.NewForConfig(restCfg)
	if err != nil {
		klog.Fatalf("create kubernetes clientset: %v", err)
	}

	node, err := clientset.CoreV1().Nodes().Get(ctx, nodeName, metav1.GetOptions{})
	if err != nil {
		klog.Fatalf("get Node %q: %v", nodeName, err)
	}

	store, err := dra.OpenStore(stateDBPath)
	if err != nil {
		klog.Fatalf("open state store %q: %v", stateDBPath, err)
	}
	defer store.Close()

	scheme := runtime.NewScheme()
	_ = corev1.AddToScheme(scheme)
	_ = resourcev1.AddToScheme(scheme)
	_ = v1alpha1.AddToScheme(scheme)

	mgr, err := ctrl.NewManager(restCfg, ctrl.Options{
		Scheme:  scheme,
		Metrics: metricsserver.Options{BindAddress: "0"},
	})
	if err != nil {
		klog.Fatalf("create controller-runtime manager: %v", err)
	}

	metadataClient := gcp.NewMetadataClient()
	plumber := netns.NewPlumber()

	draPlugin := &dra.Plugin{
		NodeName:   nodeName,
		KubeClient: mgr.GetClient(),
		Store:      store,
		Metadata:   metadataClient,
		OnFatal: func(err error) {
			klog.Errorf("fatal DRA plugin error: %v", err)
			cancel()
		},
	}

	if err := os.MkdirAll(pluginDataDir, 0o750); err != nil {
		klog.Fatalf("create plugin data dir %q: %v", pluginDataDir, err)
	}
	if err := os.MkdirAll(registrarDir, 0o750); err != nil {
		klog.Fatalf("create registrar dir %q: %v", registrarDir, err)
	}

	helper, err := kubeletplugin.Start(ctx, draPlugin,
		kubeletplugin.DriverName(v1alpha1.DriverName),
		kubeletplugin.KubeClient(clientset),
		kubeletplugin.NodeName(nodeName),
		kubeletplugin.NodeUID(node.UID),
		kubeletplugin.PluginDataDirectoryPath(pluginDataDir),
		kubeletplugin.RegistrarDirectoryPath(registrarDir),
	)
	if err != nil {
		klog.Fatalf("start DRA kubelet plugin: %v", err)
	}
	defer helper.Stop()

	// Publish an initial empty ResourceSlice pool so Kubernetes knows the driver is active on this node.
	initialRes, _ := dra.BuildDriverResources(nodeName, nil)
	if err := helper.PublishResources(ctx, initialRes); err != nil {
		klog.Fatalf("publish initial ResourceSlice: %v", err)
	}

	sliceReconciler := &nodeSliceReconciler{
		Client:     mgr.GetClient(),
		nodeName:   nodeName,
		helper:     helper,
		plumber:    plumber,
		metadata:   metadataClient,
		tcxManager: tcxMgr,
	}
	if err := ctrl.NewControllerManagedBy(mgr).
		For(&v1alpha1.DynamicNICAttachment{}).
		Named("vpc-span-node-slice").
		Complete(sliceReconciler); err != nil {
		klog.Fatalf("register node slice reconciler: %v", err)
	}

	// Periodically verify our TCX bypass link remains at head of chain (e.g. if anetd restarts).
	if tcxBypassMode != tcx.ModeOff {
		go func() {
			ticker := time.NewTicker(30 * time.Second)
			defer ticker.Stop()
			for {
				select {
				case <-ctx.Done():
					return
				case <-ticker.C:
					if err := tcxMgr.EnsureHead(); err != nil {
						klog.Warningf("TCX EnsureHead failed: %v", err)
					}
				}
			}
		}()
	}

	// Start NRI plugin in background.
	nriPlugin := &nri.Plugin{
		Store:   store,
		Plumber: plumber,
	}
	go func() {
		klog.Infof("starting NRI plugin on socket %s", nriSocketPath)
		if err := nriPlugin.Run(ctx, nriSocketPath); err != nil && ctx.Err() == nil {
			klog.Errorf("NRI plugin exited with error: %v", err)
			cancel()
		}
	}()

	klog.Infof("starting vpc-span node-agent on node %s (tcx-vlan-bypass=%s)", nodeName, tcxBypassMode)
	if err := mgr.Start(ctx); err != nil {
		klog.Fatalf("manager exited with error: %v", err)
	}
}
