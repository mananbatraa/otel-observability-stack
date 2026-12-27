#!/usr/bin/env bash
# Kill each half of the alerting pipeline on the running compose stack and
# require the dead man's switch (cmd/deadman) to notice and to name the
# broken hop:
#
#   1. Prometheus down. Alertmanager goes on relaying the last Watchdog for
#      about 4 minutes, so this passes in time only because the switch goes
#      by the evaluation time in the alert, not by the webhook's arrival.
#   2. Alertmanager down.
#
# After each, the pipeline is restarted and the switch must recover.
# Takes about 6 minutes with the default DEADMAN_TIMEOUT of 3m.
#
#   docker compose up -d && ./scripts/deadman-check.sh
set -euo pipefail

DEADMAN=${DEADMAN:-http://localhost:8083}

fail() { echo "FAIL: $*" >&2; curl -sS "$DEADMAN/status" >&2 || true; exit 1; }
field() { curl -fsS "$DEADMAN/status" | python3 -c "import json,sys; print(json.load(sys.stdin).get('$1', ''))"; }
trap 'docker compose start prometheus alertmanager >/dev/null 2>&1 || true' EXIT

# wait_state <state> <seconds>
wait_state() {
  local deadline=$((SECONDS + $2))
  until [[ "$(field state)" == "$1" ]]; do
    ((SECONDS < deadline)) || fail "switch is not $1 after $2s"
    sleep 2
  done
}

wait_state healthy 180
timeout=$(python3 -c "print(int(float('$(field timeout_seconds)')))")
echo "ok   the switch is healthy (timeout ${timeout}s)"

# kill_and_expect <service> <text the reason must contain>
kill_and_expect() {
  local service=$1 want=$2 stopped reason
  docker compose stop "$service" >/dev/null
  stopped=$SECONDS
  # The last evaluation came before the stop, so the timeout runs out within
  # it; the margin covers polling and a slow runner.
  wait_state silent $((timeout + 20))
  reason=$(field reason)
  [[ "$reason" == *"$want"* ]] || fail "$service is down but the reason is: $reason"
  echo "ok   $service down: noticed after $((SECONDS - stopped))s ($reason)"
  docker compose start "$service" >/dev/null
  wait_state healthy 180
  echo "ok   $service back: the switch recovered"
}
kill_and_expect prometheus "Prometheus has stopped evaluating"
kill_and_expect alertmanager "heartbeats stopped arriving"

for message in "alerting pipeline is silent" "alerting pipeline recovered"; do
  # The switch logs a change at its next check, up to 10s after /status shows it.
  deadline=$((SECONDS + 20))
  until n=$(docker compose logs --no-log-prefix deadman | grep -c "$message" || true); ((n >= 2)); do
    ((SECONDS < deadline)) || fail "expected 2 '$message' log records, found $n"
    sleep 2
  done
  echo "ok   logged '$message' each time"
done
echo "dead man's switch check passed"
