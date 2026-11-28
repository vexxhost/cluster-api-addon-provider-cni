#!/usr/bin/env bash
# Copyright 2026 VEXXHOST, Inc.
# SPDX-License-Identifier: Apache-2.0
#
# Opens or updates the catalog-sync pull requests: one with the latest patch
# releases, which merges by itself once its checks pass, and one adding new
# minor versions for review.
#
# GITHUB_REPOSITORY is owner/repo. The token in GH_TOKEN_FILE needs contents
# and pull requests write access to it, and must not be the GitHub Actions
# token: pull requests opened with that token don't run workflows.
set -euo pipefail

repo="${GITHUB_REPOSITORY:?set GITHUB_REPOSITORY to owner/repo}"
token="$(cat "${GH_TOKEN_FILE:?set GH_TOKEN_FILE to a file with a GitHub token}")"
api_url="https://api.github.com"
work="$(mktemp -d)"
trap 'rm -rf "$work"' EXIT

api() {
  curl -fsS -H "Authorization: Bearer ${token}" -H "Accept: application/vnd.github+json" \
    -H "X-GitHub-Api-Version: 2022-11-28" "$@"
}
json() { python3 -c "import json,sys; print(json.load(sys.stdin)$1)"; }
authorized_git() {
  git -c "http.https://github.com/.extraheader=AUTHORIZATION: basic $(printf 'x-access-token:%s' "$token" | base64 -w0)" "$@"
}

# Commit as the GitHub App's bot user, which the DCO check accepts.
app_slug="$(api "${api_url}/repos/${repo}/installation" 2>/dev/null | json "['app_slug']" 2>/dev/null || true)"
if [ -n "$app_slug" ]; then
  bot="${app_slug}[bot]"
  bot_id="$(curl -fsS "${api_url}/users/${bot}" | json "['id']")"
  git config user.name "$bot"
  git config user.email "${bot_id}+${bot}@users.noreply.github.com"
fi

git fetch -q "https://github.com/${repo}.git" main

for mode in patch minor; do
  branch="catalog-sync/${mode}"
  if [ "$mode" = patch ]; then
    title="Update the catalog to the latest CNI patch releases"
    label="catalog/patch"
    note="The catalog workflow installs every updated minor and upgrades to it from the previous minor. This pull request merges once the checks pass."
  else
    title="Add new CNI minor versions to the catalog"
    label="catalog/minor"
    note="Each new minor copies the Kubernetes range of the previous one. Check it against the linked compatibility page and fix it before merging. The catalog workflow installs every new minor on the newest Kubernetes version in its range and upgrades to it from the previous minor."
  fi

  git checkout -q -B "$branch" FETCH_HEAD
  go run ./hack/catalog-sync -mode "$mode" -summary-file "${work}/changes.md"
  if git diff --quiet -- catalog; then
    echo "No ${mode} updates."
    continue
  fi
  git add catalog
  git commit -q -s -m "$title"
  authorized_git push -q --force "https://github.com/${repo}.git" "HEAD:refs/heads/${branch}"

  {
    echo "\`hack/catalog-sync -mode ${mode}\` found these upstream releases:"
    echo
    cat "${work}/changes.md"
    echo
    echo "$note"
  } > "${work}/body.md"

  owner="${repo%%/*}"
  existing="$(api "${api_url}/repos/${repo}/pulls?state=open&head=${owner}:${branch}" |
    python3 -c 'import json, sys; prs = json.load(sys.stdin); print(prs[0]["number"] if prs else "")')"
  payload="$(TITLE="$title" BRANCH="$branch" BODY_FILE="${work}/body.md" python3 -c '
import json, os
print(json.dumps({"title": os.environ["TITLE"], "head": os.environ["BRANCH"], "base": "main",
                  "body": open(os.environ["BODY_FILE"]).read()}))')"
  if [ -n "$existing" ]; then
    number="$existing"
    api -X PATCH "${api_url}/repos/${repo}/pulls/${number}" -d "$payload" > "${work}/pr.json"
    echo "Updated pull request #${number} for ${mode} updates."
  else
    api -X POST "${api_url}/repos/${repo}/pulls" -d "$payload" > "${work}/pr.json"
    number="$(json "['number']" < "${work}/pr.json")"
    api -X POST "${api_url}/repos/${repo}/issues/${number}/labels" -d "{\"labels\": [\"${label}\"]}" > /dev/null
    echo "Opened pull request #${number} for ${mode} updates."
  fi

  if [ "$mode" = patch ]; then
    node_id="$(json "['node_id']" < "${work}/pr.json")"
    query="$(NODE_ID="$node_id" python3 -c '
import json, os
print(json.dumps({"query": "mutation($id: ID!) { enablePullRequestAutoMerge(input: {pullRequestId: $id, mergeMethod: SQUASH}) { clientMutationId } }",
                  "variables": {"id": os.environ["NODE_ID"]}}))')"
    # GraphQL reports errors with HTTP 200. Auto-merge can't be enabled when
    # the branch requires no checks; the pull request then waits for a person.
    errors="$(api -X POST "${api_url}/graphql" -d "$query" |
      python3 -c 'import json, sys; print("; ".join(e["message"] for e in json.load(sys.stdin).get("errors", [])))')"
    if [ -n "$errors" ]; then
      echo "Could not enable auto-merge on pull request #${number}: ${errors}"
    else
      echo "Enabled auto-merge on pull request #${number}."
    fi
  fi
done
