#!/usr/bin/env python3
"""Offline gate: the production install ships exactly one external host.

`deploy/` renders the release install manifest through
`hack/render-deploy-manifest.sh`. The Ingress host, the BFF
`SERVICER_AUTH_EXTERNAL_BASE_URL` and the manager `SERVICER_EXTERNAL_URL` all
have to name the same host. When they drift, an operator who replaces only the
Ingress host gets OIDC callback/logout redirects and generated namespace
kubeconfigs pointing at a host the Ingress does not serve.

The gate also requires `docs/production-install.md` to name the exact fields an
operator edits, so a host change cannot be documented for only one file.

No YAML library is used: the repository gates run on a bare Python and the
values checked here are single-line placeholders.
"""

from __future__ import annotations

import re
import sys
from pathlib import Path
from urllib.parse import urlsplit

REPO_ROOT = Path(__file__).resolve().parent.parent
DEPLOY = REPO_ROOT / "deploy"
DOCS = REPO_ROOT / "docs" / "production-install.md"

INGRESS = DEPLOY / "ingress.yaml"
BFF = DEPLOY / "bff.yaml"
MANAGER = DEPLOY / "manager.yaml"

# `- host: name` is an Ingress rule host; a bare `- name` under a `hosts:` key
# is a TLS host. Both must be served by the same name.
RULE_HOST_RE = re.compile(r"^(\s*)(?:-\s+)?host:\s*(\S+)\s*$")
TLS_HOSTS_KEY_RE = re.compile(r"^(\s*)(?:-\s+)?hosts:\s*(.*)$")
TLS_HOST_ITEM_RE = re.compile(r"^(\s*)-\s*(\S+)\s*$")

ENV_VALUE_WINDOW = 6


def fail(message: str) -> None:
    print(f"external host drift: {message}", file=sys.stderr)


def read(path: Path) -> str:
    return path.read_text(encoding="utf-8")


def ingress_hosts(text: str, name: str) -> tuple[list[str], list[str]]:
    """Return (rule hosts, tls hosts) found in an Ingress document."""
    rule_hosts: list[str] = []
    tls_hosts: list[str] = []
    lines = text.splitlines()
    index = 0
    while index < len(lines):
        line = lines[index]
        tls_key = TLS_HOSTS_KEY_RE.match(line)
        if tls_key:
            key_indent = len(tls_key.group(1))
            # A `hosts: [...]` flow sequence is not checked here; fail loudly
            # instead of silently accepting an unreadable host list.
            if tls_key.group(2).strip():
                raise SystemExit(
                    f"{name}: only block-style `hosts:` lists are checked by this "
                    "gate; use one host per line so the Ingress host stays greppable"
                )
            index += 1
            while index < len(lines):
                candidate = lines[index]
                if not candidate.strip() or candidate.lstrip().startswith("#"):
                    index += 1
                    continue
                item = TLS_HOST_ITEM_RE.match(candidate)
                if not item or len(item.group(1)) <= key_indent:
                    break
                tls_hosts.append(item.group(2).strip("'\""))
                index += 1
            continue
        rule = RULE_HOST_RE.match(line)
        if rule:
            rule_hosts.append(rule.group(2).strip("'\""))
        index += 1
    return rule_hosts, tls_hosts


def env_value(text: str, name: str, env: str) -> str:
    """Return the literal value of an env var defined by name, or ''."""
    lines = text.splitlines()
    for index, line in enumerate(lines):
        if line.strip() != f"- name: {env}":
            continue
        for follow in lines[index + 1 : index + 1 + ENV_VALUE_WINDOW]:
            match = re.match(r"^\s*value:\s*(.+)$", follow)
            if match:
                return match.group(1).strip().strip("'\"")
            if re.match(r"^\s*- name:", follow):
                break
        return ""
    return ""


def https_host(value: str, where: str) -> str:
    parsed = urlsplit(value)
    if parsed.scheme != "https" or not parsed.hostname:
        fail(f"{where} must be an absolute https URL, got {value!r}")
        raise SystemExit(1)
    if parsed.path not in ("", "/") or parsed.query or parsed.fragment:
        fail(f"{where} must be an origin without path/query, got {value!r}")
        raise SystemExit(1)
    return parsed.hostname


def main() -> int:
    for path in (INGRESS, BFF, MANAGER, DOCS):
        if not path.is_file():
            fail(f"missing required file {path.relative_to(REPO_ROOT)}")
            return 1

    hosts: list[tuple[str, str]] = []

    rule_hosts, tls_hosts = ingress_hosts(read(INGRESS), "deploy/ingress.yaml")
    if not rule_hosts:
        fail("deploy/ingress.yaml defines no `- host:` rule")
        return 1
    for host in rule_hosts:
        hosts.append(("deploy/ingress.yaml spec.rules[].host", host))
    for host in tls_hosts:
        hosts.append(("deploy/ingress.yaml spec.tls[].hosts[]", host))

    bff_value = env_value(read(BFF), "deploy/bff.yaml", "SERVICER_AUTH_EXTERNAL_BASE_URL")
    if not bff_value:
        fail("deploy/bff.yaml does not set SERVICER_AUTH_EXTERNAL_BASE_URL")
        return 1
    hosts.append(
        (
            "deploy/bff.yaml SERVICER_AUTH_EXTERNAL_BASE_URL",
            https_host(bff_value, "deploy/bff.yaml SERVICER_AUTH_EXTERNAL_BASE_URL"),
        )
    )

    manager_value = env_value(read(MANAGER), "deploy/manager.yaml", "SERVICER_EXTERNAL_URL")
    if not manager_value:
        fail("deploy/manager.yaml does not set SERVICER_EXTERNAL_URL")
        return 1
    hosts.append(
        (
            "deploy/manager.yaml SERVICER_EXTERNAL_URL",
            https_host(manager_value, "deploy/manager.yaml SERVICER_EXTERNAL_URL"),
        )
    )

    distinct = sorted({host.lower() for _, host in hosts})
    if len(distinct) > 1:
        for where, host in hosts:
            fail(f"{where}: {host}")
        fail(
            "production manifests name more than one external host "
            f"({', '.join(distinct)}); replace them with one value"
        )
        return 1

    host = distinct[0]

    missing = [
        token
        for token in (
            "deploy/ingress.yaml",
            "spec.rules[].host",
            "spec.tls[].hosts[]",
            "deploy/bff.yaml",
            "SERVICER_AUTH_EXTERNAL_BASE_URL",
            "deploy/manager.yaml",
            "SERVICER_EXTERNAL_URL",
            host,
        )
        if token not in read(DOCS)
    ]
    if missing:
        fail(
            "docs/production-install.md must name "
            + ", ".join(missing)
            + " so operators replace every field"
        )
        return 1

    print(f"external host {host} consistent across deploy/ and documented")
    return 0


if __name__ == "__main__":
    sys.exit(main())
