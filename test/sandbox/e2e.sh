#!/bin/bash
# Runs the end-to-end tests in commands/e2e_test.go against a sandbox server.
#
#   ./test/sandbox/e2e.sh                                # init, deploy, proxy
#   ./test/sandbox/e2e.sh TestE2ETemplates ghost n8n     # scaffold + deploy apps
#
# E2E_USER=deploy connects as a sudo user instead of root.
set -euo pipefail
cd "$(dirname "$0")/../.."

TEST="${1:-TestE2EServer}"
shift || true
USER_NAME="${E2E_USER:-root}"
SERVICE="${E2E_DISTRO:-ubuntu-24.04}"
BOX="neo-sandbox-$SERVICE"
COMPOSE="docker compose -f test/sandbox/docker-compose.yml"

WORK="$(mktemp -d)"
trap '$COMPOSE down -v >/dev/null 2>&1 || true; rm -rf "$WORK"' EXIT

$COMPOSE up -d --build "$SERVICE"
for _ in $(seq 1 60); do
    docker exec "$BOX" docker info >/dev/null 2>&1 && break
    sleep 1
done
docker exec "$BOX" docker info >/dev/null

ssh-keygen -t ed25519 -f "$WORK/key" -N "" -q
if [ "$USER_NAME" != root ]; then
    docker exec "$BOX" sh -c "useradd -m -s /bin/bash '$USER_NAME' && echo '$USER_NAME ALL=(ALL) NOPASSWD:ALL' > /etc/sudoers.d/e2e"
fi
docker exec -i -u "$USER_NAME" "$BOX" sh -c 'umask 077; mkdir -p ~/.ssh; cat >> ~/.ssh/authorized_keys' < "$WORK/key.pub"

PORT="$(docker port "$BOX" 22/tcp | head -1 | cut -d: -f2)"
for _ in $(seq 1 30); do
    ssh-keyscan -p "$PORT" 127.0.0.1 > "$WORK/known_hosts" 2>/dev/null || true
    [ -s "$WORK/known_hosts" ] && break
    sleep 1
done

NEO_E2E_PORT="$PORT" NEO_E2E_KEY="$WORK/key" NEO_E2E_USER="$USER_NAME" \
NEO_E2E_KNOWN_HOSTS="$WORK/known_hosts" NEO_E2E_TEMPLATES="$*" \
    go test ./commands -count=1 -v -timeout 40m -run "^$TEST\$"
