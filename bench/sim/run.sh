#!/usr/bin/env bash
# Runs the simulated benchmark on a local kind cluster: Hafen and a CPU
# utilisation HorizontalPodAutoscaler, one after the other, each serving the
# mock model server set up like a GPU server (see mock.env), under the same
# burst load from the repo's load tester. Run it from anywhere with
# "make bench-sim" or bench/sim/run.sh.
#
# It creates its own kind cluster and deletes it on exit, also on errors and
# Ctrl-C, unless BENCH_SIM_KEEP is set. Nothing leaves the machine except the
# image and chart pulls kind and metrics-server need.
set -euo pipefail

here="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
root="$(cd "${here}/../.." && pwd)"
# shellcheck source-path=SCRIPTDIR source=../gpu/lib.sh
source "${here}/../gpu/lib.sh"

KIND="${KIND:-kind}"
KIND_NODE_IMAGE="${KIND_NODE_IMAGE:-}"
CLUSTER="${BENCH_SIM_CLUSTER:-hafen-bench-sim}"
BENCH_SIM_KEEP="${BENCH_SIM_KEEP:-}"
NAMESPACE="${NAMESPACE:-hafen-bench-sim}"
IMAGE_TAG="${IMAGE_TAG:-bench}"
RESULTS_DIR="${RESULTS_DIR:-${here}/results/$(date -u +%Y%m%dT%H%M%SZ)}"
METRICS_SERVER_CHART_VERSION="${METRICS_SERVER_CHART_VERSION:-3.13.0}"
# The operator removes one surplus pod per SCALE_DOWN_DELAY. The baseline
# HPA's scale-down window in manifests/baseline.yaml is the same minute.
SCALE_DOWN_DELAY="${SCALE_DOWN_DELAY:-1m}"

# The burst profile both setups get: a shorter version of the GPU kit's.
# BURST_IDLE is longer than the ModelDeployment's scaleToZeroAfter (1m), so
# Hafen can go to zero between bursts and the second burst is a cold start.
BURST_CONCURRENCY="${BURST_CONCURRENCY:-24}"
BURST_LENGTH="${BURST_LENGTH:-90s}"
BURST_IDLE="${BURST_IDLE:-3m}"
IDLE_CONCURRENCY="${IDLE_CONCURRENCY:-0}"
LOAD_DURATION="${LOAD_DURATION:-6m}"
MAX_TOKENS="${MAX_TOKENS:-128}"
REQUEST_TIMEOUT="${REQUEST_TIMEOUT:-5m}"
OBSERVE_AFTER="${OBSERVE_AFTER:-3m}"
SAMPLE_INTERVAL="${SAMPLE_INTERVAL:-5}"
SETUPS="${SETUPS:-hafen baseline}"

# The cluster gets its own kubeconfig, so the run never touches the user's
# current context.
export KUBECONFIG="${BENCH_SIM_KUBECONFIG:-${root}/bin/bench-sim.kubeconfig}"

# Both manifests name the simulated server's image; build it under that name.
sim_image="$(awk '$1 == "image:" && $2 ~ /^hafen-mock-sim:/ { print $2; exit }' "${here}/manifests/hafen.yaml")"
[[ -n "${sim_image}" ]] || die "no hafen-mock-sim image in manifests/hafen.yaml"

delete_cluster() {
	"${KIND}" delete cluster --name "${CLUSTER}" --kubeconfig "${KUBECONFIG}" >/dev/null 2>&1 ||
		"${KIND}" delete cluster --name "${CLUSTER}" --kubeconfig "${KUBECONFIG}" >/dev/null 2>&1
}

cleanup() {
	local rc=$?
	if [[ -n "${BENCH_SIM_KEEP}" ]]; then
		log "kept kind cluster ${CLUSTER}; use it with: export KUBECONFIG=${KUBECONFIG}"
	else
		log "deleting kind cluster ${CLUSTER}"
		delete_cluster || log "could not delete kind cluster ${CLUSTER}; run: ${KIND} delete cluster --name ${CLUSTER}"
	fi
	exit "${rc}"
}

