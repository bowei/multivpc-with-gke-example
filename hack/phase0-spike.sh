#!/usr/bin/env bash
# Phase 0 validation script: attaches a GCP Dynamic NIC with an Alias IP /27 range
# to a GKE node VM and inspects metadata, VLAN link, and ipvlan behavior.
set -euo pipefail

: "${PROJECT:?Set PROJECT (GKE node project)}"
: "${ZONE:?Set ZONE (e.g. us-central1-a)}"
: "${INSTANCE:?Set INSTANCE (GKE node VM name)}"
: "${SUBNETWORK:?Set SUBNETWORK (full projects/.../regions/.../subnetworks/... path)}"
PARENT_NIC="${PARENT_NIC:-nic0}"
VLAN_ID="${VLAN_ID:-42}"
ALIAS_PREFIX="${ALIAS_PREFIX:-27}"

echo "==> Attaching dynamic NIC ${PARENT_NIC}.${VLAN_ID} (${SUBNETWORK}, /${ALIAS_PREFIX}) to ${INSTANCE}..."
gcloud compute instances network-interfaces add "${INSTANCE}" \
  --project="${PROJECT}" \
  --zone="${ZONE}" \
  --parent-nic-name="${PARENT_NIC}" \
  --vlan="${VLAN_ID}" \
  --subnetwork="${SUBNETWORK}" \
  --aliases="/${ALIAS_PREFIX}"

echo "==> Inspecting GCE instance networkInterfaces..."
gcloud compute instances describe "${INSTANCE}" \
  --project="${PROJECT}" \
  --zone="${ZONE}" \
  --format="yaml(networkInterfaces)"

cat <<EOF

==> Next manual checks inside ${INSTANCE} (via gcloud compute ssh):
  1. Check GCE Metadata Server for dynamic NIC MAC, gateway, MTU, and ip-aliases:
     curl -sH 'Metadata-Flavor: Google' \\
       'http://metadata.google.internal/computeMetadata/v1/instance/network-interfaces/?recursive=true' | jq .

  2. Check host VLAN link and gVNIC offload flags:
     ip -d link show
     ethtool -k eth0 | grep -i vlan

  3. Test creating an ipvlan child inside a scratch netns:
     sudo ip netns add span-test
     sudo ip link add link eth0.${VLAN_ID} name span0 type ipvlan mode l2
     sudo ip link set span0 netns span-test
     sudo ip netns exec span-test ip link set span0 up
     sudo ip netns exec span-test ip addr add <ALIAS_IP>/<SUBNET_MASK> dev span0
     sudo ip netns exec span-test ip route add default via <GATEWAY_IP> dev span0
     sudo ip netns exec span-test ping -c 3 <TARGET_VPC_HOST_IP>

  4. Cleanup when done:
     sudo ip netns del span-test
     gcloud compute instances network-interfaces delete "${INSTANCE}" \\
       --project="${PROJECT}" --zone="${ZONE}" --network-interface="${PARENT_NIC}.${VLAN_ID}"
EOF
