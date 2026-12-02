#!/usr/bin/env bash
# Runs on the GPU instance after setup-node.sh, from the repository root.
# Deploys each setup in turn, sends it the same burst load with the repo's
# load tester and writes the results under RESULTS_DIR/<setup>/.
#
#   bench.sh run              run every setup in SETUPS
#   bench.sh render <setup>   print the manifests of a setup (hafen|baseline)
#
# Only one setup runs at a time, so both get the same GPUs.
set -euo pipefail

# shellcheck source-path=SCRIPTDIR source=lib.sh
source "$(dirname "${BASH_SOURCE[0]}")/lib.sh"

here="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"

SETUPS="${SETUPS:-hafen baseline}"
MODEL="${MODEL:-mistralai/Mistral-7B-Instruct-v0.3}"
REVISION="${REVISION:-main}"
# MAX_REPLICAS defaults to the GPUs on the node, so neither setup gets a
# replica it could never schedule.
MAX_REPLICAS="${MAX_REPLICAS:-}"
NAMESPACE="${NAMESPACE:-${BENCH_NAME}}"
HF_TOKEN_FILE="${HF_TOKEN_FILE:-/root/.hf_token}"
RESULTS_DIR="${RESULTS_DIR:-/root/hafen-results}"
IMAGE_TAG="${IMAGE_TAG:-bench}"

# The burst profile both setups get. Between bursts the load drops to
# IDLE_CONCURRENCY; with 0 and BURST_IDLE above scaleToZeroAfter, Hafen goes
# to zero between bursts and every burst after the first is a cold start.
BURST_CONCURRENCY="${BURST_CONCURRENCY:-32}"
BURST_LENGTH="${BURST_LENGTH:-2m}"
BURST_IDLE="${BURST_IDLE:-3m}"
IDLE_CONCURRENCY="${IDLE_CONCURRENCY:-0}"
LOAD_DURATION="${LOAD_DURATION:-15m}"
MAX_TOKENS="${MAX_TOKENS:-256}"
# A request held by the router during a cold start waits for the model to
# load, so the per-request timeout covers a cold start.
REQUEST_TIMEOUT="${REQUEST_TIMEOUT:-15m}"
# OBSERVE_AFTER keeps sampling replicas after the load ends, to record how
# each setup scales down. Both setups are observed for the same time.
OBSERVE_AFTER="${OBSERVE_AFTER:-5m}"
SAMPLE_INTERVAL="${SAMPLE_INTERVAL:-5}"

export KUBECONFIG="${KUBECONFIG:-/etc/rancher/k3s/k3s.yaml}"

# render prints the manifests of setup $1 with the model, revision and
# replica limit of this run.
render() {
	local file
	case "$1" in
	hafen) file="${here}/manifests/hafen.yaml" ;;
	baseline) file="${here}/manifests/baseline.yaml" ;;
	*) die "unknown setup $1: want hafen or baseline" ;;
	esac
	sed \
		-e "s|mistralai/Mistral-7B-Instruct-v0.3|${MODEL}|" \
		-e "s|^\(    revision:\) main$|\1 ${REVISION}|" \
		-e "/^            - --revision$/{n;s|- main$|- ${REVISION}|;}" \
		-e "s|^\(  *maxReplicas:\) 1$|\1 ${MAX_REPLICAS:-1}|" \
		"${file}"
}

# Per setup: the Deployment that runs the model, its pod selector and the
# base URL the load tester sends to.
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
	local ip
	case "$1" in
	hafen) ip="$(kubectl -n hafen-system get svc hafen-router -o jsonpath='{.spec.clusterIP}')" ;;
	baseline) ip="$(kubectl -n "${NAMESPACE}" get svc bench-llm-baseline -o jsonpath='{.spec.clusterIP}')" ;;
	esac
	echo "http://${ip}"
}

# loadtest runs cmd/loadtest from its image on the host network, where the
# Service cluster IPs are reachable, and passes "$@" through.
loadtest() {
	docker run --rm --network host "hafen-loadtest:${IMAGE_TAG}" "$@"
}

# sample_timeline appends "t_seconds,desired,ready,gpu_pods" every
# SAMPLE_INTERVAL seconds, t from start epoch $3. gpu_pods counts pods
# scheduled to the node, which hold a GPU even before they are ready.
sample_timeline() {
	local setup="$1" out="$2" t0="$3" dep sel desired ready gpu
	dep="$(deployment_of "${setup}")"
	sel="$(selector_of "${setup}")"
	echo "t_seconds,desired,ready,gpu_pods" >"${out}"
	while true; do
		desired="$(kubectl -n "${NAMESPACE}" get deploy "${dep}" -o jsonpath='{.spec.replicas}' 2>/dev/null || true)"
		ready="$(kubectl -n "${NAMESPACE}" get deploy "${dep}" -o jsonpath='{.status.readyReplicas}' 2>/dev/null || true)"
		gpu="$(kubectl -n "${NAMESPACE}" get pods -l "${sel}" -o json 2>/dev/null |
			jq '[.items[] | select(.spec.nodeName != null and .status.phase != "Succeeded" and .status.phase != "Failed")] | length' ||
			true)"
		echo "$(($(date +%s) - t0)),${desired:-0},${ready:-0},${gpu:-0}" >>"${out}"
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

