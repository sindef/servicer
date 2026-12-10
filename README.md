# Servicer

Kubernetes-native control plane for self-service managed services. Servicer gives platform teams a product-shaped API and UI for curated services, while keeping Kubernetes CRDs as the source of truth.

![Servicer catalog overview](docs/img/catalog.png)

## What it does

Servicer publishes managed service products such as PostgreSQL, MySQL, Valkey, NATS, YugabyteDB, Kubernetes namespaces, and first-pass VM/KubeVirt and Cassandra/K8ssandra offerings. Users request products through the Vue UI or BFF API, and Servicer reconciles them onto one or more target clusters through operator-backed adapters and Git/Argo delivery.

High-level flow:

```text
User -> Vue UI -> BFF -> Servicer CRDs -> Controllers/Adapters -> Target clusters
```

## Repo layout

| Path | Purpose |
|------|---------|
| `api/v1alpha1/` | CRD and API types |
| `cmd/manager/` | Main controller manager binary |
| `cmd/bff/` | Product-facing backend-for-frontend |
| `internal/controllers/` | Reconciliation logic, package installation, projection |
| `internal/adapters/` | Product adapters and runtime contracts |
| `internal/deliveryrepo/` | Git publication for delivery artifacts |
| `config/crd/` | Generated CRDs |
| `config/deploy/` | Demo/local-validation manifests for Kind |
| `deploy/` | Production install manifests |
| `config/samples/` | Demo catalog, packages, tenancy, and targets |
| `web/` | Vue 3 + TypeScript frontend |
| `hack/` | Demo bootstrap and operator/dev scripts |

## Current platform surface

### CRDs

- `ActionRequest`
- `AuthProvider`
- `ClusterTarget`
- `Group`
- `NamespaceClaim`
- `OperatorPackage`
- `Policy`
- `Project`
- `RoleBinding`
- `ServiceBinding`
- `ServiceClass`
- `ServiceInstance`
- `ServicePlan`
- `Tenant`
- `User`
- `VirtualMachineClaim`

API group: `platform.servicer.io/v1alpha1`

`config/crd/bases/` is the source of truth for this list: one file per kind, in
alphabetical order above. Check it after adding or renaming a type:

```sh
ls config/crd/bases | sed -e 's/^platform\.servicer\.io_//' -e 's/\.yaml$//'
```

The control-plane backup (`config/backup/control-plane-backup.yaml`) lists all
16 kinds in its ClusterRole, so every object above is in backup scope. The
identity objects (`AuthProvider`, `User`, `Group`, `RoleBinding`) hold login,
membership and authorization data; losing them locks operators out of the UI.

### Main BFF routes

- `GET /api/auth/config`, `GET /api/auth/session`, `GET|POST /api/auth/login`, `GET /api/auth/callback`, `GET /api/auth/logout`
- `GET /api/overview`
- `GET /api/tenants`
- `GET /api/projects`
- `GET /api/catalog`
- `POST /api/requests`
- `GET /api/instances`
- `GET /api/instances/{name}`
- `PUT /api/instances/{name}`
- `DELETE /api/instances/{name}`
- `POST /api/instances/{name}/actions`
- `POST /api/actions/{name}/approval`
- `GET /api/namespaceclaims`
- `POST /api/namespaceclaims`
- `GET|PUT|DELETE /api/namespaceclaims/{name}`
- `GET /api/servicebindings`
- `GET /api/virtualmachineclaims`
- `GET /api/audit`
- `GET|POST|PUT|DELETE /api/admin/...`

### Product status

| Product | Status |
|---------|--------|
| Kubernetes Namespace | Available |
| PostgreSQL (CloudNativePG) | Available |
| MySQL | Available |
| Valkey | Available |
| NATS | Available |
| YugabyteDB | Available |
| Cassandra (K8ssandra) | Partial |
| Virtual Machine (KubeVirt) | Partial |

See [docs/feature-gaps.md](docs/feature-gaps.md) for the remaining partial areas.

## Deploying to Kubernetes

Tagged builds publish five images to GitHub Container Registry:

- `ghcr.io/sindef/servicer-manager:<version>`
- `ghcr.io/sindef/servicer-syncer:<version>`
- `ghcr.io/sindef/servicer-bff:<version>`
- `ghcr.io/sindef/servicer-web:<version>`
- `ghcr.io/sindef/servicer-tools:<version>`

The `syncer` image is used in local demo and validation paths; production `deploy/`
manifests do not deploy a syncer sidecar.

Each Git tag matching `v*` also publishes a rendered install manifest as a GitHub release asset:

```text
servicer-install-<version>.yaml
```

### Quick install from a tagged release

```bash
kubectl apply -f https://github.com/sindef/servicer/releases/download/<version>/servicer-install-<version>.yaml
```

Example:

```bash
kubectl apply -f https://github.com/sindef/servicer/releases/download/v0.1.0/servicer-install-v0.1.0.yaml
```

### Install from this repo for a specific version

```bash
./hack/render-deploy-manifest.sh v0.1.0 > servicer-install.yaml
kubectl apply -f servicer-install.yaml
```

