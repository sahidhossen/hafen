# 0013. Promotion records the new stable version in status only

- Status: Accepted
- Date: 2026-12-01
- Extends [0007](0007-canary-analysis-in-operator.md)

## Context

When a canary passes its analysis it must become the stable version. The obvious way is for the operator to copy `rollout.canary.model` into `spec.model` and drop `rollout.canary`. But many teams manage ModelDeployments with GitOps tools such as Argo CD or Flux, which own the spec. An operator that rewrites the spec fights those tools: they revert the change on the next sync, or report the resource as out of sync for good.

## Decision

The operator never writes the spec. On promotion it records the decision in `status.lastRollout`: the version, result `Promoted`, the reason and numbers behind it, the time, a hash of the canary's model, the promoted model (`promotedSource`, `promotedRevision`) and the `spec.model` it replaced (`replacedSource`, `replacedRevision`). The canary Deployment is removed, traffic goes to 100/0 and the stable Deployment serves the promoted model. `status.stable` shows the model that is serving.

The stable Deployment keeps serving the promoted model for as long as `spec.model` equals the replaced model, whether or not `rollout.canary` is still set and whatever its weight. Only a change to `spec.model` ends the promotion: setting it to the promoted model changes nothing for the pods, and setting it to any other model rolls that model out. The promotion record then stays in status as history.

A rollback is recorded the same way with result `RolledBack`, and the hash stops the canary from starting again. The hash covers only the canary's model source and revision, so editing the weight never restarts or undoes a decided rollout; changing the canary's model starts a new rollout with a fresh analysis. A rollback of a later canary keeps the promotion that is serving.

## Options considered

- The operator rewrites `spec.model` and removes `rollout.canary`. Clean for kubectl users, but it fights GitOps tools and needs write access to the spec.
- Promotion only reports success and waits for the user to update the spec. Simple, but the canary keeps a small share of traffic until then, and 100% never moves to the version that won.

## Consequences

After a promotion, users update `spec.model` to the promoted version and remove `rollout.canary`, in one change or by removing `rollout.canary` first. Neither edit moves the pods, and a promotion is never undone without a change to `spec.model`. Until users catch up, the spec and what is serving differ, and `status.stable` and `status.lastRollout` are the place to see what is serving. The flip side is that going back to the replaced model takes a change to `spec.model` too, since leaving it in place is what keeps the promotion serving.

The operator also remembers each decision in memory until its informer cache shows it, so a reconcile that reads a copy from before the decision cannot bring the canary back or switch the stable version back for a moment.