# warm_up sends one request so the weights are in the setup's cache before
# the measured run. For Hafen it then waits for scale to zero, so the run
# starts from zero replicas, which is how Hafen is meant to idle.
warm_up() {
	local setup="$1" dir="$2"
	log "${setup}: warm-up request (downloads the weights on first use)"
	if [[ "${setup}" == baseline ]]; then
		kubectl -n "${NAMESPACE}" rollout status deploy/bench-llm-baseline --timeout=30m
	fi
	loadtest --url "$(url_of "${setup}")" --model bench-llm --requests 1 --max-tokens 16 \
		--timeout 30m --output json >"${dir}/warmup.json"
	if [[ "${setup}" == hafen ]]; then
		log "hafen: waiting for scale to zero before the measured run"
		wait_for 900 5 "hafen to scale to zero" scaled_to_zero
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
	render "${setup}" | kubectl -n "${NAMESPACE}" delete --ignore-not-found --wait --timeout=10m -f - || true
	kubectl -n "${NAMESPACE}" wait pod -l "$(selector_of "${setup}")" --for=delete --timeout=10m || true
}

run_setup() {
	local setup="$1" dir="${RESULTS_DIR}/$1" t0 sampler rc=0
	mkdir -p "${dir}"
	log "${setup}: deploying ${MODEL}@${REVISION}, maxReplicas ${MAX_REPLICAS}"
	render "${setup}" | kubectl -n "${NAMESPACE}" apply -f -
	wait_for 300 5 "deployment $(deployment_of "${setup}")" deployment_exists "$(deployment_of "${setup}")"
	warm_up "${setup}" "${dir}"

	t0="$(date +%s)"
	sample_timeline "${setup}" "${dir}/timeline.csv" "${t0}" &
	sampler=$!
	log "${setup}: burst load for ${LOAD_DURATION}"
	loadtest --url "$(url_of "${setup}")" --model bench-llm \
		--profile burst --concurrency "${IDLE_CONCURRENCY}" \
		--burst-concurrency "${BURST_CONCURRENCY}" --burst-length "${BURST_LENGTH}" --burst-idle "${BURST_IDLE}" \
		--duration "${LOAD_DURATION}" --max-tokens "${MAX_TOKENS}" --timeout "${REQUEST_TIMEOUT}" \
		--report-interval 30s --output json >"${dir}/loadtest.json" 2>"${dir}/loadtest.log" || rc=$?
	echo "${rc}" >"${dir}/loadtest.exitcode"
	log "${setup}: load done (exit ${rc}), observing scale-down for ${OBSERVE_AFTER}"
	sleep "${OBSERVE_AFTER}"
	kill "${sampler}" 2>/dev/null || true
	wait "${sampler}" 2>/dev/null || true
	collect "${setup}" "${dir}"
	teardown_setup "${setup}"
}

write_meta() {
	jq -n \
		--arg model "${MODEL}" --arg revision "${REVISION}" \
		--arg gpu "$(nvidia-smi --query-gpu=name --format=csv,noheader | head -1)" \
		--argjson gpus "$(kubectl get nodes -o jsonpath='{.items[0].status.allocatable.nvidia\.com/gpu}')" \
		--argjson max_replicas "${MAX_REPLICAS}" \
		--arg burst_concurrency "${BURST_CONCURRENCY}" --arg burst_length "${BURST_LENGTH}" \
		--arg burst_idle "${BURST_IDLE}" --arg idle_concurrency "${IDLE_CONCURRENCY}" \
		--arg duration "${LOAD_DURATION}" --arg max_tokens "${MAX_TOKENS}" \
		--arg observe_after "${OBSERVE_AFTER}" --arg sample_interval "${SAMPLE_INTERVAL}" \
		--arg commit "$(cat .bench-commit 2>/dev/null || echo unknown)" \
		--arg started "$(date -u +%Y-%m-%dT%H:%M:%SZ)" \
		'$ARGS.named' >"${RESULTS_DIR}/meta.json"
}

cmd_run() {
	require_cmd kubectl docker jq nvidia-smi
	[[ -s "${HF_TOKEN_FILE}" ]] || die "no Hugging Face token in ${HF_TOKEN_FILE}"
	if [[ -z "${MAX_REPLICAS}" ]]; then
		MAX_REPLICAS="$(kubectl get nodes -o jsonpath='{.items[0].status.allocatable.nvidia\.com/gpu}')"
	fi
	mkdir -p "${RESULTS_DIR}"
	kubectl create namespace "${NAMESPACE}" --dry-run=client -o yaml | kubectl apply -f -
	kubectl -n "${NAMESPACE}" create secret generic hf-token --from-file=HF_TOKEN="${HF_TOKEN_FILE}" \
		--dry-run=client -o yaml | kubectl apply -f - >/dev/null
	write_meta
	local setup
	for setup in ${SETUPS}; do
		run_setup "${setup}"
	done
	kubectl -n "${NAMESPACE}" delete secret hf-token --ignore-not-found
	log "results in ${RESULTS_DIR}"
}

case "${1:-}" in
run) cmd_run ;;
render)
	[[ $# == 2 ]] || die "usage: bench.sh render hafen|baseline"
	render "$2"
	;;
*)
	sed -n '2,9p' "${BASH_SOURCE[0]}" | sed 's/^# \{0,1\}//' >&2
	exit 2
	;;
esac
