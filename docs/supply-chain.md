# Supply Chain

Release controls:

- Go dependency verification in CI
- builder stages pin the Go toolchain (`GOTOOLCHAIN`) so image builds honor the
  `toolchain` line in `go.mod` even when the digest-pinned builder image ships
  an older toolchain
- CI and image builds track the `toolchain` line in `go.mod` for the Go patch
  level, so a standard library advisory fixed in a patch release (for example
  GO-2026-7052 in the `net/http` HTTP/2 trailer path, fixed in 1.27.5, and
  GO-2026-6859 in `net/http`, fixed in 1.27.4) reaches `govulncheck` and the
  published binaries without waiting for a new builder image digest
- `govulncheck` for Go vulnerability reachability
- `gosec` static security checks
- Helm CLI smoke test against the manager-pinned Helm version
- Trivy filesystem scan in validation
- registry-free third-party license bundle self-consistency check in every pull
  request (`hack/check-license-bundle.py`, run by the `Build` workflow's
  `Validate` job)
- third-party license bundle regeneration and drift check (`Release hygiene`
  workflow, weekly and on demand; regeneration needs access to the Go module
  graph and the npm registry)
- Trivy image scans for every release image
- BuildKit SBOM and provenance generation for every image
- keyless cosign signing for tagged release images
- image tags publish only after the KinD e2e release gate: the `v*` tag image
  jobs need the four e2e jobs and check their results, so a failing suite
  leaves no versioned tag to pull (`hack/check-e2e-workflows.py` enforces it)
- multi-architecture images for `linux/amd64` and `linux/arm64`
- checksum verification for downloaded Helm and kubectl binaries in Containerfiles

Production install manifests use release tags. Operators can pin image digests in a downstream kustomize overlay after release artifacts are published.

Local pre-push parity check:

- `./hack/ci-local-build-security.sh` runs validate checks plus local image
  build and Trivy vulnerability scans aligned with the CI build workflow.
