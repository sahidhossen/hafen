# 0012. Served model name for custom runtimes

- Status: Accepted
- Date: 2026-12-01
- Extends [0008](0008-runtime-contract.md)

## Context

The router routes each request by its `model` field, which equals the ModelDeployment name. vLLM pods get that name through `--served-model-name`. Custom servers check the `model` field too, often rejecting unknown names, but the contract in 0008 never tells them which name to serve.

## Decision

Hafen sets `SERVED_MODEL_NAME` to the ModelDeployment name on every custom runtime pod. A custom server must accept that name in the request's `model` field and report it from `/v1/models`. The mock runtime uses it when `MOCK_MODEL_NAME` is unset.

## Options considered

- Users set the name themselves through `engine.args` or extra env. Easy to get wrong, and a rename of the ModelDeployment silently breaks routing.
- The router rewrites the `model` field to whatever the server expects. Hides the mismatch, needs per-server knowledge in the router and changes request bodies in flight.

## Consequences

Servers that read a model name from the environment work as they are. Servers that read it from another variable or a flag need a small wrapper or an arg that references `SERVED_MODEL_NAME`. The contract gains one variable that Hafen controls, so renaming a ModelDeployment keeps routing and serving in step.
