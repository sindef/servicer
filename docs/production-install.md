# Production Install

Servicer production installs use the `deploy/` kustomization. The install assumes:

- images are pinned to a release tag, then optionally pinned by digest in your environment overlay
- TLS terminates at ingress and forwards traffic to the `web` Service
- `SERVICER_AUTH_EXTERNAL_BASE_URL` is set to the canonical external HTTPS URL users see in their browser
- manager `SERVICER_EXTERNAL_URL` (or `SERVICER_AUTH_EXTERNAL_BASE_URL`) is set to the same canonical external HTTPS URL for namespace grant-access kubeconfigs
- generated delivery artifacts are committed and pushed to a GitOps repository
- Argo CD syncs the committed artifacts to target clusters
- the `PrometheusRule` and `ServiceMonitor` CRDs from Prometheus Operator exist in the cluster. The install renders the Servicer alert rules and scrape targets from `config/observability` (SLO and operations alerts documented in [Observability](observability.md)); on clusters without those CRDs, prune the monitoring subset in an environment overlay instead of applying the base as-is.
- the local development syncer sidecar is not part of the production path

Before applying `deploy/`, replace these values:

- the external host placeholder `servicer.example.com`. It appears in exactly three places, and all three must become the same production host:
  - `deploy/ingress.yaml`: `spec.rules[].host` and the matching `spec.tls[].hosts[]` entry
  - `deploy/bff.yaml`: `SERVICER_AUTH_EXTERNAL_BASE_URL` (as `https://<production host>`)
  - `deploy/manager.yaml`: `SERVICER_EXTERNAL_URL` (as `https://<production host>`)

  The BFF generates OIDC callback and logout redirects from its value, and the manager generates namespace `grant-access` kubeconfigs from its value. If any of them still names the placeholder while the Ingress serves the real host, login callbacks and handed-out kubeconfigs point at a host the Ingress does not serve. `hack/check-external-host.py` fails the build when these three values disagree or when this document stops naming the fields to edit.
- `deploy/ingress.yaml`: set `ingressClassName`, TLS Secret, and certificate issuer
- create `servicer-bff-session` with a randomly generated signing secret
- create or update `servicer-delivery-repo` with the Git repository URL, known hosts, and deploy key
- configure login throttling settings and any compensating edge controls

Example session secret:

```bash
kubectl -n servicer-system create secret generic servicer-bff-session \
  --from-literal=session-secret="$(openssl rand -base64 48)"
```

Delivery repo secret:

```bash
kubectl -n servicer-system create secret generic servicer-delivery-repo \
  --from-literal=url="$SERVICER_DELIVERY_REPO_URL" \
  --from-file=ssh-privatekey="$HOME/.ssh/servicer_delivery" \
  --from-file=known_hosts="$HOME/.ssh/known_hosts" \
  --dry-run=client -o yaml | kubectl apply -f -
```

Delivery SSH key permissions:

The deployment key is mounted from the `servicer-delivery-repo` Secret at `/home/nonroot/.ssh` and used by `GIT_SSH_COMMAND`. `Containerfile.manager` sets `USER 65532:65532`, so the key must be readable by uid 65532. Kubernetes projects Secret volumes as `root:<fsGroup>` with the volume `defaultMode`, and without a pod `fsGroup` the files stay `root:root` mode `0400`, which the manager user cannot read. SSH pushes then fail with a permission error.

`deploy/manager.yaml` therefore sets pod `securityContext.runAsUser: 65532`, `runAsGroup: 65532`, and `fsGroup: 65532`, plus `defaultMode: 0440` on the `git-ssh` Secret volume. Keep these values when overlaying the deployment. If you change the manager image user, set `fsGroup` to that user's primary group and keep the volume mode group-readable (`0440`). Do not raise the mode to world-readable.

Verify the running manager can read the key before relying on delivery:

```bash
kubectl -n servicer-system exec deploy/manager -- \
  sh -c 'id; ls -l /home/nonroot/.ssh/ssh-privatekey; head -c 1 /home/nonroot/.ssh/ssh-privatekey >/dev/null'
```

