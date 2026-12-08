#!/usr/bin/env bash
# Validate the WebFile container image and the example compose deployment.
#
# The script optionally builds the image, checks production-mode refusals,
# starts deploy/container/compose.yaml with an accounts overlay, signs in
# through PAM, creates a folder and a thumbnail through the API, and checks
# the privilege split: worker UID, file ownership and broker capabilities.
#
# Environment:
#   DOCKER                       container CLI (default: docker)
#   WEBFILE_IMAGE                image to test (default: webfile:validation)
#   WEBFILE_CONTAINER_BUILD      1 builds WEBFILE_IMAGE first (default: 1)
#   WEBFILE_CONTAINER_ACCOUNTS   managed (default) or host
#   WEBFILE_CONTAINER_CADDY      1 also applies compose.caddy.yaml
#   WEBFILE_CONTAINER_PORT       host port for WebFile HTTPS (default: 18443)
#   WEBFILE_CONTAINER_CADDY_PORT host port for Caddy HTTPS (default: 18444)
#   WEBFILE_CONTAINER_TMPDIR     parent for the work directory; it must be
#                                visible at the same path to the engine
#   WEBFILE_CONTAINER_CONNECT_ADDRESS
#                                address where published ports are reachable
#                                (default: 127.0.0.1)
#   WEBFILE_CONTAINER_ALLOW_HOST_CHANGES
#                                must be 1 for host mode, which uses sudo to
#                                create a webfile service account, state
#                                directories and a disposable test user
#   VERSION, COMMIT              expected image metadata
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
DOCKER=${DOCKER:-docker}
VERSION=${VERSION:-$(cat "$ROOT/releases/RELEASE_VERSION")}
COMMIT=${COMMIT:-$(git -C "$ROOT" rev-parse HEAD 2>/dev/null || echo local-validation)}
IMAGE=${WEBFILE_IMAGE:-webfile:validation}
ACCOUNTS=${WEBFILE_CONTAINER_ACCOUNTS:-managed}
WITH_CADDY=${WEBFILE_CONTAINER_CADDY:-0}
PORT=${WEBFILE_CONTAINER_PORT:-18443}
CADDY_PORT=${WEBFILE_CONTAINER_CADDY_PORT:-18444}
CONNECT_ADDRESS=${WEBFILE_CONTAINER_CONNECT_ADDRESS:-127.0.0.1}
TEST_USER=webfile-smoke
TEST_UID=1500
PASSWORD="smoke-$(openssl rand -hex 12)"

log() { printf '\n==> %s\n' "$*"; }
fail() {
  echo "FAIL: $*" >&2
  exit 1
}

case $ACCOUNTS in
  managed) ;;
  host)
    [[ ${WEBFILE_CONTAINER_ALLOW_HOST_CHANGES:-0} == 1 ]] ||
      fail 'host mode changes host accounts; set WEBFILE_CONTAINER_ALLOW_HOST_CHANGES=1 on a disposable machine'
    ;;
  *) fail "WEBFILE_CONTAINER_ACCOUNTS must be managed or host" ;;
esac

WORK="$(mktemp -d -p "${WEBFILE_CONTAINER_TMPDIR:-${TMPDIR:-/tmp}}" webfile-container.XXXXXX)"
CREATED_HOST_USER=0

compose() (
  # Caller variables override .env; use only this run's settings and project.
  unset "${!COMPOSE_@}" "${!WEBFILE_@}" "${!CADDY_@}"
  cd "$WORK" && "$DOCKER" compose "$@"
)

cleanup() {
  local status=$?
  set +e
  if [[ -f $WORK/.env ]]; then
    if ((status != 0)); then
      compose ps -a
      compose logs --no-color --tail 200
    fi
    compose down --volumes --remove-orphans --timeout 20 >/dev/null 2>&1
  fi
  # Root-owned accounts, homes and keys are removed through the image.
  "$DOCKER" run --rm --user 0:0 --network none --entrypoint rm -v "$WORK:/work" "$IMAGE" \
    -rf /work/accounts /work/homes /work/tls >/dev/null 2>&1
  rm -rf "$WORK"
  if ((CREATED_HOST_USER)); then
    sudo userdel --remove "$TEST_USER" >/dev/null 2>&1
  fi
  exit "$status"
}
trap cleanup EXIT

