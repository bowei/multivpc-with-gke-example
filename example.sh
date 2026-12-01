#!/usr/bin/env bash
# End-to-end demo & A/B cluster testing script for gke-vm-vpc-span.
#
# Supports flipping between two GKE cluster slots ("a" and "b", e.g. vpc-span-demo-a
# and vpc-span-demo-b) so you can reset/recreate the standby cluster while running
# tests on the active cluster.
#
# Usage:
#   ./example.sh                  # Run build, deploy, and 3-Pod test on active cluster slot
#   ./example.sh run              # Same as above
#   ./example.sh init-both        # Create both cluster slots (standby async, active sync)
#   ./example.sh flip             # Flip active cluster slot (a <-> b)
#   ./example.sh reset-standby    # Delete & recreate the standby cluster (--async by default; pass --wait to block)
#   ./example.sh status           # Show active/standby slots and cluster statuses
#   ./example.sh cleanup [a|b|all]# Tear down one slot or all resources (default: all)
#
# Environment overrides:
#   CLUSTER_SLOT=a|b                     # Force target slot for this invocation
#   CLUSTER_PREFIX=vpc-span-demo         # Cluster name prefix (<prefix>-a, <prefix>-b)
#   DATAPLANE_V2=false|secondary-nic|tcx-bypass
#                                        # Cluster networking mode (default: false)
#                                        #   false:         standard VPC-native (nic0)
#                                        #   secondary-nic: Dataplane V2 + multi-networking + nic1 pool
#                                        #   tcx-bypass:    Dataplane V2 + nic0 with TCX VLAN-bypass fallback
#   PROJECT_ID, REGION, ZONE, MACHINE_TYPE, NODE_COUNT, RELEASE_CHANNEL, CLUSTER_VERSION
set -euo pipefail

PROJECT_ID="${PROJECT_ID:-$(gcloud config get-value project 2>/dev/null)}"
REGION="${REGION:-us-central1}"
ZONE="${ZONE:-${REGION}-a}"
CLUSTER_PREFIX="${CLUSTER_PREFIX:-vpc-span-demo}"
STATE_FILE="${STATE_FILE:-.vpc-span-active-slot}"
DATAPLANE_V2="${DATAPLANE_V2:-false}"
RELEASE_CHANNEL="${RELEASE_CHANNEL:-rapid}"
CLUSTER_VERSION="${CLUSTER_VERSION:-}"
MACHINE_TYPE="${MACHINE_TYPE:-n2-standard-4}"
NODE_COUNT="${NODE_COUNT:-2}"
AR_REPO="${AR_REPO:-vpc-span}"
IMAGE_TAG="${IMAGE_TAG:-$(date +%Y%m%d-%H%M%S)}"
GSA_NAME="${GSA_NAME:-vpc-span-controller}"
GSA_EMAIL="${GSA_NAME}@${PROJECT_ID}.iam.gserviceaccount.com"
DEMO_NS="${DEMO_NS:-vpc-span-demo}"

VPC_TRUNK_NAME="vpc-span-trunk"
SUBNET_TRUNK_NAME="subnet-span-trunk"
SUBNET_TRUNK_CIDR="10.200.0.0/24"

VPC1_NAME="vpc-extra-1"
SUBNET1_NAME="subnet-extra-1"
SUBNET1_CIDR="10.201.0.0/20"

VPC2_NAME="vpc-extra-2"
SUBNET2_NAME="subnet-extra-2"
SUBNET2_CIDR="10.202.0.0/20"

if [[ -z "${PROJECT_ID}" ]]; then
  echo "ERROR: PROJECT_ID is not set and gcloud default project is empty." >&2
  exit 1
fi

log() {
  echo ""
  echo "==> $*"
}

read_active_slot() {
  if [[ -n "${CLUSTER_SLOT:-}" ]]; then
    echo "${CLUSTER_SLOT}"
    return
  fi
  if [[ -f "${STATE_FILE}" ]]; then
    local s
    s="$(tr -d '[:space:]' < "${STATE_FILE}")"
    if [[ "${s}" == "a" || "${s}" == "b" ]]; then
      echo "${s}"
      return
    fi
  fi
  echo "a"
}

other_slot() {
  if [[ "$1" == "a" ]]; then
    echo "b"
  else
    echo "a"
  fi
}

cluster_name_for_slot() {
  echo "${CLUSTER_PREFIX}-$1"
}