create_cluster() {
	local args=(create cluster --name "${CLUSTER}" --kubeconfig "${KUBECONFIG}" --wait 120s)
	[[ -n "${KIND_NODE_IMAGE}" ]] && args+=(--image "${KIND_NODE_IMAGE}")
	mkdir -p "$(dirname "${KUBECONFIG}")"
	delete_cluster || true
	log "creating kind cluster ${CLUSTER}"
	"${KIND}" "${args[@]}" >/dev/null
}

build_images() {
	log "building the operator, router, load tester and mock images"
	docker build -q -t "hafen-operator:${IMAGE_TAG}" "${root}" >/dev/null
	docker build -q -f "${root}/cmd/router/Dockerfile" -t "hafen-router:${IMAGE_TAG}" "${root}" >/dev/null
	docker build -q -f "${root}/cmd/loadtest/Dockerfile" -t "hafen-loadtest:${IMAGE_TAG}" "${root}" >/dev/null
	docker build -q -f "${root}/runtimes/mock/Dockerfile" -t "hafen-mock:${IMAGE_TAG}" "${root}" >/dev/null
	# A ModelDeployment cannot set a runtime's environment, so the settings
	# are baked into the image both setups run.
	{
		echo "FROM hafen-mock:${IMAGE_TAG}"
		grep -v '^#' "${here}/mock.env" | grep . | sed 's/^/ENV /'
	} | docker build -q -t "${sim_image}" - >/dev/null
	log "loading the images into ${CLUSTER}"
	"${KIND}" load docker-image --name "${CLUSTER}" \
		"hafen-operator:${IMAGE_TAG}" "hafen-router:${IMAGE_TAG}" "hafen-loadtest:${IMAGE_TAG}" "${sim_image}" >/dev/null
}

metrics_api_ready() {
	kubectl get --raw /apis/metrics.k8s.io/v1beta1/nodes
}

install_platform() {
	# kind ships no metrics-server, and the baseline HPA needs one to read
	# CPU. kind's kubelets serve self-signed certificates.
	log "installing metrics-server ${METRICS_SERVER_CHART_VERSION}"
	helm upgrade --install metrics-server metrics-server \
		--repo https://kubernetes-sigs.github.io/metrics-server/ --version "${METRICS_SERVER_CHART_VERSION}" \
		--namespace kube-system --set 'args={--kubelet-insecure-tls}' --wait --timeout 5m >/dev/null
	wait_for 180 5 "the metrics API" metrics_api_ready

	# The mock loads no weights, so the weight downloader is off, as in the
	# e2e tests.
	log "installing Hafen from charts/hafen"
	helm upgrade --install hafen "${root}/charts/hafen" --namespace hafen-system --create-namespace \
		--set operator.image.repository=docker.io/library/hafen-operator \
		--set operator.image.tag="${IMAGE_TAG}" \
		--set operator.image.pullPolicy=Never \
		--set operator.scaleDownDelay="${SCALE_DOWN_DELAY}" \
		--set operator.weightDownloaderImage= \
		--set router.image.repository=docker.io/library/hafen-router \
		--set router.image.tag="${IMAGE_TAG}" \
		--set router.image.pullPolicy=Never \
		--wait --timeout 5m >/dev/null
	kubectl create namespace "${NAMESPACE}" --dry-run=client -o yaml | kubectl apply -f - >/dev/null
}

manifest_of() {
	case "$1" in
	hafen) echo "${here}/manifests/hafen.yaml" ;;
	baseline) echo "${here}/manifests/baseline.yaml" ;;
	*) die "unknown setup $1: want hafen or baseline" ;;
	esac
}

deployment_of() {
	case "$1" in
	hafen) echo bench-llm-stable ;;
	baseline) echo bench-llm-baseline ;;
	esac
}

selector_of() {
	case "$1" in
	hafen) echo hafen.dev/model-deployment=bench-llm ;;
	baseline) echo app.kubernetes.io/name=bench-llm-baseline ;;
	esac
}

url_of() {
	case "$1" in
	hafen) echo http://hafen-router.hafen-system ;;
	baseline) echo "http://bench-llm-baseline.${NAMESPACE}" ;;
	esac
}

pod_finished() {
	local phase
	phase="$(kubectl -n "${NAMESPACE}" get pod "$1" -o jsonpath='{.status.phase}')"
	[[ "${phase}" == Succeeded || "${phase}" == Failed ]]
}

