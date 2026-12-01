# GKE VM VPC-Span Design

## 1. Overview

`gke-vm-vpc-span` enables Kubernetes Pods on a GKE cluster to attach to secondary GCP VPC networks **on demand** without recreating Nodes or using legacy CNI chaining (such as Multus).

It combines three mechanisms:
1. **GCP Dynamic NICs + Alias IP Ranges** — hot-attaching 802.1Q VLAN subinterfaces (`nic0.<vlan>`) with Alias IP CIDR blocks to running Compute Engine VMs via `instances.addNetworkInterface` / `instances.deleteNetworkInterface`.
2. **Native Kubernetes DRA (`resource.k8s.io/v1`)** — expressing VPC attachment intent through `DeviceClass`, `ResourceClaim`, and `ResourceClaimTemplate`, and publishing available Alias IP slots in node-scoped `ResourceSlice` objects.
3. **DRANet-style Node Plumbing (DRA Kubelet Plugin + NRI)** — anchoring the VLAN subinterface in the host network namespace and creating per-Pod `ipvlan` child interfaces inside each Pod's network namespace.

### Goals
- Use **native DRA (`resource.k8s.io/v1`)** with no mutating admission webhooks, Pod annotations, or custom user-facing network CRDs.
- Support **multiple Pods per target subnet per Node** (1:N multiplexing over a single Dynamic NIC per `(Node, Subnetwork)`).
- Keep the cluster's primary GKE CNI (`eth0`) untouched as the Pod's default network.
- Reclaim Dynamic NICs automatically when no Pods on a Node require the target subnet, with race-free 2-phase draining and orphan garbage collection.

---

## 2. High-Level Architecture

Standard Kubernetes DRA assumes devices already exist in `ResourceSlice`s before scheduling. Because Dynamic NICs are provisioned **just-in-time (JIT)**, the system splits cleanly into a **Cluster Control Plane** and a **Node Plane**:

```text
  Pod (spec.resourceClaims)
         │
         ▼
  ResourceClaim (Pending / unallocated)
         │
         ├───► Provisioner Controller (Cluster Deployment)
         │       - Watches unallocated ResourceClaims for driver "vpc-span.gke.io"
         │       - Reads VPCAttachmentConfig from DeviceClass / Claim opaque config
         │       - Checks whether existing attached Nodes already have capacity
         │       - Selects candidate Node + free VLAN ID (2..255)
         │       - Manages DynamicNICAttachment CR (per Node + Subnetwork)
         │       - Calls GCE instances.addNetworkInterface / deleteNetworkInterface
         │
         ▼ (GCE Dynamic NIC + Alias IP CIDR attached to VM)
  Node Agent (DaemonSet: DRA Kubelet Plugin + NRI Plugin)
         │       - Watches DynamicNICAttachments for its Node + GCE Metadata Server
         │       - Publishes 1 ResourceSlice device per Alias IP slot
         │
         ▼ (ResourceSlice matches Claim CEL selector)
  kube-scheduler
         │       - Allocates a unique IP-slot device to the ResourceClaim
         │       - Binds Pod to Node
         │
         ▼
  kubelet + containerd (NRI)
                 - NodePrepareResources persists Claim -> IP/VLAN mapping (bbolt)
                 - Primary GKE CNI sets up eth0
                 - NRI RunPodSandbox ensures host VLAN link <parent>.<vlan> is UP,
                   creates per-Pod ipvlan child, moves it into Pod netns,
                   and configures IP, MTU, and policy/subnet routes
```

---

## 3. API & Resource Model

Driver name: **`vpc-span.gke.io`**

### 3.1 `DeviceClass` & Opaque Configuration (`VPCAttachmentConfig`)

