#!/usr/bin/env bash
# Commits a krew manifest to the index repository as plugins/workspace.yaml and pushes
# it. An index that holds the manifest already, or the manifest of a later version, is
# left alone, so a run can be repeated at any time.
#
# usage: push-krew-manifest.sh MANIFEST
# environment: KREW_INDEX_URL, KREW_INDEX_DEPLOY_KEY (a private key that can push
# there), VERSION (the manifest's version), RUNNER_TEMP (an empty scratch directory)
set -euo pipefail

if [ -z "${KREW_INDEX_DEPLOY_KEY:-}" ]; then
  echo "::error::The KREW_INDEX_DEPLOY_KEY secret is not set"
  exit 1
fi
key="$RUNNER_TEMP/krew-index-key"
trap 'rm -f "$key"' EXIT
(umask 077 && printf '%s\n' "$KREW_INDEX_DEPLOY_KEY" > "$key")
export GIT_SSH_COMMAND="ssh -i $key -o IdentitiesOnly=yes -o StrictHostKeyChecking=accept-new -F /dev/null"

index="$RUNNER_TEMP/krew-index"
git clone --quiet --depth 1 "$KREW_INDEX_URL" "$index"
mkdir -p "$index/plugins"
# A job that runs again after a later release would otherwise move the index back. Only
# final versions are compared: sort -V puts a pre-release after its release.
final='^v[0-9]+\.[0-9]+\.[0-9]+$'
held=$(sed -n 's/^  version: //p' "$index/plugins/workspace.yaml" 2>/dev/null || true)
if [[ "$held" =~ $final && "$VERSION" =~ $final && "$held" != "$VERSION" ]] &&
  [ "$(printf '%s\n' "$held" "$VERSION" | sort -V | tail -n 1)" = "$held" ]; then
  echo "The index holds $held, a later version than $VERSION, and stays as it is"
  exit 0
fi
cp "$1" "$index/plugins/workspace.yaml"
git -C "$index" add plugins/workspace.yaml
if git -C "$index" diff --cached --quiet; then
  exit 0
fi
git -C "$index" -c user.name="github-actions[bot]" \
  -c user.email="41898282+github-actions[bot]@users.noreply.github.com" \
  commit --quiet -m "workspace $VERSION"
git -C "$index" push --quiet origin HEAD