Or:

```bash
./hack/deploy.sh v0.1.0
```

Optional environment overrides:

- `IMAGE_PREFIX=ghcr.io/<owner>/servicer` for a fork or mirrored registry
- `NAMESPACE=<namespace>` to render into a different namespace

### Base install behavior

`deploy/` is the real-cluster install path. It deploys:

- `manager`
- `bff`
- `web`
- backup and restore jobs using `tools`; restore is opt-in, see [Control-Plane Backup and Restore](docs/production-install.md#control-plane-backup-and-restore)
- webhook bootstrap/service manifests and RBAC

The web service is a `ClusterIP`. Expose it with port-forward or your own ingress:

```bash
kubectl -n servicer-system port-forward svc/web 8080:80
```

Then open:

```text
http://localhost:8080
```

For production ingress, replace the sample host `servicer.example.com` in `deploy/ingress.yaml`, and the same host in `SERVICER_AUTH_EXTERNAL_BASE_URL` (BFF) and `SERVICER_EXTERNAL_URL` (manager), before rollout. The tagged install manifest includes those placeholder values; they are not production defaults. See [Production Install](docs/production-install.md) for the exact fields.

## Demo environment

`hack/demo-setup.sh` is the primary demo/bootstrap path and is intended to be representative of the real platform shape, not a one-off toy environment.

It creates two Kind clusters:

- `servicer-app`: runs the Servicer control plane
- `servicer-target`: acts as the managed target cluster

The app cluster runs:

- `manager`
- `syncer`
- `bff`
- `web`

The target cluster receives operator packages and materialized runtime resources.

### Prerequisites

- Docker
- `kind`
- `kubectl`

### Bring the demo up

```bash
./hack/demo-setup.sh
```

Then open:

```text
http://localhost:5173
```

Demo-only sample login for the seeded local auth objects:

```text
username: demo-admin
password: demo-admin
provider: Local
```

These credentials are only for the Kind demo seeded by `config/samples/demo-auth.yaml`. Do not apply them to production clusters.

### Tear the demo down

```bash
./hack/demo-setup.sh down
```

## Local build and verification

### Go test gates

```bash
go test -race -coverprofile=coverage.out ./...
go test ./api/v1alpha1 -run 'Webhook|Validate'
go test ./internal/controllers -run 'Reconciler|Controller'
```

### Frontend PR gates

```bash
cd web
npm ci
npm run lint
npm run test:unit
npm run build
npm run build:budget
node ./node_modules/@playwright/test/cli.js install --with-deps chromium
npm run test:a11y
```

The accessibility suite is an axe/Playwright run against the built UI. It is
executed by the `Validate` job in the `Build` workflow, which installs the
Chromium browser before `npm run test:a11y`; install it locally with the
command above.

### Frontend dependency audit

Run from the repo root:

```bash
./hack/npm-audit-web.sh
```

Or directly inside `web/`:

```bash
cd web
npm audit --omit=dev --audit-level=high
```

### Manifest validation

```bash
kubectl kustomize config/deploy > /dev/null
kubectl kustomize deploy > /dev/null
kubectl kustomize config/samples > /dev/null
./hack/manifest-policy.sh deploy
./hack/networkpolicy-smoke.sh
```

### End-to-end (KinD) gates

The KinD end-to-end suites run in GitHub Actions. No suite is dispatch-only,
and every `hack/e2e-*.sh` script is wired into a workflow:
`python3 hack/check-e2e-workflows.py` runs in the Build workflow's Validate job
and fails when a suite loses its workflow or the tag release path stops
depending on it.

- `.github/workflows/e2e-backup-restore.yml` runs `./hack/e2e-backup-restore.sh`
  on every pull request against `master`/`release/**`, on every push to those
  branches, weekly, and from the tag release gate. This is the primary pull
  request e2e gate.
- `.github/workflows/e2e-product-operators.yml` runs
  `./hack/e2e-product-operators.sh` on every pull request, on every push to
  `master`/`release/**`, weekly, and from the tag release gate.
- `.github/workflows/e2e-upgrade.yml` runs `./hack/e2e-upgrade.sh` on every
  pull request, on every push to `master`/`release/**`, weekly, and from the tag
  release gate. Manual dispatches can override the previous release with the
  `previous_version` input.
- `.github/workflows/e2e-gitops.yml` runs `./hack/e2e-gitops.sh` weekly, since
  installing Argo CD into KinD is too heavy for a pull request gate, and from
  the tag release gate.

`build.yml` calls all four workflows on every `v*` tag. The five image jobs
(`build-bff`, `build-manager`, `build-syncer`, `build-web`, `build-tools`), as
well as `publish-install-manifest` and `release-security`, need those runs, so a
tag cannot push version tags (`type=semver`, `type=ref,event=tag`), the install
manifest, or the cosign signatures unless every KinD suite passed for that tag.
The image jobs keep a `!cancelled()` guard with explicit `needs.<job>.result`
checks so those `needs` do not skip them on pull requests and branch pushes.

Run any of them locally from the repository root with Docker, `kind`, `kubectl`
and Go available:

```bash
./hack/e2e-backup-restore.sh
./hack/e2e-product-operators.sh
./hack/e2e-upgrade.sh
./hack/e2e-gitops.sh
```

### Container builds

```bash
docker build -f Containerfile.manager -t servicer/manager:dev .
docker build -f Containerfile.syncer -t servicer/syncer:dev .
docker build -f Containerfile.bff -t servicer/bff:dev .
docker build -f Containerfile.web -t servicer/web:dev .
docker build -f Containerfile.tools -t servicer/tools:dev .
```

### Local CI-style image security checks

Run the same build + Trivy image scan flow used by CI before pushing:

```bash
./hack/ci-local-build-security.sh
```

This also runs `./hack/helm-cli-smoke.sh` to verify Helm CLI compatibility
with the manager's pinned Helm version.

Fast path when you only want image build/scan (skip validate checks):

```bash
./hack/ci-local-build-security.sh --skip-validate
```

### Render versioned install manifests

```bash
./hack/render-deploy-manifest.sh v0.1.0 > /dev/null
```

## Delivery model

Servicer can publish rendered artifacts into a Git worktree/repository and create Argo CD `Application` or `ApplicationSet` resources to drive sync onto target clusters. The control plane remains CRD-first: Git publication and Argo are delivery mechanisms, not the authoring system of record.

Relevant manager flags include:

- `--delivery-repo-url`
- `--delivery-repo-path`
- `--delivery-repo-worktree`
- `--delivery-repo-auto-commit`
- `--argocd-namespace`
- `--argocd-project`

Production installs use GitOps repository delivery by default. See [Production install](docs/production-install.md) for required Secrets, ingress/TLS, network policy, and RBAC details.

## Authentication

The BFF supports:

- local username/password authentication backed by Servicer `User` and `AuthProvider` CRDs
- OIDC browser login with callback flow
- LDAP username/password authentication with directory search/bind configuration from CRDs
- server-managed encrypted browser session cookies
- refresh-token renewal
- bearer-token API access

Optional bootstrap env vars for first-run access:

- `SERVICER_BOOTSTRAP_ADMIN_USERNAME`
- `SERVICER_BOOTSTRAP_ADMIN_PASSWORD`
- `SERVICER_BOOTSTRAP_ADMIN_EMAIL`
- `SERVICER_SESSION_SECRET`

External OIDC and LDAP users must be linked to Servicer `User` resources through `spec.externalIdentities` before they can receive Servicer roles. Local password users require `spec.localAuth.enabled=true` and a password hash Secret. See [Production install](docs/production-install.md) for production auth, request correlation, and rate-limiter requirements.

## Secrets note

This repo does not intentionally store live production credentials. It does include demo/bootstrap defaults in sample manifests where certain upstream operators require initial local-only credentials to self-initialize during demo bring-up. Anything under `config/samples` or `config/deploy` that contains a password, kubeconfig, local image tag, or `*.local` identity is demo-only unless a production doc explicitly says otherwise.

## Licensing

Servicer is Apache-2.0 licensed. Third-party operators, services, Go modules,
and web packages keep their own licenses and notices. See
[Third-party notices](THIRD_PARTY_NOTICES.md), and run
`./hack/generate-third-party-licenses.sh` before publishing release artifacts so
the generated `dist/THIRD_PARTY_LICENSES/` bundle is shipped beside them.

Regenerate the committed bundle and check it for drift:

```bash
./hack/generate-third-party-licenses.sh
git diff --stat dist/THIRD_PARTY_LICENSES
```

Check the committed bundle without registry access (the `Build` workflow runs the
same check on every pull request):

```bash
python3 hack/check-license-bundle.py
```

The `Release hygiene` workflow runs the same generator weekly and fails when the
committed bundle drifts from its output. Dispatch that workflow on `master` with
`refresh=true` to regenerate the bundle from CI, re-check the regenerated tree
with `hack/check-license-bundle.py`, and open a pull request against `master`.
The workflow never commits the bundle to `master` itself: the license bundle is
a legal artifact, so it lands through review like any other change.

## Additional docs

- [Feature gap analysis](docs/feature-gaps.md)
- [Release notes: v0.1.0](docs/releases/v0.1.0.md)
- [Changelog](CHANGELOG.md)
- [Catalog lifecycle](docs/catalog-lifecycle.md)
- [Audit](docs/audit.md)
- [API compatibility](docs/api-compatibility.md)
- [Observability](docs/observability.md)
- [Product support matrix](docs/product-support-matrix.md)
- [Production install](docs/production-install.md)
- [Product standards](docs/product-standards.md)
- [Reverse proxy](docs/reverse-proxy.md)
- [Tenant threat model](docs/tenant-threat-model.md)
- [Repository lifecycle](docs/repository-lifecycle.md)
- [Deletion and retention](docs/deletion-retention.md)
- [Scale limits](docs/scale-limits.md)
- [Product runbooks](docs/product-runbooks.md)
- [Supply chain](docs/supply-chain.md)