# loadtest runs cmd/loadtest as pod $1 in the cluster, where the Services
# resolve, with "${@:4}" as its flags. It writes the JSON report to $2 and
# returns the load tester's exit code. $3 bounds the wait in seconds.
loadtest() {
	local name="$1" out="$2" timeout="$3" rc
	shift 3
	kubectl -n "${NAMESPACE}" delete pod "${name}" --ignore-not-found --wait >/dev/null
	kubectl -n "${NAMESPACE}" run "${name}" --image="hafen-loadtest:${IMAGE_TAG}" \
		--image-pull-policy=Never --restart=Never -- "$@" >/dev/null
	wait_for "${timeout}" 5 "load tester ${name}" pod_finished "${name}"
	kubectl -n "${NAMESPACE}" logs "${name}" >"${out}"
	rc="$(kubectl -n "${NAMESPACE}" get pod "${name}" -o jsonpath='{.status.containerStatuses[0].state.terminated.exitCode}')"
	kubectl -n "${NAMESPACE}" delete pod "${name}" --wait=false >/dev/null
	return "${rc:-1}"
}

# sample_timeline appends "t_seconds,desired,ready,pods" every
# SAMPLE_INTERVAL seconds, t from start epoch $3. pods counts pods scheduled
# to a node, ready or not, the way a pod holds a GPU while it loads; it is
# the column summarize.sh turns into pod-hours.
sample_timeline() {
	local setup="$1" out="$2" t0="$3" dep sel desired ready pods
	dep="$(deployment_of "${setup}")"
	sel="$(selector_of "${setup}")"
	echo "t_seconds,desired,ready,pods" >"${out}"
	while true; do
		desired="$(kubectl -n "${NAMESPACE}" get deploy "${dep}" -o jsonpath='{.spec.replicas}' 2>/dev/null || true)"
		ready="$(kubectl -n "${NAMESPACE}" get deploy "${dep}" -o jsonpath='{.status.readyReplicas}' 2>/dev/null || true)"
		pods="$(kubectl -n "${NAMESPACE}" get pods -l "${sel}" -o json 2>/dev/null |
			jq '[.items[] | select(.spec.nodeName != null and .metadata.deletionTimestamp == null and .status.phase != "Succeeded" and .status.phase != "Failed")] | length' ||
			true)"
		echo "$(($(date +%s) - t0)),${desired:-0},${ready:-0},${pods:-0}" >>"${out}"
		sleep "${SAMPLE_INTERVAL}"
	done
}

deployment_exists() {
	kubectl -n "${NAMESPACE}" get deploy "$1"
}

scaled_to_zero() {
	[[ "$(kubectl -n "${NAMESPACE}" get deploy bench-llm-stable -o jsonpath='{.spec.replicas}')" == 0 ]] &&
		[[ -z "$(kubectl -n "${NAMESPACE}" get pods -l "$(selector_of hafen)" -o name)" ]]
}

# warm_up checks the setup answers before the measured run. Hafen then has
# to be back at zero replicas, so its run starts the way it idles; the
# baseline starts from its one ready replica.
warm_up() {
	local setup="$1" dir="$2"
	log "${setup}: warm-up request"
	if [[ "${setup}" == baseline ]]; then
		kubectl -n "${NAMESPACE}" rollout status deploy/bench-llm-baseline --timeout=5m >/dev/null
	fi
	loadtest warmup "${dir}/warmup.json" 360 --url "$(url_of "${setup}")" --model bench-llm \
		--requests 1 --max-tokens 16 --timeout 5m --output json ||
		die "${setup}: warm-up request failed, see ${dir}/warmup.json"
	if [[ "${setup}" == hafen ]]; then
		log "hafen: waiting for scale to zero before the measured run"
		wait_for 600 5 "hafen to scale to zero" scaled_to_zero
	fi
}

collect() {
	local setup="$1" dir="$2"
	kubectl -n "${NAMESPACE}" get events --sort-by=.lastTimestamp >"${dir}/events.txt" || true
	kubectl -n "${NAMESPACE}" get pods -o wide >"${dir}/pods.txt" || true
	case "${setup}" in
	hafen) kubectl -n "${NAMESPACE}" get modeldeployment bench-llm -o yaml >"${dir}/modeldeployment.yaml" || true ;;
	baseline) kubectl -n "${NAMESPACE}" describe hpa bench-llm-baseline >"${dir}/hpa.txt" || true ;;
	esac
}