ACTIVE_SLOT="$(read_active_slot)"
if [[ "${ACTIVE_SLOT}" != "a" && "${ACTIVE_SLOT}" != "b" ]]; then
  echo "ERROR: CLUSTER_SLOT must be 'a' or 'b', got '${ACTIVE_SLOT}'." >&2
  exit 1
fi
STANDBY_SLOT="$(other_slot "${ACTIVE_SLOT}")"
CLUSTER_NAME="${CLUSTER_NAME:-$(cluster_name_for_slot "${ACTIVE_SLOT}")}"
STANDBY_CLUSTER="$(cluster_name_for_slot "${STANDBY_SLOT}")"

IMAGE_PREFIX="${REGION}-docker.pkg.dev/${PROJECT_ID}/${AR_REPO}"
CONTROLLER_IMAGE="${IMAGE_PREFIX}/vpc-span-controller:${IMAGE_TAG}"
NODE_AGENT_IMAGE="${IMAGE_PREFIX}/vpc-span-node-agent:${IMAGE_TAG}"

cluster_exists() {
  gcloud container clusters describe "$1" \
    --project="${PROJECT_ID}" \
    --zone="${ZONE}" >/dev/null 2>&1
}

create_cluster() {
  local name="$1"
  local async_flag="${2:-}"

  if cluster_exists "${name}"; then
    log "GKE cluster ${name} already exists"
    return
  fi

  log "Creating GKE cluster ${name} in ${ZONE} (${NODE_COUNT}x ${MACHINE_TYPE}, DATAPLANE_V2=${DATAPLANE_V2})${async_flag:+ [async]}"
  local args=(
    --project="${PROJECT_ID}"
    --zone="${ZONE}"
    --machine-type="${MACHINE_TYPE}"
    --num-nodes="${NODE_COUNT}"
    --enable-gvnic
    --enable-ip-alias
    --workload-pool="${PROJECT_ID}.svc.id.goog"
  )
  case "${DATAPLANE_V2}" in
    secondary-nic)
      args+=(--enable-dataplane-v2 --enable-multi-networking)
      ;;
    tcx-bypass)
      args+=(--enable-dataplane-v2)
      ;;
    false|"")
      ;;
    *)
      echo "ERROR: invalid DATAPLANE_V2=${DATAPLANE_V2} (expected false|secondary-nic|tcx-bypass)" >&2
      exit 1
      ;;
  esac
  if [[ -n "${CLUSTER_VERSION}" ]]; then
    args+=(--cluster-version="${CLUSTER_VERSION}")
  else
    args+=(--release-channel="${RELEASE_CHANNEL}")
  fi
  if [[ "${async_flag}" == "--async" ]]; then
    args+=(--async)
  fi

  gcloud container clusters create "${name}" "${args[@]}"
}

ensure_secondary_nic_nodepool() {
  local cluster="$1"
  if [[ "${DATAPLANE_V2}" != "secondary-nic" ]]; then
    return
  fi
  create_vpc "${VPC_TRUNK_NAME}" "${SUBNET_TRUNK_NAME}" "${SUBNET_TRUNK_CIDR}"

  local pool_name="vpc-span-pool"
  if ! gcloud container node-pools describe "${pool_name}" --cluster="${cluster}" --project="${PROJECT_ID}" --zone="${ZONE}" >/dev/null 2>&1; then
    log "Creating multi-NIC node pool ${pool_name} on ${cluster} with --additional-node-network=${VPC_TRUNK_NAME}/${SUBNET_TRUNK_NAME} (nic1)"
    gcloud container node-pools create "${pool_name}" \
      --cluster="${cluster}" \
      --project="${PROJECT_ID}" \
      --zone="${ZONE}" \
      --machine-type="${MACHINE_TYPE}" \
      --num-nodes="${NODE_COUNT}" \
      --enable-gvnic \
      --additional-node-network="network=${VPC_TRUNK_NAME},subnetwork=${SUBNET_TRUNK_NAME}"
  else
    log "Multi-NIC node pool ${pool_name} already exists on ${cluster}"
  fi
}

