# gke-vm-vpc-span

## TL;DR

`gke-vm-vpc-span` is a set of Kubernetes controllers and a node agent for **GKE** that lets Pods attach to secondary **GCP VPC networks on demand**—without recreating Nodes, configuring static multi-NIC NodePools, or using CNI chaining (such as Multus).

It combines:
- **GCP Dynamic NICs + Alias IP Ranges** (`instances.addNetworkInterface` / `deleteNetworkInterface`) to hot-attach 802.1Q VLAN subinterfaces and Alias IP CIDR blocks to running GKE Nodes.
- **Native Kubernetes DRA (`resource.k8s.io/v1`)** (`DeviceClass`, `ResourceClaim`, `ResourceClaimTemplate`, `ResourceSlice`) to express VPC attachment intent and schedule Pods onto Nodes with available Alias IP slots.
- **DRANet-style Node Plumbing (DRA Kubelet Plugin + containerd NRI + Linux `ipvlan`)** to multiplex multiple Pods onto a single Dynamic NIC per `(Node, Subnetwork)` while keeping the primary GKE CNI (`eth0`) as each Pod's default network.

---

## User Guide

### Prerequisites

- **GKE cluster** with:
  - Kubernetes Dynamic Resource Allocation (**DRA `resource.k8s.io/v1`**) enabled.
  - **gVNIC**-enabled Nodes (required by GCP Dynamic NICs).
  - **Networking:**
    - **Standard VPC-native GKE** (without `--enable-dataplane-v2`): Dynamic NICs attach directly to `nic0`.
    - **GKE Dataplane V2 (preferred — secondary NIC):** Create the cluster with `--enable-dataplane-v2 --enable-multi-networking` and a node pool with `--additional-node-network=network=<trunk-vpc>,subnetwork=<trunk-subnet>` (`nic1`). The controller auto-detects Dataplane V2 (`kube-system/anetd` / `cilium-config`) and anchors Dynamic NICs onto `nic1` (isolating queues/bandwidth from `nic0` and leaving `eth0` untouched). Because `anetd` also attaches its TCX VLAN filter to `eth1`, enable `--tcx-vlan-bypass=auto` on `node-agent` so the bypass shim attaches to `eth1` only.
    - **GKE Dataplane V2 (single-NIC fallback):** Pass `--tcx-fallback=true` on the controller and `--tcx-vlan-bypass=auto` (or `on`) on `node-agent` to attach Dynamic NICs to `nic0` and prepend the eBPF TCX VLAN-bypass shim at the head of `eth0`.
  - **containerd NRI** enabled (`/var/run/nri/nri.sock`).
  - **Workload Identity** enabled for the cluster controller ServiceAccount.
- **IAM Permissions** for the controller's GCP Service Account:
  - On the GKE cluster project:
    - `compute.instances.get`
    - `compute.instances.updateNetworkInterface`
    - `compute.zoneOperations.get`
  - On each target VPC (or Shared VPC host) project:
    - `compute.subnetworks.use`
    - `compute.subnetworks.get`

### 1. Install the CRD, Controller, and Node Agent

Update the image registry (`gcr.io/PROJECT_ID/...`) and Workload Identity annotation (`iam.gke.io/gcp-service-account`) in the manifests, then apply:

```bash
kubectl apply -f deploy/crds/dynamicnicattachments.yaml
kubectl apply -f deploy/controller/manifests.yaml
kubectl apply -f deploy/node-agent/manifests.yaml
```

Verify that both components are running:

```bash
kubectl -n vpc-span-system get pods
```

### 2. Define a `DeviceClass` for a Target VPC Subnetwork

Create one `DeviceClass` per target VPC subnetwork (see [deploy/examples/vpc-b-example.yaml](deploy/examples/vpc-b-example.yaml)).

> **Note on CEL selectors:** Kubernetes DRA caps `DeviceAttribute.StringValue` at 64 characters, so subnetwork identity is matched via separate `project`, `region`, and `subnetwork` attributes, while the full subnetwork resource path is provided in `opaque.parameters`.

```yaml
apiVersion: resource.k8s.io/v1
kind: DeviceClass
metadata:
  name: vpc-b-subnet-1
spec:
  selectors:
    - cel:
        expression: >-
          device.driver == "vpc-span.gke.io" &&
          device.attributes["vpc-span.gke.io"].project == "PROJECT_B" &&
          device.attributes["vpc-span.gke.io"].region == "us-central1" &&
          device.attributes["vpc-span.gke.io"].subnetwork == "subnet-1"
  config:
    - opaque:
        driver: vpc-span.gke.io
        parameters:
          apiVersion: vpc-span.gke.io/v1alpha1
          kind: VPCAttachmentConfig
          subnetwork: projects/PROJECT_B/regions/us-central1/subnetworks/subnet-1
          aliasPrefixLength: 27       # /27 = 32 Alias IPs per attached Node
          interfaceName: net1         # Interface name inside the Pod netns
          ipvlanMode: l2              # l2 | l3 | l3s
          routes:                     # Optional static routes via this NIC
            - dst: 10.200.0.0/16
```