The output must show uid 65532 and a successful read. A `Permission denied` here explains delivery commits that never reach the GitOps repository.

Restart the manager after changing this Secret so the repository URL environment variable refreshes. Production installs run the manager with `SERVICER_PRODUCTION=true`; when the Secret is absent, publishing is not auto-committing, or publishing is not auto-pushing, ServiceInstances that render delivery artifacts are marked `Degraded` with `DeliveryRepoRequired` and are not materialized locally as if delivery succeeded.

The manager clones the configured delivery repository into an ephemeral worktree, commits rendered artifacts with the configured commit identity, and pushes to the configured branch. If the remote is unavailable, the worktree is divergent, or push fails, reconciliation fails and records the Git error in ServiceInstance status instead of silently falling back to local-only delivery.

## External URL and Proxy Headers

`SERVICER_AUTH_EXTERNAL_BASE_URL` must be the stable HTTPS origin for the BFF/web UI. OIDC redirect URLs and logout redirects are generated from this value when it is set. If it is wrong, browser login callbacks can fail or point at the wrong host.

Namespace `grant-access` kubeconfigs are generated by the manager and use `SERVICER_EXTERNAL_URL` (falling back to `SERVICER_AUTH_EXTERNAL_BASE_URL` if set in the manager environment). In production mode, grant-access actions fail when this external URL is missing instead of emitting a `servicer.local` kubeconfig.

Generated namespace kubeconfigs never set `insecure-skip-tls-verify`. If your external URL is signed by a public CA, no custom CA bundle is required. For private PKI, set `SERVICER_NAMESPACE_ACCESS_CA_DATA` on the manager to a PEM (or base64-encoded PEM) certificate bundle so kubeconfigs include `certificate-authority-data`.

`SERVICER_TRUSTED_PROXY_HEADERS=true` makes the BFF trust sanitized ingress headers for request scheme and client IP. Only enable it when the ingress strips untrusted client-supplied `X-Forwarded-*` headers and injects its own values. Otherwise leave it disabled and the BFF falls back to `RemoteAddr`.

## GitOps Delivery Requirements

Production-mode ServiceInstances that render delivery artifacts require the delivery repository publisher to be enabled with auto-commit and auto-push. A successful API create/update means the CRD request was accepted; provisioning does not appear ready unless the controller can publish or push delivery artifacts and reconcile Argo CD state. Delivery failures are surfaced in `ServiceInstance.status`, controller metrics, and Prometheus rules.

Repository credentials registered through the BFF are mirrored into Argo CD repository Secrets. Create and delete operations report failure when the Argo mirror cannot be written or removed instead of silently treating the API operation as successful.

## Login Rate Limiting

The currently implemented limiter backend is `SERVICER_LOGIN_RATE_LIMIT_BACKEND=memory`. It enforces `5` failed login attempts per provider/user/client-IP key in a 15-minute window and locks that key for 15 minutes.

This backend is per BFF pod. In production mode (`SERVICER_PRODUCTION=true`), startup fails unless `SERVICER_LOGIN_RATE_LIMIT_ACCEPT_IN_MEMORY=true` is explicitly set. The base production manifest sets that acknowledgement because no shared limiter backend exists yet; operators should use an IdP policy, WAF/ingress rate limit, or single-replica BFF deployment if stronger global throttling is required.

## Auth Identity Linking

External OIDC and LDAP identities must be linked to a Servicer `User` through `spec.externalIdentities`. OIDC subjects are matched against the issuer-qualified subject and the raw `sub` claim for legacy compatibility. LDAP subjects use the configured username attribute, falling back to the user DN.

Role grants come from `RoleBinding` subjects that match linked users or local/external groups. Tenant owner fields remain a legacy visibility path and should reference Servicer user names or mapped group names, not arbitrary IdP display names. Local password login requires `spec.localAuth.enabled=true` and a password hash Secret reference.

Production network policy defaults deny all traffic in `servicer-system`, then allow:

