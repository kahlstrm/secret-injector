# Release Runbook

## Release contract

- Versioning: SemVer tags in the form `vX.Y.Z`.
- Prereleases: use SemVer prerelease tags (for example `v0.2.0-rc.1`).
- Variants: every release publishes the default variant (AWS backends) and the `gcp` variant (adds Google Secret Manager). See [per-backend distribution](backend-variants.md).
- Binary artifacts: `linux` and `darwin` on `amd64` and `arm64`, per variant. Archives are named `secret-injector_<version>_<os>_<arch>.tar.gz` and `secret-injector-gcp_<version>_<os>_<arch>.tar.gz`.
- Build mode: release binaries are built with `CGO_ENABLED=0`.
- Go toolchain: CI and release builds use exactly the version on the `toolchain` line in `go.mod`. The `go` line stays the minimum version supported for library consumers.
- Container artifacts: GHCR multi-arch image for `linux/amd64` and `linux/arm64`, per variant.
- Container tags: every release publishes its version without the leading `v`, and the same with a `-gcp` suffix for the `gcp` variant; stable releases also update `latest` and `latest-gcp`, while prereleases do not.
- Known vulnerabilities: CI runs `govulncheck` on both variants for every pull request, every push to `main`, weekly, and before a release is built. A finding in the standard library means the `toolchain` line in `go.mod` is behind; a finding in a module means it needs an update. Dependabot opens weekly update pull requests for Go modules and for the pinned actions.
- Provenance: the release job attests every archive in `checksums.txt` and both multi-arch images with GitHub build provenance. Releases up to v0.2.0 have no attestations.
- Workflow supply chain: third-party actions are pinned to commit SHAs, with the release they correspond to in a trailing comment. Dependabot proposes updates to the pins. The release workflow is read-only except for the job that pushes the tag and the job that publishes.
- GitHub Releases: created as drafts and published after review.
- Publication timing: GHCR images are published before the draft GitHub Release is manually published.

## Pre-release checklist

1. Ensure `main` is green in CI.
2. Pull latest `main` locally.
3. Confirm release notes scope from commits since last tag.
4. Pick the next SemVer version.
5. Confirm the `toolchain` line in `go.mod` names the latest patch release of a supported Go line. A stale toolchain ships its standard-library vulnerabilities in the release binaries.
6. Optional local preflight: `make release-dry-run`. This requires Docker with `linux/amd64` and `linux/arm64` execution support, and builds and validates the complete GoReleaser snapshot without publishing.

## Start a release

Run the `Release` workflow from `main` and provide the new SemVer version. The workflow validates that the tag does not exist, then creates it from the selected `main` commit.

Alternatively, create and push the tag locally:

```sh
git checkout main
git pull --ff-only
git tag v0.1.0
git push origin v0.1.0
```

Tag pushes trigger `.github/workflows/release.yml`, which:

- validates the tag format as SemVer,
- reruns format, vet, lint, unit tests, and integration tests for both variants,
- builds a non-publishing GoReleaser snapshot and validates its checksums, each variant's archive matrix and contents, Linux images on both architectures, build metadata consistency, that only the `gcp` images accept a `gcp_secretmanager` source, and Docker `COPY --from` flow,
- creates release binaries and `checksums.txt`,
- publishes the versioned GHCR multi-arch images,
- verifies that the published version tags, default and `-gcp`, contain `linux/amd64` and `linux/arm64`,
- updates the GHCR `latest` and `latest-gcp` tags for stable releases,
- creates/updates a draft GitHub Release.

The GitHub Release remains a draft until reviewed, but the GHCR images are available as soon as GoReleaser completes.

## Publish the draft release

1. Open the draft in GitHub Releases.
2. Verify release notes and attached artifacts.
3. Click **Publish release**.

## Post-release verification

1. Verify the published release assets exist in GitHub Releases.
2. Verify `checksums.txt` is attached.
3. Verify the provenance of one archive and one image, as described under Verifying Downloads in the README.
4. Verify container image exists:

```sh
docker pull ghcr.io/kahlstrm/secret-injector:0.1.0
docker run --rm ghcr.io/kahlstrm/secret-injector:0.1.0 --version
docker pull ghcr.io/kahlstrm/secret-injector:latest
docker run --rm ghcr.io/kahlstrm/secret-injector:latest --version
docker pull ghcr.io/kahlstrm/secret-injector:0.1.0-gcp
docker run --rm ghcr.io/kahlstrm/secret-injector:0.1.0-gcp --version
```

5. For stable releases, verify that `latest` and `latest-gcp` resolve to the released version.
6. Verify copy-from flow with a local Docker build.

## If release fails

1. Fix the issue on `main`.
2. Create and push a new patch tag (for example `v0.1.1`).
3. Do not overwrite or retag an existing released version.
