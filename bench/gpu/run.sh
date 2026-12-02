#!/usr/bin/env bash
# Runs the whole GPU benchmark from your machine: creates the Scaleway
# instance, sets up k3s and Hafen on it, runs both setups, copies the
# results back and deletes the instance, also on errors and Ctrl-C.
#
#   HF_TOKEN=... bench/gpu/run.sh --i-accept-billing
#
# Benchmarks the committed HEAD of this checkout (git archive), so local
# changes and untracked files never leave the machine.
set -euo pipefail

# shellcheck source-path=SCRIPTDIR source=lib.sh
source "$(dirname "${BASH_SOURCE[0]}")/lib.sh"

here="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
repo="$(cd "${here}/../.." && pwd)"
RESULTS_DIR="${RESULTS_DIR:-${here}/results/$(date -u +%Y%m%dT%H%M%SZ)}"

# Settings passed through to bench.sh on the instance. HF_TOKEN is not one
# of them: it goes over ssh stdin into a root-only file.
passthrough=(MODEL REVISION MAX_REPLICAS SETUPS BURST_CONCURRENCY BURST_LENGTH BURST_IDLE
	IDLE_CONCURRENCY LOAD_DURATION MAX_TOKENS REQUEST_TIMEOUT OBSERVE_AFTER SAMPLE_INTERVAL)

if [[ "${1:-}" != "${BENCH_CONFIRM_FLAG}" ]]; then
	billing_warning
	die "refusing to start without ${BENCH_CONFIRM_FLAG}"
fi
require_env HF_TOKEN
require_cmd scw jq ssh git tar

mkdir -p "${BENCH_STATE_DIR}"
# Refuse before the cleanup trap exists, so it never deletes an instance an
# earlier run left behind.
if [[ -s "${BENCH_STATE_DIR}/instance.json" ]]; then
	die "${BENCH_STATE_DIR}/instance.json names an instance from an earlier run; run bench/gpu/instance.sh destroy first"
fi
ssh_opts=(-o BatchMode=yes -o ConnectTimeout=10 -o StrictHostKeyChecking=accept-new
	-o UserKnownHostsFile="${BENCH_STATE_DIR}/known_hosts")
ip=""

# remote runs a command on the instance. Callers build the command on this
# side on purpose, quoting values with printf %q.
remote() {
	# shellcheck disable=SC2029
	ssh "${ssh_opts[@]}" "root@${ip}" "$@"
}

fetch_results() {
	mkdir -p "${RESULTS_DIR}"
	remote 'test -d /root/hafen-results && tar -C /root/hafen-results -c .' | tar -x -C "${RESULTS_DIR}"
}

created=""
cleanup() {
	local rc=$?
	# Ignore further Ctrl-C so a second one cannot stop the teardown and
	# leave the instance billed.
	trap - EXIT
	trap '' INT TERM
	if [[ -n "${created}" ]]; then
		if [[ -n "${ip}" && ${rc} != 0 ]]; then
			log "copying partial results before teardown"
			fetch_results || log "no results to copy"
		fi
		log "tearing down the instance"
		if ! "${here}/instance.sh" destroy; then
			billing_warning
			log "TEARDOWN FAILED: delete it by hand: bench/gpu/instance.sh destroy, or the Scaleway console"
			rc=1
		fi
	fi
	exit "${rc}"
}
trap cleanup EXIT
trap 'exit 130' INT TERM

created=1
"${here}/instance.sh" create "${BENCH_CONFIRM_FLAG}"
ip="$("${here}/instance.sh" ip)"

log "waiting for ssh on ${ip}"
wait_for 600 10 "ssh on ${ip}" remote true

log "uploading $(git -C "${repo}" rev-parse --short HEAD)"
git -C "${repo}" archive --format=tar HEAD |
	remote 'rm -rf /root/hafen && mkdir -p /root/hafen && tar -x -C /root/hafen'
git -C "${repo}" rev-parse HEAD | remote 'cat > /root/hafen/.bench-commit'
printf '%s' "${HF_TOKEN}" | remote 'umask 077 && cat > /root/.hf_token'

remote 'cd /root/hafen && bench/gpu/setup-node.sh'

env_args=""
for v in "${passthrough[@]}"; do
	if [[ -n "${!v:-}" ]]; then
		env_args+=" ${v}=$(printf '%q' "${!v}")"
	fi
done
remote "cd /root/hafen && env RESULTS_DIR=/root/hafen-results${env_args} bench/gpu/bench.sh run"

fetch_results
"${here}/summarize.sh" "${RESULTS_DIR}"
log "done; results in ${RESULTS_DIR}"