#### `VPCAttachmentConfig` Reference

| Field | Default | Description |
| :--- | :--- | :--- |
| `subnetwork` | *(required)* | Full GCE subnetwork path (`projects/<p>/regions/<r>/subnetworks/<s>`). |
| `aliasPrefixLength` | `27` | IPv4 CIDR prefix length for the Alias IP block requested per Node (e.g., `27` = 32 IPs, `26` = 64 IPs). |
| `subnetworkRangeName` | `""` | Optional secondary IP range name on the target subnetwork (empty uses primary range). |
| `parentNIC` | `nic0` | Parent GCE vNIC name on the Node VM. |
| `interfaceName` | `net1` | Network interface name created inside the Pod's network namespace. |
| `ipvlanMode` | `l2` | Linux `ipvlan` mode (`l2`, `l3`, or `l3s`). |
| `idleTimeoutSeconds` | `120` | Cooldown before draining and detaching a Dynamic NIC with 0 active claims. |
| `routes` | `[]` | Extra static routes (`[{dst: "<cidr>", gw: "<optional-ip>"}]`) installed in the Pod netns. |

### 3. Attach a Workload Using `ResourceClaimTemplate`

Reference the `DeviceClass` from a `ResourceClaimTemplate` and mount it in your Pod or Deployment spec:

```yaml
apiVersion: resource.k8s.io/v1
kind: ResourceClaimTemplate
metadata:
  name: vpc-b-nic
  namespace: default
spec:
  spec:
    devices:
      requests:
        - name: nic
          exactly:
            deviceClassName: vpc-b-subnet-1
---
apiVersion: apps/v1
kind: Deployment
metadata:
  name: vpc-b-demo
  namespace: default
spec:
  replicas: 3
  selector:
    matchLabels:
      app: vpc-b-demo
  template:
    metadata:
      labels:
        app: vpc-b-demo
    spec:
      containers:
        - name: app
          image: busybox:1.36
          command: ["sh", "-c", "ip addr && ip route && sleep 3600"]
          resources:
            claims:
              - name: vpc-b
                request: nic
      resourceClaims:
        - name: vpc-b
          resourceClaimTemplateName: vpc-b-nic
```

### 4. Inspect Attachments and DRA State

```bash
# Check GCE Dynamic NIC lifecycle and Alias IP capacity per Node
kubectl get dynamicnicattachments  # short name: kubectl get dnic

# Check published Alias IP devices per Node
kubectl get resourceslices -l resource.kubernetes.io/driver=vpc-span.gke.io

# Check per-Pod ResourceClaim allocations
kubectl get resourceclaims -A

# Inspect the secondary interface and policy routes inside a running Pod
kubectl exec <pod-name> -- ip addr show net1
kubectl exec <pod-name> -- ip rule list
```

---

## How to Build & Test

### Requirements
- Go **1.26+** (automatically managed via `go.mod` toolchain directive)
- Docker (optional, for container images)

### Common Commands

```bash
# Run vet (host + linux/amd64), unit tests with -race, and build Linux binaries
make all

# Run unit tests with race detector
make test

# Build binaries for your local OS into bin/
make build

# Cross-compile Linux amd64 binaries (includes real Linux netlink/netns implementation)
make build-linux

# Build controller and node-agent container images
make docker-build IMAGE_PREFIX=gcr.io/YOUR_PROJECT TAG=v0.1.0
```

### Single-Node GKE Validation (Phase 0 Spike)

Before deploying to a cluster, you can validate GCP Dynamic NIC + Alias IP + `ipvlan` behavior directly on a single GKE Node using [hack/phase0-spike.sh](hack/phase0-spike.sh):

```bash
PROJECT=<gke-node-project> \
ZONE=us-central1-a \
INSTANCE=<gke-node-vm-name> \
SUBNETWORK=projects/<target-proj>/regions/us-central1/subnetworks/<subnet> \
./hack/phase0-spike.sh
```

---

## Architecture

For the full design specification, see [design.md](design.md).

### High-Level Flow

