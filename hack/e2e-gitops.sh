#!/usr/bin/env bash
set -euo pipefail

CLUSTER="${CLUSTER:-servicer-gitops-e2e}"
KIND_IMAGE="${KIND_IMAGE:-kindest/node:v1.37.0}"
DELIVERY_REMOTE="${DELIVERY_REMOTE:-$(pwd)/.e2e/servicer-delivery.git}"
DELIVERY_WORKTREE="${DELIVERY_WORKTREE:-$(pwd)/.e2e/servicer-delivery}"
DELIVERY_ROOT="${DELIVERY_ROOT:-$(pwd)/.e2e/generated}"
INSTANCE_NAME="${INSTANCE_NAME:-gitops-namespace}"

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

require kind
require kubectl
require git
require go
require curl
require tar

# The manager executes the Helm CLI from the fixed path /helm (see
# Containerfile.manager), which only exists inside the container image. This
# script runs the manager directly on the CI host, so install the pinned Helm
# release there before starting it; without it the ClusterTarget reconciler
# fails every chart-based operator package install with
# "fork/exec /helm: no such file or directory" and the suite never reaches a
# healthy target.
HELM_VERSION="$(awk -F= '/^ARG HELM_VERSION=/{print $2; exit}' Containerfile.manager)"
[[ -n "${HELM_VERSION}" ]] || { echo "unable to determine HELM_VERSION" >&2; exit 1; }
if [[ ! -x /helm ]]; then
  helm_tmp="$(mktemp -d)"
  trap 'rm -rf "${helm_tmp}"' EXIT
  curl -fsSL "https://get.helm.sh/helm-${HELM_VERSION}-linux-amd64.tar.gz" -o "${helm_tmp}/helm.tar.gz"
  tar -xzf "${helm_tmp}/helm.tar.gz" -C "${helm_tmp}"
  sudo install -m 0755 "${helm_tmp}/linux-amd64/helm" /helm
fi

mkdir -p .e2e
rm -rf "${DELIVERY_REMOTE}" "${DELIVERY_WORKTREE}" "${DELIVERY_ROOT}"
git init --bare "${DELIVERY_REMOTE}"
git clone "${DELIVERY_REMOTE}" "${DELIVERY_WORKTREE}"
git -C "${DELIVERY_WORKTREE}" config user.email servicer@example.com
git -C "${DELIVERY_WORKTREE}" config user.name Servicer
touch "${DELIVERY_WORKTREE}/README.md"
git -C "${DELIVERY_WORKTREE}" add README.md
git -C "${DELIVERY_WORKTREE}" commit -m "seed delivery repo"
git -C "${DELIVERY_WORKTREE}" branch -M main
git -C "${DELIVERY_WORKTREE}" push origin main
rm -rf "${DELIVERY_WORKTREE}"

if ! kind get clusters | grep -qx "${CLUSTER}"; then
  kind create cluster --name "${CLUSTER}" --image "${KIND_IMAGE}"
fi
kubectl config use-context "kind-${CLUSTER}" >/dev/null
kubectl apply -f config/crd/bases
kubectl wait --for=condition=Established crd --all --timeout=90s
kubectl apply -k config/samples

# The sample ClusterTarget points at an empty placeholder kubeconfig, so the
# manager would keep the target in PendingCredentials and demo-prod would stay
# PendingPlacement forever. Point the connection Secret at this cluster (same
# patch pattern as hack/demo-setup.sh and hack/e2e-backup-restore.sh). The
# manager runs on the host, so the kind kubeconfig server address is reachable.
kind get kubeconfig --name "${CLUSTER}" > .e2e/local-dev-kubeconfig
kubectl create secret generic local-dev-kubeconfig \
  --namespace servicer-system \
  --from-file=kubeconfig=.e2e/local-dev-kubeconfig \
  --dry-run=client -o yaml | kubectl apply -f -

kubectl create namespace argocd --dry-run=client -o yaml | kubectl apply -f -
kubectl apply -n argocd -f https://raw.githubusercontent.com/argoproj/argo-cd/v2.13.3/manifests/install.yaml
kubectl wait -n argocd --for=condition=Available deploy/argocd-repo-server --timeout=180s

go test ./internal/deliveryrepo ./internal/controllers

go run ./cmd/manager \
  --metrics-bind-address=:0 \
  --health-probe-bind-address=:18081 \
  --delivery-root "${DELIVERY_ROOT}" \
  --delivery-repo-url "file://${DELIVERY_REMOTE}" \
  --delivery-repo-ref main \
  --delivery-repo-path generated/delivery \
  --delivery-repo-worktree "${DELIVERY_WORKTREE}" \
  --delivery-repo-auto-commit=true \
  --delivery-repo-auto-push=true \
  --delivery-repo-branch main \
  --argocd-namespace argocd &
MANAGER_PID="$!"
trap 'kill "${MANAGER_PID}" >/dev/null 2>&1 || true' EXIT

wait_for_jsonpath "tenant/demo" "{.status.phase}" "Ready"
# The target validates and then reconciles the operator packages required by the
# published ServiceClasses, so allow the first ClusterTarget status update to
# take longer than the default two minutes before failing.
wait_for_jsonpath "clustertarget/local-dev" "{.status.reachable}" "true" 300
wait_for_jsonpath "project/demo-prod" "{.status.phase}" "Ready" 300
wait_for_jsonpath "serviceclass/namespace" "{.status.phase}" "Ready"
wait_for_jsonpath "serviceplan/namespace-team" "{.status.phase}" "Ready"

kubectl delete "serviceinstance/${INSTANCE_NAME}" --ignore-not-found >/dev/null
kubectl apply -f - <<EOF
apiVersion: platform.servicer.io/v1alpha1
kind: ServiceInstance
metadata:
  name: ${INSTANCE_NAME}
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
wait_for_jsonpath "serviceinstance/${INSTANCE_NAME}" "{.status.artifact.count}" "4"
commit="$(git --git-dir "${DELIVERY_REMOTE}" rev-parse refs/heads/main)"
if [[ -z "${commit}" ]]; then
  echo "delivery repo did not receive a commit" >&2
  exit 1
fi
APP_NAME="demo-prod-${INSTANCE_NAME}"
kubectl get -n argocd "application/${APP_NAME}" >/dev/null
source_path="$(kubectl get -n argocd "application/${APP_NAME}" -o jsonpath='{.spec.source.path}')"
if [[ "${source_path}" != generated/delivery/*"${INSTANCE_NAME}" ]]; then
  echo "unexpected Argo CD source path: ${source_path}" >&2
  exit 1
fi

echo "GitOps e2e passed: ServiceInstance published commit ${commit} and created Argo CD Application ${APP_NAME}."
