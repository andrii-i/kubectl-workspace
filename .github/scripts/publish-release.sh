#!/usr/bin/env bash
# Publishes a release from what the run built: pushes the tag for the built commit with a
# deploy key, creates the release with the archives in DIST, and checks that the published
# release holds those files. An incomplete DIST or a tag that already sits on another commit
# stops it, and a run that already published can be repeated.
#
# environment: VERSION, DIST (the run's dist artifact), REPOSITORY_URL, RELEASE_TAG_KEY (a
# private key that can push there), GH_TOKEN, GH_REPO, GITHUB_SHA, GITHUB_WORKSPACE (a
# checkout of that commit), RUNNER_TEMP (an empty scratch directory)
set -euo pipefail

# shellcheck source=deploy-key.sh
source "$(dirname "$0")/deploy-key.sh"
use_deploy_key RELEASE_TAG_KEY

# The tag cannot be taken back, so what the release needs is checked before the tag goes out.
checksums() {
  if sha256sum --version > /dev/null 2>&1; then sha256sum "$@"; else shasum -a 256 "$@"; fi
}
if ! (cd "$DIST" && checksums --check checksums.txt > /dev/null) || [ ! -s "$DIST/CHANGELOG.md" ]; then
  echo "::error::$DIST lacks the release notes or an archive that checksums.txt names"
  exit 1
fi

tagged=$(git ls-remote --tags "$REPOSITORY_URL" "refs/tags/$VERSION" | cut -f1)
if [ -z "$tagged" ]; then
  git -C "$GITHUB_WORKSPACE" push --quiet "$REPOSITORY_URL" "$GITHUB_SHA:refs/tags/$VERSION"
elif [ "$tagged" != "$GITHUB_SHA" ]; then
  echo "::error::The tag $VERSION is on $tagged, and this run built $GITHUB_SHA"
  exit 1
fi

# A draft is what an attempt that failed between its uploads left, or someone's by hand.
is_draft=$(gh release view "$VERSION" --json isDraft --jq .isDraft 2>/dev/null || echo none)
if [ "$is_draft" = true ]; then
  gh release delete "$VERSION" --yes
fi
if [ "$is_draft" = false ]; then
  echo "The release $VERSION is published already"
else
  flags=(--verify-tag --title "$VERSION" --notes-file "$DIST/CHANGELOG.md")
  if [[ "$VERSION" == *-* ]]; then
    flags+=(--prerelease)
  fi
  gh release create "$VERSION" "${flags[@]}" "$DIST"/*.tar.gz "$DIST"/*.zip "$DIST/checksums.txt"
fi

# Write access is enough to change a draft's files and to publish another release on a tag
# that exists, so the files the release holds are compared with the built ones.
built=$({ cat "$DIST/checksums.txt" && cd "$DIST" && checksums checksums.txt; } |
  sed 's/^/sha256:/' | sort)
published=$(gh api "repos/$GH_REPO/releases/tags/$VERSION" \
  --jq '.assets[] | "\(.digest)  \(.name)"' | sort)
if [ "$published" != "$built" ]; then
  echo "::error::The release $VERSION holds other files than this run built"
  echo "Built (<) and published (>):"
  diff <(echo "$built") <(echo "$published") || true
  exit 1
fi
