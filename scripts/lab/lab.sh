#!/usr/bin/env bash
# Lab for the integration tests of mariadb-ops-mcp (SPEC.md §7.3).
#
# For one MariaDB version it starts the target topologies, a MariaDB that holds
# the CMDB, and three instances of the server itself on the same network:
#
#   lab-<V>-primary        prod primary (GTID binlog, performance_schema=ON)
#   lab-<V>-replica        prod replica (read_only=1, replicating from primary)
#   lab-<V>-solo           dev standalone (performance_schema=ON)
#   lab-<V>-nops           staging standalone (performance_schema=OFF)
#   lab-<V>-cmdb           MariaDB CMDB, loaded from sql/ + scripts/lab/seed.sql
#   lab-<V>-mcp            the server with valid credentials & TRUST_PROXY=true
#   lab-<V>-mcp-badauth    the server with an invalid target password
#   lab-<V>-mcp-smallcap   the server with MAX_PAYLOAD_BYTES=4096 (truncation)
#
# Usage: scripts/lab/lab.sh <command> <version>      version: 10.6 | 10.11 | 11.4 | 11.8
#   up       start the containers, configure replication, load data and the CMDB
#   serve    build the server and start its three instances
#   test     run the integration tests against the served lab
#   run      up, serve, test
#   status   list the containers and endpoints
#   logs     show the primary server's log
#   env      print shell exports for connecting to the lab
#   down     remove the lab (bounded: a container that will not go is reported)
#
# Everything listens on 127.0.0.1 only. The passwords below are for this lab
# and nothing else.
set -euo pipefail

# Color & TTY detection (respects NO_COLOR and FORCE_COLOR).
IS_TTY_OUT=0
IS_TTY_ERR=0
[ -t 1 ] && [ "${TERM:-}" != "dumb" ] && IS_TTY_OUT=1
[ -t 2 ] && [ "${TERM:-}" != "dumb" ] && IS_TTY_ERR=1

USE_COLOR_OUT=0
USE_COLOR_ERR=0
if [ -z "${NO_COLOR:-}" ]; then
  if [ -n "${FORCE_COLOR:-}" ] && [ "${FORCE_COLOR:-0}" != "0" ]; then
    USE_COLOR_OUT=1
    USE_COLOR_ERR=1
  else
    USE_COLOR_OUT=$IS_TTY_OUT
    USE_COLOR_ERR=$IS_TTY_ERR
  fi
fi

if [ "$USE_COLOR_OUT" -eq 1 ]; then
  C_RESET=$'\033[0m'; C_BOLD=$'\033[1m'; C_DIM=$'\033[2m'
  C_RED=$'\033[31m'; C_GREEN=$'\033[32m'; C_YELLOW=$'\033[33m'
  C_CYAN=$'\033[36m'
else
  C_RESET=''; C_BOLD=''; C_DIM=''
  C_RED=''; C_GREEN=''; C_YELLOW=''
  C_CYAN=''
fi

if [ "$USE_COLOR_ERR" -eq 1 ]; then
  E_RESET=$'\033[0m'; E_BOLD=$'\033[1m'
  E_RED=$'\033[31m'
else
  E_RESET=''; E_BOLD=''
  E_RED=''
fi

LAB_VERBOSE=${LAB_VERBOSE:-0}

section() {
  printf '\n%s%s▸ %s%s\n' "$C_BOLD" "$C_CYAN" "$1" "$C_RESET"
}

step_start() {
  if [ "$IS_TTY_OUT" -eq 1 ]; then
    printf '  %s•%s %s...' "$C_DIM" "$C_RESET" "$1"
  fi
}

step_ok() {
  local msg="$1" detail="${2:-}"
  [ "$IS_TTY_OUT" -eq 1 ] && printf '\r\033[K'
  if [ -n "$detail" ]; then
    printf '  %s✓%s %s %s(%s)%s\n' "$C_GREEN" "$C_RESET" "$msg" "$C_DIM" "$detail" "$C_RESET"
  else
    printf '  %s✓%s %s\n' "$C_GREEN" "$C_RESET" "$msg"
  fi
}

step_skip() {
  local msg="$1" detail="${2:-}"
  [ "$IS_TTY_OUT" -eq 1 ] && printf '\r\033[K'
  if [ -n "$detail" ]; then
    printf '  %s–%s %s%s%s %s(%s)%s\n' "$C_DIM" "$C_RESET" "$C_DIM" "$msg" "$C_RESET" "$C_DIM" "$detail" "$C_RESET"
  else
    printf '  %s–%s %s%s%s\n' "$C_DIM" "$C_RESET" "$C_DIM" "$msg" "$C_RESET"
  fi
}

step_fail() {
  [ "$IS_TTY_OUT" -eq 1 ] && printf '\r\033[K'
  printf '  %s%s✗%s %s%s%s\n' "$E_RED" "$E_BOLD" "$E_RESET" "$E_RED" "$1" "$E_RESET" >&2
}

die() {
  [ "$IS_TTY_OUT" -eq 1 ] && printf '\r\033[K'
  printf '%s%s✗%s %s%s%s\n' "$E_RED" "$E_BOLD" "$E_RESET" "$E_RED" "$1" "$E_RESET" >&2
  exit "${2:-1}"
}

print_captured() {
  local label="$1" out="$2" line
  [ -z "$out" ] && return 0
  printf '    %s[%s output]%s\n' "$C_DIM" "$label" "$C_RESET"
  while IFS= read -r line; do
    printf '    %s│%s %s%s%s\n' "$C_DIM" "$C_RESET" "$C_DIM" "$line" "$C_RESET"
  done <<<"$out"
}

