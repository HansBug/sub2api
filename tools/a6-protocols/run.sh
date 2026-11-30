#!/usr/bin/env bash
set -euo pipefail
umask 077
here=$(cd -- "$(dirname -- "$0")" && pwd)
mode=${1:-candidate}
case "$mode" in baseline|candidate|publisher|publisher-baseline) ;;
    *) echo "Use baseline, candidate, publisher or publisher-baseline" >&2; exit 2 ;;
esac
export FIXTURE_IMAGE=${2:?Supply the local gateway image as the second argument}
mounts=()
driver=(/fixture/probe.py "$mode")
if [[ "$mode" == publisher || "$mode" == publisher-baseline ]]; then
    console=$(cd -- "${A6_CONSOLE_CHECKOUT:?Supply the console checkout for the publisher test}" && pwd)
    [[ -f "$console/e2e/native_publication/probe_publication.py" ]]
    mounts=(-v "$console/backend:/controller:ro" -v "$console/e2e/native_publication:/publication:ro" -e PYTHONPATH=/controller:/fixture)
    driver=(/publication/probe_publication.py)
    if [[ "$mode" == publisher-baseline ]]; then driver+=(incompatible); fi
fi
image_id=$(docker image inspect "$FIXTURE_IMAGE" --format '{{.Id}}')
if [[ -n "${EXPECTED_IMAGE_ID:-}" ]]; then [[ "$image_id" == "$EXPECTED_IMAGE_ID" ]]; fi
FIXTURE_DNS=${3:-$(python3 - "$here" <<'PY'
import pathlib, re, sys
svc = pathlib.Path(sys.argv[1]).parents[1] / "backend/internal/service"
hosts = set()
for source in svc.glob("a6*.go"):
    if not source.name.endswith("_test.go"):
        hosts.update(re.findall(r'"https://([a-zA-Z0-9.-]+)/v1"', source.read_text()))
if len(hosts) != 1:
    raise SystemExit("Supply the image's upstream DNS name as the third argument")
print(hosts.pop())
PY
)}
[[ "$FIXTURE_DNS" =~ ^[A-Za-z0-9-]+([.][A-Za-z0-9-]+)+$ ]]
FIXTURE_TMP=$(mktemp -d)
FIXTURE_PASSWORD="Synthetic-$(openssl rand -hex 18)"
FIXTURE_SECRET=$(openssl rand -hex 32)
export FIXTURE_DNS FIXTURE_TMP FIXTURE_PASSWORD FIXTURE_SECRET
project="protocols$(openssl rand -hex 6)"
compose=(docker compose -p "$project" -f "$here/compose.yaml")
cleanup() {
    "${compose[@]}" down -v --timeout 2 >&2 || true
    rm -rf -- "$FIXTURE_TMP"
}
trap cleanup EXIT
tls="$FIXTURE_TMP/tls"
mkdir "$tls"
openssl req -x509 -newkey rsa:2048 -nodes -days 1 -subj '/CN=Protocol fixture CA' \
    -keyout "$tls/ca.key" -out "$tls/ca.pem" 2>/dev/null
openssl req -new -newkey rsa:2048 -nodes -subj "/CN=$FIXTURE_DNS" \
    -keyout "$tls/server.key" -out "$tls/server.csr" 2>/dev/null
openssl x509 -req -days 1 -in "$tls/server.csr" -CA "$tls/ca.pem" -CAkey "$tls/ca.key" \
    -CAcreateserial -extfile <(echo "subjectAltName=DNS:$FIXTURE_DNS") -out "$tls/server.crt" 2>/dev/null
chmod 644 "$tls/ca.pem"
startup_status=0
"${compose[@]}" up -d --pull never --wait >&2 || startup_status=$?
if ((startup_status)); then
    # Inspect only operational fields. Container logs and environment can contain bootstrap credentials.
    while IFS= read -r id; do
        [[ -n "$id" ]] || continue
        docker inspect --format 'service={{index .Config.Labels "com.docker.compose.service"}} state={{.State.Status}} exit={{.State.ExitCode}} oom={{.State.OOMKilled}} restarts={{.RestartCount}}{{with index .State "Health"}} health={{.Status}} failing_streak={{.FailingStreak}} probe_exit_codes={{range .Log}}{{.ExitCode}} {{end}}{{end}}' "$id" >&2 || true
    done < <("${compose[@]}" ps -aq)
    if [[ -n $("${compose[@]}" ps --status running -q gateway) ]]; then
        "${compose[@]}" exec -T gateway sh -s >&2 <<'PROBE' || true
