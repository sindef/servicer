#!/usr/bin/env python3
"""Offline gate: KinD e2e apiservers stay inside the client-go support window.

The manager is compiled against the `k8s.io/*` modules pinned in go.mod, but the
e2e suites prove it against a KinD apiserver whose Kubernetes minor is chosen by
the `KIND_IMAGE` default in each script. client-go only guarantees compatibility
with an apiserver one minor older or newer than its own release, so a KinD image
several minors behind the modules means every CRD apply, server-side dry-run and
reconciliation assertion runs against an unsupported apiserver.

This gate fails when:

* a hack/e2e-*.sh script no longer pins a `kindest/node:vX.Y.Z` KIND_IMAGE;
* hack/kind-demo.sh, which drives the same KinD stack, no longer pins one;
* a `.github/workflows/*.yml` `azure/setup-kubectl` step has no parseable
  `version`, or an e2e workflow has no such step at all;
* the KinD image, kubectl and the sample ClusterTarget version disagree about
  the tested Kubernetes minor;
* any pinned minor falls outside the go.mod k8s.io/client-go minor ±1.

Run it from the repository root: `python3 hack/check-e2e-k8s-version.py`.
"""

from __future__ import annotations

import argparse
import re
import sys
from pathlib import Path

GO_MOD = "go.mod"
KIND_DEMO = Path("hack/kind-demo.sh")
SAMPLE_TARGET = Path("config/samples/local-dev-cluster-target.yaml")

CLIENT_GO_RE = re.compile(r"^\s*k8s\.io/client-go\s+v0\.(\d+)\.\d+", re.MULTILINE)
KIND_IMAGE_RE = re.compile(
    r"""KIND_IMAGE=["']?\$\{KIND_IMAGE:-kindest/node:v(\d+)\.(\d+)\.(\d+)\}"""
)
KUBECTL_VERSION_RE = re.compile(r"""^\s*version:\s*["']?v?(\d+)\.(\d+)\.(\d+)""")
SAMPLE_VERSION_RE = re.compile(r"^\s*kubernetesVersion:\s*[\"']?v?(\d+)\.(\d+)\.(\d+)", re.MULTILINE)


def setup_kubectl_pins(text: str) -> list[tuple[int, str | None]]:
    """(line number, version value) for every `azure/setup-kubectl` step."""
    lines = text.splitlines()
    pins: list[tuple[int, str | None]] = []
    for index, line in enumerate(lines):
        if "azure/setup-kubectl" not in line or line.strip().startswith("#"):
            continue
        indent = len(line) - len(line.lstrip())
        version = None
        for following in lines[index + 1 :]:
            if not following.strip():
                continue
            if len(following) - len(following.lstrip()) < indent:
                break  # dedent ends the step
            if following.lstrip().startswith("- "):
                break  # next step
            match = KUBECTL_VERSION_RE.match(following)
            if match:
                version = ".".join(match.groups())
                break
        pins.append((index + 1, version))
    return pins


def minor_of_triplet(groups: tuple[str, str, str]) -> int:
    return int(groups[1])