- an ingress controller in namespace `ingress-nginx` to `web`
- `web` to `bff`
- Prometheus in namespace `monitoring` to BFF and manager metrics
- manager webhook traffic from any namespace to port `9443`
- DNS egress to `kube-system`
- Kubernetes API egress for the backup CronJob, opt-in restore Job, and webhook bootstrap Job
- BFF TCP/443 egress (fail-open) for Kubernetes API, OIDC, and LDAPS endpoints
- manager HTTPS/SSH egress (fail-open) for Argo CD and Git endpoints

If your ingress, monitoring, DNS, Argo CD, Git, LDAP, or OIDC endpoints live elsewhere or need non-443 ports such as LDAP StartTLS on 389, adjust `deploy/network-policies.yaml` in an overlay before rollout.

The base policies intentionally keep these fail-open egress paths because upstream Kubernetes `NetworkPolicy` cannot express hostnames. For production, replace these broad destination rules with environment-specific `ipBlock` CIDRs and/or CNI-specific policy overlays for:

- OIDC issuer/discovery + token endpoints
- LDAP/LDAPS directory endpoints
- Git remotes used by delivery publishing
- remote cluster Kubernetes API endpoints

Validate the final policy in a NetworkPolicy-enforcing cluster:

```bash
./hack/networkpolicy-smoke.sh runtime
```

## Component Permissions

`servicer-manager` owns reconciliation. It has read-only access across reconciled Servicer CRDs, status-write access for reconciler statuses, and targeted runtime mutation rights for namespace/serviceinstance reconciliation, action execution, External Secrets projection, Argo CD application objects, and leader election.

`servicer-bff` uses split roles:

- `servicer-bff-read`: read-only CRD plus Secret/ConfigMap/Event access for API responses, auth, audit, and namespace access token validation.
- `servicer-bff-write`: CRD writes only for exposed API mutation endpoints and core writes only to `secrets`/`configmaps` (auth material, repository registration, audit store).

This split removes direct BFF write access to Kubernetes RBAC objects, pods, namespaces, and workload controllers.

`servicer-webhook-bootstrap` only creates/updates the webhook serving Secret and patches admission webhook configurations.

`servicer-control-plane-backup` only reads Servicer CRDs and selected runtime state for the nightly backup CronJob.

`servicer-control-plane-restore` (opt-in `config/backup/restore` overlay) can create/update/patch what a restore applies: all 16 Servicer CRDs, `namespaces`, `secrets`, `configmaps`, `serviceaccounts`, `roles`, `rolebindings`, and Argo CD `applications`/`applicationsets`. It also needs `escalate` on `roles` and `bind` on `rolebindings`, because a restored Role may grant more than this role holds and Kubernetes escalation prevention rejects the write otherwise. It has no `delete` verbs, so a restore cannot remove existing objects. The two roles stay separate so exporting a snapshot never has write access.

Wildcard RBAC rules are not allowed in production manifests.

The permission boundaries above are derived from current API usage in `internal/bff/*.go` and `internal/controllers/*_controller.go` (create/update/delete/patch call sites), then enforced by manifest policy checks.

### Remaining Broad Permissions

- `servicer-manager` retains cluster-wide `secrets` and `namespaces` mutation rights because runtime credentials and tenant namespaces are created/rotated/deleted during reconciliation and action execution.
  - Owner: Platform controller maintainers.
- `servicer-manager` retains workload patch/update rights (`deployments`, `statefulsets`, `daemonsets`, `jobs`, `cronjobs`, `pods`) because service binding/action flows patch live workloads for restart/credential integration and create runtime admin jobs.
  - Owner: Product controller maintainers.
- `servicer-manager` retains `argoproj.io` application/applicationSet mutation rights because GitOps delivery reconciliation creates, updates, and removes Argo CD objects.
  - Owner: GitOps/delivery maintainers.

## Control-Plane Backup and Restore

The nightly `servicer-control-plane-backup` CronJob (from `config/backup/`) writes sanitized control-plane snapshots to the `servicer-control-plane-backups` PVC under `/backups/servicer-<UTC timestamp>/`. Snapshots skip the namespace-generated `kube-root-ca.crt` ConfigMap and `default` ServiceAccount: the namespace controller recreates them in the target cluster, and restoring the ConfigMap would overwrite the target cluster's CA bundle.

