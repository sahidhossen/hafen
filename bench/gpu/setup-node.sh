#!/usr/bin/env bash
# Runs on the GPU instance, as root, from the repository root. Installs k3s
# with the NVIDIA runtime as default, the NVIDIA device plugin and Helm,
# builds the Hafen images from this checkout and installs the local chart.
set -euo pipefail

# shellcheck source-path=SCRIPTDIR source=lib.sh
source "$(dirname "${BASH_SOURCE[0]}")/lib.sh"

K3S_VERSION="${K3S_VERSION:-v1.34.2+k3s1}"
HELM_VERSION="${HELM_VERSION:-v4.3.2}"
DEVICE_PLUGIN_VERSION="${DEVICE_PLUGIN_VERSION:-0.17.1}"
IMAGE_TAG="${IMAGE_TAG:-bench}"

export KUBECONFIG=/etc/rancher/k3s/k3s.yaml

[[ "$(id -u)" == 0 ]] || die "run as root on the benchmark instance"
[[ -f charts/hafen/Chart.yaml ]] || die "run from the repository root"
require_cmd curl docker nvidia-smi

log "GPU: $(nvidia-smi --query-gpu=name,memory.total --format=csv,noheader | paste -sd ';' -)"

if ! command -v k3s >/dev/null 2>&1; then
	log "installing k3s ${K3S_VERSION}"
	# k3s finds the NVIDIA container runtime from the toolkit on the GPU
	# image. Making it the default runtime lets GPU pods run without a
	# runtimeClassName, so the Hafen pods need no benchmark-only settings.
	curl -sfL https://get.k3s.io |
		INSTALL_K3S_VERSION="${K3S_VERSION}" \
			INSTALL_K3S_EXEC="--default-runtime=nvidia --disable=traefik --write-kubeconfig-mode=600" sh -
fi
wait_for 300 5 "the k3s node" kubectl wait node --all --for=condition=Ready --timeout=5s

if ! command -v helm >/dev/null 2>&1; then
	log "installing helm ${HELM_VERSION}"
	tmp="$(mktemp -d)"
	curl -sfL "https://get.helm.sh/helm-${HELM_VERSION}-linux-amd64.tar.gz" | tar -xz -C "${tmp}"
	install -m 0755 "${tmp}/linux-amd64/helm" /usr/local/bin/helm
	rm -rf "${tmp}"
fi

log "installing the NVIDIA device plugin ${DEVICE_PLUGIN_VERSION}"
helm upgrade --install nvidia-device-plugin nvidia-device-plugin \
	--repo https://nvidia.github.io/k8s-device-plugin --version "${DEVICE_PLUGIN_VERSION}" \
	--namespace nvidia-device-plugin --create-namespace --wait --timeout 5m
gpu_allocatable() {
	local n
	n="$(kubectl get nodes -o jsonpath='{.items[0].status.allocatable.nvidia\.com/gpu}')"
	[[ -n "${n}" && "${n}" -gt 0 ]]
}
wait_for 300 5 "nvidia.com/gpu on the node" gpu_allocatable
log "node has $(kubectl get nodes -o jsonpath='{.items[0].status.allocatable.nvidia\.com/gpu}') GPU(s)"

log "building the Hafen images"
docker build -q -t "hafen-operator:${IMAGE_TAG}" . >/dev/null
docker build -q -f cmd/router/Dockerfile -t "hafen-router:${IMAGE_TAG}" . >/dev/null
docker build -q -f cmd/loadtest/Dockerfile -t "hafen-loadtest:${IMAGE_TAG}" . >/dev/null
log "importing the images into k3s"
docker save "hafen-operator:${IMAGE_TAG}" "hafen-router:${IMAGE_TAG}" | k3s ctr images import - >/dev/null

log "installing Hafen from charts/hafen"
helm upgrade --install hafen charts/hafen --namespace hafen-system --create-namespace \
	--set operator.image.repository=docker.io/library/hafen-operator \
	--set operator.image.tag="${IMAGE_TAG}" \
	--set operator.image.pullPolicy=Never \
	--set router.image.repository=docker.io/library/hafen-router \
	--set router.image.tag="${IMAGE_TAG}" \
	--set router.image.pullPolicy=Never \
	--wait --timeout 5m
log "node ready"
