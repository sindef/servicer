#!/usr/bin/env python3
"""Offline gate: the in-cluster restore path has the RBAC it needs.

`config/backup/restore/control-plane-restore-job.yaml` runs
`/workspace/hack/control-plane-backup.sh restore`, which issues `kubectl apply`
for every snapshot object. The backup ServiceAccount is read-only (`get`/`list`),
so a restore Job running as that identity fails on the first apply. The restore
overlay therefore ships its own ServiceAccount/ClusterRole, and this gate keeps
the role, the Job and the script's apply targets in sync:

  - the Job runs as the ServiceAccount the restore ClusterRoleBinding binds;
  - the ClusterRole grants `kubectl apply` verbs (get/list/create/update/patch)
    for every resource the restore path applies: the 16 Servicer CRDs, secrets,
    configmaps, serviceaccounts, roles, rolebindings, namespaces and the Argo CD
    applications/applicationsets;
  - the backup ClusterRole stays read-only;
  - no restore rule uses a wildcard;
  - `hack/e2e-backup-restore.sh` restores through the rendered Job instead of
    the operator's local admin kubeconfig, so the RBAC is exercised in CI, and
    stages the snapshot under the `/backups/servicer-*` name the Job restores.

Run it from the repository root: `python3 hack/check-restore-rbac.py`.
"""

from __future__ import annotations

import re
import sys
from pathlib import Path

RESTORE_DIR = Path("config/backup/restore")
RESTORE_JOB = RESTORE_DIR / "control-plane-restore-job.yaml"
RESTORE_RBAC = RESTORE_DIR / "control-plane-restore-rbac.yaml"
RESTORE_KUSTOMIZATION = RESTORE_DIR / "kustomization.yaml"
BACKUP_MANIFEST = Path("config/backup/control-plane-backup.yaml")
BACKUP_SCRIPT = Path("hack/control-plane-backup.sh")
E2E_SCRIPT = Path("hack/e2e-backup-restore.sh")

APPLY_VERBS = {"get", "list", "create", "update", "patch"}
READONLY_VERBS = {"get", "list"}
FULL_VERBS = {"*", "delete", "deletecollection"}

SERVICE_ACCOUNT = "servicer-control-plane-restore"
RESTORE_NAMESPACE = "servicer-system"


def documents(text: str) -> list[str]:
    return [doc for doc in re.split(r"(?m)^---[ \t]*$", text) if doc.strip()]


def inline_list(value: str) -> list[str]:
    value = value.strip()
    if value.startswith("[") and value.endswith("]"):
        value = value[1:-1]
    return [item.strip().strip("\"'") for item in value.split(",") if item.strip()]


def top_level(doc: str, key: str) -> str:
    match = re.search(rf"(?m)^{re.escape(key)}:[ \t]*(\S*)[ \t]*$", doc)
    return (match.group(1).strip("\"'") if match else "").strip()


def metadata_name(doc: str) -> str:
    match = re.search(r"(?m)^  name:[ \t]*(\S+)[ \t]*$", doc)
    return match.group(1).strip("\"'") if match else ""


def parse_rules(doc: str) -> list[dict[str, list[str]]]:
    rules: list[dict[str, list[str]]] = []
    current: dict[str, list[str]] | None = None
    block = ""
    for line in doc.splitlines():
        if re.match(r"^\s*#", line) or not line.strip():
            continue
        start = re.match(r"^  - ([A-Za-z]+):[ \t]*(.*)$", line)
        if start:
            current = {start.group(1): inline_list(start.group(2))}
            block = start.group(1)
            rules.append(current)
            continue
        if current is None:
            continue
        key = re.match(r"^    ([A-Za-z]+):[ \t]*(.*)$", line)
        if key:
            name, value = key.group(1), key.group(2).strip()
            current[name] = inline_list(value)
            block = name
            continue
        item = re.match(r"^      -[ \t]*(\S+)[ \t]*$", line)
        if item:
            current.setdefault(block, []).append(item.group(1).strip("\"'"))
    return rules


def find_document(text: str, kind: str, name: str) -> str | None:
    for doc in documents(text):
        if top_level(doc, "kind") == kind and metadata_name(doc) == name:
            return doc
    return None


def script_list(text: str, variable: str) -> list[str]:
    match = re.search(rf"{variable}=\(\n(.*?)\n\s*\)", text, re.DOTALL)
    if not match:
        return []
    return [line.strip() for line in match.group(1).splitlines() if line.strip()]


def covers(rules: list[dict[str, list[str]]], group: str, resource: str, verbs: set[str]) -> bool:
    for rule in rules:
        if group not in rule.get("apiGroups", []):
            continue
        if resource not in rule.get("resources", []):
            continue
        if verbs.issubset(set(rule.get("verbs", []))):
            return True
    return False


def split_resource(entry: str) -> tuple[str, str]:
    """`roles.rbac.authorization.k8s.io` -> (roles, rbac.authorization.k8s.io)."""
    if "." in entry:
        resource, group = entry.split(".", 1)
        return resource, group
    return entry, ""


