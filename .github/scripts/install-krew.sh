#!/usr/bin/env bash
# Installs krew, kubectl's plugin manager, on a Linux amd64 runner as kubectl-krew on
# PATH, at the pinned version and checksum.
set -euo pipefail

version=v0.5.0
sha256=5d5a221fffdf331d1c5c68d9917530ecd102e0def5b5a6d62eeed1c404efb28a

cd "$RUNNER_TEMP"
curl -fsSLO "https://github.com/kubernetes-sigs/krew/releases/download/$version/krew-linux_amd64.tar.gz"
echo "$sha256  krew-linux_amd64.tar.gz" | sha256sum --check
tar -xzf krew-linux_amd64.tar.gz
sudo mv krew-linux_amd64 /usr/local/bin/kubectl-krew
