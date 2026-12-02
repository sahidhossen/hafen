# Security policy

## Supported versions

Hafen is in early development. Security fixes go to the latest release and `main`.

## Deployment model

The router has no authentication. It resolves a model by name across all namespaces, so any client that reaches it can call every ModelDeployment in the cluster, and `/v1/models` lists them all. Expose the router only on a trusted network, or put it behind your own gateway that handles authentication and authorization.

## Reporting a vulnerability

Please do not report security problems in public issues, discussions or pull requests.

Report them privately through GitHub: open the repository's **Security** tab and choose **Report a vulnerability**, or go to <https://github.com/sahidhossen/hafen/security/advisories/new>.

Include:

- what the problem is and what an attacker could do with it
- steps to reproduce, or a proof of concept
- the Hafen version or commit, and your Kubernetes version

You should get a first reply within 7 days. We will keep you updated while we work on a fix and credit you in the advisory unless you prefer otherwise.
