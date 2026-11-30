#!/usr/bin/env bash
# An image is required locally. All gateway traffic stays on a temporary internal Docker network.
set -euo pipefail
umask 077
here=$(cd -- "$(dirname -- "$0")" && pwd)
mode=${1:-compatible}
fork_source=${SUB2API_SOURCE:-$(git -C "$here" rev-parse --show-toplevel 2>/dev/null || true)}
local_image=${2:-}
case "$mode" in
    stock)
        expected=sha256:2fae951d1050f0e0d4d62c1691af9ff919439201f3fec0b5ab7f4aefee83a8fa
        local_image=${local_image:-weishaw/sub2api@$expected} ;;
    v4)
        expected=sha256:1d1925c8995759010c9453304248382e2e61fb6ccb517913c0d4813a5b54d129
        local_image=${local_image:-local/a6-sub2api:0.2.26-native-scheduler-v4-admin-ui} ;;
    v4-rebuild)
        expected=${EXPECTED_IMAGE_ID:-}
        local_image=${local_image:-sub2api:affinity-v4-rebuild} ;;
    compatible) expected=${EXPECTED_IMAGE_ID:-} ;;
    *) echo 'Usage: run.sh [compatible|stock|v4|v4-rebuild] [LOCAL_IMAGE] [DNS_ALIAS]' >&2; exit 2 ;;
esac
if [[ -z "$local_image" ]]; then
    commit=$(git -C "$fork_source" rev-parse HEAD 2>/dev/null || true)
    if [[ -n "$commit" ]]; then
        mapfile -t matching < <(docker image ls --filter "label=org.opencontainers.image.revision=$commit" \
            --format '{{.ID}} {{.Repository}}:{{.Tag}}' | awk '$2 !~ /<none>/ && !seen[$1]++ {print $2}')
        if [[ ${#matching[@]} == 1 ]]; then local_image=${matching[0]}; fi
        if [[ ${#matching[@]} -gt 1 ]]; then
            echo 'Multiple local images match this checkout. Supply the intended image as the second argument.' >&2
            exit 2
        fi
    fi
    local_image=${local_image:-sub2api:affinity-local}
fi
export FIXTURE_IMAGE=$local_image
actual=$(docker image inspect "$FIXTURE_IMAGE" --format '{{.Id}}')
if [[ -n "$expected" && "$actual" != "$expected" ]]; then
    docker image inspect "$FIXTURE_IMAGE" --format '{{range .RepoDigests}}{{println .}}{{end}}' \
        | awk -F@ -v expected="$expected" '$NF == expected {found=1} END {exit !found}'
fi
FIXTURE_DNS=${3:-}
# The historic release compares its supplier base URL against a literal. Resolve that
# name inside Docker with a one-day test CA. No DNS request or HTTP probe goes to the real supplier.
if [[ -z "$FIXTURE_DNS" && "$mode" != stock ]]; then
    if [[ -f "$fork_source/backend/internal/service/a6_account_route.go" ]]; then
        FIXTURE_DNS=$(python3 - "$fork_source/backend/internal/service/a6_account_route.go" <<'PY'
import pathlib, re, sys
source = pathlib.Path(sys.argv[1]).read_text()
found = re.search(r'(?:GetOpenAIBaseURL\(\)|Credentials\["base_url"\])\s*==\s*"https://([A-Za-z0-9.-]+)/v1"', source)
print(found[1] if found else "")
PY
        )
    fi
fi
export FIXTURE_DNS=${FIXTURE_DNS:-supplier.affinity.test}
[[ "$FIXTURE_DNS" =~ ^[A-Za-z0-9-]+([.][A-Za-z0-9-]+)+$ ]]
FIXTURE_TMP=$(mktemp -d)
project="affinity$(openssl rand -hex 6)"
FIXTURE_SECRET=$(openssl rand -hex 32)
FIXTURE_PASSWORD="Synthetic-$(openssl rand -hex 16)"
export FIXTURE_TMP FIXTURE_SECRET FIXTURE_PASSWORD
compose=(docker compose -p "$project" -f "$here/compose.yaml")
cleanup() {
    "${compose[@]}" down -v --timeout 2 >&2 || true
    rm -rf -- "$FIXTURE_TMP"
}
trap cleanup EXIT
mkdir "$FIXTURE_TMP/tls"
tls=$FIXTURE_TMP/tls
openssl req -x509 -newkey rsa:2048 -nodes -days 1 -subj '/CN=Affinity fixture CA' \
    -keyout "$tls/ca.key" -out "$tls/ca.pem" 2>/dev/null
openssl req -new -newkey rsa:2048 -nodes -subj "/CN=$FIXTURE_DNS" \
    -keyout "$tls/server.key" -out "$tls/server.csr" 2>/dev/null
openssl x509 -req -days 1 -in "$tls/server.csr" -CA "$tls/ca.pem" -CAkey "$tls/ca.key" \
    -CAcreateserial -extfile <(echo "subjectAltName=DNS:$FIXTURE_DNS") -out "$tls/server.crt" 2>/dev/null
chmod 644 "$tls/ca.pem"
"${compose[@]}" up -d --pull never --wait >&2
app=$("${compose[@]}" ps -q gateway)
[[ $(docker inspect "$app" --format '{{len .NetworkSettings.Networks}} {{.Image}}') == "1 $actual" ]]
[[ $(docker network inspect "${project}_default" --format '{{.Internal}}') == true ]]
[[ $("${compose[@]}" ps --status running --services | sort | xargs) == 'cache db gateway supplier' ]]
# Synthetic acknowledgement record for the freshly auto-created fixture administrator.
"${compose[@]}" exec -T db psql -q -U affinity -d affinity -v ON_ERROR_STOP=1 >&2 <<'SQL'
DO $$ BEGIN
  IF current_database() <> 'affinity' OR current_user <> 'affinity' THEN
    RAISE EXCEPTION 'fixture database only';
  END IF;
  INSERT INTO settings (key, value, updated_at)
    SELECT 'admin_compliance_acknowledgement:' || id::text,
           '{"version":"v2026.06.10","user_agent":"isolated synthetic fixture"}', now()
    FROM users WHERE email = 'admin@fixture.invalid';
END $$;
SQL
binary=$("${compose[@]}" exec -T gateway sha256sum /app/sub2api | awk '{print $1}')
if [[ "$mode" == v4 ]]; then
    [[ "$binary" == a39bd1ea1f9850a8763fae84bdd7592b44d1bc1ab5200ce6327a85e89983f8d1 ]]
fi
docker run --rm --pull never --network "container:$app" -v "$here:/fixture:ro" \
    -e FIXTURE_PASSWORD -e FIXTURE_SECRET -e FIXTURE_DNS \
    -e "FIXTURE_IMAGE_ID=$actual" -e "FIXTURE_BINARY_SHA256=$binary" \
    python@sha256:5e2bdb1b0d542d5039cffb8181c65930093949194a65c365dfb1b0fe13a4fa5b \
    python -B /fixture/probe.py "$mode"
