#!/usr/bin/env python3
"""Offline gate: CI validates the SPA on the Node major that ships the image.

The Validate job runs `npm ci`, lint, `test:unit`, the axe/Playwright suite,
`npm run build` and `build:budget` on whatever Node `actions/setup-node`
installs, while Containerfile.web compiles and ships the SPA from its own
`node:<major>-alpine` builder image. When the two majors drift, CI proves the
frontend only on a runtime that never reaches the cluster: a Node-major-only
build failure in the shipped image, or a pass that only holds on the older
major, stays undetected until the tag-released image build.

This gate fails when:

* Containerfile.web no longer pins a `node:<major>...` builder image;
* the Validate job in `.github/workflows/build.yml` has no `node-version`, or
  its major differs from the Containerfile.web builder;
* `.github/actions/regenerate-license-bundle/action.yml`, which also runs
  `npm ci` through hack/generate-third-party-licenses.sh, pins another major;
* the build.yml pin loses its comment naming Containerfile.web, so the next
  editor cannot see why the two values are tied together.

Run it from the repository root: `python3 hack/check-node-version.py`.
"""

from __future__ import annotations

import argparse
import re
import sys
from pathlib import Path

WEB_CONTAINERFILE = "Containerfile.web"
BUILD_WORKFLOW = Path(".github/workflows/build.yml")
LICENSE_ACTION = Path(".github/actions/regenerate-license-bundle/action.yml")
VALIDATE_JOB = "validate"

NODE_IMAGE_RE = re.compile(r"^FROM\b[^\n]*?\bnode:([^\s@]+)", re.MULTILINE)
NODE_VERSION_RE = re.compile(r"""^\s*node-version:\s*["']?([^"'\s#]+)""", re.MULTILINE)
MAJOR_RE = re.compile(r"^v?(\d+)")


def major_of(value: str) -> str | None:
    """Major release of a Node image tag or setup-node version string."""
    match = MAJOR_RE.match(value.strip())
    return match.group(1) if match else None


def containerfile_node(text: str) -> tuple[str, str] | None:
    """(tag, major) of the first `node:<tag>` build stage in a Containerfile."""
    match = NODE_IMAGE_RE.search(text)
    if not match:
        return None
    tag = match.group(1)
    major = major_of(tag)
    return (tag, major) if major else None


def job_blocks(workflow_text: str) -> dict[str, str]:
    """Split the `jobs:` mapping of a workflow into one block per job id."""
    lines = workflow_text.splitlines()
    if "jobs:" not in lines:
        return {}
    blocks: dict[str, list[str]] = {}
    current = None
    for line in lines[lines.index("jobs:") + 1 :]:
        if line and not line.startswith(" "):
            break  # another top-level key ends the jobs mapping
        match = re.match(r"^  ([A-Za-z0-9_-]+):\s*$", line)
        if match:
            current = match.group(1)
            blocks[current] = []
            continue
        if current is not None:
            blocks[current].append(line)
    return {name: "\n".join(body) for name, body in blocks.items()}


def setup_node_block(text: str) -> str | None:
    """The `- name: Set up Node` step body, or None when the file has no such step."""
    lines = text.splitlines()
    for index, line in enumerate(lines):
        if line.strip() != "- name: Set up Node":
            continue
        indent = len(line) - len(line.lstrip())
        body: list[str] = []
        for following in lines[index + 1 :]:
            if not following.strip():
                body.append(following)
                continue
            if len(following) - len(following.lstrip()) <= indent:
                break  # dedent ends the step
            body.append(following)
        return "\n".join(body)
    return None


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

    containerfile_path = root / WEB_CONTAINERFILE
    if not containerfile_path.is_file():
        print(f"error: {WEB_CONTAINERFILE} is missing", file=sys.stderr)
        return 1
    parsed = containerfile_node(containerfile_path.read_text(encoding="utf-8"))
    if parsed is None:
        print(
            f"error: {WEB_CONTAINERFILE} has no `node:<major>-alpine` builder stage to "
            "compare the CI Node version against",
            file=sys.stderr,
        )
        return 1
    image_tag, image_major = parsed

    workflow_path = root / BUILD_WORKFLOW
    if not workflow_path.is_file():
        print(f"error: {BUILD_WORKFLOW} is missing", file=sys.stderr)
        return 1
    workflow_text = workflow_path.read_text(encoding="utf-8")
    validate_block = job_blocks(workflow_text).get(VALIDATE_JOB)
    if validate_block is None:
        errors.append(f"{BUILD_WORKFLOW} has no `{VALIDATE_JOB}` job")
        validate_block = workflow_text
    step = setup_node_block(validate_block)
    if step is None:
        errors.append(
            f"{BUILD_WORKFLOW} `{VALIDATE_JOB}` job has no `Set up Node` step; the frontend "
            f"steps would run on the runner default instead of the node:{image_tag} builder runtime"
        )
    else:
        match = NODE_VERSION_RE.search(step)
        if not match:
            errors.append(
                f"{BUILD_WORKFLOW} `{VALIDATE_JOB}` Set up Node step has no `node-version`; "
                f"pin Node {image_major} to match {WEB_CONTAINERFILE} node:{image_tag}"
            )
        else:
            ci_version = match.group(1)
            ci_major = major_of(ci_version)
            if ci_major != image_major:
                errors.append(
                    f"{BUILD_WORKFLOW} pins Node {ci_version} (major {ci_major}) but "
                    f"{WEB_CONTAINERFILE} builds the shipped SPA on node:{image_tag} "
                    f"(major {image_major}); CI would validate the frontend on a runtime "
                    "that never ships"
                )
        if WEB_CONTAINERFILE not in step:
            errors.append(
                f"{BUILD_WORKFLOW} Set up Node step no longer comments that its "
                f"`node-version` tracks the {WEB_CONTAINERFILE} builder image; keep the "
                "note so the two pins stay tied together"
            )

    action_path = root / LICENSE_ACTION
    if not action_path.is_file():
        errors.append(f"{LICENSE_ACTION} is missing")
    else:
        action_text = action_path.read_text(encoding="utf-8")
        action_step = setup_node_block(action_text)
        action_match = NODE_VERSION_RE.search(action_step or action_text)
        if not action_match:
            errors.append(f"{LICENSE_ACTION} has no `node-version` to compare")
        else:
            action_version = action_match.group(1)
            action_major = major_of(action_version)
            if action_major != image_major:
                errors.append(
                    f"{LICENSE_ACTION} pins Node {action_version} (major {action_major}) but "
                    f"{WEB_CONTAINERFILE} builds the shipped SPA on node:{image_tag} "
                    f"(major {image_major}); the license bundle would be generated with "
                    "another npm/vendor tree than the shipped build"
                )

    if not errors:
        print(
            f"Node runtime OK: {WEB_CONTAINERFILE} node:{image_tag}, CI validate job and "
            "license bundle action on major "
            f"{image_major}"
        )
        return 0
    for error in errors:
        print(f"error: {error}", file=sys.stderr)
    return 1


if __name__ == "__main__":
    raise SystemExit(main(sys.argv[1:]))
