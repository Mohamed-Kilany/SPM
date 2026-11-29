#!/usr/bin/env bash
# Browser end-to-end gate.
#
# Starts the isolated test stack with the `e2e` profile, bootstraps Gitea (admin
# user, API token, organization, Actions runner token), runs the Playwright suite
# against the real SPM API and UI behind Envoy, and fails on any axe
# serious/critical violation.
#
# The Argo CD surface is a deterministic API double (test_argo_stub). SPM's real
# Argo CD client and delivery reconciler are still exercised; only the control
# plane that would need a privileged Kubernetes cluster is replaced. The
# production stack continues to run real Argo CD.
#
# Required on the runner: bash, curl, node 24, npm, docker compose and a Docker
# daemon with the socket at /var/run/docker.sock (act_runner starts sibling job
# containers).
#
# Exit status is non-zero on the first failed stage. On failure the script
# writes e2e-stack.log (compose logs) and e2e-tests.log (Playwright output) for
# the workflow to upload. Set KEEP_STACK=1 to leave the stack running for
# debugging.

set -Eeuo pipefail

ROOT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$ROOT_DIR"

COMPOSE_FILE="docker-compose.test.yml"
COMPOSE=(docker compose -f "$COMPOSE_FILE" --profile e2e)

KEEP_STACK="${KEEP_STACK:-0}"
GITEA_PORT="${SPM_TEST_GITEA_PORT:-3000}"
ENVOY_PORT="${SPM_TEST_ENVOY_PORT:-8080}"
ARGO_PORT="${SPM_TEST_ARGO_PORT:-9090}"
GITEA_HOST="http://127.0.0.1:${GITEA_PORT}"
APP_HOST="http://127.0.0.1:${ENVOY_PORT}"
ARGO_HOST="http://127.0.0.1:${ARGO_PORT}"

# Gitea is the source-control system the E2E flow provisions repositories in.
# The browser and the Playwright runner reach it on loopback, while the API and
# act_runner job containers reach it on the Compose network. Gitea's own
# ROOT_URL must be the internal address so clone URLs resolve inside job
# containers; the public URL is what SPM stores for the browser-facing link.
# Both are exported explicitly so a local .env cannot override the test stack.
export GITEA_ROOT_URL="http://test_gitea:3000"
export GITEA_PUBLIC_URL="http://localhost:${GITEA_PORT}"
export ARGOCD_ENABLED="true"
export ARGOCD_BASE_URL="http://test_argo_stub:8080"

gitea_exec() {
    "${COMPOSE[@]}" exec -T -u 1000 test_gitea "$@"
}

cleanup() {
    local status=$?
    trap - EXIT

    if [ "$status" -ne 0 ]; then
        echo "::group::E2E stack logs"
        "${COMPOSE[@]}" logs --no-color > e2e-stack.log 2>&1 || true
        cat e2e-stack.log || true
        echo "::endgroup::"
        if [ -f e2e-tests.log ]; then
            echo "::group::Playwright output"
            cat e2e-tests.log || true
            echo "::endgroup::"
        fi
    fi

    if [ "$KEEP_STACK" != "1" ]; then
        "${COMPOSE[@]}" down -v --remove-orphans >/dev/null 2>&1 || true
    else
        echo "KEEP_STACK=1: leaving the E2E stack running."
    fi

    exit "$status"
}
trap cleanup EXIT

echo "Validating the isolated test stack with the e2e profile..."
"${COMPOSE[@]}" config --quiet

echo "Building the API, AI, UI and Argo double images..."
"${COMPOSE[@]}" build test_api_backend test_ai_service test_ui_static test_argo_stub

echo "Starting PostgreSQL, NATS and Gitea..."
"${COMPOSE[@]}" up -d --wait --wait-timeout 420 test_postgres test_nats test_gitea

echo "Bootstrapping the Gitea admin user..."
admin_ready=0
for attempt in $(seq 1 20); do
    output="$(gitea_exec gitea admin user create \
        --admin \
        --username spm-admin \
        --password 'spm-e2e-admin-password' \
        --email spm-admin@example.com \
        --must-change-password=false 2>&1)" && rc=0 || rc=$?
    if [ "$rc" -eq 0 ]; then
        echo "Gitea admin user created."
        admin_ready=1
        break
    fi
    if printf '%s' "$output" | grep -qi 'already exists'; then
        echo "Gitea admin user already exists."
        admin_ready=1
        break
    fi
    echo "Gitea is still initializing (attempt ${attempt}/20)..."
    sleep 3
done
if [ "$admin_ready" != "1" ]; then
    echo "The Gitea admin user could not be provisioned."
    exit 1
fi

echo "Generating the Gitea API token..."
token_name="spm-e2e-$(date +%s)"
token_output="$(gitea_exec gitea admin user generate-access-token \
    --username spm-admin \
    --token-name "$token_name" \
    --scopes all \
    --raw 2>&1)"