teardown_setup() {
	local setup="$1"
	log "${setup}: deleting"
	kubectl -n "${NAMESPACE}" delete --ignore-not-found --wait --timeout=5m -f "$(manifest_of "${setup}")" >/dev/null || true
	kubectl -n "${NAMESPACE}" wait pod -l "$(selector_of "${setup}")" --for=delete --timeout=5m >/dev/null 2>&1 || true
}

# seconds turns a Go duration made of m and s parts, such as 6m or 1m30s,
# into seconds.
seconds() {
	local d="$1" total=0
	[[ "${d}" =~ ^(([0-9]+)m)?(([0-9]+)s)?$ ]] || die "duration ${d}: use m and s only"
	total=$((${BASH_REMATCH[2]:-0} * 60 + ${BASH_REMATCH[4]:-0}))
	echo "${total}"
}

run_setup() {
	local setup="$1" dir="${RESULTS_DIR}/$1" t0 sampler rc=0 limit
	mkdir -p "${dir}"
	log "${setup}: deploying"
	kubectl -n "${NAMESPACE}" apply -f "$(manifest_of "${setup}")" >/dev/null
	wait_for 120 2 "deployment $(deployment_of "${setup}")" deployment_exists "$(deployment_of "${setup}")"
	warm_up "${setup}" "${dir}"

	t0="$(date +%s)"
	sample_timeline "${setup}" "${dir}/timeline.csv" "${t0}" &
	sampler=$!
	limit=$(($(seconds "${LOAD_DURATION}") + $(seconds "${REQUEST_TIMEOUT}") + 120))
	log "${setup}: burst load for ${LOAD_DURATION}"
	loadtest load "${dir}/loadtest.json" "${limit}" --url "$(url_of "${setup}")" --model bench-llm \
		--profile burst --concurrency "${IDLE_CONCURRENCY}" \
		--burst-concurrency "${BURST_CONCURRENCY}" --burst-length "${BURST_LENGTH}" --burst-idle "${BURST_IDLE}" \
		--duration "${LOAD_DURATION}" --max-tokens "${MAX_TOKENS}" --timeout "${REQUEST_TIMEOUT}" \
		--output json || rc=$?
	echo "${rc}" >"${dir}/loadtest.exitcode"
	log "${setup}: load done (exit ${rc}), observing scale-down for ${OBSERVE_AFTER}"
	sleep "$(seconds "${OBSERVE_AFTER}")"
	kill "${sampler}" 2>/dev/null || true
	wait "${sampler}" 2>/dev/null || true
	collect "${setup}" "${dir}"
	teardown_setup "${setup}"
}

write_meta() {
	jq -n \
		--arg kind_node_image "${KIND_NODE_IMAGE}" \
		--arg mock_env "$(grep -v '^#' "${here}/mock.env" | grep . | paste -sd ' ' -)" \
		--arg max_replicas "4" --arg scale_down_delay "${SCALE_DOWN_DELAY}" \
		--arg burst_concurrency "${BURST_CONCURRENCY}" --arg burst_length "${BURST_LENGTH}" \
		--arg burst_idle "${BURST_IDLE}" --arg idle_concurrency "${IDLE_CONCURRENCY}" \
		--arg duration "${LOAD_DURATION}" --arg max_tokens "${MAX_TOKENS}" \
		--arg observe_after "${OBSERVE_AFTER}" --arg sample_interval "${SAMPLE_INTERVAL}" \
		--arg commit "$(git -C "${root}" rev-parse HEAD 2>/dev/null || echo unknown)" \
		--arg started "$(date -u +%Y-%m-%dT%H:%M:%SZ)" \
		'$ARGS.named' >"${RESULTS_DIR}/meta.json"
}

main() {
	require_cmd "${KIND}" docker kubectl helm jq awk git
	mkdir -p "${RESULTS_DIR}"
	trap cleanup EXIT
	trap 'exit 130' INT TERM
	create_cluster
	build_images
	install_platform
	write_meta
	local setup
	for setup in ${SETUPS}; do
		run_setup "${setup}"
	done
	bash "${here}/../gpu/summarize.sh" "${RESULTS_DIR}"
	log "results in ${RESULTS_DIR}"
}

main "$@"
