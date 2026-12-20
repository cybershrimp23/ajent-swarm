#!/usr/bin/env bash
# E2E recovery: with the binaries e2e.sh built, launch a session through the
# real service, kill the service and its children the way a machine crash does,
# restart the service and drive the rebuild through the API: the auth probe
# gates on the pending record, resume relaunches the session under its own id,
# and the gate opens once the record settles.
set -euo pipefail

cd "$(dirname "$0")/.."
ROOT=$PWD

PORT=${SWARM_RECOVERY_PORT:-8383}
PROVIDER_PORT=${FAKE_PROVIDER_PORT:-8392}
URL="http://127.0.0.1:$PORT"
PASSWORD=${SWARM_PASSWORD:-recovery-secret}
USER_NAME=$(id -un)

command -v curl >/dev/null || { echo "curl is required" >&2; exit 1; }
[ -x bin/e2e-swarm ] && [ -x bin/e2e-ajent ] || {
  echo "bin/e2e-swarm and bin/e2e-ajent are required, run scripts/e2e.sh first" >&2
  exit 1
}

cleanup() {
  trap - EXIT INT TERM
  [ -n "${SWARM_PID:-}" ] && kill "$SWARM_PID" 2>/dev/null || true
  [ -n "${PROVIDER_PID:-}" ] && kill "$PROVIDER_PID" 2>/dev/null || true
  pkill -KILL -f "$ROOT/bin/e2e-ajent" 2>/dev/null || true
  wait 2>/dev/null || true
  rm -rf "${HOME_DIR:-}" "${WORKSPACE:-}"
}
trap cleanup EXIT INT TERM

HOME_DIR=$(mktemp -d /tmp/swarm-recovery-home.XXXXXX)
WORKSPACE=$(mktemp -d /tmp/swarm-recovery-ws.XXXXXX)
cat > "$HOME_DIR/models.json" <<EOF
{
  "version": 1,
  "providers": {
    "fake": {
      "api": "openai-completions",
      "baseUrl": "http://127.0.0.1:$PROVIDER_PORT/v1",
      "apiKey": "dummy",
      "models": [{"id": "fake-model", "contextWindow": 8192}]
    }
  }
}
EOF
echo '{"control":{"enabled":true}}' > "$HOME_DIR/config.json"

echo "==> starting fake provider"
FAKE_PROVIDER_PORT=$PROVIDER_PORT node scripts/fake-provider.mjs &
PROVIDER_PID=$!

start_swarm() {
  # --kill-children-on-shutdown only acts on a clean stop, the crash below
  # skips it on purpose; the cleanup trap still reaps through it
  AJENT_HOME="$HOME_DIR" AJENT_SWARM_PASSWORD="$PASSWORD" \
    bin/e2e-swarm --port "$PORT" --host 127.0.0.1 --password \
    --kill-children-on-shutdown --ajent-bin "$ROOT/bin/e2e-ajent" </dev/null &
  SWARM_PID=$!
  for _ in $(seq 1 100); do
    code=$(curl -s -o /dev/null -w '%{http_code}' "$URL/api/me" 2>/dev/null || true)
    { [ "$code" = "401" ] || [ "$code" = "200" ]; } && return
    sleep 0.2
  done
  echo "swarm never answered on $URL" >&2
  exit 1
}

# api METHOD PATH [BODY] prints the response body, the status lands in STATUS
api() {
  local method=$1 path=$2 body=${3:-}
  if [ -n "$body" ]; then
    STATUS=$(curl -s -o /tmp/swarm-recovery-body -w '%{http_code}' -b "$JAR" -c "$JAR" \
      -X "$method" -H 'Content-Type: application/json' --data "$body" "$URL$path")
  else
    STATUS=$(curl -s -o /tmp/swarm-recovery-body -w '%{http_code}' -b "$JAR" -c "$JAR" \
      -X "$method" "$URL$path")
  fi
  cat /tmp/swarm-recovery-body
}