GITEA_API_TOKEN="$(printf '%s\n' "$token_output" \
    | sed 's/^[[:space:]]*//; s/[[:space:]]*$//' \
    | grep -vE '^(level|time)=' \
    | grep -v '^$' \
    | tail -n1)" || true
if [ -z "$GITEA_API_TOKEN" ] || ! curl -fsS \
    -H "Authorization: token $GITEA_API_TOKEN" \
    "$GITEA_HOST/api/v1/user" >/dev/null 2>&1; then
    # Some builds decorate the raw token with a label; fall back to the
    # 40-character hexadecimal token itself.
    GITEA_API_TOKEN="$(printf '%s\n' "$token_output" \
        | grep -oE '[0-9a-f]{40}' \
        | tail -n1 || true)"
fi
if [ -z "$GITEA_API_TOKEN" ] || ! curl -fsS \
    -H "Authorization: token $GITEA_API_TOKEN" \
    "$GITEA_HOST/api/v1/user" >/dev/null 2>&1; then
    echo "Gitea returned an API token that could not be authenticated."
    exit 1
fi
export GITEA_API_TOKEN

echo "Ensuring the Gitea organization exists..."
org_status="$(curl -sS -o /dev/null -w '%{http_code}' \
    -H "Authorization: token $GITEA_API_TOKEN" \
    "$GITEA_HOST/api/v1/orgs/spm")"
if [ "$org_status" = "404" ]; then
    curl -fsS -X POST \
        -H "Authorization: token $GITEA_API_TOKEN" \
        -H 'Content-Type: application/json' \
        -d '{"username":"spm","visibility":"public"}' \
        "$GITEA_HOST/api/v1/orgs" >/dev/null
    echo "Gitea organization 'spm' created."
elif [ "$org_status" = "200" ]; then
    echo "Gitea organization 'spm' already exists."
else
    echo "Gitea organization lookup failed with HTTP $org_status."
    exit 1
fi

echo "Generating the Gitea Actions runner token..."
runner_output="$(gitea_exec gitea actions generate-runner-token 2>&1)" && rc=0 || rc=$?
GITEA_RUNNER_TOKEN="$(printf '%s\n' "$runner_output" \
    | sed 's/^[[:space:]]*//; s/[[:space:]]*$//' \
    | grep -vE '^(level|time)=' \
    | grep -v '^$' \
    | tail -n1 \
    | awk '{print $NF}')" || true
if [ "$rc" -ne 0 ] || [ -z "$GITEA_RUNNER_TOKEN" ]; then
    # Older Gitea builds expose the registration token through the admin API.
    registration="$(curl -fsS \
        -H "Authorization: token $GITEA_API_TOKEN" \
        "$GITEA_HOST/api/v1/admin/runners/registration-token" 2>/dev/null || true)"
    GITEA_RUNNER_TOKEN="$(printf '%s' "$registration" \
        | sed -n 's/.*"token"[[:space:]]*:[[:space:]]*"\([^"]*\)".*/\1/p')"
fi
if [ -z "$GITEA_RUNNER_TOKEN" ]; then
    echo "The Gitea Actions runner token could not be generated."
    exit 1
fi
export GITEA_RUNNER_TOKEN

echo "Starting the API, AI service, UI, Envoy, Argo double and Actions runner..."
"${COMPOSE[@]}" up -d --wait --wait-timeout 420 \
    test_api_backend test_ai_service test_ui_static test_ui_envoy \
    test_argo_stub test_act_runner

echo "Waiting for the browser-facing edge..."
edge_ready=0
for _ in $(seq 1 60); do
    if curl -fsS "$APP_HOST/" >/dev/null 2>&1; then
        edge_ready=1
        break
    fi
    sleep 2
done
if [ "$edge_ready" != "1" ]; then
    echo "The UI did not become reachable through Envoy."
    exit 1
fi

echo "Waiting for the Argo CD API double..."
argo_ready=0
for _ in $(seq 1 30); do
    if curl -fsS "$ARGO_HOST/healthz" >/dev/null 2>&1; then
        argo_ready=1
        break
    fi
    sleep 2
done
if [ "$argo_ready" != "1" ]; then
    echo "The Argo CD API double did not become healthy."
    exit 1
fi

echo "Installing the Playwright toolchain..."
if [ ! -x ui/node_modules/.bin/playwright ]; then
    (cd ui && npm ci --no-audit --no-fund --prefer-offline)
fi
(cd ui && npx playwright install --with-deps chromium)

echo "Running the Playwright suite and axe checks..."
set -o pipefail
(
    cd ui
    export E2E_BASE_URL="$APP_HOST"
    export E2E_GITEA_URL="$GITEA_HOST"
    export E2E_ARGOCD_URL="$ARGO_HOST"
    export GITEA_ROOT_URL="$GITEA_HOST"
    export E2E_CHANNEL=bundled
    export CI=true
    npx playwright test
) 2>&1 | tee e2e-tests.log

echo "E2E gate passed."
