#!/bin/sh
# Runs suchaq's end-to-end test. Everything runs in Docker; the host needs
# only Docker with Compose. KEEP=1 leaves the stack up afterwards, so you can
# look at the traces in Jaeger at http://localhost:16686 (JAEGER_PORT changes
# the port).
set -eu
cd "$(dirname "$0")/.."

compose="docker compose -f e2e/compose.yaml"

# Step images, built into the host's Docker for the docker-backend agent.
docker build -q -t suchaq:e2e . >/dev/null
docker build -q -t suchaq-e2e-tools -f e2e/Dockerfile --target tools . >/dev/null

$compose down -v --remove-orphans >/dev/null 2>&1 || true
status=0
$compose build -q
# "run" starts every service the driver depends on, then runs the driver.
$compose run --rm driver || status=$?

if [ "$status" -ne 0 ]; then
  echo "--- logs of the other services ---"
  $compose logs --no-color --tail 40 forgejo-init woodpecker agent-docker agent-local
fi
if [ "${KEEP:-0}" != 1 ]; then
  $compose down -v --remove-orphans >/dev/null 2>&1
fi
exit "$status"
