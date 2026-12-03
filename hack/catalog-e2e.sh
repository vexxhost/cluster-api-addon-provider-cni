#!/usr/bin/env bash
# Copyright 2026 VEXXHOST, Inc.
# SPDX-License-Identifier: Apache-2.0
#
# Runs the catalog e2e spec once for every catalog minor that differs from
# the catalog at the given git ref: it installs the minor on the newest
# Kubernetes version it supports and upgrades to it from the previous minor.
set -euo pipefail

base_ref="${1:?usage: hack/catalog-e2e.sh <git ref to compare with>}"
artifacts="${ARTIFACTS:-$(pwd)/_artifacts}"
base_dir="$(mktemp -d)"
trap 'rm -rf "$base_dir"' EXIT

for f in $(git ls-tree --name-only "$base_ref" catalog/ | grep '\.yaml$'); do
  git show "${base_ref}:${f}" > "${base_dir}/$(basename "$f")"
done

minors="$(go run ./hack/catalog-sync -mode changed -base-dir "$base_dir" -catalog-dir catalog)"
echo "Changed minors: ${minors}"

python3 -c 'import json, sys; [print(m["cni"], m["minor"]) for m in json.loads(sys.argv[1])]' "$minors" |
  while read -r cni minor; do
    echo "Running the catalog e2e spec for ${cni} ${minor}"
    E2E_CATALOG_CNI="$cni" E2E_CATALOG_MINOR="$minor" \
      make test-e2e GINKGO_FOCUS='\[Catalog\]' ARTIFACTS="${artifacts}/catalog-${cni}-${minor}" < /dev/null
  done
