#!/usr/bin/env python3
"""Offline self-consistency gate for the committed third-party license bundle.

`hack/generate-third-party-licenses.sh` writes `dist/THIRD_PARTY_LICENSES/` from
the resolved Go module graph and the installed npm package tree. Regeneration
needs access to the Go module proxy and the npm registry, so the `Release
hygiene` workflow owns the registry-backed drift check: it regenerates the
bundle and fails when the committed copy would change.

This script is the registry-free companion gate that runs on every pull request
(`Build` -> `Validate`). It verifies that the committed bundle is internally
consistent, so a hand-edited or half-committed refresh is caught immediately
instead of waiting for the weekly regeneration job:

  * the bundle mirrors `LICENSE` (as `SERVICER-LICENSE`) and
    `THIRD_PARTY_NOTICES.md` byte for byte
  * every `web/PACKAGE_LICENSES.tsv` row resolves to a license directory, or is
    recorded as an approved exception, and every license directory has a row
  * the committed approved exceptions match the reviewed set in
    `hack/generate-third-party-licenses.sh`
  * approved exceptions no longer ship a license file upstream
  * every license directory holds at least one upstream license/notice file
  * manifests are sorted, unique, and free of malformed rows
  * no `web/MISSING_LICENSE_FILES.tsv`, which would mean the bundle was
    committed with unapproved missing license files
  * the committed resolved version list (`go/MODULE_VERSIONS.tsv`) matches the
    modules and versions `go.mod` resolves
  * every package `web/package-lock.json` installs (except platform-specific
    optional packages) has a `web/PACKAGE_LICENSES.tsv` row at the resolved
    version, every row matches a version the lockfile resolves, and a row for a
    package the lockfile no longer resolves fails the check

The version comparison is registry-free and runs on every pull request, so a
dependency bump that forgets the bundle fails review instead of only the weekly
`Release hygiene` regeneration job. What this gate still cannot do is fetch the
new license texts: refreshing those needs the Go module proxy and the npm
registry, which stays with `hack/generate-third-party-licenses.sh` and the
`Release hygiene` workflow.

Usage:
    python3 hack/check-license-bundle.py [bundle-directory]
"""

from __future__ import annotations

import json
import re
import sys
from pathlib import Path

ROOT = Path(__file__).resolve().parent.parent
DEFAULT_BUNDLE = ROOT / "dist" / "THIRD_PARTY_LICENSES"
GENERATOR = ROOT / "hack" / "generate-third-party-licenses.sh"

LICENSE_FILE_PATTERN = re.compile(r"^(licen[sc]e|copying|notice)", re.IGNORECASE)
SANITIZE_PATTERN = re.compile(r"[/:@+]")
GO_ENTRY_PATTERN = re.compile(r"^.+_v[0-9]")
APPROVED_BLOCK_PATTERN = re.compile(r"const approved = new Set\(\[(.*?)\]\)", re.DOTALL)
APPROVED_ENTRY_PATTERN = re.compile(r"['\"]([^'\"]+)['\"]")

WEB_MANIFEST = "web/PACKAGE_LICENSES.tsv"
WEB_APPROVED = "web/APPROVED_LICENSE_EXCEPTIONS.tsv"
WEB_MISSING = "web/MISSING_LICENSE_FILES.tsv"
GO_MANIFEST = "go/MODULE_VERSIONS.tsv"
GO_MISSING = "go/MISSING_LICENSE_FILES.tsv"
ALLOWED_ROOT_ENTRIES = {"SERVICER-LICENSE", "THIRD_PARTY_NOTICES.md", "go", "web", "operators"}
MIRRORED_FILES = (
    ("LICENSE", "SERVICER-LICENSE"),
    ("THIRD_PARTY_NOTICES.md", "THIRD_PARTY_NOTICES.md"),
)

problems: list[str] = []


def fail(message: str) -> None:
    problems.append(message)


def relative(path: Path) -> str:
    try:
        return str(path.relative_to(ROOT))
    except ValueError:
        return str(path)


