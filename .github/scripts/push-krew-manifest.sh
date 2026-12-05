#!/usr/bin/env bash
# Commits a krew manifest to the index repository as plugins/workspace.yaml and pushes
# it. A manifest the index already holds is left alone, so a run can be repeated.
#
# usage: push-krew-manifest.sh MANIFEST
# environment: KREW_INDEX_URL, KREW_INDEX_DEPLOY_KEY (a private key that can push
# there), VERSION (for the commit message), RUNNER_TEMP (an empty scratch directory)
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
cp "$1" "$index/plugins/workspace.yaml"
git -C "$index" add plugins/workspace.yaml
if git -C "$index" diff --cached --quiet; then
  exit 0
fi
git -C "$index" -c user.name="github-actions[bot]" \
  -c user.email="41898282+github-actions[bot]@users.noreply.github.com" \
  commit --quiet -m "workspace $VERSION"
git -C "$index" push --quiet origin HEAD