def check(root: Path) -> list[str]:
    errors: list[str] = []

    for path in (RESTORE_JOB, RESTORE_RBAC, RESTORE_KUSTOMIZATION, BACKUP_MANIFEST, BACKUP_SCRIPT, E2E_SCRIPT):
        if not (root / path).is_file():
            return [f"{path} is missing"]

    rbac_text = (root / RESTORE_RBAC).read_text(encoding="utf-8")
    job_text = (root / RESTORE_JOB).read_text(encoding="utf-8")
    kustomization = (root / RESTORE_KUSTOMIZATION).read_text(encoding="utf-8")
    script = (root / BACKUP_SCRIPT).read_text(encoding="utf-8")
    e2e = (root / E2E_SCRIPT).read_text(encoding="utf-8")

    # 1. The overlay actually ships the RBAC, so the render helper emits it.
    for required in (RESTORE_RBAC.name, RESTORE_JOB.name):
        if required not in kustomization:
            errors.append(f"{RESTORE_KUSTOMIZATION}: resources must include {required}")

    # 2. Job identity == bound ServiceAccount, in the same namespace.
    sa_doc = find_document(rbac_text, "ServiceAccount", SERVICE_ACCOUNT)
    if sa_doc is None:
        errors.append(f"{RESTORE_RBAC}: ServiceAccount {SERVICE_ACCOUNT} is missing")
    elif f"namespace: {RESTORE_NAMESPACE}" not in sa_doc:
        errors.append(f"{RESTORE_RBAC}: ServiceAccount {SERVICE_ACCOUNT} must live in {RESTORE_NAMESPACE}")

    role_doc = find_document(rbac_text, "ClusterRole", SERVICE_ACCOUNT)
    if role_doc is None:
        errors.append(f"{RESTORE_RBAC}: ClusterRole {SERVICE_ACCOUNT} is missing")
        rules: list[dict[str, list[str]]] = []
    else:
        rules = parse_rules(role_doc)
        if not rules:
            errors.append(f"{RESTORE_RBAC}: ClusterRole {SERVICE_ACCOUNT} has no rules")

    binding_doc = find_document(rbac_text, "ClusterRoleBinding", SERVICE_ACCOUNT)
    if binding_doc is None:
        errors.append(f"{RESTORE_RBAC}: ClusterRoleBinding {SERVICE_ACCOUNT} is missing")
    else:
        if f"kind: ClusterRole\n  name: {SERVICE_ACCOUNT}" not in binding_doc.replace("\r", ""):
            errors.append(f"{RESTORE_RBAC}: ClusterRoleBinding must reference ClusterRole {SERVICE_ACCOUNT}")
        if f"name: {SERVICE_ACCOUNT}" not in binding_doc.split("subjects:", 1)[-1]:
            errors.append(f"{RESTORE_RBAC}: ClusterRoleBinding must bind ServiceAccount {SERVICE_ACCOUNT}")
        if f"namespace: {RESTORE_NAMESPACE}" not in binding_doc.split("subjects:", 1)[-1]:
            errors.append(f"{RESTORE_RBAC}: ClusterRoleBinding subject namespace must be {RESTORE_NAMESPACE}")

    job_sa = re.search(r"(?m)^      serviceAccountName:[ \t]*(\S+)[ \t]*$", job_text)
    if not job_sa:
        errors.append(f"{RESTORE_JOB}: template.serviceAccountName is missing")
    elif job_sa.group(1) != SERVICE_ACCOUNT:
        errors.append(
            f"{RESTORE_JOB}: serviceAccountName is {job_sa.group(1)}, want {SERVICE_ACCOUNT}; "
            "the backup ServiceAccount is read-only and cannot apply a restore"
        )

    # 3. The Job still runs the restore script the rules were derived from.
    if "control-plane-backup.sh restore" not in job_text:
        errors.append(f"{RESTORE_JOB}: command no longer runs hack/control-plane-backup.sh restore")

    # 4. Every resource the restore path applies is writable.
    cluster_resources = script_list(script, "cluster_resources")
    if len(cluster_resources) != 16:
        errors.append(f"{BACKUP_SCRIPT}: expected 16 cluster_resources, found {len(cluster_resources)}")
    for entry in cluster_resources:
        resource, group = split_resource(entry)
        if not covers(rules, group, resource, APPLY_VERBS):
            errors.append(
                f"{RESTORE_RBAC}: restore applies {entry} but the ClusterRole does not grant {sorted(APPLY_VERBS)}"
            )

    namespaced_resources = script_list(script, "namespaced_resources")
    if not namespaced_resources:
        errors.append(f"{BACKUP_SCRIPT}: namespaced_resources list not found")
    for entry in namespaced_resources:
        resource, group = split_resource(entry)
        if not covers(rules, group, resource, APPLY_VERBS):
            errors.append(
                f"{RESTORE_RBAC}: restore applies {entry} but the ClusterRole does not grant {sorted(APPLY_VERBS)}"
            )

    if "create namespace" not in script:
        errors.append(f"{BACKUP_SCRIPT}: restore no longer recreates the control-plane namespace")
    if not covers(rules, "", "namespaces", {"get", "create", "patch"}):
        errors.append(f"{RESTORE_RBAC}: restore recreates the namespace but the ClusterRole cannot create/patch namespaces")

    if "applications.argoproj.io" in script:
        for resource in ("applications", "applicationsets"):
            if not covers(rules, "argoproj.io", resource, APPLY_VERBS):
                errors.append(
                    f"{RESTORE_RBAC}: restore applies argoproj.io {resource} but the ClusterRole does not grant "
                    f"{sorted(APPLY_VERBS)}"
                )

    # 5. No wildcards, and no write-only surprise verbs on the read path.
    for rule in rules:
        for key in ("apiGroups", "resources", "verbs"):
            if "*" in rule.get(key, []):
                errors.append(f"{RESTORE_RBAC}: ClusterRole {SERVICE_ACCOUNT} must not use wildcard {key}")

    # 6. Backup stays read-only: exporting must never be able to mutate state.
    backup_text = (root / BACKUP_MANIFEST).read_text(encoding="utf-8")
    backup_role = find_document(backup_text, "ClusterRole", "servicer-control-plane-backup")
    if backup_role is None:
        errors.append(f"{BACKUP_MANIFEST}: ClusterRole servicer-control-plane-backup is missing")
    else:
        for rule in parse_rules(backup_role):
            verbs = set(rule.get("verbs", []))
            if verbs - READONLY_VERBS:
                errors.append(
                    f"{BACKUP_MANIFEST}: backup ClusterRole must stay {sorted(READONLY_VERBS)}, "
                    f"found {sorted(verbs)}"
                )

    # 7. The e2e restores in-cluster so the RBAC is exercised.
    if "render-control-plane-restore.sh" not in e2e:
        errors.append(f"{E2E_SCRIPT}: must render the restore Job with hack/render-control-plane-restore.sh")
    # Comments may name the script; only real invocations count.
    e2e_code = "\n".join(line for line in e2e.splitlines() if not line.lstrip().startswith("#"))
    if re.search(r"control-plane-backup\.sh[ \t]+restore", e2e_code):
        errors.append(
            f"{E2E_SCRIPT}: must not restore with the local admin kubeconfig; "
            "run the rendered Job so the restore ServiceAccount is exercised"
        )
    if "job/servicer-control-plane-restore" not in e2e:
        errors.append(f"{E2E_SCRIPT}: must wait for job/servicer-control-plane-restore to complete")

    # 8. The e2e asserts the restore identity's permissions, so the shipped RBAC
    #    has to be applied first: on a fresh cluster the ServiceAccount has no
    #    binding yet and every `auth can-i` check would fail (or, worse, pass for
    #    the wrong reason once the Job's own apply lands later).
    rbac_apply = e2e_code.find("control-plane-restore-rbac.yaml")
    first_check = e2e_code.find("auth can-i")
    if rbac_apply == -1:
        errors.append(
            f"{E2E_SCRIPT}: must apply {RESTORE_RBAC} before asserting the restore "
            "ServiceAccount's permissions"
        )
    elif first_check != -1 and rbac_apply > first_check:
        errors.append(
            f"{E2E_SCRIPT}: applies {RESTORE_RBAC} after the 'kubectl auth can-i' "
            "checks; apply the restore RBAC first so the assertions test the shipped role"
        )

    # 9. The e2e stages its snapshot under the directory name the restore Job
    #    accepts. The Job re-checks that BACKUP_PATH is a `/backups/servicer-*`
    #    directory (the layout the backup CronJob writes); a mismatch fails the
    #    pod on its guard and then looks like a five minute `kubectl wait`
    #    timeout instead of the real error.
    guard = re.search(r"/backups/([A-Za-z0-9._-]+)\*\)", job_text)
    if guard is None:
        errors.append(
            f"{RESTORE_JOB}: BACKUP_PATH guard no longer accepts a /backups/<name>* directory"
        )
    else:
        prefix = guard.group(1)
        e2e_backup_dir = next(
            (line for line in e2e.splitlines() if line.startswith("BACKUP_DIR=")), ""
        )
        if not e2e_backup_dir:
            errors.append(f"{E2E_SCRIPT}: BACKUP_DIR default is missing")
        elif f"/{prefix}" not in e2e_backup_dir:
            errors.append(
                f"{E2E_SCRIPT}: BACKUP_DIR must default to a /{prefix}* directory name; "
                f"the restore Job rejects anything else"
            )

    return errors


def main() -> int:
    root = Path(__file__).resolve().parent.parent
    errors = check(root)
    if errors:
        for error in errors:
            print(f"error: {error}", file=sys.stderr)
        return 1
    print("restore RBAC OK: the in-cluster restore ServiceAccount can apply every snapshot object")
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