def sanitize(value: str) -> str:
    return SANITIZE_PATTERN.sub("_", value)


def read_rows(path: Path, columns: int) -> list[list[str]]:
    rows: list[list[str]] = []
    lines = path.read_text(encoding="utf-8").splitlines()
    for number, line in enumerate(lines, start=1):
        if line.strip() == "":
            fail(f"{relative(path)}:{number}: blank line is not allowed")
            continue
        fields = line.split("\t")
        if len(fields) != columns or any(field == "" for field in fields):
            fail(f"{relative(path)}:{number}: expected {columns} non-empty tab-separated fields, got {line!r}")
            continue
        rows.append(fields)
    if lines != sorted(lines):
        fail(f"{relative(path)}: entries are not sorted; regenerate the bundle instead of editing it")
    return rows


def license_files(directory: Path) -> list[Path]:
    return sorted(path for path in directory.rglob("*") if path.is_file())


def check_license_directory(directory: Path) -> int:
    files = license_files(directory)
    if not files:
        fail(f"{relative(directory)}: no license files; regenerate the bundle instead of committing an empty directory")
        return 0
    for path in files:
        if not LICENSE_FILE_PATTERN.match(path.name):
            fail(f"{relative(path)}: unexpected file in a license directory; the generator only copies license, copying and notice files")
    return len(files)


def check_mirrored_file(source_name: str, bundle_name: str) -> None:
    source = ROOT / source_name
    mirrored = BUNDLE / bundle_name
    if not source.is_file():
        fail(f"{source_name}: missing from the repository")
        return
    if not mirrored.is_file():
        fail(f"dist/THIRD_PARTY_LICENSES/{bundle_name}: missing; the generator copies it from {source_name}")
        return
    if source.read_bytes() != mirrored.read_bytes():
        fail(f"dist/THIRD_PARTY_LICENSES/{bundle_name}: does not match {source_name}; refresh the bundle")


def generator_approved_exceptions() -> set[str]:
    """Reviewed npm exception set hard-coded in the generator script."""
    if not GENERATOR.is_file():
        fail(f"{relative(GENERATOR)}: missing; cannot verify the approved exception set")
        return set()
    match = APPROVED_BLOCK_PATTERN.search(GENERATOR.read_text(encoding="utf-8"))
    if match is None:
        fail(
            f"{relative(GENERATOR)}: cannot locate the reviewed npm approved exception set "
            "(expected `const approved = new Set([...])`)"
        )
        return set()
    return set(APPROVED_ENTRY_PATTERN.findall(match.group(1)))