Cluster administrators (or platform teams) define a `DeviceClass` per target VPC subnetwork (analogous to a `StorageClass`). Using `opaque.parameters` for provisioning/plumbing parameters and CEL `selectors` for scheduling keeps the controller free of CEL parsing:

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
          device.attributes["vpc-span.gke.io"].project == "proj-b" &&
          device.attributes["vpc-span.gke.io"].region == "us-central1" &&
          device.attributes["vpc-span.gke.io"].subnetwork == "subnet-1"
  config:
    - opaque:
        driver: vpc-span.gke.io
        parameters:
          apiVersion: vpc-span.gke.io/v1alpha1
          kind: VPCAttachmentConfig
          subnetwork: projects/proj-b/regions/us-central1/subnetworks/subnet-1
          aliasPrefixLength: 27         # Allocates /27 (32 Alias IPs) per attached Node
          subnetworkRangeName: ""       # Optional secondary range name; empty = primary range
          interfaceName: net1           # Interface name inside Pod netns
          ipvlanMode: l2                # l2 | l3 | l3s (default: l2)
          routes:                       # Optional additional CIDRs routed via this NIC
            - dst: 10.200.0.0/16
```

Workloads consume the class using standard DRA manifests:

```yaml
apiVersion: resource.k8s.io/v1
kind: ResourceClaimTemplate
metadata:
  name: vpc-b-nic
spec:
  spec:
    devices:
      requests:
        - name: nic
          exactly:
            deviceClassName: vpc-b-subnet-1
---
apiVersion: v1
kind: Pod
metadata:
  name: app
spec:
  containers:
    - name: app
      image: busybox
      command: ["sleep", "3600"]
      resources:
        claims:
          - name: vpc-b
            request: nic
  resourceClaims:
    - name: vpc-b
      resourceClaimTemplateName: vpc-b-nic
```

### 3.2 `ResourceSlice` Layout (1 Device per Alias IP Slot)

When a Dynamic NIC is attached to a Node with an Alias IP CIDR (e.g., `10.20.0.32/27`), the Node Agent publishes **1 discrete device per usable Alias IP** in its node-scoped `ResourceSlice` (`resource.k8s.io/v1`). Because Kubernetes DRA restricts `DeviceAttribute.StringValue` to at most 64 characters, subnetwork identity is published as separate `project`, `region`, and `subnetwork` name attributes:

```yaml
devices:
  - name: nic0-vlan42-10-20-0-32
    attributes:
      vpc-span.gke.io/project:
        string: "proj-b"
      vpc-span.gke.io/region:
        string: "us-central1"
      vpc-span.gke.io/subnetwork:
        string: "subnet-1"
      vpc-span.gke.io/network:
        string: "vpc-b"
      vpc-span.gke.io/ip:
        string: "10.20.0.32"
      vpc-span.gke.io/vlan:
        int: 42
      vpc-span.gke.io/parentNIC:
        string: "nic0"
      vpc-span.gke.io/attachment:
        string: "<DynamicNICAttachment name>"
