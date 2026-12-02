#!/usr/bin/env bash
# Summarizes a results directory written by bench.sh into summary.json and
# summary.csv, one row per setup.
#
#   summarize.sh <results-dir>
#
# PRICE_PER_GPU_HOUR (default 0.75, the EUR price of a Scaleway L4-1-24G)
# turns GPU-hours into a cost.
set -euo pipefail

# shellcheck source-path=SCRIPTDIR source=lib.sh
source "$(dirname "${BASH_SOURCE[0]}")/lib.sh"

PRICE_PER_GPU_HOUR="${PRICE_PER_GPU_HOUR:-0.75}"

[[ $# == 1 && -d "$1" ]] || die "usage: summarize.sh <results-dir>"
require_cmd jq awk
dir="$1"

# timeline_stats reads timeline.csv (t_seconds,desired,ready,gpu_pods) and
# prints JSON. GPU-hours integrate gpu_pods over time, each sample holding
# until the next. The first scale-up is the first sample with more ready
# replicas than at the start; from zero ready replicas it is the cold start.
timeline_stats() {
	awk -F, '
		NR == 2 { start = $3; maxr = $3; tp = $1; gp = $4; next }
		NR > 2 {
			gs += gp * ($1 - tp); tp = $1; gp = $4
			if ($3 > maxr) maxr = $3
			if (up == "" && $3 > start) up = $1
		}
		END {
			if (NR < 2) { print "{}"; exit }
			printf "{\"first_scale_up_seconds\":%s,\"cold_start_seconds\":%s,\"max_ready_replicas\":%d,\"gpu_hours\":%.6f}\n",
				(up == "" ? "null" : up), (up != "" && start == 0 ? up : "null"), maxr, gs / 3600
		}' "$1"
}

rows=()
for setup in hafen baseline; do
	[[ -s "${dir}/${setup}/loadtest.json" && -s "${dir}/${setup}/timeline.csv" ]] || continue
	tl="$(timeline_stats "${dir}/${setup}/timeline.csv")"
	if [[ "${tl}" == "{}" ]]; then
		log "skipping ${setup}: timeline.csv has no samples"
		continue
	fi
	rows+=("$(jq -c \
		--arg setup "${setup}" \
		--argjson tl "${tl}" \
		--argjson price "${PRICE_PER_GPU_HOUR}" \
		'{
			setup: $setup,
			requests: .requests,
			ok: .ok,
			failed: .failed,
			error_rate: .error_rate,
			ttft_p50_seconds: .ttft_seconds.p50,
			ttft_p95_seconds: .ttft_seconds.p95,
			latency_p95_seconds: .latency_seconds.p95,
			output_tokens_per_second: .output_tokens_per_second
		} + $tl + {
			gpu_hours: (($tl.gpu_hours * 10000 | round) / 10000),
			gpu_cost: (($tl.gpu_hours * $price * 10000 | round) / 10000)
		}' \
		"${dir}/${setup}/loadtest.json")")
done
((${#rows[@]} > 0)) || die "no setup in ${dir} has loadtest.json and timeline.csv"

printf '%s\n' "${rows[@]}" | jq -s . >"${dir}/summary.json"
jq -r '
	["setup", "requests", "ok", "failed", "error_rate", "ttft_p50_seconds", "ttft_p95_seconds",
	 "latency_p95_seconds", "output_tokens_per_second", "first_scale_up_seconds",
	 "cold_start_seconds", "max_ready_replicas", "gpu_hours", "gpu_cost"] as $cols
	| ($cols | @csv), (.[] | [.[$cols[]]] | @csv)' "${dir}/summary.json" >"${dir}/summary.csv"
log "wrote ${dir}/summary.json and ${dir}/summary.csv"