def check_web_bundle() -> tuple[int, int]:
    manifest_path = BUNDLE / WEB_MANIFEST
    approved_path = BUNDLE / WEB_APPROVED
    if not manifest_path.is_file():
        fail(f"dist/THIRD_PARTY_LICENSES/{WEB_MANIFEST}: missing")
    if not approved_path.is_file():
        fail(f"dist/THIRD_PARTY_LICENSES/{WEB_APPROVED}: missing")
    if (BUNDLE / WEB_MISSING).is_file():
        fail(
            f"dist/THIRD_PARTY_LICENSES/{WEB_MISSING}: present; the bundle was committed with "
            "unapproved missing license files. Review them and extend the approved exception set "
            "in hack/generate-third-party-licenses.sh before refreshing the bundle"
        )
    if not manifest_path.is_file() or not approved_path.is_file():
        return (0, 0)

    rows = read_rows(manifest_path, 3)
    approved_rows = read_rows(approved_path, 3)

    row_keys: list[str] = []
    expected_dirs: dict[str, str] = {}
    for name, version, _license in rows:
        key = f"{name}@{version}"
        if key in row_keys:
            fail(f"{WEB_MANIFEST}: duplicate entry for {key}")
        row_keys.append(key)
        expected_dirs[sanitize(key)] = key

    actual_dirs = sorted(
        path
        for path in (BUNDLE / "web").iterdir()
        if path.is_dir() and any(path.rglob("*"))  # git cannot track an empty directory
    )
    actual_dir_names = {path.name for path in actual_dirs}

    for directory in actual_dirs:
        if directory.name not in expected_dirs:
            fail(f"{relative(directory)}: no {WEB_MANIFEST} row; regenerate the bundle instead of adding directories")
        else:
            check_license_directory(directory)

    approved_keys: list[str] = []
    for name, version, _license in approved_rows:
        key = f"{name}@{version}"
        if key in approved_keys:
            fail(f"{WEB_APPROVED}: duplicate entry for {key}")
        approved_keys.append(key)
        if key not in row_keys:
            fail(f"{WEB_APPROVED}: {key} has no {WEB_MANIFEST} row; the generated exception set is derived from the manifest")
        if sanitize(key) in actual_dir_names:
            fail(f"{WEB_APPROVED}: {key} now ships a license file, so it must be dropped from the approved exceptions")

    reviewed = generator_approved_exceptions()
    for key in sorted(reviewed - set(approved_keys)):
        fail(
            f"{WEB_APPROVED}: missing approved exception {key}; the committed bundle does not match the reviewed "
            "set in hack/generate-third-party-licenses.sh"
        )
    for key in sorted(set(approved_keys) - reviewed):
        fail(
            f"{WEB_APPROVED}: unexpected approved exception {key}; add it to the reviewed set in "
            "hack/generate-third-party-licenses.sh or refresh the bundle"
        )

    for key in row_keys:
        if sanitize(key) not in actual_dir_names and key not in approved_keys:
            fail(
                f"{relative(BUNDLE / 'web' / sanitize(key))}: missing license directory for {key} and "
                f"no entry in {WEB_APPROVED}"
            )

    return (len(row_keys), len(actual_dirs))


def check_go_bundle() -> int:
    go_dir = BUNDLE / "go"
    entries = sorted(go_dir.iterdir())
    checked = 0
    for entry in entries:
        if entry.is_dir():
            # Git cannot track an empty directory, so an entry with no files is
            # a workspace leftover rather than committed content.
            if not any(path.is_file() for path in entry.rglob("*")):
                continue
            if not GO_ENTRY_PATTERN.match(entry.name):
                fail(f"{relative(entry)}: directory name does not look like a sanitized module@version entry")
            check_license_directory(entry)
            checked += 1
        elif entry.name not in (GO_MISSING.rsplit("/", 1)[-1], GO_MANIFEST.rsplit("/", 1)[-1]):
            fail(f"{relative(entry)}: unexpected file in the Go bundle; the generator only writes per-module license directories")
    missing = go_dir / "MISSING_LICENSE_FILES.tsv"
    if missing.is_file():
        for module, version, note in read_rows(missing, 3):
            if note != "NO_LICENSE_FILE_FOUND":
                fail(f"{relative(missing)}: unexpected record {module}@{version} {note!r}")
            if sanitize(f"{module}@{version}") in {entry.name for entry in entries}:
                fail(f"{relative(go_dir / sanitize(module + '@' + version))}: has a license file but is listed in {missing.name}")
    return checked


def parse_go_mod() -> dict[str, str]:
    """Modules and versions required by go.mod, including indirect ones."""
    path = ROOT / "go.mod"
    if not path.is_file():
        fail("go.mod: missing from the repository")
        return {}
    modules: dict[str, str] = {}
    in_require_block = False
    for number, raw in enumerate(path.read_text(encoding="utf-8").splitlines(), start=1):
        line = raw.split("//", 1)[0].strip()
        if line == "":
            continue
        if in_require_block:
            if line == ")":
                in_require_block = False
                continue
            fields = line.split()
        elif line.startswith("require ("):
            in_require_block = True
            continue
        elif line.startswith("require "):
            fields = line[len("require "):].split()
        else:
            continue
        if len(fields) != 2:
            fail(f"go.mod:{number}: cannot parse require entry {raw.strip()!r}")
            continue
        modules[fields[0]] = fields[1]
    return modules


