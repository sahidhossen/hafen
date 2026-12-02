#!/usr/bin/env bash
# Creates, deletes and lists the Scaleway GPU instance for the benchmark.
#
#   instance.sh create --i-accept-billing   create the instance (billed)
#   instance.sh destroy                     delete it, its volumes and its IP
#   instance.sh status                      list instances left from a run
#   instance.sh ip                          print the instance's public IP
#
# Credentials come from the scw CLI's own environment variables
# (SCW_ACCESS_KEY, SCW_SECRET_KEY, SCW_DEFAULT_PROJECT_ID) or its config file.
set -euo pipefail

# shellcheck source-path=SCRIPTDIR source=lib.sh
source "$(dirname "${BASH_SOURCE[0]}")/lib.sh"

SCW_ZONE="${SCW_ZONE:-fr-par-2}"
SCW_INSTANCE_TYPE="${SCW_INSTANCE_TYPE:-L4-1-24G}"
# The GPU OS image ships the NVIDIA driver, Docker and the NVIDIA container
# toolkit, so the node setup does not install a driver.
SCW_IMAGE="${SCW_IMAGE:-ubuntu_jammy_gpu_os_12}"
# Weights of a 7B model, the vLLM image and the k3s images need about 60 GB.
SCW_ROOT_VOLUME="${SCW_ROOT_VOLUME:-b:150G}"

state_file="${BENCH_STATE_DIR}/instance.json"

usage() {
	sed -n '2,10p' "${BASH_SOURCE[0]}" | sed 's/^# \{0,1\}//' >&2
	exit 2
}

# list_instances prints the instances that create made as a JSON array:
# exact name and the BENCH_NAME tag, so a server the user named the same way
# by hand is never deleted. The name filter of scw matches substrings, so jq
# does the exact match.
list_instances() {
	scw instance server list zone="${SCW_ZONE}" name="${BENCH_NAME}" -o json |
		jq --arg n "${BENCH_NAME}" '[.[] | select(.name == $n and ((.tags // []) | index($n)))]'
}

cmd_create() {
	if [[ "${1:-}" != "${BENCH_CONFIRM_FLAG}" ]]; then
		billing_warning
		die "refusing to create a billed instance without ${BENCH_CONFIRM_FLAG}"
	fi
	require_cmd scw jq
	if [[ -s "${state_file}" ]]; then
		die "${state_file} already names an instance; run instance.sh destroy first"
	fi
	billing_warning
	mkdir -p "${BENCH_STATE_DIR}"
	log "creating ${SCW_INSTANCE_TYPE} in ${SCW_ZONE} from ${SCW_IMAGE}"
	local out
	out="$(scw instance server create \
		type="${SCW_INSTANCE_TYPE}" \
		zone="${SCW_ZONE}" \
		image="${SCW_IMAGE}" \
		name="${BENCH_NAME}" \
		tags.0="${BENCH_NAME}" \
		root-volume="${SCW_ROOT_VOLUME}" \
		ip=new \
		--wait -o json)"
	jq --arg zone "${SCW_ZONE}" '{
		id: .id,
		zone: $zone,
		ip: (.public_ip.address // .public_ips[0].address),
		type: .commercial_type
	}' <<<"${out}" >"${state_file}"
	log "created $(jq -r '.id + " at " + .ip' "${state_file}")"
}

cmd_destroy() {
	require_cmd scw jq
	local ids zone="${SCW_ZONE}"
	if [[ -s "${state_file}" ]]; then
		ids="$(jq -r '.id' "${state_file}")"
		zone="$(jq -r '.zone' "${state_file}")"
	else
		# No state file, for example after a crash before it was written:
		# find instances by name so nothing billed is left behind.
		ids="$(list_instances | jq -r '.[].id')"
	fi
	local id
	for id in ${ids}; do
		log "deleting instance ${id} with its volumes and IP"
		scw instance server delete "${id}" zone="${zone}" \
			with-volumes=all with-ip=true force-shutdown=true
	done
	rm -f "${state_file}"
	SCW_ZONE="${zone}" cmd_status
}

cmd_status() {
	require_cmd scw jq
	local left
	left="$(list_instances | jq -r '.[] | "\(.id) \(.name) \(.state)"')"
	if [[ -n "${left}" ]]; then
		log "instances still billed in ${SCW_ZONE}:"
		printf '%s\n' "${left}"
		return 1
	fi
	log "no ${BENCH_NAME} instance in ${SCW_ZONE}"
}

cmd_ip() {
	[[ -s "${state_file}" ]] || die "no instance recorded in ${state_file}"
	require_cmd jq
	jq -r '.ip' "${state_file}"
}

case "${1:-}" in
create) shift; cmd_create "$@" ;;
destroy) cmd_destroy ;;
status) cmd_status ;;
ip) cmd_ip ;;
*) usage ;;
esac
