#!/usr/bin/env python3
"""Offline gate: control-plane backup/restore stays restorable in-cluster.

Two properties of `hack/control-plane-backup.sh` are checked here.

1. It must not export or re-apply the objects every namespace controller
   creates (`kube-root-ca.crt` ConfigMap and the `default` ServiceAccount).
   Restoring the ConfigMap overwrites the target cluster's CA bundle, and
   applying either one to a freshly created `servicer-system` namespace races
   the namespace controller: `kubectl apply` reads the object as missing, takes
   the create path, and fails the whole restore with `AlreadyExists`. The KinD
   backup/restore e2e only catches that when the race is lost, so this gate
   exercises the filter directly.

2. Restoring the `generated-delivery.tgz` snapshot must not try to reproduce
   the archived uid/gid. The archive is written on a workstation, while the
   restore Job (`config/backup/restore/control-plane-restore-job.yaml`) runs
   with `allowPrivilegeEscalation: false` and all capabilities dropped, so the
   pod has no CAP_CHOWN. Plain `tar -x` writes every file and then exits
   non-zero on `Cannot change ownership ... Operation not permitted`, failing a
   restore that actually succeeded.

Run it from the repository root: `python3 hack/check-control-plane-backup.py`.
"""

from __future__ import annotations

import json
import re
import shlex
import subprocess
import sys
from pathlib import Path

SCRIPT = Path("hack/control-plane-backup.sh")


def python_blocks(text: str) -> list[str]:
    """The `<<'PY'` heredocs of the script, in file order."""
    return re.findall(r"<<'PY'\n(.*?)\nPY\n", text, re.DOTALL)


def run_python(source: str, stdin: str) -> str:
    completed = subprocess.run(
        [sys.executable, "-c", source],
        input=stdin,
        capture_output=True,
        text=True,
        check=False,
    )
    if completed.returncode != 0:
        raise AssertionError(f"heredoc failed: {completed.stderr.strip()}")
    return completed.stdout


def items_of(document: str) -> list[dict]:
    payload = json.loads(document)
    if payload.get("kind") != "List":
        raise AssertionError(f"expected a List, got {payload.get('kind')!r}")
    return payload.get("items", [])


def names(items: list[dict]) -> list[tuple[str, str]]:
    return sorted((item.get("kind"), (item.get("metadata") or {}).get("name")) for item in items)


def list_of(*items: dict) -> str:
    return json.dumps({"apiVersion": "v1", "kind": "List", "items": list(items)})


def object_of(kind: str, name: str) -> dict:
    return {
        "apiVersion": "v1",
        "kind": kind,
        "metadata": {"name": name, "namespace": "servicer-system", "uid": "abc", "resourceVersion": "42"},
        "status": {"phase": "Ready"},
    }


