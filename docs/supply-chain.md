# Supply Chain

Release controls:

- Go dependency verification in CI
- CI and builder stages track the Go patch level from the `toolchain` line in
  `go.mod`: workflows install that version and the builder stages run with
  `GOTOOLCHAIN=auto`, so image builds fetch it even when the digest-pinned
  builder image ships an older toolchain. A standard library fix that only
  ships in a newer patch release requires bumping the `toolchain` line and the
  workflow `go-version` together; the `go` directive stays the minimum language
  version.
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
- multi-architecture images for `linux/amd64` and `linux/arm64`
- checksum verification for downloaded Helm and kubectl binaries in Containerfiles

Production install manifests use release tags. Operators can pin image digests in a downstream kustomize overlay after release artifacts are published.

Local pre-push parity check:

- `./hack/ci-local-build-security.sh` runs validate checks plus local image
  build and Trivy vulnerability scans aligned with the CI build workflow.