def main(argv: list[str]) -> int:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument(
        "--repo-root",
        default=str(Path(__file__).resolve().parent.parent),
        help="repository root to check (default: the parent of hack/)",
    )
    args = parser.parse_args(argv)
    root = Path(args.repo_root).resolve()

    errors: list[str] = []

    go_mod_path = root / GO_MOD
    if not go_mod_path.is_file():
        print(f"error: {GO_MOD} is missing", file=sys.stderr)
        return 1
    client_match = CLIENT_GO_RE.search(go_mod_path.read_text(encoding="utf-8"))
    if not client_match:
        print(
            f"error: {GO_MOD} has no k8s.io/client-go version to compare against",
            file=sys.stderr,
        )
        return 1
    client_minor = int(client_match.group(1))
    supported_minors = {client_minor - 1, client_minor, client_minor + 1}

    # (relative path, line, label, minor) for every Kubernetes pin found.
    pins: list[tuple[str, int, str, int]] = []

    scripts = sorted((root / "hack").glob("e2e-*.sh"))
    if not scripts:
        errors.append("no hack/e2e-*.sh scripts found")
    if (root / KIND_DEMO).is_file():
        scripts.append(root / KIND_DEMO)

    for path in scripts:
        relative = path.relative_to(root).as_posix()
        text = path.read_text(encoding="utf-8")
        matches = KIND_IMAGE_RE.findall(text)
        if not matches:
            errors.append(
                f"{relative} has no KIND_IMAGE `kindest/node:vX.Y.Z` pin; the e2e "
                f"apiserver minor must stay inside the k8s.io/client-go "
                f"v0.{client_minor} support window"
            )
            continue
        for line_number, line in enumerate(text.splitlines(), start=1):
            match = KIND_IMAGE_RE.search(line)
            if not match:
                continue
            groups = match.groups()
            pins.append(
                (relative, line_number, f"KinD image kindest/node:v{'.'.join(groups)}", minor_of_triplet(groups))
            )

    workflows = sorted((root / ".github" / "workflows").glob("*.yml"))
    e2e_workflows = {path for path in workflows if path.name.startswith("e2e-")}
    for path in workflows:
        relative = path.relative_to(root).as_posix()
        text = path.read_text(encoding="utf-8")
        step_pins = setup_kubectl_pins(text)
        if path in e2e_workflows and not step_pins:
            errors.append(
                f"{relative} runs a KinD e2e suite but has no `azure/setup-kubectl` "
                "step with a `version` pin"
            )
        for line_number, version in step_pins:
            if version is None:
                errors.append(
                    f"{relative}:{line_number} `azure/setup-kubectl` step has no parseable "
                    "`version`; pin the Kubernetes minor tested against the KinD image"
                )
                continue
            major, minor, _patch = (int(part) for part in version.split("."))
            pins.append((relative, line_number, f"kubectl v{major}.{minor}.{_patch}", minor))

    sample_path = root / SAMPLE_TARGET
    if sample_path.is_file():
        relative = SAMPLE_TARGET.as_posix()
        text = sample_path.read_text(encoding="utf-8")
        sample_match = SAMPLE_VERSION_RE.search(text)
        if sample_match:
            groups = sample_match.groups()
            version = "v" + ".".join(groups)
            line_number = text[: sample_match.start()].count("\n") + 1
            pins.append(
                (
                    relative,
                    line_number,
                    f"sample ClusterTarget {version}",
                    minor_of_triplet(groups),
                )
            )

    if not pins and not errors:
        errors.append("no KinD image or kubectl pins found to check")

    minors = sorted({minor for _, _, _, minor in pins})
    if len(minors) > 1:
        detail = "; ".join(
            f"{path}:{line} {label}" for path, line, label, _minor in pins
        )
        errors.append(
            "KinD image, kubectl and the sample ClusterTarget disagree about the "
            f"tested Kubernetes minors ({detail}); pin one minor so the suites prove "
            "a single supported apiserver"
        )

    unsupported = [pin for pin in pins if pin[3] not in supported_minors]
    for path, line, label, minor in unsupported:
        errors.append(
            f"{path}:{line} {label} runs Kubernetes 1.{minor}, but {GO_MOD} pins "
            f"k8s.io/client-go v0.{client_minor}, which only supports apiservers "
            f"1.{client_minor - 1}, 1.{client_minor} and 1.{client_minor + 1}"
        )

    if not errors:
        tested = ", ".join(f"1.{minor}" for minor in minors)
        print(
            f"e2e Kubernetes version OK: KinD, kubectl and samples on {tested}, "
            f"inside the k8s.io/client-go v0.{client_minor} support window"
        )
        return 0
    for error in errors:
        print(f"error: {error}", file=sys.stderr)
    return 1


if __name__ == "__main__":
    raise SystemExit(main(sys.argv[1:]))