# field reads one dotted path out of the last body through python3
field() {
  python3 - "$1" <<'EOF'
import json, sys
body = open('/tmp/swarm-recovery-body').read()
value = json.loads(body) if body.strip() else {}
for part in sys.argv[1].split('.'):
    if isinstance(value, list):
        value = value[int(part)]
    else:
        value = value.get(part) if isinstance(value, dict) else None
    if value is None:
        break
print('' if value is None else value)
EOF
}

echo "==> first service run: launch a session"
start_swarm
JAR=$(mktemp /tmp/swarm-recovery-jar.XXXXXX)
api POST /api/auth/bootstrap "{\"password\":\"$PASSWORD\"}" >/dev/null
api POST /api/auth/login "{\"username\":\"$USER_NAME\",\"password\":\"$PASSWORD\"}" >/dev/null
api POST /api/sessions "{\"workspace\":\"$WORKSPACE\",\"model\":\"fake/fake-model\"}" >/dev/null
[ "$STATUS" = "200" ] || { echo "launch answered $STATUS" >&2; exit 1; }
SESSION_ID=$(field sessionId)
[ -n "$SESSION_ID" ] || { echo "launch named no session" >&2; exit 1; }
for _ in $(seq 1 150); do
  api GET /api/sessions >/dev/null
  python3 - "$SESSION_ID" <<'EOF' && break
import json, sys
rows = json.load(open('/tmp/swarm-recovery-body'))
sys.exit(0 if any(r.get('sessionId') == sys.argv[1] and r.get('state') == 'online' for r in rows) else 1)
EOF
  sleep 0.2
done
echo "    session $SESSION_ID online"

echo "==> crash: SIGKILL the service and its children, no clean shutdown"
kill -KILL "$SWARM_PID"
pkill -KILL -f "$ROOT/bin/e2e-ajent" || true
sleep 0.5
SWARM_PID=""

echo "==> second service run: the loss gates the shell"
start_swarm
api POST /api/auth/login "{\"username\":\"$USER_NAME\",\"password\":\"$PASSWORD\"}" >/dev/null
api GET /api/me >/dev/null
[ "$(field recovery)" = "pending" ] || { echo "expected a pending recovery, got '$(field recovery)'" >&2; exit 1; }
api GET /api/recovery >/dev/null
[ "$(field state)" = "pending" ] || { echo "record is not pending" >&2; exit 1; }
[ "$(field entries.0.sessionId)" = "$SESSION_ID" ] || { echo "the lost session is not in the record" >&2; exit 1; }
[ "$(field entries.0.resumable)" = "True" ] || { echo "the session should be resumable" >&2; exit 1; }
echo "    record pending for $SESSION_ID, resumable"

echo "==> resume through the API"
api POST /api/recovery/resume '{}' >/dev/null
[ "$STATUS" = "202" ] || { echo "resume answered $STATUS" >&2; exit 1; }
for _ in $(seq 1 150); do
  api GET /api/recovery >/dev/null
  [ "$(field state)" = "resumed" ] && break
  sleep 0.2
done
[ "$(field state)" = "resumed" ] || { echo "recovery never settled: $(cat /tmp/swarm-recovery-body)" >&2; exit 1; }
[ "$(field entries.0.status)" = "resumed" ] || { echo "entry is $(field entries.0.status), not resumed" >&2; exit 1; }
for _ in $(seq 1 150); do
  api GET /api/sessions >/dev/null
  python3 - "$SESSION_ID" <<'EOF' && break
import json, sys
rows = json.load(open('/tmp/swarm-recovery-body'))
sys.exit(0 if any(r.get('sessionId') == sys.argv[1] and r.get('state') == 'online' for r in rows) else 1)
EOF
  sleep 0.2
done
api GET /api/me >/dev/null
[ -z "$(field recovery)" ] || { echo "the gate still blocks: $(field recovery)" >&2; exit 1; }
echo "    session resumed under $SESSION_ID, the gate opened"

# a settled record refuses a second resume
api POST /api/recovery/resume '{}' >/dev/null
[ "$STATUS" = "409" ] || { echo "a settled record should refuse a resume, got $STATUS" >&2; exit 1; }
echo "==> recovery e2e ok"