def go_missing_modules() -> set[str]:
    """Modules the generator recorded as shipping no license file."""
    missing = BUNDLE / GO_MISSING
    if not missing.is_file():
        return set()
    return {module for module, _version, _note in read_rows(missing, 3)}


def check_go_versions() -> int:
    """Compare the committed module version list against go.mod."""
    manifest_path = BUNDLE / GO_MANIFEST
    if not manifest_path.is_file():
        fail(f"dist/THIRD_PARTY_LICENSES/{GO_MANIFEST}: missing; regenerate the bundle")
        return 0
    rows = read_rows(manifest_path, 2)
    committed: dict[str, str] = {}
    for module, version in rows:
        if module in committed:
            fail(f"{GO_MANIFEST}: duplicate entry for {module}")
        committed[module] = version

    required = parse_go_mod()
    missing_modules = go_missing_modules()
    for module in sorted(required):
        version = required[module]
        if module not in committed:
            fail(
                f"{GO_MANIFEST}: no entry for {module} {version}; go.mod requires it, so the committed "
                "bundle is stale. Run ./hack/generate-third-party-licenses.sh and commit the result"
            )
        elif committed[module] != version:
            fail(
                f"{GO_MANIFEST}: entry for {module} says {committed[module]} but go.mod requires {version}; "
                "the committed bundle is stale. Run ./hack/generate-third-party-licenses.sh and commit the result"
            )
    for module in sorted(set(committed) - set(required) - missing_modules):
        fail(
            f"{GO_MANIFEST}: entry for {module} {committed[module]} is not required by go.mod; "
            "the committed bundle holds a module the dependency graph no longer uses"
        )
    return len(committed)


def lockfile_versions() -> dict[str, set[str]]:
    """Package versions resolved by web/package-lock.json, keyed by package name."""
    path = ROOT / "web" / "package-lock.json"
    if not path.is_file():
        fail("web/package-lock.json: missing from the repository")
        return {}
    document = json.loads(path.read_text(encoding="utf-8"))
    resolved: dict[str, set[str]] = {}
    for location, metadata in document.get("packages", {}).items():
        if not location.startswith("node_modules/"):
            continue
        if not isinstance(metadata, dict) or metadata.get("link") is True:
            continue
        name = metadata.get("name") or location.rsplit("node_modules/", 1)[-1]
        version = metadata.get("version")
        if not name or not version:
            continue
        resolved.setdefault(name, set()).add(version)
    return resolved


def lockfile_installed_versions() -> dict[str, set[str]]:
    """Lockfile versions the web build always installs, keyed by package name.

    Platform-specific optional packages (`optional`, `os`, `cpu`) are skipped:
    npm installs only the ones matching the build host, so the committed bundle
    legitimately carries a subset of those.
    """
    path = ROOT / "web" / "package-lock.json"
    if not path.is_file():
        return {}
    document = json.loads(path.read_text(encoding="utf-8"))
    installed: dict[str, set[str]] = {}
    for location, metadata in document.get("packages", {}).items():
        if not location.startswith("node_modules/"):
            continue
        if not isinstance(metadata, dict) or metadata.get("link") is True:
            continue
        if metadata.get("optional") is True or metadata.get("os") or metadata.get("cpu"):
            continue
        name = metadata.get("name") or location.rsplit("node_modules/", 1)[-1]
        version = metadata.get("version")
        if not name or not version:
            continue
        installed.setdefault(name, set()).add(version)
    return installed


