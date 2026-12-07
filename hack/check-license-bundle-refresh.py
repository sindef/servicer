#!/usr/bin/env python3
"""Refresh-path gate: a regenerated bundle must not add missing license files.

`hack/generate-third-party-licenses.sh` records Go modules it found no license
file for in `dist/THIRD_PARTY_LICENSES/go/MISSING_LICENSE_FILES.tsv` instead of
failing, and `hack/check-license-bundle.py` accepts those rows as long as they
do not contradict a license directory that exists in the bundle. That leaves the
registry-backed regeneration path blind to a generator change that silently
stops copying a module's license text: the text moves from the bundle into the
missing list, the bundle stays self-consistent, and the refreshed bundle would
be offered for review as a normal dependency bump.

The `Release hygiene` refresh dispatch compares the regenerated list with the
committed one before it offers the bundle for review. A refresh may drop
entries (a module now ships a license file upstream) but never add one: a new
entry means a dependency's license text is missing and needs a reviewed
decision about the approved exception set.

Usage:
    python3 hack/check-license-bundle-refresh.py [--baseline-rev REV] [bundle-directory]
"""

from __future__ import annotations

import argparse
import subprocess
import sys
from pathlib import Path

ROOT = Path(__file__).resolve().parent.parent
DEFAULT_BUNDLE = ROOT / "dist" / "THIRD_PARTY_LICENSES"
MANIFEST = "go/MISSING_LICENSE_FILES.tsv"
COLUMNS = 3


def relative(path: Path) -> str:
    try:
        return str(path.relative_to(ROOT))
    except ValueError:
        return str(path)


def parse_rows(text: str, source: str) -> list[tuple[str, str, str]]:
    rows: list[tuple[str, str, str]] = []
    for number, line in enumerate(text.splitlines(), start=1):
        if line.strip() == "":
            continue
        fields = line.split("\t")
        if len(fields) != COLUMNS:
            raise ValueError(f"{source}:{number}: expected {COLUMNS} tab-separated fields, got {line!r}")
        rows.append((fields[0], fields[1], fields[2]))
    return rows


def baseline_rows(revision: str, manifest: Path) -> list[tuple[str, str, str]]:
    """Rows recorded by the committed bundle, empty when it has no such file."""
    try:
        tracked = manifest.resolve().relative_to(ROOT).as_posix()
    except ValueError:
        # A bundle outside the repository has no committed baseline, so every
        # current row is treated as new.
        return []
    reference = f"{revision}:{tracked}"
    exists = subprocess.run(
        ["git", "cat-file", "-e", reference],
        cwd=ROOT,
        capture_output=True,
        text=True,
    )
    if exists.returncode != 0:
        return []
    shown = subprocess.run(
        ["git", "show", reference],
        cwd=ROOT,
        capture_output=True,
        text=True,
    )
    if shown.returncode != 0:
        raise ValueError(f"cannot read the committed baseline {reference}: {shown.stderr.strip()}")
    return parse_rows(shown.stdout, reference)


def main(argv: list[str]) -> int:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument(
        "--baseline-rev",
        default="HEAD",
        help="git revision holding the committed bundle to compare against (default: HEAD)",
    )
    parser.add_argument(
        "bundle",
        nargs="?",
        default=None,
        help="bundle directory to check (default: dist/THIRD_PARTY_LICENSES)",
    )
    args = parser.parse_args(argv)
    bundle = Path(args.bundle).resolve() if args.bundle else DEFAULT_BUNDLE
    manifest = bundle / MANIFEST

    if not manifest.is_file():
        print(f"No {relative(manifest)} in the regenerated bundle; no missing Go license files recorded.")
        return 0

    try:
        current = parse_rows(manifest.read_text(encoding="utf-8"), relative(manifest))
        baseline = baseline_rows(args.baseline_rev, manifest)
    except ValueError as error:
        print(f"error: {error}", file=sys.stderr)
        return 1

    committed = set(baseline)
    introduced = [row for row in current if row not in committed]

    if introduced:
        for module, version, note in introduced:
            print(
                f"error: {relative(manifest)}: {module} {version} ({note}) is not in the committed "
                "bundle; the refresh would ship a module whose license file went missing",
                file=sys.stderr,
            )
        print(
            "The regenerated bundle added unapproved missing license files. Review the generator "
            "output and, if the module truly ships no license file, record a reviewed decision "
            "before refreshing dist/THIRD_PARTY_LICENSES.",
            file=sys.stderr,
        )
        return 1

    print(
        f"Regenerated bundle adds no Go missing-license entries compared with {args.baseline_rev} "
        f"({len(current)} recorded, {len(committed)} committed)."
    )
    return 0


if __name__ == "__main__":
    sys.exit(main(sys.argv[1:]))
