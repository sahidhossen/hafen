# 0005. Operator scrapes metrics directly, Prometheus is optional

- Status: Accepted
- Date: 2026-12-01

## Context

Scaling and rollout decisions need fresh metrics from model server pods and the router. Many small clusters don't run Prometheus, and a scaling loop that depends on it fails when Prometheus does.

## Decision

The operator scrapes each pod's `/metrics` endpoint and the router's metrics endpoint directly, in Prometheus text format. Prometheus and Grafana are optional, for people looking at dashboards.

## Options considered

- Query Prometheus. Adds a hard dependency, scrape-interval lag and another failure point.
- Pods push metrics to the operator. Requires changing model servers.

## Consequences

Hafen works on a bare cluster. The operator needs network access to pods, and scraping cost grows with pod count, which is fine for the 1 to 8 GPU setups Hafen targets. Metric names are configurable per runtime.
