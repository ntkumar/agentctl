#!/usr/bin/env bash
# Creates two OpenShell sandboxes that make allowed and denied requests, then
# prints the agentctl config to watch them with. Needs a working gateway.
#
#   OPENSHELL            the CLI to use (default: openshell on PATH)
#   AGENTCTL_NAMESPACE   the Docker driver's sandbox_label (default: default)
set -euo pipefail
D=$(cd "$(dirname "$0")" && pwd)
cli=$(command -v "${OPENSHELL:-openshell}") || { echo "openshell CLI not found; set OPENSHELL" >&2; exit 1; }
case $cli in /*) ;; *) cli=$PWD/$cli ;; esac

# The stand-in agent: an allowed GET, a denied POST and a blocked name, every 30 s.
agent='while :; do
  for m in GET POST; do
    exec 3<>/dev/tcp/example.com/80 && { printf "%s / HTTP/1.1\r\nHost: example.com\r\nContent-Length: 0\r\nConnection: close\r\n\r\n" $m >&3; timeout 10 cat <&3 >/dev/null; exec 3>&-; }
  done
  (echo >/dev/tcp/blocked.example.net/443) 2>/dev/null
  sleep 30
done'

for name in agentctl-test-alpha agentctl-test-beta; do
  "$cli" sandbox create --name "$name" --label purpose=agentctl-test --policy "$D/policy.yaml" \
    --detach --no-tty --no-auto-providers --timeout 180 -o json \
    -- bash -c 'exec -a sandbox-test-agent bash -c "$1"' _ "$agent" >/dev/null
  echo "created $name"
done
"$cli" sandbox list

# A service does not see this shell's variables, so pass on those the CLI uses.
env=""
for var in XDG_CONFIG_HOME XDG_STATE_HOME OPENSHELL_GATEWAY OPENSHELL_WORKSPACE; do
  if [ -n "${!var:-}" ]; then env="$env${env:+, }\"$var\": \"${!var}\""; fi
done
cat <<CONFIG

Add these keys to your agentctl config (~/.config/agentctl/config.json), then restart agentctl:

{
  "agent_rules": [{ "name": "Sandbox test agent", "programs": ["sandbox-test-agent"] }],
  "openshell": {
    "cli": "$cli",
    "env": {${env:+ $env }},
    "namespace": "${AGENTCTL_NAMESPACE:-default}"
  }
}

Remove the sandboxes afterwards with $D/down.sh
CONFIG
