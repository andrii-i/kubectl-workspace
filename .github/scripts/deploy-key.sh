# shellcheck shell=bash
# Sourced by the scripts that push over SSH with a deploy key.

# use_deploy_key NAME makes git use the private key in the variable NAME and no other, and
# trust for github.com only the host key that GitHub publishes at https://api.github.com/meta.
use_deploy_key() {
  local name=$1
  if [ -z "${!name:-}" ]; then
    echo "::error::The $name secret is not set"
    exit 1
  fi
  deploy_key_dir=$(mktemp -d "$RUNNER_TEMP/deploy-key.XXXXXX")
  trap 'rm -rf "$deploy_key_dir"' EXIT
  (umask 077 && printf '%s\n' "${!name}" > "$deploy_key_dir/key")
  echo 'github.com ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIOMqqnkVzrm0SdG6UOoqKLsabgH5C9okWi0dh2l9GKJl' \
    > "$deploy_key_dir/known_hosts"
  export GIT_SSH_COMMAND="ssh -i $deploy_key_dir/key -o IdentitiesOnly=yes -o StrictHostKeyChecking=yes \
-o UserKnownHostsFile=$deploy_key_dir/known_hosts -o GlobalKnownHostsFile=/dev/null -F /dev/null"
}
