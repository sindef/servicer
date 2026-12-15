#!/usr/bin/env bash
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
OUT="${ROOT}/dist/THIRD_PARTY_LICENSES"
sanitize() {
  printf '%s' "$1" | tr '/:@+' '____'
}

copy_license_files() {
  local source_dir="$1"
  local target_dir="$2"
  mkdir -p "${target_dir}"
  find "${source_dir}" -maxdepth 2 -type f \
    \( -iname 'license*' -o -iname 'copying*' -o -iname 'notice*' \) \
    -print0 | sort -z | while IFS= read -r -d '' file; do
      local rel
      rel="${file#"${source_dir}/"}"
      mkdir -p "${target_dir}/$(dirname "${rel}")"
      cp "${file}" "${target_dir}/${rel}"
    done
}

rm -rf "${OUT}"
mkdir -p "${OUT}/go" "${OUT}/web" "${OUT}/operators"

cp "${ROOT}/LICENSE" "${OUT}/SERVICER-LICENSE"
cp "${ROOT}/THIRD_PARTY_NOTICES.md" "${OUT}/THIRD_PARTY_NOTICES.md"

pushd "${ROOT}" >/dev/null
# Sources for build dependencies are already in the module cache; graph-only
# modules (test dependencies of dependencies) are not needed to build this
# module, so a partial download is expected and must not abort the generator.
GOFLAGS="-mod=readonly" go mod download all 2>/dev/null || true
# The bundle covers exactly the modules go.mod requires. With Go 1.17+ graph
# pruning go.mod lists every module that provides a package to this module's
# build, so this is the shipped dependency set. Restricting the bundle to it
# keeps the output identical whether or not graph-only modules happen to be in
# the local module cache, which is what makes the registry-free gate in
# hack/check-license-bundle.py an exact comparison.
requirements="$(mktemp)"
modules="$(mktemp)"
resolved="$(mktemp)"
trap 'rm -f "${requirements}" "${modules}" "${resolved}"' EXIT
go mod edit -json | node -e '
const fs = require("fs")
const data = JSON.parse(fs.readFileSync(0, "utf8"))
for (const requirement of data.Require || []) {
  console.log(`${requirement.Path}\t${requirement.Version}`)
}
' >"${requirements}"
# -e keeps the resolvable modules when graph-only modules (test dependencies of
# dependencies) are absent from the local module cache, which is the normal
# case for a build-only checkout.
go list -m -e -f '{{if not .Main}}{{.Path}}{{"\t"}}{{.Version}}{{"\t"}}{{.Dir}}{{end}}' all >"${modules}" || true
# Filter with node instead of awk: this script already requires node for the
# go.mod parse above and the npm step below, and minimal images ship node
# without awk.
node - "${requirements}" "${modules}" >"${resolved}" <<'NODE'
const fs = require('fs')
const [requirementsPath, modulesPath] = process.argv.slice(2)
const required = new Set(
  fs
    .readFileSync(requirementsPath, 'utf8')
    .split('\n')
    .filter((line) => line !== '')
)
for (const line of fs.readFileSync(modulesPath, 'utf8').split('\n')) {
  if (line === '') continue
  const [module, version] = line.split('\t')
  if (required.has(`${module}\t${version}`)) console.log(line)
}
NODE
: >"${OUT}/go/MODULE_VERSIONS.tsv"
while IFS=$'\t' read -r module version dir; do
  [[ -n "${module}" && -n "${version}" && -n "${dir}" && -d "${dir}" ]] || continue
  printf '%s\t%s\n' "${module}" "${version}" >>"${OUT}/go/MODULE_VERSIONS.tsv"
  target="${OUT}/go/$(sanitize "${module}@${version}")"
  copy_license_files "${dir}" "${target}"
  if ! find "${target}" -type f | grep -q .; then
    rmdir "${target}" 2>/dev/null || true
    printf '%s\t%s\t%s\n' "${module}" "${version}" "NO_LICENSE_FILE_FOUND" >>"${OUT}/go/MISSING_LICENSE_FILES.tsv"
  fi
done <"${resolved}"
sort -o "${OUT}/go/MODULE_VERSIONS.tsv" "${OUT}/go/MODULE_VERSIONS.tsv"
popd >/dev/null

npm --prefix "${ROOT}/web" ci --ignore-scripts

node - "${ROOT}" "${OUT}" <<'NODE'
const fs = require('fs')
const path = require('path')

const root = process.argv[2]
const out = process.argv[3]
const nodeModules = path.join(root, 'web', 'node_modules')
const summary = []
const missing = []
// Approved exceptions are reviewed as part of release hygiene: packages that
// ship no license file upstream are listed here with the version resolved by
// web/package-lock.json. Revisit this set whenever the web dependency tree
// moves, before refreshing dist/THIRD_PARTY_LICENSES.
const approved = new Set([
  // Native binary packages ship no license file; the package metadata records
  // the MIT license and the binding is a build-time dependency of vite.
  '@rolldown/binding-linux-x64-gnu@1.4.0',
])
const approvedMatches = []