def check_web_versions() -> int:
    """Compare committed web package versions against package-lock.json."""
    manifest_path = BUNDLE / WEB_MANIFEST
    if not manifest_path.is_file():
        fail(f"dist/THIRD_PARTY_LICENSES/{WEB_MANIFEST}: missing; regenerate the bundle")
        return 0
    rows = read_rows(manifest_path, 3)
    resolved = lockfile_versions()
    committed = {f"{name}@{version}" for name, version, _license in rows}

    for name, version, _license in rows:
        versions = resolved.get(name)
        if not versions:
            # A row for a package the lockfile does not resolve at all means the
            # bundle still carries a license text for a dependency the web tree
            # no longer installs. Platform-specific optional packages are still
            # listed in the lockfile, so they are not exempt.
            fail(
                f"{WEB_MANIFEST}: entry for {name} says {version} but web/package-lock.json resolves no "
                f"version of {name}; the committed bundle holds a package the web tree no longer installs. "
                "Run ./hack/generate-third-party-licenses.sh and commit the result"
            )
            continue
        if version not in versions:
            locked = ", ".join(sorted(versions))
            fail(
                f"{WEB_MANIFEST}: entry for {name} says {version} but web/package-lock.json resolves {locked}; "
                "the committed bundle is stale. Run ./hack/generate-third-party-licenses.sh and commit the result"
            )

    # The reverse direction: a dependency the lockfile installs but the bundle
    # never recorded means the shipped license set under-reports what the web
    # build distributes, which is exactly how a partial refresh slips through.
    for name in sorted(lockfile_installed_versions()):
        for version in sorted(lockfile_installed_versions()[name]):
            key = f"{name}@{version}"
            if key in committed:
                continue
            fail(
                f"{WEB_MANIFEST}: no entry for {key}; web/package-lock.json installs it, so the committed "
                "bundle omits a package the web build distributes. "
                "Run ./hack/generate-third-party-licenses.sh and commit the result"
            )

    package_json = ROOT / "web" / "package.json"
    if not package_json.is_file():
        fail("web/package.json: missing from the repository")
    return len(rows)


def main(argv: list[str]) -> int:
    global BUNDLE
    if len(argv) > 2:
        print("usage: check-license-bundle.py [bundle-directory]", file=sys.stderr)
        return 2
    BUNDLE = Path(argv[1]).resolve() if len(argv) == 2 else DEFAULT_BUNDLE

    if not BUNDLE.is_dir():
        print(f"error: missing bundle directory: {relative(BUNDLE)}", file=sys.stderr)
        return 1

    for entry in sorted(BUNDLE.iterdir()):
        if entry.name not in ALLOWED_ROOT_ENTRIES:
            fail(f"{relative(entry)}: unexpected bundle entry; regenerate the bundle instead of adding files")
    for required in ("SERVICER-LICENSE", "THIRD_PARTY_NOTICES.md", "operators/README.md"):
        path = BUNDLE / required
        if not path.is_file() or path.stat().st_size == 0:
            fail(f"{relative(path)}: missing or empty")
    if not (BUNDLE / "go").is_dir():
        fail(f"{relative(BUNDLE / 'go')}: missing")
    if not (BUNDLE / "web").is_dir():
        fail(f"{relative(BUNDLE / 'web')}: missing")

    for source_name, bundle_name in MIRRORED_FILES:
        check_mirrored_file(source_name, bundle_name)

    web_packages = web_directories = go_modules = go_versions = 0
    if (BUNDLE / "web").is_dir():
        web_packages, web_directories = check_web_bundle()
        check_web_versions()
    if (BUNDLE / "go").is_dir():
        go_modules = check_go_bundle()
        go_versions = check_go_versions()

    if problems:
        for problem in problems:
            print(f"error: {problem}", file=sys.stderr)
        print(
            f"dependency license bundle check failed: {len(problems)} problem(s).\n"
            "Regenerate with ./hack/generate-third-party-licenses.sh on a machine with registry "
            "access and commit dist/THIRD_PARTY_LICENSES, or dispatch the Release hygiene workflow "
            "on master with refresh=true.",
            file=sys.stderr,
        )
        return 1

    print(
        "Dependency license bundle is self-consistent and matches go.mod and web/package-lock.json "
        f"({go_modules} Go modules, {go_versions} committed Go version rows, "
        f"{web_packages} web packages, {web_directories} web license directories)."
    )
    return 0


if __name__ == "__main__":
    sys.exit(main(sys.argv))