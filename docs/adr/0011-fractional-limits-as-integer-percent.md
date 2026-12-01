# 0011. Fractional limits as integer percentages

- Status: Accepted
- Date: 2026-12-01

## Context

Two limits in the ModelDeployment spec are fractions: the KV cache usage that triggers a scale-up and the error rate that triggers a rollback. Kubernetes API conventions advise against floats in APIs. A `resource.Quantity` avoids floats, but the CRD schema for a quantity accepts only integers and strings, so an unquoted YAML value such as `0.8` is rejected.

## Decision

Both limits are integer percentages: `scaling.maxKvCacheUsagePercent` (1 to 100, default 80) and `rollout.analysis.maxErrorRatePercent` (0 to 100, default 2). Plain minimum and maximum markers validate them.

## Options considered

- Quantity strings, written quoted as `"0.8"` or `800m`. Valid, but easy to get wrong and surprising for a value most users write as a number.
- `float64` with `allowDangerousTypes`. Reads naturally, but goes against API conventions and floats do not round-trip exactly.
- A schemaless field checked by the controller. Accepts any number, but CEL cannot validate it, so bad values are only reported after the object is stored.

## Consequences

Values are simple to write and are validated by the API server. Resolution is one whole percent, so an error rate limit below 1% cannot be expressed. A finer unit would need a new field.