wait_cluster_ready() {
  local name="$1"
  log "Waiting for GKE cluster ${name} to reach RUNNING state"
  for _ in $(seq 1 90); do
    local st
    st="$(gcloud container clusters describe "${name}" --project="${PROJECT_ID}" --zone="${ZONE}" --format='value(status)' 2>/dev/null || echo MISSING)"
    if [[ "${st}" == "RUNNING" ]]; then
      echo "Cluster ${name} is RUNNING."
      return 0
    fi
    if [[ "${st}" == "ERROR" || "${st}" == "DEGRADED" ]]; then
      echo "ERROR: Cluster ${name} entered status ${st}." >&2
      return 1
    fi
    echo "  ${name}: ${st}..."
    sleep 10
  done
  echo "ERROR: Timed out waiting for cluster ${name} to reach RUNNING." >&2
  return 1
}

cmd_status() {
  echo "Active slot:  ${ACTIVE_SLOT} (${CLUSTER_NAME})"
  echo "Standby slot: ${STANDBY_SLOT} (${STANDBY_CLUSTER})"
  echo ""
  for s in a b; do
    local name
    name="$(cluster_name_for_slot "${s}")"
    local st
    st="$(gcloud container clusters describe "${name}" --project="${PROJECT_ID}" --zone="${ZONE}" --format='value(status,currentMasterVersion)' 2>/dev/null || echo "NOT_FOUND")"
    local marker=" "
    [[ "${s}" == "${ACTIVE_SLOT}" ]] && marker="*"
    printf "  [%s] slot %s  %-24s  %s\n" "${marker}" "${s}" "${name}" "${st}"
  done
}

cmd_flip() {
  echo "${STANDBY_SLOT}" > "${STATE_FILE}"
  ACTIVE_SLOT="${STANDBY_SLOT}"
  STANDBY_SLOT="$(other_slot "${ACTIVE_SLOT}")"
  CLUSTER_NAME="$(cluster_name_for_slot "${ACTIVE_SLOT}")"
  STANDBY_CLUSTER="$(cluster_name_for_slot "${STANDBY_SLOT}")"
  log "Flipped active slot -> ${ACTIVE_SLOT} (${CLUSTER_NAME}); standby is now ${STANDBY_SLOT} (${STANDBY_CLUSTER})"

  if cluster_exists "${CLUSTER_NAME}"; then
    wait_cluster_ready "${CLUSTER_NAME}"
    gcloud container clusters get-credentials "${CLUSTER_NAME}" \
      --project="${PROJECT_ID}" \
      --zone="${ZONE}"
  else
    echo "Note: ${CLUSTER_NAME} does not exist yet; run './example.sh' to create and test on it."
  fi
  cmd_status
}

cmd_reset_standby() {
  local wait_mode="${1:-}"
  log "Resetting standby slot ${STANDBY_SLOT} (${STANDBY_CLUSTER}) while keeping active slot ${ACTIVE_SLOT} (${CLUSTER_NAME}) untouched"

  if cluster_exists "${STANDBY_CLUSTER}"; then
    log "Deleting standby cluster ${STANDBY_CLUSTER}"
    gcloud container clusters delete "${STANDBY_CLUSTER}" \
      --project="${PROJECT_ID}" \
      --zone="${ZONE}" \
      --quiet
  fi

  if [[ "${wait_mode}" == "--wait" ]]; then
    create_cluster "${STANDBY_CLUSTER}"
  else
    create_cluster "${STANDBY_CLUSTER}" "--async"
    log "Standby cluster ${STANDBY_CLUSTER} recreation started asynchronously. Continue testing on ${CLUSTER_NAME} or run './example.sh status'."
  fi
}

cmd_init_both() {
  ensure_apis_and_vpcs
  log "Initializing both cluster slots: standby ${STANDBY_CLUSTER} (async) and active ${CLUSTER_NAME} (sync)"
  create_cluster "${STANDBY_CLUSTER}" "--async"
  create_cluster "${CLUSTER_NAME}"
  echo "${ACTIVE_SLOT}" > "${STATE_FILE}"
  cmd_status
}