// Walk the installed tree, including packages npm nests under another
// package's node_modules. Nested copies are distributed with the build too, so
// they need their own license entry; the lockfile pins the nesting, which keeps
// the generated set reproducible.
function packages(dir) {
  if (!fs.existsSync(dir)) return []
  const entries = fs.readdirSync(dir, { withFileTypes: true })
  const found = []
  for (const entry of entries) {
    if (!entry.isDirectory() || entry.name.startsWith('.')) continue
    const full = path.join(dir, entry.name)
    if (entry.name.startsWith('@')) {
      found.push(...packages(full))
      continue
    }
    const manifest = path.join(full, 'package.json')
    if (!fs.existsSync(manifest)) continue
    found.push(full)
    found.push(...packages(path.join(full, 'node_modules')))
  }
  return found
}

function sanitize(value) {
  return value.replace(/[\/:@+]/g, '_')
}

function copyRecursive(src, dest) {
  fs.mkdirSync(path.dirname(dest), { recursive: true })
  fs.copyFileSync(src, dest)
}

const seen = new Set()
for (const dir of packages(nodeModules)) {
  const manifest = JSON.parse(fs.readFileSync(path.join(dir, 'package.json'), 'utf8'))
  if (manifest.private === true) continue
  const name = manifest.name || path.basename(dir)
  const version = manifest.version || 'unknown'
  const key = `${name}@${version}`
  if (seen.has(key)) continue
  seen.add(key)
  const license = typeof manifest.license === 'string' ? manifest.license : JSON.stringify(manifest.license || '')
  const target = path.join(out, 'web', sanitize(`${name}@${version}`))
  summary.push([name, version, license || 'UNKNOWN'].join('\t'))

  let copied = 0
  for (const file of fs.readdirSync(dir)) {
    if (/^(licen[sc]e|copying|notice)/i.test(file)) {
      copyRecursive(path.join(dir, file), path.join(target, file))
      copied++
    }
  }
  if (copied === 0) missing.push([name, version, license || 'UNKNOWN'].join('\t'))
}

fs.writeFileSync(path.join(out, 'web', 'PACKAGE_LICENSES.tsv'), summary.sort().join('\n') + '\n')
const unresolved = []
for (const row of missing.sort()) {
  const [name, version] = row.split('\t')
  const key = `${name}@${version}`
  if (approved.has(key)) {
    approvedMatches.push(row)
  } else {
    unresolved.push(row)
  }
}
// Always write the approved exception list, even when it is empty: the
// registry-free gate in hack/check-license-bundle.py requires the file so an
// empty reviewed set is a recorded decision instead of a missing artifact.
fs.writeFileSync(
  path.join(out, 'web', 'APPROVED_LICENSE_EXCEPTIONS.tsv'),
  approvedMatches.length ? approvedMatches.join('\n') + '\n' : ''
)
if (unresolved.length) {
  fs.writeFileSync(path.join(out, 'web', 'MISSING_LICENSE_FILES.tsv'), unresolved.join('\n') + '\n')
  console.error(`Unapproved missing license files detected: ${unresolved.length}`)
  process.exit(1)
}
NODE

# Normalize bundle file modes: npm package tarballs may carry executable bits
# on license files, and the committed bundle must not depend on those bits.
find "${OUT}" -type f -exec chmod 0644 {} +

cat >"${OUT}/operators/README.md" <<'EOF'
# Operator and service license sources

This directory records externally installed or referenced operator/service
software. Servicer does not vendor these projects into its source tree.

- CloudNativePG: Apache-2.0, https://github.com/cloudnative-pg/cloudnative-pg
- External Secrets Operator: Apache-2.0, https://github.com/external-secrets/external-secrets
- Valkey: BSD-3-Clause, https://github.com/valkey-io/valkey
- YugabyteDB core: Apache-2.0, https://github.com/yugabyte/yugabyte-db
- YugabyteDB Kubernetes Operator: Apache-2.0, https://github.com/yugabyte/yugabyte-k8s-operator
- YugabyteDB Anywhere / Yugaware: separate installed software terms, https://www.yugabyte.com/legal/
- PostgreSQL: PostgreSQL License, https://www.postgresql.org/about/licence/
- NATS: Apache-2.0, https://github.com/nats-io/nats-server
- KubeVirt: Apache-2.0, https://github.com/kubevirt/kubevirt
- K8ssandra: Apache-2.0, https://github.com/k8ssandra/k8ssandra-operator
- Apache Cassandra: Apache-2.0, https://github.com/apache/cassandra
- Argo CD: Apache-2.0, https://github.com/argoproj/argo-cd
EOF

echo "Wrote ${OUT}"