if ! command -v wget >/dev/null; then echo "gateway health probe: wget is missing"; exit 0; fi
rc=0
headers=$(wget -S -T 5 -O /dev/null http://127.0.0.1:8080/health 2>&1) || rc=$?
status=$(printf '%s\n' "$headers" | awk '$1 ~ /^HTTP\// && $2 ~ /^[0-9][0-9][0-9]$/ {s=$2} END {print s ? s : "none"}')
echo "gateway loopback /health HTTP=$status wget_exit=$rc"
PROBE
    fi
    exit "$startup_status"
fi
app=$("${compose[@]}" ps -q gateway)
[[ $(docker network inspect "${project}_default" --format '{{.Internal}}') == true ]]
[[ $(docker inspect "$app" --format '{{len .NetworkSettings.Networks}} {{.Image}}') == "1 $image_id" ]]
[[ $("${compose[@]}" ps --status running --services | sort | xargs) == 'cache db gateway supplier' ]]
started=$(docker inspect "$app" --format '{{.State.StartedAt}} {{.RestartCount}}')
# Seed the same local-only bootstrap acknowledgement as the Responses affinity fixture.
psql=("${compose[@]}" exec -T db psql -qAt -U affinity -d affinity -v ON_ERROR_STOP=1)
"${psql[@]}" >&2 <<'SQL'
DO $$ BEGIN
  IF current_user <> 'affinity' OR current_database() <> 'affinity' THEN RAISE EXCEPTION 'fixture only'; END IF;
  INSERT INTO settings (key, value, updated_at)
    SELECT 'admin_compliance_acknowledgement:' || id::text,
           '{"version":"v2026.06.10","user_agent":"isolated synthetic fixture"}', now()
    FROM users WHERE email='admin@fixture.invalid';
END $$;
SQL
binary=$("${compose[@]}" exec -T gateway sha256sum /app/sub2api | awk '{print $1}')
docker run --rm --pull never --network "container:$app" -v "$here:/fixture:ro" "${mounts[@]}" \
    -e FIXTURE_DNS -e FIXTURE_SECRET -e FIXTURE_PASSWORD \
    -e "FIXTURE_IMAGE_ID=$image_id" -e "FIXTURE_BINARY_SHA256=$binary" \
    python@sha256:5e2bdb1b0d542d5039cffb8181c65930093949194a65c365dfb1b0fe13a4fa5b \
    python -B "${driver[@]}" >"$FIXTURE_TMP/client.json"
[[ $(docker inspect "$app" --format '{{.State.StartedAt}} {{.RestartCount}}') == "$started" ]]
target=$(python3 - "$FIXTURE_TMP/client.json" "$mode" <<'PY'
import json, sys
with open(sys.argv[1]) as handle:
    report = json.load(handle)
if report["mode"] != sys.argv[2]:
    raise SystemExit("Fixture driver returned results for a different mode")
print(sum(r["status"] == 200 for r in report["requests"]))
PY
)
for ((tick=0; tick<50; tick++)); do
    [[ $("${psql[@]}" -c 'select count(*) from usage_logs') -ge $target ]] && break
    sleep 0.3
done
"${psql[@]}" <"$here/usage.sql" >"$FIXTURE_TMP/db.json"
"${compose[@]}" exec -T gateway sh -c 'for f in /app/data/protocol-test-audit/*.jsonl; do [ ! -f "$f" ] || cat "$f"; done' \
    >"$FIXTURE_TMP/audit.jsonl"
python3 -B "$here/reconcile.py" "$FIXTURE_TMP/client.json" "$FIXTURE_TMP/db.json" "$FIXTURE_TMP/audit.jsonl"
