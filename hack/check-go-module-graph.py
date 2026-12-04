#!/usr/bin/env python3
"""Validate the resolved Go module graph against go.mod and go.sum.

Branch protection requires the `update-go_modules_graph` status check, but
GitHub's automatic dependency submission only reports that check for
default-branch pushes, so pull requests never carried it. This gate re-derives
the module graph the submission describes and fails when the committed go.sum
does not describe it. That is the drift a dependency bump leaves behind when
only the version in go.mod changes: the selected module then has no `h1:`
checksum, so the submitted graph and the build disagree.

The comparison covers the modules go.mod requires, because those are the
modules the build and the shipped license bundle cover. Graph-only modules
(test dependencies of dependencies) appear in `go list -m all` but Go's module
graph pruning never loads their sources, so go.sum legitimately carries no
checksum for them; demanding one would fail on a graph this repository cannot
verify offline.
"""

from __future__ import annotations

import json
import subprocess
import sys
from pathlib import Path

GO_SUM = Path("go.sum")


def fail(message: str) -> None:
    print(f"error: {message}", file=sys.stderr)
    raise SystemExit(1)


def run_go(*args: str) -> str:
    try:
        proc = subprocess.run(["go", *args], capture_output=True, text=True)
    except FileNotFoundError:
        fail("go toolchain not found on PATH")
    if proc.returncode != 0:
        detail = (proc.stderr or proc.stdout).strip()
        fail(f"go {' '.join(args)} failed: {detail}")
    return proc.stdout


def decode_stream(document: str, command: str) -> list[dict]:
    """Decode the concatenated JSON objects produced by `go ... -json`."""
    decoder = json.JSONDecoder()
    items: list[dict] = []
    index = 0
    while True:
        while index < len(document) and document[index].isspace():
            index += 1
        if index >= len(document):
            return items
        try:
            item, index = decoder.raw_decode(document, index)
        except json.JSONDecodeError as exc:
            fail(f"cannot parse go {command} output: {exc}")
        items.append(item)


def load_go_sum() -> dict[str, dict[str, set[tuple[str, str]]]]:
    if not GO_SUM.is_file():
        fail("go.sum is missing")
    sums: dict[str, dict[str, set[tuple[str, str]]]] = {}
    for lineno, line in enumerate(GO_SUM.read_text(encoding="utf-8").splitlines(), 1):
        if not line.strip():
            continue
        fields = line.split()
        if len(fields) != 3:
            fail(f"go.sum:{lineno}: expected three fields, got {len(fields)}")
        module, version, digest = fields
        kind = "go.mod" if version.endswith("/go.mod") else "module"
        version = version.removesuffix("/go.mod")
        entry = sums.setdefault(module, {"module": set(), "go.mod": set()})
        entry[kind].add((version, digest))
    return sums


def main() -> int:
    modules = decode_stream(run_go("list", "-m", "-json", "all"), "list -m")
    if not modules:
        fail("go list -m all resolved no modules")
    resolved = {module.get("Path", ""): module for module in modules if module.get("Path")}

    requirements = decode_stream(run_go("mod", "edit", "-json"), "mod edit")[0].get("Require") or []
    if not requirements:
        fail("go.mod requires no modules")

    sums = load_go_sum()
    direct = indirect = 0
    missing: list[str] = []
    absent: list[str] = []

    for requirement in requirements:
        path = requirement["Path"]
        module = resolved.get(path)
        if module is None:
            absent.append(path)
            continue

        version = module.get("Version") or requirement.get("Version") or ""
        if not version:
            fail(f"module {path} resolved without a version")

        checksum_module, checksum_version = path, version
        replacement = module.get("Replace")
        if replacement:
            checksum_module = replacement.get("Path") or path
            checksum_version = replacement.get("Version") or ""
            if not checksum_version:
                # Local directory replacement: no module checksum applies.
                checksum_module = ""

        if checksum_module:
            entry = sums.get(checksum_module, {})
            has_source = any(known == checksum_version for known, _ in entry.get("module", set()))
            has_metadata = any(known == checksum_version for known, _ in entry.get("go.mod", set()))
            if not has_source or not has_metadata:
                missing.append(f"{checksum_module}@{checksum_version}")

        if module.get("Indirect"):
            indirect += 1
        else:
            direct += 1

    if missing:
        fail(
            "go.sum has no module checksum for "
            + ", ".join(sorted(missing))
            + "; run 'go mod tidy', commit go.sum and refresh the license bundle"
        )

    if absent:
        fail("go.mod requires modules missing from the resolved graph: " + ", ".join(sorted(absent)))

    print(
        f"Go module graph consistent: {len(requirements)} required modules "
        f"({direct} direct, {indirect} indirect) with matching go.sum checksums "
        f"across {len(resolved)} resolved modules."
    )
    return 0


if __name__ == "__main__":
    sys.exit(main())
