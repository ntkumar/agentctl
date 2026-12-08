#!/usr/bin/env bash
# Deletes the sandboxes that up.sh created, and nothing else.
#   OPENSHELL   the CLI to use (default: openshell on PATH)
set -uo pipefail
cli=${OPENSHELL:-openshell}
status=0
for name in agentctl-test-alpha agentctl-test-beta; do
  "$cli" sandbox delete "$name" || status=1
done
echo "Deletion can finish in the background. Sandboxes now:"
"$cli" sandbox list || status=1
exit $status
