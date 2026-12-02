# Releasing

A release is a `vX.Y.Z` tag. Pushing the tag runs `.github/workflows/release.yml`.

## Steps

1. Set `version` and `appVersion` in `charts/hafen/Chart.yaml` to `X.Y.Z` and the image tags in its `artifacthub.io/images` annotation, write the release notes in `docs/release-notes/vX.Y.Z.md`, move the `Unreleased` entries in `CHANGELOG.md` under `X.Y.Z` with the date, and merge that change to `main`.
2. Wait until CI on `main` is green for that merge commit. Tag only after it passes.
3. Tag the merge commit and push the tag:

   ```bash
   git tag vX.Y.Z
   git push origin vX.Y.Z
   ```

4. On the first release only, once the release workflow has run: GHCR creates packages private, so set each one to public in its package settings and link it to the repository:
   - `hafen-operator`
   - `hafen-router`
   - `charts/hafen` (the chart)

## What the workflow does

1. Fails fast unless the tag is `vMAJOR.MINOR.PATCH` and matches both `version` and `appVersion` in `Chart.yaml`.
2. Builds multi-arch (`linux/amd64`, `linux/arm64`) images with provenance and SBOM attestations and pushes them to GHCR as `X.Y.Z` and `X.Y`. There is no `latest` tag.
   - `ghcr.io/sahidhossen/hafen-operator`
   - `ghcr.io/sahidhossen/hafen-router`
3. Lints and packages the chart, then pushes it to `oci://ghcr.io/sahidhossen/charts` (`hafen`, version `X.Y.Z`).
4. Creates a GitHub release for the tag with the chart `.tgz` attached. Its text is `docs/release-notes/vX.Y.Z.md`; without that file GitHub generates notes from the merged pull requests.

The mock runtime and load tester images are test tooling and are not released.

Install a release with:

```bash
helm install hafen oci://ghcr.io/sahidhossen/charts/hafen --version X.Y.Z
```

## Dry run

Run the workflow from the Actions tab (or `gh workflow run release.yml --ref <branch>`) with `dry_run` left at `true`. It uses the version in `Chart.yaml` as the tag, builds both images for both architectures and packages the chart. It pushes no image or chart and creates no release.
