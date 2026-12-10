#!/usr/bin/env bash
set -euo pipefail

SOURCE_CLUSTER="${SOURCE_CLUSTER:-servicer-backup-source}"
RESTORE_CLUSTER="${RESTORE_CLUSTER:-servicer-backup-restore}"
KIND_IMAGE="${KIND_IMAGE:-kindest/node:v1.37.0}"
# The restore Job only restores a `/backups/servicer-*` directory (the layout
# the backup CronJob writes), so the staged snapshot has to carry that name:
# anything else fails the pod on its first line and surfaces here as a five
# minute `kubectl wait` timeout. `hack/check-restore-rbac.py` keeps the two in
# sync.
BACKUP_DIR="${BACKUP_DIR:-$(pwd)/.e2e/servicer-$(date -u +%Y%m%d-%H%M%S)}"

require() {
  if ! command -v "$1" >/dev/null 2>&1; then
    echo "missing required command: $1" >&2
    exit 1
  fi
}

wait_for_jsonpath() {
  local resource="$1"
  local jsonpath="$2"
  local expected="$3"
  local timeout="${4:-120}"
  local start
  start="$(date +%s)"
  while true; do
    value="$(kubectl get "${resource}" -o "jsonpath=${jsonpath}" 2>/dev/null || true)"
    if [[ "${value}" == "${expected}" ]]; then
      return 0
    fi
    if (( "$(date +%s)" - start > timeout )); then
      echo "timed out waiting for ${resource} ${jsonpath}; last value: ${value}" >&2
      return 1
    fi
    sleep 2
  done
}

create_cluster() {
  local cluster="$1"
  if ! kind get clusters | grep -qx "${cluster}"; then
    kind create cluster --name "${cluster}" --image "${KIND_IMAGE}"
  fi
  kubectl config use-context "kind-${cluster}" >/dev/null
  kubectl apply -f config/crd/bases
  kubectl wait --for=condition=Established crd --all --timeout=90s
}

require kind
require kubectl
require go
require python3
require tar
# The restore Job runs in-cluster, so its tools image is built locally and
# loaded into the KinD node under the tag the manifest requests.
require docker

rm -rf "${BACKUP_DIR}"
mkdir -p "$(dirname "${BACKUP_DIR}")"

create_cluster "${SOURCE_CLUSTER}"
kubectl apply -k config/samples

# The sample ClusterTarget points at an empty placeholder kubeconfig, so the
# manager would keep the target in PendingCredentials and demo-prod would stay
# PendingPlacement forever. Point the connection Secret at this source cluster
# (same patch pattern as hack/demo-setup.sh).
mkdir -p .e2e
kind get kubeconfig --name "${SOURCE_CLUSTER}" > .e2e/local-dev-kubeconfig
kubectl create secret generic local-dev-kubeconfig \
  --namespace servicer-system \
  --from-file=kubeconfig=.e2e/local-dev-kubeconfig \
  --dry-run=client -o yaml | kubectl apply -f -

go run ./cmd/manager --metrics-bind-address=:0 --health-probe-bind-address=:18082 --delivery-root .e2e/source-delivery &
MANAGER_PID="$!"
trap 'kill "${MANAGER_PID}" >/dev/null 2>&1 || true' EXIT
wait_for_jsonpath "tenant/demo" "{.status.phase}" "Ready"
wait_for_jsonpath "project/demo-prod" "{.status.phase}" "Ready"
wait_for_jsonpath "serviceclass/namespace" "{.status.phase}" "Ready"
wait_for_jsonpath "serviceplan/namespace-team" "{.status.phase}" "Ready"
kubectl apply -f - <<'EOF'
apiVersion: platform.servicer.io/v1alpha1
kind: ServiceInstance
metadata:
  name: backup-namespace
spec:
  projectRef:
    name: demo-prod
  serviceClassRef:
    name: namespace
  servicePlanRef:
    name: namespace-team
  deletionPolicy: delete
  exposure:
    mode: cluster-internal
  secretPolicy:
    deliveryMode: manual
EOF
# The namespace adapter renders Namespace, ResourceQuota, LimitRange and
# NetworkPolicy (see internal/adapters/namespace_adapter_test.go).
wait_for_jsonpath "serviceinstance/backup-namespace" "{.status.artifact.count}" "4"
./hack/control-plane-backup.sh backup "${BACKUP_DIR}"
kill "${MANAGER_PID}" >/dev/null 2>&1 || true
trap - EXIT

create_cluster "${RESTORE_CLUSTER}"