cmd_cleanup() {
  local target="${1:-all}"

  delete_slot() {
    local s="$1"
    local name
    name="$(cluster_name_for_slot "${s}")"
    if cluster_exists "${name}"; then
      log "Cleaning up demo namespace on ${name} (best-effort)"
      gcloud container clusters get-credentials "${name}" --project="${PROJECT_ID}" --zone="${ZONE}" 2>/dev/null || true
      kubectl delete namespace "${DEMO_NS}" --ignore-not-found --wait=true --timeout=120s 2>/dev/null || true

      log "Deleting GKE cluster ${name} in ${ZONE}"
      gcloud container clusters delete "${name}" \
        --project="${PROJECT_ID}" \
        --zone="${ZONE}" \
        --quiet || true
    else
      log "GKE cluster ${name} does not exist"
    fi
  }

  case "${target}" in
    a|b)
      delete_slot "${target}"
      ;;
    all)
      delete_slot a
      delete_slot b

      for vpc in "${VPC1_NAME}" "${VPC2_NAME}" "${VPC_TRUNK_NAME}"; do
        log "Deleting firewall rules, subnet, and VPC ${vpc}"
        gcloud compute firewall-rules delete "${vpc}-allow-internal" \
          --project="${PROJECT_ID}" --quiet 2>/dev/null || true
        local sub="subnet-${vpc#vpc-}"
        gcloud compute networks subnets delete "${sub}" \
          --project="${PROJECT_ID}" --region="${REGION}" --quiet 2>/dev/null || true
        gcloud compute networks delete "${vpc}" \
          --project="${PROJECT_ID}" --quiet 2>/dev/null || true
      done

      log "Deleting GSA ${GSA_EMAIL}"
      gcloud iam service-accounts delete "${GSA_EMAIL}" \
        --project="${PROJECT_ID}" --quiet 2>/dev/null || true

      rm -f "${STATE_FILE}"
      ;;
    *)
      echo "Usage: $0 cleanup [a|b|all]" >&2
      exit 1
      ;;
  esac

  log "Cleanup (${target}) complete."
}

create_vpc() {
  local vpc="$1"
  local subnet="$2"
  local cidr="$3"

  if ! gcloud compute networks describe "${vpc}" --project="${PROJECT_ID}" >/dev/null 2>&1; then
    log "Creating custom-mode VPC ${vpc}"
    gcloud compute networks create "${vpc}" \
      --project="${PROJECT_ID}" \
      --subnet-mode=custom
  else
    log "VPC ${vpc} already exists"
  fi

  if ! gcloud compute networks subnets describe "${subnet}" --project="${PROJECT_ID}" --region="${REGION}" >/dev/null 2>&1; then
    log "Creating subnetwork ${subnet} (${cidr}) in ${vpc}"
    gcloud compute networks subnets create "${subnet}" \
      --project="${PROJECT_ID}" \
      --network="${vpc}" \
      --region="${REGION}" \
      --range="${cidr}"
  else
    log "Subnetwork ${subnet} already exists"
  fi

  # Firewall rule matches on CIDR range (GCP network tags do not apply to Alias IPs).
  if ! gcloud compute firewall-rules describe "${vpc}-allow-internal" --project="${PROJECT_ID}" >/dev/null 2>&1; then
    log "Creating internal allow firewall rule for ${vpc} (${cidr})"
    gcloud compute firewall-rules create "${vpc}-allow-internal" \
      --project="${PROJECT_ID}" \
      --network="${vpc}" \
      --allow=icmp,tcp,udp \
      --source-ranges="${cidr}" \
      --destination-ranges="${cidr}"
  fi
}

ensure_apis_and_vpcs() {
  log "Ensuring required GCP APIs are enabled in ${PROJECT_ID}"
  gcloud services enable \
    compute.googleapis.com \
    container.googleapis.com \
    artifactregistry.googleapis.com \
    iam.googleapis.com \
    --project="${PROJECT_ID}"

  create_vpc "${VPC1_NAME}" "${SUBNET1_NAME}" "${SUBNET1_CIDR}"
  create_vpc "${VPC2_NAME}" "${SUBNET2_NAME}" "${SUBNET2_CIDR}"
}