```text
  Pod (spec.resourceClaims)
         │
         ▼
  ResourceClaim (Pending / unallocated)
         │
         ├───► Provisioner Controller (Cluster Deployment)
         │       - Watches unallocated ResourceClaims for driver "vpc-span.gke.io"
         │       - Reuses existing Ready/Attaching DynamicNICAttachments with free IP slots
         │       - Otherwise picks an eligible Node + free VLAN ID (2..255)
         │       - Creates DynamicNICAttachment CR & calls GCE addNetworkInterface
         │         with an Alias IP CIDR block (e.g. /27)
         │
         ▼ (GCE Dynamic NIC attached to VM)
  Node Agent (DaemonSet: DRA Kubelet Plugin + NRI Plugin)
         │       - Watches DynamicNICAttachments for its Node
         │       - Expands Alias CIDRs -> 1 discrete DRA Device per IP in ResourceSlice
         │
         ▼ (ResourceSlice matches Claim CEL selector)
  kube-scheduler
         │       - Allocates a unique Alias IP device to the ResourceClaim
         │       - Binds Pod to Node (acts as distributed IPAM)
         │
         ▼
  kubelet + containerd (NRI)
                 - NodePrepareResources persists Claim -> IP/VLAN/MAC/Routes in bbolt
                 - Primary GKE CNI configures eth0 as usual
                 - NRI RunPodSandbox ensures host VLAN link <parent>.<vlan> is UP,
                   creates per-Pod ipvlan child, moves it into Pod netns,
                   and sets IP, MTU, source-policy routing, and static routes
```

### Key Design Choices

- **Multiple Pods per Target Subnet per Node (1:N):** GCP allows at most one NIC per subnet per VM and enforces MAC/IP anti-spoofing (so `macvlan` frames are dropped). Instead of moving the VLAN NIC into a single Pod, the host keeps `<parent>.<vlan>` UP in the root netns with a GCE Alias IP CIDR block, and each Pod receives an `ipvlan` child interface sharing the Dynamic NIC's MAC with its own Alias IP.
- **Scheduler-as-IPAM via Discrete `ResourceSlice` Devices:** Publishing one DRA `Device` per Alias IP slot works on baseline `resource.k8s.io/v1` (no alpha/beta consumable-capacity gates) and eliminates node-local IPAM races because `kube-scheduler` exclusively allocates each IP slot to a single `ResourceClaim`.
- **Warm Reuse & Scale-Out:** The first Pod targeting a subnet on a Node triggers one GCE `addNetworkInterface` call (with e.g. `/27` = 32 IPs). Subsequent Pods targeting the same subnet pack onto the same Node immediately with **zero GCE API calls** until the block or Node compute capacity is full.
- **2-Phase Safe Drain:** When a `DynamicNICAttachment` has 0 allocated claims for `idleTimeoutSeconds`, the controller transitions it to `Draining`. The Node Agent withdraws its devices from the `ResourceSlice`; only after confirming 0 published devices and 0 racing allocations does the controller transition to `Detaching` and call GCE `deleteNetworkInterface` (aborting back to `Ready` if a Pod raced in).
- **Policy-Based Routing:** Each Pod interface installs a dedicated routing table (`1000 + vlanID`) with `ip rule add from <alias-ip>/32 lookup <table>` so reply traffic to the secondary VPC egresses the dynamic NIC without modifying `eth0`'s default route.

---

## Configuration Flags

### Controller (`cmd/controller`)

| Flag | Default | Description |
| :--- | :--- | :--- |
| `--leader-elect` | `false` | Enable leader election for high availability. |
| `--max-dynamic-nics-per-node` | `10` | Maximum Dynamic NICs attached per GKE Node. |
| `--default-idle-timeout` | `120s` | Default cooldown before draining an unused attachment. |
| `--poll-interval` | `15s` | Reconciliation interval for `DynamicNICAttachment` status/drain checks. |
| `--gc-interval` | `5m` | Interval for the periodic orphan GCE Dynamic NIC GC pass. |
| `--reap-untracked-nics` | `false` | When `true`, deletes GCE Dynamic NICs on cluster Nodes that have no matching `DynamicNICAttachment` CR (log-only when `false`). |
| `--dataplane-v2-mode` | `auto` | Dataplane V2 parent NIC selection mode: `auto` (detect `anetd`/`cilium-config` and prefer secondary NIC), `secondary-nic`, `tcx-bypass`, or `disabled`. |
| `--secondary-parent-nic` | `nic1` | Secondary parent vNIC name used on Dataplane V2 multi-NIC node pools. |
| `--tcx-fallback` | `false` | In `dataplane-v2-mode=auto`, fall back to `nic0` when no Node has `--secondary-parent-nic` (pair with `--tcx-vlan-bypass` on `node-agent`). |

### Node Agent (`cmd/node-agent`)

