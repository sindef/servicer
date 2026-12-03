#!/usr/bin/env bash
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
OUT="${ROOT}/dist/THIRD_PARTY_LICENSES"
GO_VERSIONS="${OUT}/go/MODULE_VERSIONS.tsv"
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
      rel="${file#"${source_dir}"/}"
      mkdir -p "${target_dir}/$(dirname "${rel}")"
      cp "${file}" "${target_dir}/${rel}"
    done
}

rm -rf "${OUT}"
mkdir -p "${OUT}/go" "${OUT}/web" "${OUT}/operators"

cp "${ROOT}/LICENSE" "${OUT}/SERVICER-LICENSE"
cp "${ROOT}/THIRD_PARTY_NOTICES.md" "${OUT}/THIRD_PARTY_NOTICES.md"

pushd "${ROOT}" >/dev/null
# The committed module/version list is derived from go.mod, not from
# `go list -m all`. `all` resolves the whole module graph, including module
# versions that minimal version selection discards, so it needs registry access
# even when every selected module is already unpacked in the module cache.
# go.mod already records the selected version of every module the build uses,
# which is also what hack/check-license-bundle.py compares against.
node - "${ROOT}/go.mod" "${GO_VERSIONS}" <<'NODE'
const fs = require('fs')

const [gomod, out] = process.argv.slice(2)
const modules = new Map()
let inBlock = false

for (const raw of fs.readFileSync(gomod, 'utf8').split('\n')) {
  const line = raw.replace(/\/\/.*$/, '').trim()
  if (line === '') continue
  if (/^require\s*\($/.test(line)) {
    inBlock = true
    continue
  }
  if (inBlock && line === ')') {
    inBlock = false
    continue
  }
  if (inBlock) {
    const fields = line.split(/\s+/)
    if (fields.length === 2) modules.set(fields[0], fields[1])
    continue
  }
  const single = /^require\s+(\S+)\s+(\S+)$/.exec(line)
  if (single !== null) modules.set(single[1], single[2])
}

const rows = [...modules.entries()].sort(([a], [b]) => (a < b ? -1 : a > b ? 1 : 0))
fs.writeFileSync(out, rows.map(([name, version]) => `${name}\t${version}`).join('\n') + '\n')
NODE

while IFS=$'\t' read -r module version; do
  [[ -n "${module}" && -n "${version}" ]] || continue
  dir="$(go list -m -f '{{.Dir}}' "${module}@${version}")"
  if [[ -z "${dir}" || ! -d "${dir}" ]]; then
    echo "error: no module directory for ${module}@${version}; run this script where the Go module graph is reachable" >&2
    exit 1
  fi
  target="${OUT}/go/$(sanitize "${module}@${version}")"
  copy_license_files "${dir}" "${target}"
  if ! find "${target}" -type f | grep -q .; then
    rmdir "${target}" 2>/dev/null || true
    printf '%s\t%s\t%s\n' "${module}" "${version}" "NO_LICENSE_FILE_FOUND" >>"${OUT}/go/MISSING_LICENSE_FILES.tsv"
  fi
done <"${GO_VERSIONS}"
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
  '@rolldown/binding-linux-x64-gnu@1.2.15'
])
const approvedMatches = []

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
    if (fs.existsSync(manifest)) found.push(full)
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

for (const dir of packages(nodeModules)) {
  const manifest = JSON.parse(fs.readFileSync(path.join(dir, 'package.json'), 'utf8'))
  if (manifest.private === true) continue
  const name = manifest.name || path.basename(dir)
  const version = manifest.version || 'unknown'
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
if (approvedMatches.length) {
  fs.writeFileSync(path.join(out, 'web', 'APPROVED_LICENSE_EXCEPTIONS.tsv'), approvedMatches.join('\n') + '\n')
}
if (unresolved.length) {
  fs.writeFileSync(path.join(out, 'web', 'MISSING_LICENSE_FILES.tsv'), unresolved.join('\n') + '\n')
  console.error(`Unapproved missing license files detected: ${unresolved.length}`)
  process.exit(1)
}
NODE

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