The restore Job is deliberately not part of the base install. `deploy/` renders only the CronJob, its ServiceAccount/RBAC, and the PVC; the Job lives in the opt-in `config/backup/restore` overlay because its command fails on purpose until an operator points it at a real backup directory. `hack/manifest-policy.sh` fails if a base render ever contains the restore Job or its `BACKUP_PATH` placeholder again.

### List available backups

The backups PVC is only mounted by the backup CronJob, so list it from a one-shot pod:

```bash
kubectl -n servicer-system run backup-ls --rm -it --restart=Never \
  --image=ghcr.io/sindef/servicer-tools:v0.1.0 \
  --command -- ls -1 /backups
```

`--command` is required. The tools image is built with `ENTRYPOINT ["/bin/bash"]` (`Containerfile.tools`), and arguments after a bare `--` populate the container `args` field rather than replacing that entrypoint. The pod would then start as `bash sh -c 'ls -1 /backups'`, and bash would treat `sh` as the name of a script file and fail. `--command -- …` writes the arguments to the container `command` field instead, which replaces the image entrypoint and runs `ls` directly. The same applies to `-- /bin/bash -c '…'`; it becomes `bash /bin/bash -c …` and fails the same way. The restore Job avoids this by setting `command:` explicitly in the manifest.

### Restore from a backup

```bash
BACKUP_PATH=/backups/servicer-20260101-021700
bash hack/render-control-plane-restore.sh "$BACKUP_PATH" | kubectl apply -f -
kubectl -n servicer-system wait --for=condition=complete \
  job/servicer-control-plane-restore --timeout=10m
kubectl -n servicer-system logs job/servicer-control-plane-restore
kubectl -n servicer-system delete job servicer-control-plane-restore
```

The render helper rejects the placeholder path, relative segments, and anything outside `/backups`. The Job re-checks that `BACKUP_PATH` is an existing `/backups/servicer-*` directory on the PVC before restoring, then deletes nothing: remove the finished Job yourself once the logs look right.

The rendered overlay also creates the restore identity, `servicer-control-plane-restore`: a ServiceAccount in `servicer-system` bound to a ClusterRole with `create`/`update`/`patch` on the Servicer CRDs, `namespaces`, `secrets`, `configmaps`, `serviceaccounts`, `roles`, `rolebindings`, and Argo CD `applications`/`applicationsets`. Restore applies every snapshot object with `kubectl apply`, so it must not run as the read-only `servicer-control-plane-backup` ServiceAccount: that identity fails on the first apply. Do not widen the backup ServiceAccount instead. `python3 hack/check-restore-rbac.py` fails when the ClusterRole, the Job identity, and the restore apply targets drift apart, and `hack/e2e-backup-restore.sh` runs the rendered Job in-cluster in KinD so the RBAC is exercised on every pull request.

Restore also drops the namespace-generated `kube-root-ca.crt` ConfigMap and `default` ServiceAccount before applying anything, including for backups written before that filter existed. Applying them to a freshly created `servicer-system` namespace races the namespace controller and fails the whole restore with `AlreadyExists`.

Workstation fallback: if you copied a backup directory off the PVC, run `./hack/control-plane-backup.sh restore <dir>` directly against the target cluster.

### One-time cleanup of legacy installs

Older releases shipped the restore Job in the base render, so upgraded clusters may still carry a permanently `Failed` Job and failing pods in `servicer-system`:

```bash
kubectl -n servicer-system delete job servicer-control-plane-restore --ignore-not-found
```

## Demo-Only Inputs

Do not copy `config/deploy` or `config/samples` credentials into production. The demo path includes local images, local kubeconfigs, `demo-admin` login data, and operator bootstrap constants intended only for Kind/demo validation. Production users, providers, cluster targets, and operator defaults must be created from environment-specific Secrets and reviewed catalog data.
