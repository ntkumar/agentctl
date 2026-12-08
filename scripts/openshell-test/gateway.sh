#!/usr/bin/env bash
# Runs the OpenShell gateway as a container, for distributions that OpenShell's
# installer does not support. The container gets the Docker socket, which gives
# it root-equivalent control of this machine: use it for testing only.
#
#   ./gateway.sh start|stop
#
# GATEWAY_DIR (default ~/openshell) must already hold gateway.toml and the
# gateway's state/ directory. Both are mounted at the same path inside.
set -euo pipefail
name=agentctl-test-gateway
image=quay.io/ai-openshell/gateway@sha256:bd9d96fe8c9dd178028e74a99f9212fc00098123bae238a25d340ad9426b646e # 0.1.11
dir=${GATEWAY_DIR:-$HOME/openshell}
health=${GATEWAY_HEALTH:-http://127.0.0.1:17671/healthz}

case ${1:-} in
start)
  for need in "$dir/gateway.toml" "$dir/state"; do
    [ -e "$need" ] || { echo "missing $need (see README.md)" >&2; exit 1; }
  done
  docker run -d --name "$name" --label agentctl-test=1 --network host \
    --user "$(id -u):$(id -g)" --group-add "$(stat -c %g /var/run/docker.sock)" \
    -e HOME="$dir/state" -e XDG_DATA_HOME="$dir/state" -e XDG_STATE_HOME="$dir/state" \
    -e OPENSHELL_DB_URL="sqlite:$dir/state/gateway.db?mode=rwc" \
    -v /var/run/docker.sock:/var/run/docker.sock \
    -v "$dir/state:$dir/state" -v "$dir/gateway.toml:$dir/gateway.toml:ro" \
    "$image" --config "$dir/gateway.toml" >/dev/null
  curl -sf --retry 30 --retry-connrefused --retry-delay 1 --max-time 90 -o /dev/null "$health"
  echo "gateway running as $name"
  ;;
stop)
  docker rm -f "$name"
  ;;
*)
  echo "usage: $0 start|stop" >&2
  exit 2
  ;;
esac