cmd_run() {
  echo "${ACTIVE_SLOT}" > "${STATE_FILE}"
  log "Running end-to-end test on active slot ${ACTIVE_SLOT} (${CLUSTER_NAME}); standby is ${STANDBY_SLOT} (${STANDBY_CLUSTER})"

  # 1 & 2. APIs + VPCs
  ensure_apis_and_vpcs

  # 3. Active GKE cluster (+ multi-NIC node pool when DATAPLANE_V2=secondary-nic)
  create_cluster "${CLUSTER_NAME}"
  wait_cluster_ready "${CLUSTER_NAME}"
  ensure_secondary_nic_nodepool "${CLUSTER_NAME}"

  log "Fetching kubeconfig credentials for ${CLUSTER_NAME}"
  gcloud container clusters get-credentials "${CLUSTER_NAME}" \
    --project="${PROJECT_ID}" \
    --zone="${ZONE}"

  # 4. Configure IAM & Workload Identity for vpc-span-controller
  if ! gcloud iam service-accounts describe "${GSA_EMAIL}" --project="${PROJECT_ID}" >/dev/null 2>&1; then
    log "Creating GCP Service Account ${GSA_EMAIL}"
    gcloud iam service-accounts create "${GSA_NAME}" \
      --project="${PROJECT_ID}" \
      --display-name="GKE VM VPC-Span Controller"
  fi

  log "Granting Compute permissions to ${GSA_EMAIL}"
  gcloud projects add-iam-policy-binding "${PROJECT_ID}" \
    --member="serviceAccount:${GSA_EMAIL}" \
    --role="roles/compute.instanceAdmin.v1" \
    --condition=None >/dev/null

  gcloud projects add-iam-policy-binding "${PROJECT_ID}" \
    --member="serviceAccount:${GSA_EMAIL}" \
    --role="roles/compute.networkUser" \
    --condition=None >/dev/null

  log "Binding Workload Identity for vpc-span-system/vpc-span-controller"
  gcloud iam service-accounts add-iam-policy-binding "${GSA_EMAIL}" \
    --project="${PROJECT_ID}" \
    --role="roles/iam.workloadIdentityUser" \
    --member="serviceAccount:${PROJECT_ID}.svc.id.goog[vpc-span-system/vpc-span-controller]" >/dev/null

  # 5. Build and push controller & node-agent container images
  if ! gcloud artifacts repositories describe "${AR_REPO}" --project="${PROJECT_ID}" --location="${REGION}" >/dev/null 2>&1; then
    log "Creating Artifact Registry repository ${AR_REPO} in ${REGION}"
    gcloud artifacts repositories create "${AR_REPO}" \
      --project="${PROJECT_ID}" \
      --location="${REGION}" \
      --repository-format=docker
  fi

  log "Configuring Docker auth for ${REGION}-docker.pkg.dev"
  gcloud auth configure-docker "${REGION}-docker.pkg.dev" --quiet

  log "Building and pushing ${CONTROLLER_IMAGE} and ${NODE_AGENT_IMAGE} (linux/amd64)"
  if docker buildx version >/dev/null 2>&1; then
    docker buildx build --platform linux/amd64 --target controller -t "${CONTROLLER_IMAGE}" --push .
    docker buildx build --platform linux/amd64 --target node-agent -t "${NODE_AGENT_IMAGE}" --push .
  else
    docker build --platform linux/amd64 --target controller -t "${CONTROLLER_IMAGE}" .
    docker build --platform linux/amd64 --target node-agent -t "${NODE_AGENT_IMAGE}" .
    docker push "${CONTROLLER_IMAGE}"
    docker push "${NODE_AGENT_IMAGE}"
  fi

  # 6. Install CRD, controller, and node-agent onto the active GKE cluster
  log "Installing DynamicNICAttachment CRD"
  kubectl apply -f deploy/crds/dynamicnicattachments.yaml

  local ctrl_tcx_fallback="false"
  local agent_tcx_bypass="off"
  if [[ "${DATAPLANE_V2}" == "secondary-nic" ]]; then
    # GKE Dataplane V2 attaches Cilium TCX hooks to eth1 as well as eth0;
    # --tcx-vlan-bypass=auto automatically attaches our bypass shim only on eth1 (leaving eth0 untouched).
    agent_tcx_bypass="auto"
  elif [[ "${DATAPLANE_V2}" == "tcx-bypass" ]]; then
    ctrl_tcx_fallback="true"
    agent_tcx_bypass="auto"
  fi

  log "Installing vpc-span-controller (${CONTROLLER_IMAGE}, tcx-fallback=${ctrl_tcx_fallback})"
  sed \
    -e "s|gcr.io/PROJECT_ID/vpc-span-controller:latest|${CONTROLLER_IMAGE}|g" \
    -e "s|vpc-span-controller@PROJECT_ID.iam.gserviceaccount.com|${GSA_EMAIL}|g" \
    -e "s|--tcx-fallback=false|--tcx-fallback=${ctrl_tcx_fallback}|g" \
    deploy/controller/manifests.yaml | kubectl apply -f -

  log "Installing vpc-span-node-agent (${NODE_AGENT_IMAGE}, tcx-vlan-bypass=${agent_tcx_bypass})"
  sed \
    -e "s|gcr.io/PROJECT_ID/vpc-span-node-agent:latest|${NODE_AGENT_IMAGE}|g" \
    -e "s|--tcx-vlan-bypass=off|--tcx-vlan-bypass=${agent_tcx_bypass}|g" \
    deploy/node-agent/manifests.yaml | kubectl apply -f -

  log "Waiting for controller and node-agent rollouts"
  kubectl -n vpc-span-system rollout status deployment/vpc-span-controller --timeout=180s
  kubectl -n vpc-span-system rollout status daemonset/vpc-span-node-agent --timeout=180s

  # 7. Reset demo namespace for clean iterative re-runs, then deploy 3 Debian Pods:
  #    - pod-a: vpc-extra-1 (net1)
  #    - pod-b: vpc-extra-2 (net2)
  #    - pod-c: BOTH vpc-extra-1 (net1) and vpc-extra-2 (net2)
  if kubectl get namespace "${DEMO_NS}" >/dev/null 2>&1; then
    log "Resetting existing demo namespace ${DEMO_NS}"
    kubectl delete namespace "${DEMO_NS}" --wait=true --timeout=120s
  fi

  SUBNET1_URI="projects/${PROJECT_ID}/regions/${REGION}/subnetworks/${SUBNET1_NAME}"
  SUBNET2_URI="projects/${PROJECT_ID}/regions/${REGION}/subnetworks/${SUBNET2_NAME}"

  log "Creating DeviceClasses, ResourceClaimTemplates, and 3 Debian Pods in namespace ${DEMO_NS}"
  kubectl apply -f - <<EOF
apiVersion: v1
kind: Namespace
metadata:
  name: ${DEMO_NS}
---
apiVersion: resource.k8s.io/v1
kind: DeviceClass
metadata:
  name: vpc-extra-1
spec:
  selectors:
    - cel:
        expression: >-
          device.driver == "vpc-span.gke.io" &&
          device.attributes["vpc-span.gke.io"].project == "${PROJECT_ID}" &&
          device.attributes["vpc-span.gke.io"].region == "${REGION}" &&
          device.attributes["vpc-span.gke.io"].subnetwork == "${SUBNET1_NAME}"
  config:
    - opaque:
        driver: vpc-span.gke.io
        parameters:
          apiVersion: vpc-span.gke.io/v1alpha1
          kind: VPCAttachmentConfig
          subnetwork: ${SUBNET1_URI}
          aliasPrefixLength: 27
          interfaceName: net1
          ipvlanMode: l2
          routes:
            - dst: ${SUBNET1_CIDR}
---
apiVersion: resource.k8s.io/v1
kind: DeviceClass
metadata:
  name: vpc-extra-2
spec:
  selectors:
    - cel:
        expression: >-
          device.driver == "vpc-span.gke.io" &&
          device.attributes["vpc-span.gke.io"].project == "${PROJECT_ID}" &&
          device.attributes["vpc-span.gke.io"].region == "${REGION}" &&
          device.attributes["vpc-span.gke.io"].subnetwork == "${SUBNET2_NAME}"
  config:
    - opaque:
        driver: vpc-span.gke.io
        parameters:
          apiVersion: vpc-span.gke.io/v1alpha1
          kind: VPCAttachmentConfig
          subnetwork: ${SUBNET2_URI}
          aliasPrefixLength: 27
          interfaceName: net2
          ipvlanMode: l2
          routes:
            - dst: ${SUBNET2_CIDR}
---
apiVersion: resource.k8s.io/v1
kind: ResourceClaimTemplate
metadata:
  name: vpc-extra-1-nic
  namespace: ${DEMO_NS}
spec:
  spec:
    devices:
      requests:
        - name: nic
          exactly:
            deviceClassName: vpc-extra-1
---
apiVersion: resource.k8s.io/v1
kind: ResourceClaimTemplate
metadata:
  name: vpc-extra-2-nic
  namespace: ${DEMO_NS}
spec:
  spec:
    devices:
      requests:
        - name: nic
          exactly:
            deviceClassName: vpc-extra-2
---
# Pod A: attached to vpc-extra-1 (net1)
apiVersion: v1
kind: Pod
metadata:
  name: pod-a
  namespace: ${DEMO_NS}
spec:
  containers:
    - name: debian
      image: debian:bookworm-slim
      command:
        - sh
        - -c
        - "apt-get update -qq && apt-get install -y -qq iproute2 iputils-ping >/dev/null && sleep infinity"
      resources:
        claims:
          - name: extra1
            request: nic
  resourceClaims:
    - name: extra1
      resourceClaimTemplateName: vpc-extra-1-nic
---
# Pod B: attached to vpc-extra-2 (net2)
apiVersion: v1
kind: Pod
metadata:
  name: pod-b
  namespace: ${DEMO_NS}
spec:
  containers:
    - name: debian
      image: debian:bookworm-slim
      command:
        - sh
        - -c
        - "apt-get update -qq && apt-get install -y -qq iproute2 iputils-ping >/dev/null && sleep infinity"
      resources:
        claims:
          - name: extra2
            request: nic
  resourceClaims:
    - name: extra2
      resourceClaimTemplateName: vpc-extra-2-nic
---
# Pod C: attached to BOTH vpc-extra-1 (net1) and vpc-extra-2 (net2)
apiVersion: v1
kind: Pod
metadata:
  name: pod-c
  namespace: ${DEMO_NS}
spec:
  containers:
    - name: debian
      image: debian:bookworm-slim
      command:
        - sh
        - -c
        - "apt-get update -qq && apt-get install -y -qq iproute2 iputils-ping >/dev/null && sleep infinity"
      resources:
        claims:
          - name: extra1
            request: nic
          - name: extra2
            request: nic
  resourceClaims:
    - name: extra1
      resourceClaimTemplateName: vpc-extra-1-nic
    - name: extra2
      resourceClaimTemplateName: vpc-extra-2-nic
EOF

  # 8. Wait for all 3 Pods and verify Dynamic NICs + cross-VPC connectivity
  log "Waiting for pod-a, pod-b, and pod-c to become Ready (GCE Dynamic NIC attach + DRA scheduling)"
  kubectl -n "${DEMO_NS}" wait --for=condition=Ready pod/pod-a pod/pod-b pod/pod-c --timeout=300s

  log "Cluster state summary (${CLUSTER_NAME})"
  kubectl get dynamicnicattachments -o wide
  kubectl -n "${DEMO_NS}" get resourceclaims
  kubectl -n "${DEMO_NS}" get pods -o wide

  # Wait briefly for apt-get iproute2/iputils-ping inside each Debian Pod.
  for p in pod-a pod-b pod-c; do
    log "Waiting for iproute2 & ping inside ${p}"
    for _ in $(seq 1 30); do
      if kubectl -n "${DEMO_NS}" exec "${p}" -- sh -c "command -v ip >/dev/null && command -v ping >/dev/null"; then
        break
      fi
      sleep 2
    done
    echo "--- ${p} interfaces ---"
    kubectl -n "${DEMO_NS}" exec "${p}" -- ip -brief addr
  done

  POD_A_IP="$(kubectl -n "${DEMO_NS}" exec pod-a -- sh -c "ip -4 -o addr show dev net1 | awk '{print \$4}' | cut -d/ -f1")"
  POD_B_IP="$(kubectl -n "${DEMO_NS}" exec pod-b -- sh -c "ip -4 -o addr show dev net2 | awk '{print \$4}' | cut -d/ -f1")"

  log "Testing connectivity from pod-c -> pod-a (${POD_A_IP}) over vpc-extra-1 (net1)"
  kubectl -n "${DEMO_NS}" exec pod-c -- ping -I net1 -c 3 "${POD_A_IP}"

  log "Testing connectivity from pod-c -> pod-b (${POD_B_IP}) over vpc-extra-2 (net2)"
  kubectl -n "${DEMO_NS}" exec pod-c -- ping -I net2 -c 3 "${POD_B_IP}"

  log "Demo succeeded on slot ${ACTIVE_SLOT} (${CLUSTER_NAME})!"
  echo "  Flip slots:     ./example.sh flip"
  echo "  Reset standby:  ./example.sh reset-standby"
  echo "  Cleanup all:    ./example.sh cleanup all"
}

CMD="${1:-run}"
shift || true

case "${CMD}" in
  run)           cmd_run "$@" ;;
  init-both)     cmd_init_both "$@" ;;
  flip)          cmd_flip "$@" ;;
  reset-standby) cmd_reset_standby "$@" ;;
  status)        cmd_status "$@" ;;
  cleanup)       cmd_cleanup "$@" ;;
  *)
    echo "Unknown command: ${CMD}" >&2
    echo "Usage: $0 [run|init-both|flip|reset-standby|status|cleanup [a|b|all]]" >&2
    exit 1
    ;;
esac
