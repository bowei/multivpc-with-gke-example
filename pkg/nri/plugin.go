package nri

import (
	"context"
	"fmt"

	nriapi "github.com/containerd/nri/pkg/api"
	"github.com/containerd/nri/pkg/stub"
	"k8s.io/klog/v2"

	"github.com/bowei/gke-vm-vpc-span/pkg/dra"
	"github.com/bowei/gke-vm-vpc-span/pkg/netns"
)

const (
	defaultPluginName = "vpc-span"
	defaultPluginIdx  = "10"
)

// Plugin handles containerd NRI lifecycle events to attach prepared ipvlan interfaces
// into Pod network namespaces.
type Plugin struct {
	Store   *dra.Store
	Plumber netns.Plumber
}

var (
	_ stub.RunPodInterface    = (*Plugin)(nil)
	_ stub.StopPodInterface   = (*Plugin)(nil)
	_ stub.RemovePodInterface = (*Plugin)(nil)
)

// Run connects the NRI plugin to containerd and blocks until ctx is canceled or the connection closes.
func (p *Plugin) Run(ctx context.Context, socketPath string) error {
	opts := []stub.Option{
		stub.WithPluginName(defaultPluginName),
		stub.WithPluginIdx(defaultPluginIdx),
	}
	if socketPath != "" {
		opts = append(opts, stub.WithSocketPath(socketPath))
	}

	s, err := stub.New(p, opts...)
	if err != nil {
		return fmt.Errorf("create NRI stub: %w", err)
	}
	go func() {
		<-ctx.Done()
		s.Stop()
	}()
	return s.Run(ctx)
}

// RunPodSandbox attaches all prepared vpc-span ipvlan interfaces into the Pod's network namespace.
func (p *Plugin) RunPodSandbox(_ context.Context, pod *nriapi.PodSandbox) error {
	if pod == nil || pod.GetUid() == "" {
		return nil
	}

	ifaces, err := p.Store.ListByPodUID(pod.GetUid())
	if err != nil {
		return fmt.Errorf("lookup prepared interfaces for pod %s/%s (%s): %w",
			pod.GetNamespace(), pod.GetName(), pod.GetUid(), err)
	}
	if len(ifaces) == 0 {
		return nil
	}

	netnsPath := resolvePodNetnsPath(pod)
	if netnsPath == "" {
		return fmt.Errorf("could not resolve network namespace path for pod %s/%s (%s)",
			pod.GetNamespace(), pod.GetName(), pod.GetUid())
	}

	for _, iface := range ifaces {
		klog.Infof("attaching vpc-span interface %s (ip=%s vlan=%d mode=%s) to pod %s/%s (%s)",
			iface.InterfaceName, iface.IP, iface.VLANID, iface.IPVLanMode,
			pod.GetNamespace(), pod.GetName(), pod.GetUid())
		if err := p.Plumber.AttachPodInterface(netnsPath, iface); err != nil {
			return fmt.Errorf("attach interface %s to pod %s/%s: %w",
				iface.InterfaceName, pod.GetNamespace(), pod.GetName(), err)
		}
	}
	return nil
}

// StopPodSandbox logs sandbox stop; Linux automatically destroys ipvlan children when the Pod netns exits.
func (p *Plugin) StopPodSandbox(_ context.Context, pod *nriapi.PodSandbox) error {
	if pod != nil {
		klog.V(2).Infof("StopPodSandbox %s/%s (%s)", pod.GetNamespace(), pod.GetName(), pod.GetUid())
	}
	return nil
}

// RemovePodSandbox logs sandbox removal.
func (p *Plugin) RemovePodSandbox(_ context.Context, pod *nriapi.PodSandbox) error {
	if pod != nil {
		klog.V(2).Infof("RemovePodSandbox %s/%s (%s)", pod.GetNamespace(), pod.GetName(), pod.GetUid())
	}
	return nil
}

func resolvePodNetnsPath(pod *nriapi.PodSandbox) string {
	if linux := pod.GetLinux(); linux != nil {
		for _, ns := range linux.GetNamespaces() {
			if ns.GetType() == "network" && ns.GetPath() != "" {
				return ns.GetPath()
			}
		}
	}
	if pid := pod.GetPid(); pid > 0 {
		return fmt.Sprintf("/proc/%d/ns/net", pid)
	}
	return ""
}
