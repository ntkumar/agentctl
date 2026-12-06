#!/usr/bin/env bash
# End-to-end smoke test of the built binary: starts the daemon, checks that auth
# is enforced and that a platform agent can report in and show up in the state.
# Works on Linux, macOS and Windows (Git Bash). Used by CI; run it locally with:
#   scripts/smoke.sh
set -euo pipefail

PORT="${SMOKE_PORT:-7799}"
BASE="http://127.0.0.1:$PORT"
WORK="$(mktemp -d)"
EXE="$WORK/agentctl-smoke"
[ "${RUNNER_OS:-}" = Windows ] && EXE="$EXE.exe"

go build -o "$EXE" .
export XDG_CONFIG_HOME="$WORK/cfg" # keep the test's token away from the real one

"$EXE" serve -addr "127.0.0.1:$PORT" >"$WORK/daemon.log" 2>&1 &
PID=$!
cleanup() { kill "$PID" 2>/dev/null || true; rm -rf "$WORK" 2>/dev/null || true; }
trap cleanup EXIT

fail() { echo "SMOKE FAIL: $*" >&2; echo "--- daemon log"; cat "$WORK/daemon.log" >&2 || true; exit 1; }

for _ in $(seq 1 40); do curl -fsS "$BASE/healthz" >/dev/null 2>&1 && break; sleep 0.25; done
curl -fsS "$BASE/healthz" >/dev/null || fail "daemon did not start"

URL="$("$EXE" url -addr "127.0.0.1:$PORT")"
TOKEN="${URL##*token=}"
[ "${#TOKEN}" -ge 32 ] || fail "no token in url output: $URL"

code="$(curl -s -o /dev/null -w '%{http_code}' "$BASE/api/v1/state")"
[ "$code" = 401 ] || fail "unauthenticated /api/v1/state returned $code, want 401"
code="$(curl -s -o /dev/null -w '%{http_code}' -H 'Host: evil.example' "$BASE/healthz")"
[ "$code" = 403 ] || fail "foreign Host header returned $code, want 403"

curl -fsS -o /dev/null -X POST "$BASE/api/v1/report" \
  -H "Authorization: Bearer $TOKEN" -H 'Content-Type: application/json' \
  -d '{"id":"smoke-1","name":"Smoke test agent","status":"active","model":"claude-haiku-4-5","usage":{"input_tokens":1000,"output_tokens":100}}' \
  || fail "report was rejected"

for _ in $(seq 1 40); do
  state="$(curl -fsS -H "Authorization: Bearer $TOKEN" "$BASE/api/v1/state" 2>/dev/null || true)"
  case "$state" in *'"r:smoke-1"'*) break ;; esac
  sleep 0.5
done
case "$state" in *'"r:smoke-1"'*) ;; *) fail "reported agent never appeared in state: $state" ;; esac

curl -fsS "$BASE/" | grep -qi "agentctl" || fail "dashboard page not served"
echo "SMOKE OK on ${RUNNER_OS:-$(uname -s)}"