```

**Why discrete IP-slot devices:**
- Works on all Kubernetes `resource.k8s.io/v1` clusters without requiring alpha/beta `DRAConsumableCapacity` gates.
- **`kube-scheduler` acts as the distributed IPAM allocator**: once a `ResourceClaim` is allocated device `nic0-vlan42-10-20-0-32`, that IP is exclusively bound to that Claim with zero node-local IPAM races.

### 3.3 Internal CRD: `DynamicNICAttachment` (`vpc-span.gke.io/v1alpha1`)

Cluster-scoped CRD owned by the Provisioner Controller, keyed logically by **`(nodeName, subnetwork)`**:

- **Spec:**
  - `nodeName`: Kubernetes Node name
  - `project`, `zone`, `instanceName`: GCE VM coordinates (parsed from `node.spec.providerID`)
  - `parentNIC`: Parent vNIC name (default `nic0`)
  - `vlanID`: Allocated 802.1Q VLAN tag (`2..255`, unique per `(nodeName, parentNIC)`)
  - `subnetwork`: Full GCE subnetwork self-link / resource path
  - `aliasPrefixLength`: CIDR prefix length requested from GCP (e.g., `27` for `/27`)
  - `subnetworkRangeName`: Optional secondary range name
  - `idleTimeoutSeconds`: Cooldown before draining an unused attachment (default `120`)
- **Status:**
  - `phase`: `Pending` | `Attaching` | `Ready` | `Draining` | `Detaching` | `Failed`
  - `networkInterfaceName`: GCE dynamic NIC name (e.g., `nic0.42`)
  - `network`: Resolved GCE VPC network URI
  - `macAddress`: GCE-assigned MAC for the dynamic NIC
  - `primaryIP`: Primary IP assigned by GCE to the dynamic NIC (reserved on host, not handed to Pods)
  - `gatewayIP`: Subnet gateway IP (from GCE Metadata / Subnet)
  - `mtu`: Interface MTU
  - `aliasCIDRs`: Allocated Alias IP CIDR ranges (e.g., `["10.20.0.32/27"]`)
  - `totalIPs`, `allocatedClaims`: Capacity and active reference count
  - `lastUsedTime`: Timestamp used for idle cooldown before teardown
  - `conditions`: Standard Kubernetes conditions

---

## 4. Detailed Component Design

### 4.1 Provisioner Controller (`cmd/controller`)

Runs as a Deployment using Workload Identity (with leader election). Consists of three cooperating loops:

1. **Claim Demand Reconciler (`pkg/controller/provisioner.go`):**
   - Watches `ResourceClaim` objects (`resource.k8s.io/v1`).
   - Filters for unallocated claims (`claim.Status.Allocation == nil`) referencing a `DeviceClass` with `vpc-span.gke.io` config.
   - Extracts `VPCAttachmentConfig` (`subnetwork`, `aliasPrefixLength`, `subnetworkRangeName`).
   - Checks existing `Ready` / `Attaching` / `Pending` `DynamicNICAttachment` objects for `subnetwork`:
     - Counts free IP slots across Nodes that can plausibly host the requesting Pod (basic checks: Node `Ready`, unschedulable=false, taint/toleration match, `nodeSelector` match, allocatable CPU/memory headroom).
     - If sufficient unallocated capacity already exists (or is currently attaching) on eligible Nodes, **does nothing**—the new Pod will pack onto an existing Dynamic NIC as soon as `kube-scheduler` binds it.
     - Otherwise, selects a new candidate Node that:
       - Passes Pod eligibility predicates,
       - Has no existing `DynamicNICAttachment` for the same `subnetwork`,
       - Has Dynamic NIC quota headroom and an unused VLAN ID in `[2, 255]`.
     - Creates a `DynamicNICAttachment` CR (`Phase: Pending`) with finalizer `vpc-span.gke.io/finalizer`.

2. **Attachment Lifecycle Reconciler (`pkg/controller/attachment_reconciler.go`):**
   - Serializes GCE mutations **per Node** (via an in-process per-Node mutex/queue) because GCE rejects concurrent mutating network operations on the same VM.
   - **`Pending` → `Attaching` → `Ready`:**
     - Calls GCE `instances.addNetworkInterface` with `parentNicName`, `vlan`, `subnetwork`, and `aliasIpRanges: [{ipCidrRange: "/<prefix>", subnetworkRangeName}]`.
     - Waits for the zonal LRO to complete, then calls `instances.get` to record `networkInterfaceName`, `network`, `macAddress`, `primaryIP`, and the concrete assigned `aliasCIDRs`.
     - Transitions to `Ready`.
   - **Active Usage Tracking & Idle Cooldown:**
     - Counts `ResourceClaim`s whose `status.allocation.devices.results` reference devices belonging to this `DynamicNICAttachment`.
     - Updates `status.allocatedClaims` and `status.lastUsedTime`.
     - If `allocatedClaims == 0` for longer than `idleTimeoutSeconds` (and no pending unsatisfied claims need this subnet), transitions to `Draining`.
   - **2-Phase Safe Teardown (`Draining` → `Detaching` → Deleted):**
     - **Phase 1 (`Draining`):** Node Agent sees `phase == Draining` and removes all devices for this attachment from its `ResourceSlice`. Once the `ResourceSlice` no longer advertises those devices, the controller re-checks `ResourceClaim`s.
       - If a Pod raced in and got allocated before the `ResourceSlice` update took effect (`allocatedClaims > 0`), **abort drain** and transition back to `Ready`.
     - **Phase 2 (`Detaching`):** With 0 allocated claims and 0 published devices, call GCE `instances.deleteNetworkInterface?networkInterfaceName=nic0.<vlan>`.
     - On success (or `404` if the VM/NIC is already gone), remove the finalizer and delete the `DynamicNICAttachment`.

3. **Orphan Garbage Collector (`pkg/controller/gc.go`):**
   - Periodically reconciles managed Dynamic NICs on cluster Nodes against `DynamicNICAttachment` CRs and cleans up attachments whose Kubernetes `Node` no longer exists.

### 4.2 Node Agent (`cmd/node-agent`)

Runs as a privileged DaemonSet (`hostNetwork: true`, `CAP_NET_ADMIN`, `CAP_SYS_ADMIN`) on every eligible GKE Node.

1. **ResourceSlice Publisher (`pkg/dra/slice_publisher.go`):**
   - Watches `DynamicNICAttachment` objects with `spec.nodeName == <this node>` (supplemented by GCE Metadata Server queries for gateway/MTU when needed).
   - For each attachment in `Phase == Ready`, expands `status.aliasCIDRs` into individual IP-slot `Device` entries and publishes them to the cluster via Kubernetes' `resourceslice.Controller` (from `k8s.io/dynamic-resource-allocation/resourceslice`).
   - For any attachment in `Draining`, `Detaching`, or deleted, omits its devices from the `ResourceSlice` so `kube-scheduler` cannot schedule new Claims onto it.

2. **DRA Kubelet Plugin (`pkg/dra/plugin.go`):**
   - Registers with `kubelet` using `k8s.io/dynamic-resource-allocation/kubeletplugin`.
   - **`PrepareResourceClaims` (`NodePrepareResources`):**
     - Extracts the allocated device attributes (`ip`, `vlan`, `parentNIC`, `subnetwork`, `attachment`) and opaque `VPCAttachmentConfig` (`interfaceName`, `ipvlanMode`, `routes`) from each `ResourceClaim`.
     - Resolves the attachment's `macAddress`, `gatewayIP`, `mtu`, and subnet prefix length.
     - Persists the `claimUID → PreparedInterface` record in a local `bbolt` database (`/var/lib/vpc-span/state.db`) so restarts do not lose sandbox state.
     - Returns empty CDI devices (network plumbing happens via NRI when the Pod netns is created, matching DRANet's pattern).
   - **`UnprepareResourceClaims` (`NodeUnprepareResources`):**
     - Removes the `claimUID` record from `bbolt` and performs best-effort cleanup if any host-side resources remain.

3. **NRI Plugin (`pkg/nri/plugin.go`) & Netlink Plumber (`pkg/netns/`):**
   - Connects to containerd's NRI socket (`/var/run/nri/nri.sock`).
   - **`RunPodSandbox`:**
     - Looks up all prepared interfaces in `bbolt` matching `pod.UID` (via `ResourceClaim` `reservedFor` / pod UID mapping).
     - **Host VLAN setup (idempotent):** Finds the parent OS link corresponding to `parentNIC` (e.g., `nic0` → `ens4`/`eth0` via MAC match from GCE Metadata or configured parent name). Ensures Linux 802.1Q VLAN link `<parent>.<vlan>` exists, has the GCE-assigned MAC address, correct MTU, and is `UP` in the host netns.
     - **Per-Pod `ipvlan` setup:**
       - Creates a temporary `ipvlan` link on `<parent>.<vlan>` (`mode l2` / `l3` / `l3s`, `flag bridge`).
       - Moves the `ipvlan` link into the Pod's network namespace (`/proc/<pid>/ns/net` or sandbox Linux netns path).
       - Inside the Pod netns: renames the link to `interfaceName` (e.g., `net1`), sets MTU, brings it `UP`, assigns `<alias-ip>/<prefix>` (or `/32` in L3 mode), and configures:
         - Policy-based routing (`ip rule add from <alias-ip>/32 lookup <table>` + default route via `gatewayIP` on `net1` in `<table>`) so return traffic to the target VPC egresses `net1` without disturbing `eth0`'s main default route.
         - Any explicit destination routes from `VPCAttachmentConfig.routes` in the main table via `gatewayIP` on `net1`.
   - **`StopPodSandbox` / `RemovePodSandbox`:**
     - Linux automatically destroys the `ipvlan` child link when the Pod netns is torn down. The plugin cleans up any per-Pod runtime bookkeeping.
     - When a `DynamicNICAttachment` transitions to `Detaching`, the Node Agent also deletes the host-side `<parent>.<vlan>` link if still present.

---

## 5. End-to-End Sequences

### 5.1 First Pod on a Node (Cold Attach)
1. Pod created with `ResourceClaimTemplate` → `ResourceClaim` stays unallocated (`Pending`).
2. Provisioner Controller picks Node-1, allocates VLAN `42`, creates `DynamicNICAttachment` (`node-1`, `subnet-1`, `/27`).
3. Controller calls GCE `addNetworkInterface` (`nic0`, `vlan: 42`, `aliasIpRanges: ["/27"]`) → `status.phase = Ready` with `aliasCIDRs: ["10.20.0.32/27"]`.
4. Node-1 Agent publishes 32 IP-slot devices in its `ResourceSlice`.
5. `kube-scheduler` allocates `nic0-vlan42-10-20-0-32` to the Claim and binds Pod to Node-1.
6. `kubelet` calls `PrepareResourceClaims` → Node Agent persists Claim→`10.20.0.32` in `bbolt`.
7. Primary CNI sets up `eth0`; NRI `RunPodSandbox` ensures `ens4.42` is UP on host, creates `ipvlan` child `net1` (`10.20.0.32`) inside Pod netns with policy routes.

### 5.2 Second Pod for Same Subnet on Same Node (Warm Reuse)
1. Pod-2 created referencing the same `DeviceClass` → `ResourceClaim-2` created.
2. `ResourceSlice` on Node-1 already has 31 free IP slots (`10.20.0.33`..`10.20.0.63`).
3. `kube-scheduler` **immediately** allocates `nic0-vlan42-10-20-0-33` and binds Pod-2 to Node-1 — **zero GCE API calls**.
4. NRI `RunPodSandbox` reuses host `ens4.42` and attaches a second `ipvlan` child (`10.20.0.33`) inside Pod-2's netns.

### 5.3 Teardown (2-Phase Safe Drain)
1. Last Pod on Node-1 terminates → `ResourceClaim` deleted → `allocatedClaims` drops to `0`.
2. After `idleTimeoutSeconds`, Controller sets `DynamicNICAttachment.status.phase = Draining`.
3. Node-1 Agent removes all 32 devices from its `ResourceSlice`.
4. Controller verifies `allocatedClaims == 0` (no racing scheduler allocation), transitions to `Detaching`.
5. Node-1 Agent deletes host `ens4.42`; Controller calls GCE `deleteNetworkInterface(nic0.42)` and deletes the CR.

---

## 6. Security & IAM Requirements

- **Controller Service Account (Workload Identity):**
  - On the GKE cluster project: `compute.instances.get`, `compute.instances.updateNetworkInterface`, `compute.zoneOperations.get`.
  - On each target VPC / Shared VPC host project: `compute.subnetworks.use`, `compute.subnetworks.get`.
- **Node Agent DaemonSet:**
  - `hostNetwork: true`, `CAP_NET_ADMIN`, `CAP_SYS_ADMIN` (for netlink VLAN/ipvlan creation and `setns` into Pod netns).
  - Host mounts: `/var/lib/kubelet/plugins`, `/var/lib/kubelet/plugins_registry`, `/var/run/nri/nri.sock`, `/var/lib/vpc-span`, `/var/run/netns` (or containerd netns paths).
  - RBAC: read `DynamicNICAttachment`, read `ResourceClaim`, read/write `ResourceSlice` scoped to its own Node.

---

## 7. Known Limitations (Deferred for Initial Implementation)

- **IP / CIDR Conflicts:** Overlapping IP ranges between the GKE cluster VPC (Node/Pod/Service CIDRs) and target VPCs, or between multiple target VPCs attached to the same Node or Pod, are **not detected or mitigated**. Callers are responsible for ensuring non-overlapping CIDRs.
- **GKE Dataplane V2 (`anetd`/Cilium) Support:** GKE Dataplane V2 attaches Cilium TCX BPF hooks (`cil_from_netdev`/`cil_to_netdev`) on both `eth0` (`nic0`) and multi-network `eth1` (`nic1`) that drop 802.1Q VLAN frames (`VLAN traffic disallowed by VLAN filter`) by default. The controller detects Dataplane V2 (`kube-system/anetd` or `cilium-config`) automatically (`--dataplane-v2-mode=auto`) and anchors Dynamic NICs onto a secondary parent vNIC (`--secondary-parent-nic=nic1`, provisioned via `--enable-multi-networking` + `--additional-node-network`) to isolate queues/bandwidth and leave `eth0` untouched, paired with `--tcx-vlan-bypass=auto` on `node-agent` to short-circuit (`TCX_PASS`) active Dynamic NIC VLAN IDs on `eth1`. As an optional single-NIC fallback (no `nic1` node pool required), enabling `--tcx-fallback=true` on the controller falls back to `nic0` with `--tcx-vlan-bypass=auto|on` on `eth0`.
- **GCP Firewall Source Tags:** GCP firewall network tags apply only to a NIC's primary IP, not Alias IPs. Firewall rules in the target VPC must match Alias IP CIDR ranges instead of VM network tags.
- **Best-Effort Pre-Scheduling Placement:** The Provisioner Controller evaluates basic Pod scheduling predicates (Node readiness, taints, `nodeSelector`, allocatable CPU/mem) rather than embedding the full `kube-scheduler` pipeline; complex affinity/topology-spread edge cases rely on idle-attachment expiry and retry.
- **Shared Parent gVNIC Queues & Bandwidth:** Dynamic NICs share RX/TX queues and aggregate throughput with `nic0` with no per-Pod QoS/TC shaping.
- **Host Guest-Agent Coordination:** On GKE COS/Ubuntu nodes, `google-guest-agent` may auto-create VLAN links or run DHCP in the root netns. The Node Agent ensures the host VLAN link is UP without installing conflicting default routes; Phase 0 cluster validation should verify exact COS guest-agent behavior on the target GKE node image.
- **Dynamic NIC Primary IP Overhead:** Each attached Dynamic NIC consumes 1 primary IP on the target subnet in addition to its Alias IP CIDR block.

---

## 8. Repository Layout

```text
gke-vm-vpc-span/
├── design.md
├── Makefile
├── go.mod
├── api/v1alpha1/
│   ├── types.go                      # VPCAttachmentConfig + DynamicNICAttachment types & DeepCopy
│   └── register.go                   # Scheme registration
├── cmd/
│   ├── controller/main.go            # Cluster Provisioner Controller binary
│   └── node-agent/main.go            # Node DRA + NRI DaemonSet binary
├── pkg/
│   ├── gcp/
│   │   ├── client.go                 # ComputeClient interface + real GCE Compute v1 implementation
│   │   ├── metadata.go               # GCE Metadata Server client (NIC/MAC/gateway/MTU discovery)
│   │   └── fake.go                   # In-memory fake ComputeClient for tests
│   ├── ipam/
│   │   └── cidr.go                   # Alias CIDR expansion & deterministic device naming
│   ├── controller/
│   │   ├── config.go                 # DeviceClass + ResourceClaim opaque config extraction
│   │   ├── candidate.go              # Node eligibility filtering, VLAN allocation, headroom checks
│   │   ├── provisioner.go            # Unallocated ResourceClaim demand reconciler
│   │   ├── attachment_reconciler.go  # Per-Node serialized GCE attach/2-phase drain/detach
│   │   └── gc.go                     # Periodic orphan dynamic NIC garbage collector
│   ├── dra/
│   │   ├── store.go                  # bbolt persistent store for prepared Claim -> Interface state
│   │   ├── slice_publisher.go        # DynamicNICAttachment -> ResourceSlice builder & publisher
│   │   └── plugin.go                 # DRA kubeletplugin (Prepare/UnprepareResourceClaims)
│   ├── netns/
│   │   ├── plumber.go                # Cross-platform Plumber interface + specs
│   │   ├── plumber_linux.go          # Linux netlink: 802.1Q VLAN, ipvlan, netns move, IP & policy routes
│   │   └── plumber_stub.go           # Non-Linux stub for darwin development/testing
│   └── nri/
│       └── plugin.go                 # containerd NRI plugin (RunPodSandbox / StopPodSandbox)
├── deploy/
│   ├── crds/                         # DynamicNICAttachment CRD YAML
│   ├── controller/                   # Deployment, ServiceAccount, RBAC
│   ├── node-agent/                   # DaemonSet, ServiceAccount, RBAC
│   └── examples/                     # Sample DeviceClass, ResourceClaimTemplate, Pod
└── hack/
    └── phase0-spike.sh               # Single-node GKE Dynamic NIC + Alias IP + ipvlan validation script
```