usage() {
  cat >&2 <<EOF
${E_BOLD}Usage:${E_RESET} scripts/lab/lab.sh <command> <version> [--tls]

${E_BOLD}Commands:${E_RESET}
  up       start the containers, configure replication, load data and the CMDB
  serve    build the server and start its three instances
  test     run the integration tests against the served lab
  run      up, serve, test
  status   list the containers and endpoints
  logs     show the primary server's log
  env      print shell exports for connecting to the lab
  down     remove the lab

${E_BOLD}Versions:${E_RESET} 10.6 | 10.11 | 11.4 | 11.8
${E_BOLD}Options:${E_RESET}  --tls (enforce verified TLS with ephemeral lab CA on target nodes)
${E_BOLD}Env:${E_RESET}      LAB_TLS=0|1 · LAB_VERBOSE=1 · NO_COLOR=1 · FORCE_COLOR=1
EOF
  exit 2
}

LAB_TLS_EXPLICIT=0
if [ "${LAB_TLS+set}" = "set" ]; then
  LAB_TLS_EXPLICIT=1
fi
LAB_TLS=${LAB_TLS:-0}

POSITIONAL=()
while [ "$#" -gt 0 ]; do
  case "$1" in
    --tls)
      LAB_TLS=1
      LAB_TLS_EXPLICIT=1
      shift
      ;;
    -h | --help)
      usage
      ;;
    -*)
      die "unknown option '$1'" 2
      ;;
    *)
      POSITIONAL+=("$1")
      shift
      ;;
  esac
done

ACTION=${POSITIONAL[0]:-}
VER=${POSITIONAL[1]:-}
if [ -z "$ACTION" ] || [ -z "$VER" ] || [ "${#POSITIONAL[@]}" -gt 2 ]; then
  usage
fi
case "$VER" in
  10.6)  BASE=31060 ;;
  10.11) BASE=31110 ;;
  11.4)  BASE=31140 ;;
  11.8)  BASE=31180 ;;
  *) die "unsupported version '$VER': expected 10.6, 10.11, 11.4 or 11.8" 2 ;;
esac
case "$LAB_TLS" in
  1 | true | TRUE | yes | YES) LAB_TLS=1 ;;
  0 | false | FALSE | no | NO | '') LAB_TLS=0 ;;
  *) die "unsupported LAB_TLS '$LAB_TLS': expected 0 or 1" 2 ;;
esac

V=$(echo "$VER" | tr -d .)                   # 11.8 -> 118
ROOT=$(cd "$(dirname "$0")/../.." && pwd)
LAB_DIR=${MCP_LAB_DIR:-/tmp/mariadb-ops-mcp-lab}
NET="mdb-lab-$V"
TARGET_IMG="docker.io/library/mariadb:$VER"
CMDB_IMG=${MCP_LAB_CMDB_IMAGE:-docker.io/library/mariadb:10.11}
SRV_IMG="docker.io/library/busybox:latest"

# Lab-only credentials.
LAB_PW='LabPass-12345'          # Target MariaDB svc_ai_ops_ro
LAB_ROOT_PW='LabRoot-12345'     # MariaDB root
LAB_OPS_PW='LabOps-12345'       # CMDB mcp_ops
LAB_REPL_PW='LabRepl-12345'     # Replication user

ROLES=(primary replica solo nops)
PORT_CMDB=$((BASE + 10))
PORT_MCP=$((BASE + 11))
PORT_MCP_BAD=$((BASE + 12))
PORT_MCP_SMALL=$((BASE + 13))

prefix() { echo "lab-$V"; }
name() { echo "lab-$V-$1"; }

port_of() {
  local i=0 r
  for r in "${ROLES[@]}"; do
    [ "$r" = "$1" ] && { echo $((BASE + 1 + i)); return; }
    i=$((i + 1))
  done
  return 1
}

container_uses_tls() {
  local cmd
  cmd=$(podman inspect -f '{{range .Config.Cmd}}{{.}} {{end}}' "$(name primary)" 2>/dev/null) || return 1
  case "$cmd" in
    *--ssl-cert=*) return 0 ;;
    *) return 1 ;;
  esac
}

ensure_tls_matches_lab() {
  [ -n "$(podman ps -aq -f name="^$(name primary)$")" ] || return 0
  if container_uses_tls; then
    if [ "$LAB_TLS" -ne 1 ]; then
      die "existing lab for $VER uses verified TLS; pass LAB_TLS=1/--tls or run 'down $VER' first"
    fi
  else
    if [ "$LAB_TLS" -eq 1 ]; then
      die "existing lab for $VER uses default TLS; run 'down $VER' first before starting with --tls"
    fi
  fi
}

detect_running_mode() {
  if [ -n "$(podman ps -aq -f name="^$(name primary)$")" ]; then
    if [ "$LAB_TLS_EXPLICIT" -eq 0 ]; then
      if container_uses_tls; then
        LAB_TLS=1
      else
        LAB_TLS=0
      fi
    else
      ensure_tls_matches_lab
    fi
  fi
}

