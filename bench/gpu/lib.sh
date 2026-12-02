# shellcheck shell=bash disable=SC2034
# Helpers shared by the GPU benchmark scripts. Source it, do not run it.
# SC2034 is off because the scripts that source this file read its variables.

# BENCH_NAME names the instance, its tag and the Kubernetes namespace.
BENCH_NAME="${BENCH_NAME:-hafen-bench}"
# BENCH_CONFIRM_FLAG is the flag that allows a script to create or keep
# billed cloud resources. Nothing is created without it.
BENCH_CONFIRM_FLAG="--i-accept-billing"
# BENCH_STATE_DIR holds the instance ID and IP between commands. It lives
# outside the repository so nothing about the instance is ever committed.
BENCH_STATE_DIR="${BENCH_STATE_DIR:-${HOME}/.hafen-bench}"

log() {
	printf '%s bench: %s\n' "$(date -u +%H:%M:%S)" "$*" >&2
}

die() {
	log "error: $*"
	exit 1
}

require_cmd() {
	local c
	for c in "$@"; do
		command -v "$c" >/dev/null 2>&1 || die "$c is required but not on PATH"
	done
}

require_env() {
	local v
	for v in "$@"; do
		[[ -n "${!v:-}" ]] || die "set $v in the environment"
	done
}

billing_warning() {
	cat >&2 <<'EOF'
==============================================================================
 WARNING: this creates a Scaleway GPU instance that is billed per minute
 until it is deleted. The scripts delete it on exit, including on errors
 and Ctrl-C, but a killed laptop or a lost network cannot run that cleanup.
 Check afterwards with:  bench/gpu/instance.sh status
==============================================================================
EOF
}

# wait_for runs "$@" every interval seconds until it succeeds or timeout
# seconds have passed. It polls a condition instead of sleeping a fixed time.
wait_for() {
	local timeout="$1" interval="$2" what="$3"
	shift 3
	local deadline=$((SECONDS + timeout))
	until "$@" >/dev/null 2>&1; do
		((SECONDS < deadline)) || die "timed out after ${timeout}s waiting for ${what}"
		sleep "$interval"
	done
}