# In-cluster restore. The restore path applies objects, so it must run with the
# restore ServiceAccount from `config/backup/restore`, not the operator's admin
# kubeconfig: `servicer-control-plane-backup` only has get/list, and a local
# admin restore can never surface a missing RBAC rule.
TOOLS_IMAGE="${TOOLS_IMAGE:-ghcr.io/sindef/servicer-tools:v0.1.0}"
BACKUP_NAME="$(basename "${BACKUP_DIR}")"
# The Job's own guard accepts only `/backups/servicer-*`. Fail here with the
# reason instead of inside the pod, where it reads as a wait timeout.
case "${BACKUP_NAME}" in
  servicer-*) ;;
  *)
    echo "BACKUP_DIR must end in a servicer-* directory name so the restore Job accepts it (got: ${BACKUP_NAME})" >&2
    exit 1
    ;;
esac
REMOTE_BACKUP_PATH="/backups/${BACKUP_NAME}"

# Build the tools image under the tag the rendered Job requests so the manifest
# runs exactly as `hack/render-control-plane-restore.sh` emits it.
docker build -f Containerfile.tools -t "${TOOLS_IMAGE}" .
kind load docker-image --name "${RESTORE_CLUSTER}" "${TOOLS_IMAGE}"

# The Job mounts the backups PVC, and its ServiceAccount lives in
# servicer-system, so both have to exist before the Job is created.
kubectl create namespace servicer-system --dry-run=client -o yaml | kubectl apply -f -
kubectl apply -f - <<'EOF'
apiVersion: v1
kind: PersistentVolumeClaim
metadata:
  name: servicer-control-plane-backups
  namespace: servicer-system
spec:
  accessModes: ["ReadWriteOnce"]
  resources:
    requests:
      storage: 1Gi
EOF

# Stage the snapshot on the PVC with a seed pod: the backup directory only
# exists on this workstation.
kubectl apply -f - <<EOF
apiVersion: v1
kind: Pod
metadata:
  name: restore-backup-seed
  namespace: servicer-system
spec:
  restartPolicy: Never
  containers:
    - name: seed
      image: ${TOOLS_IMAGE}
      command: ["/bin/sh", "-c", "sleep 600"]
      volumeMounts:
        - name: backups
          mountPath: /backups
  volumes:
    - name: backups
      persistentVolumeClaim:
        claimName: servicer-control-plane-backups
EOF
kubectl -n servicer-system wait --for=condition=Ready pod/restore-backup-seed --timeout=180s
kubectl cp "${BACKUP_DIR}" "servicer-system/restore-backup-seed:/backups/"
kubectl -n servicer-system delete pod restore-backup-seed --wait=true --timeout=120s

# Apply the shipped restore ServiceAccount/ClusterRole first. The assertions
# below run against the overlay's own identity, so on a fresh cluster this has
# to exist before `kubectl auth can-i` can answer for it.
kubectl apply -f config/backup/restore/control-plane-restore-rbac.yaml

# The restore identity must be able to apply and must not be a back door to
# cluster-admin: if the write verbs are still missing here, the Job below fails
# on the first `kubectl apply` inside hack/control-plane-backup.sh restore.
RESTORE_SA="system:serviceaccount:servicer-system:servicer-control-plane-restore"
for ability in \
  "create namespaces" \
  "patch namespaces" \
  "create secrets" \
  "patch configmaps" \
  "create serviceaccounts" \
  "patch rolebindings.rbac.authorization.k8s.io" \
  "patch tenants.platform.servicer.io"; do
  read -r verb resource <<<"${ability}"
  if ! kubectl auth can-i "${verb}" "${resource}" --as="${RESTORE_SA}" >/dev/null; then
    echo "restore ServiceAccount cannot ${verb} ${resource}" >&2
    exit 1
  fi
done
for ability in \
  "delete secrets" \
  "delete namespaces" \
  "create clusterrolebindings.rbac.authorization.k8s.io"; do
  read -r verb resource <<<"${ability}"
  if kubectl auth can-i "${verb}" "${resource}" --as="${RESTORE_SA}" >/dev/null; then
    echo "restore ServiceAccount must not be able to ${verb} ${resource}" >&2
    exit 1
  fi
done

bash hack/render-control-plane-restore.sh "${REMOTE_BACKUP_PATH}" | kubectl apply -f -
if ! kubectl -n servicer-system wait --for=condition=complete \
  job/servicer-control-plane-restore --timeout=300s; then
  kubectl -n servicer-system describe job servicer-control-plane-restore >&2 || true
  kubectl -n servicer-system logs job/servicer-control-plane-restore >&2 || true
  exit 1
fi
kubectl -n servicer-system logs job/servicer-control-plane-restore

kubectl get tenant/demo >/dev/null
kubectl get project/demo-prod >/dev/null
kubectl get serviceinstance/backup-namespace >/dev/null

echo "Backup/restore e2e passed in-cluster with ${RESTORE_SA} using ${BACKUP_DIR}."
