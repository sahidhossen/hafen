# Contributing to Hafen

Thanks for your interest in Hafen. This guide covers how to set up the project, make a change and get it merged.

By taking part you agree to follow the [Code of Conduct](CODE_OF_CONDUCT.md).

## Before you start

- For bugs and small fixes, open a pull request directly or link an existing issue.
- For new features or API changes, open an issue first so we can agree on the approach.
- Issues labelled `good first issue` are a good place to start.

## Development setup

You need:

- Go (the version in `go.mod`)
- Docker
- kubectl for the local cluster and end-to-end tests

Other tools (controller-gen, envtest, golangci-lint, kustomize, kind, chainsaw) are downloaded into `bin/` by the Makefile on first use.

```bash
git clone https://github.com/sahidhossen/hafen.git
cd hafen
make build test lint
```

### Local cluster and e2e tests

```bash
make dev            # create the kind cluster "hafen", build and load images, deploy the operator
make kind-down      # delete it
make e2e            # run the Chainsaw tests in test/e2e on a fresh "hafen-e2e" cluster, then delete it
E2E_KEEP=1 make e2e # keep the cluster afterwards; it prints the KUBECONFIG to use
make e2e-run        # run the tests against an existing kind cluster with the operator deployed
```

The e2e tests use the mock runtime, so they need no GPU and download no model.

## Making a change

1. Create a branch from `main`, named `<type>/<issue-number>-<short-slug>`, for example `feat/12-scale-to-zero`.
2. Write the code and the tests together. Logic goes in plain Go packages with table-driven unit tests. Reconcilers are tested with envtest.
3. If you change API types or RBAC markers, run `make manifests generate` and commit the result.
4. Run the checks:

   ```bash
   make fmt vet lint test
   make verify
   ```

5. Update the docs in `docs/` when behaviour changes. Record architecture decisions as an ADR in `docs/adr/`.

## Commits

We use [Conventional Commits](https://www.conventionalcommits.org/):

```text
feat(scaler): scale on queue depth
fix(router): return 503 when cold start times out
docs: add runtime contract guide
```

Subject in imperative mood, lowercase, under 72 characters, no trailing period. Keep one logical change per commit.

## Pull requests

- Link the issue with `Closes #N`.
- Describe what changed, why, and how you tested it.
- CI must be green. Pull requests are squash merged.

## Reporting security issues

Please do not open public issues for security problems. See [SECURITY.md](SECURITY.md).