if [[ ${WEBFILE_CONTAINER_BUILD:-1} == 1 ]]; then
  log "Building $IMAGE"
  "$DOCKER" build \
    --build-arg VERSION="$VERSION" \
    --build-arg COMMIT="$COMMIT" \
    --build-arg BUILD_DATE="$(date -u +%Y-%m-%dT%H:%M:%SZ)" \
    -t "$IMAGE" "$ROOT"
fi

log 'Checking image metadata'
metadata="$("$DOCKER" run --rm --network none "$IMAGE" version)"
[[ $metadata == "webfile $VERSION (commit $COMMIT, built "* ]] || fail "unexpected metadata: $metadata"
echo "$metadata"
archive_tool="$(sed -n 's/.*"executable": *"\([^"]*\)".*/\1/p' "$ROOT/deploy/container/webfile.json")"
"$DOCKER" run --rm --network none --entrypoint "$archive_tool" "$IMAGE" i >/dev/null ||
  fail "configured archive executable $archive_tool is missing from the image"

log 'Checking production refusals'
expect_refusal() {
  local description=$1 expected=$2 output
  shift 2
  if output="$("$@" 2>&1)"; then
    fail "$description was accepted"
  fi
  [[ $output == *"$expected"* ]] || fail "$description failed without '$expected': $output"
  echo "refused: $description"
}
python3 - "$ROOT/deploy/container/webfile.json" "$WORK" <<'PY'
import json, sys
base = json.load(open(sys.argv[1]))
development = json.loads(json.dumps(base))
development["auth"]["mode"] = "none"
development["auth"]["cookie_secure"] = False
development["tls"] = {"certificate_file": "", "private_key_file": ""}
plain = json.loads(json.dumps(base))
plain["tls"] = {"certificate_file": "", "private_key_file": ""}
json.dump(development, open(f"{sys.argv[2]}/development.json", "w"))
json.dump(plain, open(f"{sys.argv[2]}/plain-http.json", "w"))
PY
chmod 0644 "$WORK/development.json" "$WORK/plain-http.json"
expect_refusal 'development configuration' 'incompatible with this production build' \
  "$DOCKER" run --rm --network none -v "$WORK/development.json:/etc/webfile/webfile.json:ro" "$IMAGE"
expect_refusal 'PAM over plain HTTP' 'require a TLS certificate' \
  "$DOCKER" run --rm --network none -v "$WORK/plain-http.json:/etc/webfile/webfile.json:ro" "$IMAGE"
expect_refusal 'broker as root' 'refusing to run the broker as root' \
  "$DOCKER" run --rm --network none --user 0:0 "$IMAGE"
expect_refusal 'broker with the wrong service IDs' 'does not match the webfile account' \
  "$DOCKER" run --rm --network none --user 901:901 "$IMAGE"
expect_refusal 'launcher without root' 'launcher must run as root' \
  "$DOCKER" run --rm --network none "$IMAGE" launcher

log "Preparing $ACCOUNTS-accounts deployment in $WORK"
cp "$ROOT"/deploy/container/{compose.yaml,compose.host-accounts.yaml,compose.managed-accounts.yaml,compose.caddy.yaml,Caddyfile,webfile.json} "$WORK/"
chmod 0644 "$WORK/webfile.json" "$WORK/Caddyfile"
mkdir -p "$WORK/tls"
openssl req -x509 -newkey ec -pkeyopt ec_paramgen_curve:prime256v1 -nodes -days 2 \
  -subj '/CN=webfile' -addext 'subjectAltName=DNS:webfile,DNS:localhost,IP:127.0.0.1' \
  -keyout "$WORK/tls/webfile.key" -out "$WORK/tls/webfile.crt" 2>/dev/null
chmod 0644 "$WORK/tls/webfile.crt"
chmod 0640 "$WORK/tls/webfile.key"

if [[ $ACCOUNTS == host ]]; then
  getent group webfile >/dev/null || sudo groupadd --system webfile
  getent passwd webfile >/dev/null ||
    sudo useradd --system --gid webfile --home-dir /var/lib/webfile --no-create-home --shell /usr/sbin/nologin webfile
  sudo install -d -m 0755 -o root -g root /var/cache/webfile
  sudo install -d -m 0750 -o webfile -g webfile /var/lib/webfile /var/cache/webfile/thumbnails
  if getent passwd "$TEST_USER" >/dev/null; then
    fail "host user $TEST_USER already exists"
  fi
  sudo useradd --create-home --uid "$TEST_UID" --user-group --shell /usr/sbin/nologin "$TEST_USER"
  CREATED_HOST_USER=1
  printf '%s:%s\n' "$TEST_USER" "$PASSWORD" | sudo chpasswd
  broker_uid="$(id -u webfile)"
  key_gid="$(id -g webfile)"
else
  mkdir -p "$WORK/accounts" "$WORK/homes"
  broker_uid=900
  key_gid=900
fi
# The broker reads the key through its webfile group, as the guide requires.
"$DOCKER" run --rm --user 0:0 --network none --entrypoint chown -v "$WORK/tls:/tls" "$IMAGE" "0:$key_gid" /tls/webfile.key

compose_files="compose.yaml:compose.$ACCOUNTS-accounts.yaml"
public_url="https://localhost:$PORT"
if [[ $WITH_CADDY == 1 ]]; then
  compose_files+=":compose.caddy.yaml"
  public_url="https://localhost:$CADDY_PORT"
fi
cat >"$WORK/.env" <<EOF
COMPOSE_PROJECT_NAME=webfile-validation-$(openssl rand -hex 6)
COMPOSE_FILE=$compose_files
WEBFILE_IMAGE=$IMAGE
WEBFILE_HOST_UID=$broker_uid
WEBFILE_HOST_GID=$key_gid
WEBFILE_PUBLIC_URL=$public_url
WEBFILE_HTTPS_PORT=$PORT
WEBFILE_HOSTNAME=localhost
CADDY_HTTP_PORT=$((CADDY_PORT + 1))
CADDY_HTTPS_PORT=$CADDY_PORT
EOF

compose config --quiet
log 'Starting services'
compose up --detach --wait --wait-timeout 180

if [[ $ACCOUNTS == managed ]]; then
  log "Creating managed account $TEST_USER"
  printf '%s\n' "$PASSWORD" |
    compose exec -T webfile-launcher webfile-accounts add "$TEST_USER" --uid "$TEST_UID" --password-stdin
  compose exec -T webfile sh -c 'test ! -r /var/lib/webfile-accounts/etc/shadow' ||
    fail 'the broker can read managed password hashes'
fi
test_gid="$(compose exec -T webfile-launcher id -g "$TEST_USER" | tr -d '\r')"
test_home="$(compose exec -T webfile-launcher getent passwd "$TEST_USER" | cut -d: -f6 | tr -d '\r')"

ca_file="$WORK/tls/webfile.crt"
public_port=$PORT
if [[ $WITH_CADDY == 1 ]]; then
  compose exec -T caddy cat /data/caddy/pki/authorities/local/root.crt >"$WORK/caddy-root.crt"
  ca_file="$WORK/caddy-root.crt"
  public_port=$CADDY_PORT
fi
api() {
  curl --silent --show-error --cacert "$ca_file" --resolve "localhost:$public_port:$CONNECT_ADDRESS" \
    --cookie "$WORK/cookies" --cookie-jar "$WORK/cookies" "$@"
}
json_field() {
  python3 -c 'import json, sys; print(json.load(sys.stdin)[sys.argv[1]])' "$1"
}

log "Exercising the API through $public_url"
[[ "$(api --fail "$public_url/api/health" | json_field ok)" == True ]] || fail 'health check failed'
status="$(api -o /dev/null -w '%{http_code}' -H 'Content-Type: application/json' -H "Origin: $public_url" \
  --data "{\"username\":\"$TEST_USER\",\"password\":\"wrong-password\"}" "$public_url/api/login")"
[[ $status == 401 ]] || fail "wrong password returned HTTP $status"
login="$(api --fail-with-body -H 'Content-Type: application/json' -H "Origin: $public_url" \
  --data "{\"username\":\"$TEST_USER\",\"password\":\"$PASSWORD\"}" "$public_url/api/login")"
csrf="$(json_field csrf_token <<<"$login")"
api --fail-with-body "$public_url/api/fs/dir?path=/Home" >/dev/null
api --fail-with-body -X POST -H 'Content-Type: application/json' -H "Origin: $public_url" -H "X-WebFile-CSRF: $csrf" \
  --data '{"path":"/Home/container-smoke"}' "$public_url/api/fs/mkdir" >/dev/null
echo 'signed in, listed and created /Home/container-smoke'

# A tiny PNG exercises image thumbnails through the cross-container cache socket.
compose exec -T webfile-launcher sh -c "
  printf '%s' 'iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mP8z8BQDwAEhQGAhKmMIQAAAABJRU5ErkJggg==' |
    base64 -d >'$test_home/pixel.png' && chown $TEST_UID:$test_gid '$test_home/pixel.png'"
thumbnail_type="$(api --fail-with-body -o /dev/null -w '%{content_type}' \
  "$public_url/api/fs/thumbnail?path=/Home/pixel.png&width=64&height=64")"
[[ $thumbnail_type == image/* ]] || fail "thumbnail returned $thumbnail_type"
[[ -n "$(compose exec -T webfile sh -c 'find /var/cache/webfile/thumbnails -type f -name "*.thumb" | head -n 1')" ]] ||
  fail 'thumbnail was not stored in the broker cache'
echo "thumbnail generated and cached ($thumbnail_type)"
# curl keeps an upgraded connection open, so the timeout ends it after 101.
ws_status="$(api --http1.1 -o /dev/null -w '%{http_code}' --max-time 3 \
  -H 'Connection: Upgrade' -H 'Upgrade: websocket' -H 'Sec-WebSocket-Version: 13' \
  -H 'Sec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==' -H "Origin: $public_url" \
  "$public_url/api/fs/ws" 2>/dev/null || true)"
[[ $ws_status == 101 ]] || fail "WebSocket upgrade returned HTTP $ws_status"
echo 'WebSocket upgrade accepted'
if [[ $WITH_CADDY == 1 ]]; then
  compose config --format json |
    python3 -c 'import json, sys; sys.exit(bool(json.load(sys.stdin)["services"]["webfile"].get("ports")))' ||
    fail 'WebFile is still published directly alongside Caddy'
fi

log 'Checking the privilege split'
owner="$(compose exec -T webfile-launcher stat -c '%u:%g' "$test_home/container-smoke" | tr -d '\r')"
[[ $owner == "$TEST_UID:$test_gid" ]] || fail "created folder is owned by $owner, expected $TEST_UID:$test_gid"
echo "created folder owner: $owner"
# Single-quoted scripts expand their variables inside the containers.
# shellcheck disable=SC2016
worker_ids="$(compose exec -T webfile-launcher sh -c '
  for process in /proc/[0-9]*; do
    if tr "\000" " " <"$process/cmdline" 2>/dev/null | grep -q -- "^/usr/local/bin/webfile worker .*-username '"$TEST_USER"' "; then
      awk "/^(Uid|Gid):/ { printf \"%s %s \", \$2, \$3 }" "$process/status"
    fi
  done' | tr -d '\r')"
[[ $worker_ids == "$TEST_UID $TEST_UID $test_gid $test_gid " ]] || fail "worker credentials were '$worker_ids'"
echo "worker real/effective UID and GID: $worker_ids"
# shellcheck disable=SC2016
broker_caps="$(compose exec -T webfile sh -c '
  [ "$(id -u)" != 0 ] || exit 1
  [ ! -e '"$test_home"' ] || exit 2
  for process in /proc/[0-9]*; do
    if tr "\000" " " <"$process/cmdline" 2>/dev/null | grep -q "^/usr/local/bin/webfile serve "; then
      grep -E "^Cap(Prm|Eff|Bnd):" "$process/status"
    fi
  done' | tr -d '\r')" || fail 'the broker runs as root or can see user homes'
echo "$broker_caps"
[[ -n $broker_caps ]] || fail 'broker process not found'
[[ "$(grep -cv '0000000000000000$' <<<"$broker_caps")" == 0 ]] || fail 'the broker holds capabilities'
launcher_network="$(compose exec -T webfile-launcher sh -c 'ls /sys/class/net' | tr -d '\r' | xargs)"
[[ $launcher_network == lo ]] || fail "the launcher has network interfaces: $launcher_network"
echo "launcher network interfaces: $launcher_network"

log "Container validation passed ($ACCOUNTS accounts$([[ $WITH_CADDY == 1 ]] && echo ', Caddy'))"