def check(root: Path) -> list[str]:
    errors: list[str] = []
    script = root / SCRIPT
    if not script.is_file():
        return [f"{SCRIPT} is missing"]
    text = script.read_text(encoding="utf-8")

    blocks = python_blocks(text)
    if len(blocks) != 2:
        return [f"{SCRIPT}: expected the sanitize and generated-object heredocs, found {len(blocks)}"]
    sanitize_py, generated_py = blocks

    # Backup path: every exported list goes through the sanitize + filter pipe.
    if "python3 -c \"$SANITIZE_PY\" | strip_generated" not in text:
        errors.append(f"{SCRIPT}: sanitize_json no longer filters generated objects")
    # Restore path: backups written before the filter existed are filtered too.
    if 'strip_generated <"$file"' not in text:
        errors.append(f"{SCRIPT}: restore no longer filters generated objects out of old backups")

    cases = {
        "configmaps": list_of(
            object_of("ConfigMap", "kube-root-ca.crt"),
            object_of("ConfigMap", "servicer-runtime"),
        ),
        "serviceaccounts": list_of(
            object_of("ServiceAccount", "default"),
            object_of("ServiceAccount", "servicer-manager"),
        ),
        "mixed": list_of(
            object_of("ConfigMap", "kube-root-ca.crt"),
            object_of("ServiceAccount", "default"),
        ),
    }
    expected = {
        "configmaps": [("ConfigMap", "servicer-runtime")],
        "serviceaccounts": [("ServiceAccount", "servicer-manager")],
        "mixed": [],
    }

    for label, payload in cases.items():
        try:
            filtered = items_of(run_python(generated_py, payload))
        except AssertionError as error:
            errors.append(f"{label}: {error}")
            continue
        if names(filtered) != expected[label]:
            errors.append(f"{label}: kept {names(filtered)}, want {expected[label]}")

    # Empty kubectl output (e.g. --ignore-not-found with no objects) sanitizes
    # into an empty List, and both steps must accept it.
    for label, source in (("sanitize", sanitize_py), ("generated", generated_py)):
        try:
            if items_of(run_python(source, "")) != []:
                errors.append(f"{label}: empty input produced items")
        except AssertionError as error:
            errors.append(f"{label}: empty input: {error}")

    # End to end on the backup pipeline: sanitized churn is dropped and the
    # namespace-generated objects never reach the snapshot.
    try:
        snapshot = run_python(sanitize_py, cases["mixed"])
        filtered = items_of(run_python(generated_py, snapshot))
        if filtered:
            errors.append(f"sanitize+filter kept {names(filtered)}, want none")
    except AssertionError as error:
        errors.append(f"sanitize+filter: {error}")

    # Sanitize alone still strips server-populated metadata and status, so the
    # filter did not replace it by accident.
    try:
        sanitized = items_of(run_python(sanitize_py, list_of(object_of("ConfigMap", "servicer-runtime"))))
        if len(sanitized) != 1:
            errors.append(f"sanitize kept {len(sanitized)} items, want 1")
        else:
            metadata = sanitized[0].get("metadata", {})
            leaked = sorted({"uid", "resourceVersion"} & set(metadata))
            if leaked:
                errors.append(f"sanitize leaked metadata {leaked}")
            if "status" in sanitized[0]:
                errors.append("sanitize kept status")
    except AssertionError as error:
        errors.append(f"sanitize: {error}")

    # The in-cluster restore has no CAP_CHOWN, so extraction must ignore the
    # captured ownership instead of failing the Job after writing the files.
    extraction: tuple[str, list[str]] | None = None
    for line in text.splitlines():
        stripped = line.strip()
        if not stripped.startswith("tar ") or "generated-delivery.tgz" not in stripped:
            continue
        try:
            tokens = shlex.split(stripped)
        except ValueError as error:
            errors.append(f"{SCRIPT}: cannot parse tar command {stripped!r}: {error}")
            continue
        extracts = "--extract" in tokens or any(
            token.startswith("-") and not token.startswith("--") and "x" in token[1:] for token in tokens
        )
        if extracts:
            extraction = (stripped, tokens)
            break
    if extraction is None:
        errors.append(f"{SCRIPT}: the generated-delivery.tgz extraction command is missing")
    else:
        command, tokens = extraction
        if "--no-same-owner" not in tokens:
            errors.append(
                f"{SCRIPT}: restore extracts generated-delivery.tgz without --no-same-owner "
                f"({command!r}); the hardened restore Job has no CAP_CHOWN and fails on the "
                "archived uid/gid"
            )
        for forbidden in ("--same-owner", "--preserve-permissions", "-p"):
            if forbidden in tokens:
                errors.append(
                    f"{SCRIPT}: restore extracts generated-delivery.tgz with {forbidden}, "
                    "which needs CAP_CHOWN and fails the hardened restore Job"
                )

    return errors


def main() -> int:
    root = Path(__file__).resolve().parent.parent
    errors = check(root)
    if errors:
        for error in errors:
            print(f"error: {error}", file=sys.stderr)
        return 1
    print(
        "control-plane backup filter OK: namespace-generated objects are never backed up or "
        "restored, and restore extraction ignores the archived uid/gid"
    )
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
