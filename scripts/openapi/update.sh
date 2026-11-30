#!/bin/sh -eu

# DMTF Redfish-Publications release 2026.2.
DMTF_COMMIT="4f81814e399213c9055863ddaff42791c6b3706a"
DMTF_URL="https://raw.githubusercontent.com/DMTF/Redfish-Publications/${DMTF_COMMIT}/openapi"

GO="${GO:-go}"

export LC_ALL=C

usage() {
  echo "usage: update.sh [update|checksums]" >&2
  exit 1
}

# fetch downloads the schema file $1 into the schema directory.
fetch() {
  curl --fail --silent --show-error --location \
    --proto '=https' --proto-redir '=https' --retry 3 \
    --output "${schemas}/$1" "${DMTF_URL}/$1"
}

# bundle resolves all references of the schema file $1 into $2.
bundle() {
  # Redocly downloads remote references without a checksum.
  if grep -nE "[\"']?\\\$ref[\"']?:.*://" "${schemas}"/*.yaml; then
    echo "ERROR: remote reference in schema" >&2
    exit 1
  fi

  # Redocly runs code from a config file in the current directory.
  (
    cd "${tmp}/home"
    unset REDOCLY_AUTHORIZATION
    HOME="${tmp}/home" "${tmp}/npm/node_modules/.bin/openapi" bundle --output "${schemas}/$2" "${schemas}/$1"
  )
}

update() {
  files=$(awk '{ print $2 }' "${manifest}")
  for file in ${files}; do
    fetch "${file}"
  done

  (cd "${schemas}" && sha256sum --check --strict --quiet "${manifest}")

  # Keep the file names. Redocly uses them to name components.
  sed -i 's|http://redfish\.dmtf\.org/schemas/v1/||g' "${schemas}"/*.yaml

  "${GO}" run ./cmd/redfish-openapi-filter "${schemas}/openapi.yaml" "${schemas}/openapi.filtered.yaml"
  rm "${schemas}/openapi.yaml"

  cp "${scripts}/package.json" "${scripts}/package-lock.json" "${tmp}/npm/"
  (cd "${tmp}/npm" && npm ci --ignore-scripts --include=dev --no-audit --no-fund)

  bundle openapi.filtered.yaml openapi.bundled.yaml
  "${GO}" run ./cmd/redfish-openapi-apply-annotations components "${schemas}/openapi.bundled.yaml" "${schemas}/openapi.patched-components.yaml"
  bundle openapi.patched-components.yaml openapi.bundled2.yaml
  "${GO}" run ./cmd/redfish-openapi-apply-annotations paths "${schemas}/openapi.bundled2.yaml" "${schemas}/openapi.patched-paths.yaml"

  install -m 0644 "${schemas}/openapi.patched-paths.yaml" internal/api/openapi.patched-paths.yaml
}

# checksums trusts the downloaded files. Only use it for an intended change.
checksums() {
  fetch openapi.yaml
  "${GO}" run ./cmd/redfish-openapi-filter "${schemas}/openapi.yaml" "${tmp}/filtered.yaml"

  # The annotations command adds a reference to the settings schema.
  sources="${tmp}/filtered.yaml cmd/redfish-openapi-apply-annotations/main.go"
  while [ -n "${sources}" ]; do
    # shellcheck disable=SC2086
    grep -ohE '[A-Za-z0-9_.-]+\.yaml#/' ${sources} > "${tmp}/refs" || [ $? -eq 1 ]
    names=$(sed 's|#/$||' "${tmp}/refs" | sort -u)

    sources=""
    for name in ${names}; do
      if [ -e "${schemas}/${name}" ]; then
        continue
      fi

      fetch "${name}"
      sources="${sources} ${schemas}/${name}"
    done
  done

  (cd "${schemas}" && sha256sum -- *.yaml) > "${tmp}/SHA256SUMS"
  install -m 0644 "${tmp}/SHA256SUMS" "${manifest}"
}

[ $# -eq 1 ] || usage

cd "$(dirname "$0")/../.."
scripts="${PWD}/scripts/openapi"
manifest="${scripts}/SHA256SUMS"

tmp=$(mktemp -d)
trap 'rm -rf "${tmp}"' EXIT
schemas="${tmp}/schemas"
mkdir "${schemas}" "${tmp}/npm" "${tmp}/home"

case "$1" in
  update) update ;;
  checksums) checksums ;;
  *) usage ;;
esac