# gen_tls_certs <dir> <ca_cn> <role...> generates an ephemeral CA and per-node
# server certificates readable by the official mariadb image (uid 999).
gen_tls_certs() {
  local tls_dir="$1" ca_cn="$2"
  shift 2
  local roles=("$@")
  local ready=1 r
  if [ ! -f "$tls_dir/ca.pem" ]; then
    ready=0
  fi
  for r in "${roles[@]}"; do
    if [ ! -f "$tls_dir/$r-cert.pem" ] || [ ! -f "$tls_dir/$r-key.pem" ]; then
      ready=0
      break
    fi
  done
  [ "$ready" -eq 1 ] && return 0

  rm -rf "$tls_dir"
  mkdir -p "$tls_dir"

  openssl req -x509 -newkey rsa:2048 -nodes -days 7 \
    -subj "/CN=${ca_cn}" \
    -keyout "$tls_dir/ca-key.pem" -out "$tls_dir/ca.pem" >/dev/null 2>&1

  for r in "${roles[@]}"; do
    local cname
    cname="$(name "$r")"
    cat >"$tls_dir/node.ext" <<EOF
basicConstraints=CA:FALSE
keyUsage=digitalSignature,keyEncipherment
extendedKeyUsage=serverAuth
subjectAltName=DNS:${cname},DNS:localhost,IP:127.0.0.1
EOF
    openssl req -newkey rsa:2048 -nodes \
      -subj "/CN=${cname}" \
      -keyout "$tls_dir/$r-key.pem" -out "$tls_dir/node.csr" >/dev/null 2>&1
    openssl x509 -req -in "$tls_dir/node.csr" -CA "$tls_dir/ca.pem" -CAkey "$tls_dir/ca-key.pem" \
      -CAcreateserial -out "$tls_dir/$r-cert.pem" -days 7 -extfile "$tls_dir/node.ext" >/dev/null 2>&1
    chmod 644 "$tls_dir/$r-cert.pem"
    chmod 400 "$tls_dir/$r-key.pem"
    # The official mariadb image runs as uid 999.
    podman unshare chown 999:999 "$tls_dir/$r-key.pem"
  done

  rm -f "$tls_dir"/*.csr "$tls_dir"/*.ext "$tls_dir"/*.srl "$tls_dir/ca-key.pem"
  chmod 644 "$tls_dir/ca.pem"
}

mariadb_tls_certs() {
  local tls_dir="$LAB_DIR/mariadb-tls-$V"
  step_start "Preparing MariaDB TLS certificates"
  gen_tls_certs "$tls_dir" "lab-$V-mariadb-ca" "${ROLES[@]}"
  step_ok "MariaDB TLS certificates ready"
}

cmdb_tls_certs() {
  local tls_dir="$LAB_DIR/cmdb-tls-$V"
  gen_tls_certs "$tls_dir" "lab-$V-cmdb-ca" cmdb
}

up() {
  local mode_desc="default"
  [ "$LAB_TLS" -eq 1 ] && mode_desc="verified TLS"
  section "Starting lab containers (MariaDB $VER · network $NET · TLS: $mode_desc)"
  ensure_tls_matches_lab
  mkdir -p "$LAB_DIR"

  if podman network exists "$NET" >/dev/null 2>&1; then
    step_skip "Network $NET" "already exists"
  else
    step_start "Creating network $NET"
    podman network create "$NET" >/dev/null
    step_ok "Network $NET created"
  fi

  local tls_dir="$LAB_DIR/mariadb-tls-$V"
  if [ "$LAB_TLS" -eq 1 ]; then
    mariadb_tls_certs
  fi

  local r started=0 existing=0
  for r in "${ROLES[@]}"; do
    local cname host_port
    cname="$(name "$r")"
    host_port="$(port_of "$r")"
    if [ -n "$(podman ps -aq -f name="^${cname}$")" ]; then
      step_skip "$cname" "already exists"
      existing=$((existing + 1))
      continue
    fi
    local cmd=()
    case "$r" in
      primary)
        cmd=(--server-id=101 --log-bin=mysql-bin --binlog-format=ROW --performance-schema=ON)
        ;;
      replica)
        cmd=(--server-id=102 --read-only=1 --log-bin=mysql-bin --binlog-format=ROW --performance-schema=ON)
        ;;
      solo)
        cmd=(--server-id=103 --log-bin=mysql-bin --binlog-format=ROW --performance-schema=ON)
        ;;
      nops)
        cmd=(--server-id=104 --performance-schema=OFF)
        ;;
    esac
    local extra_mounts=()
    if [ "$LAB_TLS" -eq 1 ]; then
      extra_mounts+=(-v "$tls_dir:/etc/mariadb-tls:ro")
      cmd+=(
        "--ssl-ca=/etc/mariadb-tls/ca.pem"
        "--ssl-cert=/etc/mariadb-tls/${r}-cert.pem"
        "--ssl-key=/etc/mariadb-tls/${r}-key.pem"
      )
    fi
    step_start "Starting $cname"
    podman run -d --name "$cname" --network "$NET" -p "127.0.0.1:${host_port}:3306" \
      -e MARIADB_ROOT_PASSWORD="$LAB_ROOT_PW" \
      "${extra_mounts[@]}" "$TARGET_IMG" "${cmd[@]}" >/dev/null
    step_ok "Started $cname" "127.0.0.1:${host_port}"
    started=$((started + 1))
  done

  if cmdb_up; then
    started=$((started + 1))
  else
    existing=$((existing + 1))
  fi
  printf '\n  %s✓%s %sContainers for %s ready%s %s(%d started, %d existing · network %s)%s\n' \
    "$C_GREEN" "$C_RESET" "$C_BOLD" "$VER" "$C_RESET" "$C_DIM" "$started" "$existing" "$NET" "$C_RESET"
}

# cmdb_up starts MariaDB with the schema, audit table, and service account from
# sql/, seeded with this lab's topology. Returns 0 if started, 1 if existing.
cmdb_up() {
  local cname
  cname="$(name cmdb)"
  if [ -n "$(podman ps -aq -f name="^${cname}$")" ]; then
    step_skip "$cname" "already exists"
    return 1
  fi
  step_start "Preparing CMDB TLS certificates & SQL init"
  cmdb_tls_certs
  local tls_dir="$LAB_DIR/cmdb-tls-$V"
  local init="$LAB_DIR/cmdb-init-$V"
  rm -rf "$init"
  mkdir -p "$init"
  cp "$ROOT/sql/01_cmdb_schema.sql" "$init/01-schema.sql"
  cp "$ROOT/sql/02_audit_table.sql" "$init/02-audit.sql"
  # Only extract the mcp_ops section from sql/03_grants.sql for the CMDB host.
  sed -n '1,/^-- 2\./p' "$ROOT/sql/03_grants.sql" \
    | sed -e "s/'mcp_ops'@'10\.20\.0\.%'/'mcp_ops'@'%'/g" \
          -e "s/<from-secret-store>/$LAB_OPS_PW/g" >"$init/03-grants.sql"
  sed -e "s/__V__/$V/g" "$ROOT/scripts/lab/seed.sql" >"$init/04-seed.sql"
  step_ok "CMDB TLS certificates & SQL init ready"

  step_start "Starting $cname"
  podman run -d --name "$cname" --network "$NET" -p "127.0.0.1:$PORT_CMDB:3306" \
    -v "$init:/docker-entrypoint-initdb.d:ro" \
    -v "$tls_dir:/etc/mysql/tls:ro" \
    -e MARIADB_ROOT_PASSWORD="$LAB_ROOT_PW" "$CMDB_IMG" \
    --ssl-ca=/etc/mysql/tls/ca.pem \
    --ssl-cert=/etc/mysql/tls/cmdb-cert.pem \
    --ssl-key=/etc/mysql/tls/cmdb-key.pem >/dev/null
  step_ok "Started $cname" "127.0.0.1:$PORT_CMDB"
  return 0
}

wait_mdb() {
  local role="$1" cname i elapsed
  cname="$(name "$role")"
  for i in $(seq 1 60); do
    if podman exec -e MYSQL_PWD="$LAB_ROOT_PW" "$cname" mariadb -uroot -h127.0.0.1 -e "SELECT 1" >/dev/null 2>&1; then
      elapsed=$((i - 1))
      if [ "$elapsed" -gt 0 ]; then
        step_ok "$cname ready" "${elapsed}s"
      else
        step_ok "$cname ready"
      fi
      return 0
    fi
    if [ "$IS_TTY_OUT" -eq 1 ]; then
      printf '\r\033[K  %s•%s Waiting for %s %s(%ds)%s' \
        "$C_CYAN" "$C_RESET" "$cname" "$C_DIM" "$i" "$C_RESET"
    fi
    sleep 1
  done
  step_fail "SETUP FAILED: $cname did not answer SELECT 1 within 60 s"
  exit 1
}

run_sql() {
  local role="$1" sql="$2"
  podman exec -i -e MYSQL_PWD="$LAB_ROOT_PW" "$(name "$role")" mariadb -uroot -h127.0.0.1 <<<"$sql"
}

setup() {
  local r out rc=0 t0 elapsed
  section "Initializing replication & seeding data (MariaDB $VER)"
  for r in "${ROLES[@]}"; do wait_mdb "$r"; done

  step_start "Configuring primary/replica GTID replication"
  t0=$(date +%s)
  out=$(run_sql primary "
    CREATE USER IF NOT EXISTS 'repl'@'%' IDENTIFIED BY '$LAB_REPL_PW';
    GRANT REPLICATION SLAVE ON *.* TO 'repl'@'%';
    FLUSH PRIVILEGES;
  " 2>&1) || rc=$?
  [ "$rc" -eq 0 ] || { step_fail "SETUP FAILED: replication user on primary"; print_captured primary "$out" >&2; exit "$rc"; }

  local repl_status
  repl_status=$(podman exec -e MYSQL_PWD="$LAB_ROOT_PW" "$(name replica)" \
    mariadb -uroot -h127.0.0.1 -N -e "SHOW ALL REPLICAS STATUS" 2>/dev/null || true)
  if [ -z "$repl_status" ]; then
    local ssl_opts=""
    if [ "$LAB_TLS" -eq 1 ]; then
      ssl_opts=", MASTER_SSL=1, MASTER_SSL_CA='/etc/mariadb-tls/ca.pem'"
    fi
    out=$(run_sql replica "
      STOP SLAVE;
      RESET SLAVE ALL;
      CHANGE MASTER TO
        MASTER_HOST='$(name primary)',
        MASTER_PORT=3306,
        MASTER_USER='repl',
        MASTER_PASSWORD='$LAB_REPL_PW',
        MASTER_USE_GTID=slave_pos${ssl_opts};
      START SLAVE;
    " 2>&1) || rc=$?
    [ "$rc" -eq 0 ] || { step_fail "SETUP FAILED: CHANGE MASTER TO on replica"; print_captured replica "$out" >&2; exit "$rc"; }
  fi

  local i repl_ok=0
  for i in $(seq 1 30); do
    local st
    st=$(podman exec -e MYSQL_PWD="$LAB_ROOT_PW" "$(name replica)" \
      mariadb -uroot -h127.0.0.1 -e "SHOW SLAVE STATUS\G" 2>/dev/null || true)
    if printf '%s\n' "$st" | grep -q 'Slave_IO_Running: Yes' && printf '%s\n' "$st" | grep -q 'Slave_SQL_Running: Yes'; then
      repl_ok=1
      break
    fi
    sleep 1
  done
  [ "$repl_ok" -eq 1 ] || die "SETUP FAILED: replication threads did not reach Yes within 30 s"
  elapsed=$(($(date +%s) - t0))
  step_ok "Primary/replica replication running" "${elapsed}s"

  local target_sql
  target_sql=$(sed -e "s/__LAB_PW__/$LAB_PW/g" "$ROOT/scripts/lab/setup/target.sql")
  for r in primary solo nops; do
    step_start "Seeding schemas & svc_ai_ops_ro on $(name "$r")"
    rc=0
    out=$(run_sql "$r" "$target_sql" 2>&1) || rc=$?
    if [ "$rc" -ne 0 ]; then
      step_fail "SETUP FAILED: seeding $(name "$r") (exit $rc)"
      print_captured "$r" "$out" >&2
      exit "$rc"
    fi
    [ "$LAB_VERBOSE" = "1" ] && [ -n "$out" ] && print_captured "$r" "$out"
    step_ok "Seeded $(name "$r")"
  done

  step_start "Waiting for replica to apply seed data"
  local synced=0
  for i in $(seq 1 30); do
    local cnt
    cnt=$(podman exec -e MYSQL_PWD="$LAB_ROOT_PW" "$(name replica)" \
      mariadb -uroot -h127.0.0.1 -N -e "SELECT COUNT(*) FROM orders.orders" 2>/dev/null || echo 0)
    if [ "${cnt:-0}" -ge 50 ]; then
      synced=1
      break
    fi
    sleep 1
  done
  [ "$synced" -eq 1 ] || die "SETUP FAILED: replica did not receive seeded orders.orders rows"
  step_ok "Replica synced"

  # Warm performance_schema statement digests and index usage counters.
  for r in primary replica solo; do
    run_sql "$r" "
      SELECT COUNT(*) FROM orders.orders WHERE customer_id = 101;
      SELECT COUNT(*) FROM orders.orders WHERE status = 'paid';
      SELECT COUNT(*) FROM orders.order_items WHERE order_id = 1;
    " >/dev/null 2>&1 || true
  done

  local cmdb_ok=0
  for i in $(seq 1 90); do
    if podman exec -e MYSQL_PWD="$LAB_OPS_PW" "$(name cmdb)" mariadb -umcp_ops -h127.0.0.1 \
        --ssl-ca=/etc/mysql/tls/ca.pem --ssl-verify-server-cert -N -e \
        'SELECT COUNT(*) FROM agent_cmdb.mariadb_servers' >/dev/null 2>&1; then
      cmdb_ok=1
      elapsed=$((i - 1))
      if [ "$elapsed" -gt 0 ]; then
        step_ok "MariaDB CMDB seeded & ready" "${elapsed}s"
      else
        step_ok "MariaDB CMDB seeded & ready"
      fi
      break
    fi
    if [ "$IS_TTY_OUT" -eq 1 ]; then
      printf '\r\033[K  %s•%s Waiting for MariaDB CMDB init %s(%ds)%s' \
        "$C_CYAN" "$C_RESET" "$C_DIM" "$i" "$C_RESET"
    fi
    sleep 1
  done
  [ "$cmdb_ok" -eq 1 ] || die "SETUP FAILED: the CMDB was not loaded within 90 s"
  printf '\n  %s✓%s %sLab for %s is set up%s\n' "$C_GREEN" "$C_RESET" "$C_BOLD" "$VER" "$C_RESET"
}

serve() {
  local mode_desc="default"
  [ "$LAB_TLS" -eq 1 ] && mode_desc="verified TLS"
  section "Serving mariadb-ops-mcp ($VER · TLS: $mode_desc)"
  ensure_tls_matches_lab

  step_start "Building mariadb-ops-mcp binary"
  (cd "$ROOT" && make -s build)
  chmod 755 "$ROOT/bin/mariadb-ops-mcp"
  step_ok "Built bin/mariadb-ops-mcp"

  step_start "Replacing previous server containers"
  unserve
  step_ok "Cleared previous server containers"

  local common=(
    -e CMDB_DSN="mcp_ops:${LAB_OPS_PW}@tcp($(name cmdb):3306)/agent_cmdb?tls=skip-verify"
    -e CMDB_CACHE_TTL_SECONDS=5
    -e LISTEN_ADDR=0.0.0.0:8080
    -e MCP_TRANSPORT=http
    -e MARIADB_USERNAME=svc_ai_ops_ro
    -v "$ROOT/bin/mariadb-ops-mcp:/mariadb-ops-mcp:ro"
    --entrypoint /mariadb-ops-mcp
  )

  if [ "$LAB_TLS" -eq 1 ]; then
    mariadb_tls_certs
    local tls_dir="$LAB_DIR/mariadb-tls-$V"
    common+=(
      -v "$tls_dir:/etc/mariadb-tls:ro"
      -e MARIADB_TLS_CA_FILE=/etc/mariadb-tls/ca.pem
      -e MARIADB_TLS_MODE=verify-full
    )
  else
    common+=(-e MARIADB_TLS_MODE=preferred)
  fi

  # Staging uses MARIADB_PASSWORD_STAGING to exercise per-tier password overrides.
  # TRUST_PROXY=true lets gateway-asserted caller headers reach the server log.
  step_start "Starting $(name mcp)"
  podman run -d --name "$(name mcp)" --network "$NET" -p "127.0.0.1:$PORT_MCP:8080" \
    "${common[@]}" \
    -e MARIADB_PASSWORD="$LAB_PW" \
    -e MARIADB_PASSWORD_STAGING="$LAB_PW" \
    -e TRUST_PROXY=true "$SRV_IMG" >/dev/null
  step_ok "Started $(name mcp)" "127.0.0.1:$PORT_MCP"

  step_start "Starting $(name mcp-badauth)"
  podman run -d --name "$(name mcp-badauth)" --network "$NET" -p "127.0.0.1:$PORT_MCP_BAD:8080" \
    "${common[@]}" \
    -e MARIADB_PASSWORD="not-the-password" "$SRV_IMG" >/dev/null
  step_ok "Started $(name mcp-badauth)" "127.0.0.1:$PORT_MCP_BAD"

  step_start "Starting $(name mcp-smallcap)"
  podman run -d --name "$(name mcp-smallcap)" --network "$NET" -p "127.0.0.1:$PORT_MCP_SMALL:8080" \
    "${common[@]}" \
    -e MARIADB_PASSWORD="$LAB_PW" \
    -e MAX_PAYLOAD_BYTES=4096 "$SRV_IMG" >/dev/null
  step_ok "Started $(name mcp-smallcap)" "127.0.0.1:$PORT_MCP_SMALL"

  printf '\n  %s%-14s %-26s %s%s\n' "$C_BOLD" "INSTANCE" "ENDPOINT" "NOTES" "$C_RESET"
  printf '  %s────────────   ────────────────────────   ─────────────────────────────%s\n' "$C_DIM" "$C_RESET"
  printf '  %-14s %s%-26s%s %s%s%s\n' "mcp" "$C_CYAN" "http://127.0.0.1:$PORT_MCP" "$C_RESET" "$C_DIM" "valid auth ($mode_desc), TRUST_PROXY=true" "$C_RESET"
  printf '  %-14s %s%-26s%s %s%s%s\n' "mcp-badauth" "$C_CYAN" "http://127.0.0.1:$PORT_MCP_BAD" "$C_RESET" "$C_DIM" "invalid password" "$C_RESET"
  printf '  %-14s %s%-26s%s %s%s%s\n' "mcp-smallcap" "$C_CYAN" "http://127.0.0.1:$PORT_MCP_SMALL" "$C_RESET" "$C_DIM" "MAX_PAYLOAD_BYTES=4096" "$C_RESET"
}

unserve() {
  local n
  for n in mcp mcp-badauth mcp-smallcap; do
    remove_container "$n" || true
  done
}

# sleepers starts bounded long-running queries on primary and solo so
# get_processlist observes an active statement and verifies literal redaction.
sleepers() {
  local r
  for r in primary solo; do
    podman exec -d -e MYSQL_PWD="$LAB_PW" "$(name "$r")" mariadb -usvc_ai_ops_ro -h127.0.0.1 orders \
      -e "SELECT id, note FROM orders WHERE note = 'sensitive-lab-token' OR SLEEP(45) = 0 LIMIT 1" \
      >/dev/null 2>&1 || true
  done
}

colorize_gotest() {
  if [ "$USE_COLOR_OUT" -eq 0 ]; then
    cat
    return
  fi
  awk \
    -v c_reset="$C_RESET" -v c_bold="$C_BOLD" -v c_dim="$C_DIM" \
    -v c_red="$C_RED" -v c_green="$C_GREEN" -v c_yellow="$C_YELLOW" \
    -v c_cyan="$C_CYAN" '
  {
    line = $0
    if (line ~ /^=== (RUN|PAUSE|CONT)/) {
      print c_cyan line c_reset
    } else if (line ~ /^[[:space:]]*--- PASS:/ || line ~ /^PASS$/ || line ~ /^ok[[:space:]]/) {
      print c_green c_bold line c_reset
    } else if (line ~ /^[[:space:]]*--- FAIL:/ || line ~ /^FAIL([[:space:]]|$)/) {
      print c_red c_bold line c_reset
    } else if (line ~ /^[[:space:]]*--- SKIP:/) {
      print c_yellow line c_reset
    } else if (line ~ /^\?[[:space:]]/) {
      print c_dim line c_reset
    } else {
      print line
    }
    fflush()
  }'
}

run_tests() {
  local i ready=0
  detect_running_mode
  local mode_desc="default"
  [ "$LAB_TLS" -eq 1 ] && mode_desc="verified TLS"
  section "Running integration suite (MariaDB $VER · TLS: $mode_desc)"

  step_start "Starting background sleeper queries"
  sleepers
  step_ok "Background sleeper queries started"

  for i in $(seq 1 30); do
    if curl -fsS "http://127.0.0.1:$PORT_MCP/healthz" >/dev/null 2>&1; then
      ready=1
      if [ "$i" -gt 1 ]; then
        step_ok "Server /healthz ready" "$((i - 1))s"
      else
        step_ok "Server /healthz ready"
      fi
      break
    fi
    if [ "$IS_TTY_OUT" -eq 1 ]; then
      printf '\r\033[K  %s•%s Waiting for server /healthz %s(%ds)%s' \
        "$C_CYAN" "$C_RESET" "$C_DIM" "$i" "$C_RESET"
    fi
    sleep 1
  done
  [ "$ready" -eq 1 ] || die "server at http://127.0.0.1:$PORT_MCP did not answer /healthz within 30 s"

  printf '\n'
  local test_rc=0
  MCP_ITEST_URL="http://127.0.0.1:$PORT_MCP" \
  MCP_ITEST_BADAUTH_URL="http://127.0.0.1:$PORT_MCP_BAD" \
  MCP_ITEST_SMALLCAP_URL="http://127.0.0.1:$PORT_MCP_SMALL" \
  MCP_ITEST_CMDB_ROOT_DSN="root:${LAB_ROOT_PW}@tcp(127.0.0.1:$PORT_CMDB)/agent_cmdb?tls=skip-verify&parseTime=true" \
  MCP_ITEST_PRIMARY_DSN="root:${LAB_ROOT_PW}@tcp(127.0.0.1:$(port_of primary))/orders?tls=preferred&parseTime=true" \
  MCP_ITEST_SOLO_DSN="root:${LAB_ROOT_PW}@tcp(127.0.0.1:$(port_of solo))/orders?tls=preferred&parseTime=true" \
  MCP_ITEST_CMDB_TLS_CA_FILE="$LAB_DIR/cmdb-tls-$V/ca.pem" \
  MCP_ITEST_PREFIX="$(prefix)" \
  MCP_ITEST_VERSION="$VER" \
  MCP_ITEST_MARIADB_PASSWORD="$LAB_PW" \
  MCP_ITEST_TLS="$LAB_TLS" \
    go test -tags=integration -count=1 -run TestLab -timeout 10m -v ./test/integration/... 2>&1 \
    | colorize_gotest || test_rc=$?

  printf '\n'
  if [ "$test_rc" -ne 0 ]; then
    step_fail "Integration suite failed (exit $test_rc)"
    exit "$test_rc"
  fi
  step_ok "Integration suite passed"

  local callers
  callers=$(grep -c '"caller":\?"lab-agent"' <(podman logs "$(name mcp)" 2>&1)) || true
  [ "${callers:-0}" -gt 0 ] || die "the caller identity did not reach the server's log"
  step_ok "Caller identity logged" "$callers lines"
}

remove_container() {
  local n
  n="$(name "$1")"
  [ -n "$(podman ps -aq -f name="^$n$")" ] || return 0
  timeout --kill-after=10 60 podman rm -f -t 1 "$n" >/dev/null 2>&1 || true
  [ -z "$(podman ps -aq -f name="^$n$")" ] && return 0
  timeout --kill-after=10 60 podman rm -f -t 0 "$n" >&2 || true
  [ -z "$(podman ps -aq -f name="^$n$")" ]
}

down() {
  local r cname stuck=() removed=0 absent=0
  section "Tearing down lab (MariaDB $VER)"
  for r in mcp mcp-badauth mcp-smallcap replica primary solo nops cmdb; do
    cname="$(name "$r")"
    if [ -z "$(podman ps -aq -f name="^${cname}$")" ]; then
      absent=$((absent + 1))
      continue
    fi
    step_start "Removing $cname"
    if remove_container "$r"; then
      step_ok "Removed $cname"
      removed=$((removed + 1))
    else
      step_fail "Failed to remove $cname"
      stuck+=("$r")
    fi
  done
  if [ ${#stuck[@]} -gt 0 ]; then
    die "Could not remove: ${stuck[*]}. The lab for $VER is not gone."
  fi
  if podman network exists "$NET" >/dev/null 2>&1; then
    podman network rm "$NET" >/dev/null 2>&1 || true
    step_ok "Removed network $NET"
  fi
  local d
  for d in "$LAB_DIR/cmdb-tls-$V" "$LAB_DIR/cmdb-init-$V" "$LAB_DIR/mariadb-tls-$V"; do
    if [ -d "$d" ]; then
      podman unshare rm -rf "$d" >/dev/null 2>&1 || rm -rf "$d"
      step_ok "Removed directory" "$d"
    fi
  done
  printf '\n  %s✓%s %sLab for %s removed%s %s(%d container(s) removed, %d already absent)%s\n' \
    "$C_GREEN" "$C_RESET" "$C_BOLD" "$VER" "$C_RESET" "$C_DIM" "$removed" "$absent" "$C_RESET"
}

endpoint_of() {
  local role="$1" p
  case "$role" in
    cmdb) echo "127.0.0.1:$PORT_CMDB" ;;
    mcp) echo "http://127.0.0.1:$PORT_MCP" ;;
    mcp-badauth) echo "http://127.0.0.1:$PORT_MCP_BAD" ;;
    mcp-smallcap) echo "http://127.0.0.1:$PORT_MCP_SMALL" ;;
    *)
      if p=$(port_of "$role"); then
        echo "127.0.0.1:$p"
      else
        echo "-"
      fi
      ;;
  esac
}

status() {
  local r cname state endpoint state_col running=0 total=0
  detect_running_mode
  local mode_desc="default"
  [ "$LAB_TLS" -eq 1 ] && mode_desc="verified TLS"
  section "Lab Status — MariaDB $VER (network: $NET · TLS: $mode_desc)"
  printf '  %s%-14s %-21s %-10s %s%s\n' "$C_BOLD" "ROLE" "CONTAINER" "STATE" "ENDPOINT" "$C_RESET"
  printf '  %s────────────   ───────────────────   ────────   ──────────────────────%s\n' "$C_DIM" "$C_RESET"
  for r in "${ROLES[@]}" cmdb mcp mcp-badauth mcp-smallcap; do
    cname="$(name "$r")"
    state="$(podman inspect -f '{{.State.Status}}' "$cname" 2>/dev/null || echo missing)"
    endpoint="$(endpoint_of "$r")"
    total=$((total + 1))
    case "$state" in
      running)
        state_col="$C_GREEN"
        running=$((running + 1))
        ;;
      exited | dead | removing)
        state_col="$C_RED"
        ;;
      created | paused | restarting)
        state_col="$C_YELLOW"
        ;;
      *)
        state_col="$C_DIM"
        ;;
    esac
    printf '  %-14s %-21s %s%-10s%s %s%s%s\n' \
      "$r" "$cname" "$state_col" "$state" "$C_RESET" "$C_DIM" "$endpoint" "$C_RESET"
  done
  local sum_col="$C_YELLOW"
  [ "$running" -eq "$total" ] && sum_col="$C_GREEN"
  [ "$running" -eq 0 ] && sum_col="$C_DIM"
  printf '\n  %s%d/%d containers running%s\n' "$sum_col" "$running" "$total" "$C_RESET"
}

format_logs() {
  if [ "$USE_COLOR_OUT" -eq 0 ]; then
    cat
    return
  fi
  if command -v jq >/dev/null 2>&1; then
    jq -R -r \
      --arg c_reset "$C_RESET" --arg c_bold "$C_BOLD" --arg c_dim "$C_DIM" \
      --arg c_red "$C_RED" --arg c_green "$C_GREEN" --arg c_yellow "$C_YELLOW" \
      --arg c_cyan "$C_CYAN" '
      (try fromjson catch null) as $j
      | if ($j | type) == "object" and ($j | has("msg")) then
          (($j.time // "") | sub("\\.[0-9]+"; "")) as $t
          | (($j.level // "INFO") | tostring) as $lvl
          | (($lvl + "     ")[0:5]) as $lvl_pad
          | (if $lvl == "ERROR" then $c_red + $c_bold
             elif $lvl == "WARN" then $c_yellow
             elif $lvl == "DEBUG" then $c_dim
             else $c_green end) as $lc
          | ($j | del(.time, .level, .msg) | to_entries
             | map($c_cyan + .key + $c_reset + "=" + $c_dim + (if (.value | type) == "string" then .value else (.value | tojson) end) + $c_reset)
             | join(" ")) as $fields
          | ($c_dim + $t + $c_reset + " " + $lc + $lvl_pad + $c_reset + " " + $c_bold + ($j.msg | tostring) + $c_reset + (if $fields != "" then " " + $fields else "" end))
        else
          .
        end
    '
    return
  fi
  awk \
    -v c_reset="$C_RESET" -v c_bold="$C_BOLD" -v c_dim="$C_DIM" \
    -v c_red="$C_RED" -v c_green="$C_GREEN" -v c_yellow="$C_YELLOW" '
  {
    line = $0
    if (line ~ /^\{/ && line ~ /"level":/) {
      gsub(/"level":"ERROR"/, c_red c_bold "&" c_reset, line)
      gsub(/"level":"WARN"/, c_yellow "&" c_reset, line)
      gsub(/"level":"INFO"/, c_green "&" c_reset, line)
      gsub(/"level":"DEBUG"/, c_dim "&" c_reset, line)
      if (match(line, /"time":"[^"]*"/)) {
        t = substr(line, RSTART, RLENGTH)
        line = substr(line, 1, RSTART - 1) c_dim t c_reset substr(line, RSTART + RLENGTH)
      }
    }
    print line
    fflush()
  }'
}

logs() {
  podman logs "$(name mcp)" 2>&1 | format_logs
}

print_env() {
  detect_running_mode
  cat <<EOF
export MCP_ITEST_URL="http://127.0.0.1:${PORT_MCP}"
export MCP_ITEST_BADAUTH_URL="http://127.0.0.1:${PORT_MCP_BAD}"
export MCP_ITEST_SMALLCAP_URL="http://127.0.0.1:${PORT_MCP_SMALL}"
export MCP_ITEST_CMDB_ROOT_DSN="root:${LAB_ROOT_PW}@tcp(127.0.0.1:${PORT_CMDB})/agent_cmdb?tls=skip-verify&parseTime=true"
export MCP_ITEST_PRIMARY_DSN="root:${LAB_ROOT_PW}@tcp(127.0.0.1:$(port_of primary))/orders?tls=preferred&parseTime=true"
export MCP_ITEST_SOLO_DSN="root:${LAB_ROOT_PW}@tcp(127.0.0.1:$(port_of solo))/orders?tls=preferred&parseTime=true"
export MCP_ITEST_CMDB_TLS_CA_FILE="${LAB_DIR}/cmdb-tls-${V}/ca.pem"
export MCP_ITEST_PREFIX="$(prefix)"
export MCP_ITEST_VERSION="${VER}"
export MCP_ITEST_MARIADB_PASSWORD="${LAB_PW}"
export MCP_ITEST_TLS="${LAB_TLS}"
export CMDB_DSN="mcp_ops:${LAB_OPS_PW}@tcp(127.0.0.1:${PORT_CMDB})/agent_cmdb?tls=skip-verify&parseTime=true"
export MARIADB_USERNAME="svc_ai_ops_ro"
export MARIADB_PASSWORD="${LAB_PW}"
EOF
  if [ "$LAB_TLS" -eq 1 ]; then
    cat <<EOF
export MARIADB_TLS_CA_FILE="${LAB_DIR}/mariadb-tls-${V}/ca.pem"
export MARIADB_TLS_MODE="verify-full"
EOF
  else
    cat <<EOF
export MARIADB_TLS_MODE="preferred"
EOF
  fi
}

case "$ACTION" in
  up) up; setup ;;
  serve) serve ;;
  test) run_tests ;;
  run) up; setup; serve; run_tests ;;
  status) status ;;
  logs) logs ;;
  env) print_env ;;
  down) down ;;
  *) die "unknown action '$ACTION': expected up|serve|test|run|status|logs|env|down" 2 ;;
esac