| Flag | Default | Description |
| :--- | :--- | :--- |
| `--node-name` | `$NODE_NAME` | Kubernetes Node name this DaemonSet Pod runs on. |
| `--state-db` | `/var/lib/vpc-span/state.db` | Path to local `bbolt` state store for prepared claims. |
| `--nri-socket` | `/var/run/nri/nri.sock` | Path to containerd NRI UNIX socket. |
| `--plugin-data-dir` | `/var/lib/kubelet/plugins/vpc-span.gke.io` | DRA kubelet plugin socket/data directory. |
| `--registrar-dir` | `/var/lib/kubelet/plugins_registry` | Kubelet plugin registration directory. |
| `--tcx-vlan-bypass` | `off` | Optional eBPF TCX VLAN-bypass fallback for Dataplane V2 on `nic0`/`nic1`: `off`, `auto` (attach only if external TCX programs exist on parent link), or `on`. |
| `--bpf-pin-dir` | `/sys/fs/bpf/vpc-span` | bpffs directory used to pin the `vspan_vlans` map and TCX links for hitless `node-agent` restarts (empty disables pinning). |

---

## Repository Layout

```text
.
├── design.md                           # Detailed architecture & design document
├── Makefile / Dockerfile               # Build, test, and container image targets
├── api/v1alpha1/                       # VPCAttachmentConfig & DynamicNICAttachment API types
├── cmd/
│   ├── controller/                     # Cluster Provisioner + Attachment Reconciler + Orphan GC
│   └── node-agent/                     # Node DRA Kubelet Plugin + ResourceSlice Publisher + NRI Plugin
├── pkg/
│   ├── controller/                     # Claim demand reconciler, Node selector, GCE lifecycle, GC
│   ├── dra/                            # bbolt store, ResourceSlice builder, kubeletplugin.DRAPlugin
│   ├── gcp/                            # GCE Compute v1 client, Metadata Server client, fake client
│   ├── ipam/                           # Subnetwork/providerID parsing, CIDR expansion, device naming
│   ├── netns/                          # Linux netlink VLAN/ipvlan/policy-route plumber (+ non-Linux stub)
│   └── nri/                            # containerd NRI RunPodSandbox/StopPodSandbox plugin
├── deploy/                             # CRD, controller Deployment, node-agent DaemonSet, examples
└── hack/phase0-spike.sh                # Single-node GCP Dynamic NIC + ipvlan manual validation script
```

---

## Known Limitations

- **IP / CIDR Conflicts (Deferred):** Overlapping IP ranges between the GKE cluster VPC (Node/Pod/Service CIDRs) and target VPCs—or between multiple target VPCs attached to the same Node/Pod—are **not detected or mitigated**. Ensure target VPC CIDRs do not overlap with cluster ranges.
- **GCP Firewall Source Tags:** GCP network tags only match a NIC's primary IP, not Alias IPs. Firewall rules in target VPCs must match Alias IP CIDR ranges instead of VM network tags.
- **Best-Effort Pre-Scheduling Placement:** The Provisioner Controller evaluates basic Node predicates (Node readiness, unschedulable state, taints/tolerations, `nodeSelector`, allocatable CPU/memory) rather than the full `kube-scheduler` plugin pipeline.
- **Shared Parent gVNIC Queues:** Dynamic NICs share RX/TX queues and aggregate bandwidth with `nic0`, with no per-Pod QoS/TC shaping.
- **Primary IP Overhead:** Each attached Dynamic NIC consumes 1 primary IP on the target subnet (reserved for the host VLAN link) in addition to its Alias IP CIDR block.

---

## Troubleshooting

- **Pod stuck in `Pending`:**
  - Check `kubectl describe pod <pod>` and `kubectl get resourceclaims` to confirm the `ResourceClaim` exists and is unallocated.
  - Check controller logs (`kubectl -n vpc-span-system logs deploy/vpc-span-controller`) for IAM errors (`compute.subnetworks.use` / `compute.instances.updateNetworkInterface`) or candidate Node filtering messages.
  - Check `kubectl get dnic -o wide` to see the attachment's `PHASE` and `status.message`.
- **`DynamicNICAttachment` is `Ready`, but Pod still doesn't schedule:**
  - Verify `kubectl get resourceslices` lists devices for that Node and that the `project`, `region`, and `subnetwork` attributes match the `DeviceClass` CEL selector exactly.
- **Pod starts, but `net1` is missing or traffic drops:**
  - Check node-agent logs on that Node (`kubectl -n vpc-span-system logs -l app.kubernetes.io/name=vpc-span-node-agent`) for NRI connection or netlink errors.
  - Confirm containerd has NRI enabled and `/var/run/nri/nri.sock` is mounted.
  - Verify target VPC firewall rules allow traffic from the assigned Alias IP CIDR (not just VM network tags).
