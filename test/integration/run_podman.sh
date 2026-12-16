#!/usr/bin/env bash
set -euo pipefail

# Spins up Podman MariaDB 10.6, 10.11, 11.4, and 11.8 containers, initializes CMDB + grants,
# runs `go test -tags=integration`, and cleans up on exit.

ROOT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
NET_NAME="mdb-ops-it-net"
CONTAINERS=()

cleanup() {
  for c in "${CONTAINERS[@]}"; do
    podman rm -f "$c" >/dev/null 2>&1 || true
  done
  podman network rm "$NET_NAME" >/dev/null 2>&1 || true
}
trap cleanup EXIT

podman network create "$NET_NAME" >/dev/null 2>&1 || true

start_mdb() {
  local name="$1" image="$2" port="$3" server_id="$4" extra_args="${5:-}"
  CONTAINERS+=("$name")
  podman run -d --name "$name" --network "$NET_NAME" -p "127.0.0.1:${port}:3306" \
    -e MARIADB_ROOT_PASSWORD=rootpass \
    "$image" \
    --server-id="$server_id" --log-bin=mysql-bin --binlog-format=ROW $extra_args >/dev/null
}

wait_mdb() {
  local name="$1"
  for _ in $(seq 1 45); do
    if podman exec "$name" mariadb -uroot -prootpass -e "SELECT 1" >/dev/null 2>&1; then
      return 0
    fi
    sleep 1
  done
  echo "Timed out waiting for $name" >&2
  return 1
}

start_mdb "it-mdb-106"  "docker.io/library/mariadb:10.6"  13306 106 "--performance-schema=ON"
start_mdb "it-mdb-1011" "docker.io/library/mariadb:10.11" 13311 111 "--performance-schema=OFF"
start_mdb "it-mdb-114"  "docker.io/library/mariadb:11.4"  13314 114 "--performance-schema=ON"
start_mdb "it-mdb-118-p" "docker.io/library/mariadb:11.8" 13318 1181 "--performance-schema=ON"
start_mdb "it-mdb-118-r" "docker.io/library/mariadb:11.8" 13319 1182 "--read-only=1 --performance-schema=ON"

for c in "${CONTAINERS[@]}"; do
  wait_mdb "$c"
done

# Configure replication between it-mdb-118-p and it-mdb-118-r
podman exec it-mdb-118-p mariadb -uroot -prootpass -e "CREATE USER IF NOT EXISTS 'repl'@'%' IDENTIFIED BY 'replpass'; GRANT REPLICATION SLAVE ON *.* TO 'repl'@'%';"
podman exec it-mdb-118-r mariadb -uroot -prootpass -e "CHANGE MASTER TO MASTER_HOST='it-mdb-118-p', MASTER_USER='repl', MASTER_PASSWORD='replpass', MASTER_USE_GTID=slave_pos; START SLAVE;"

# Seed sample schemas & svc_ai_ops_ro on each target node
for c in "${CONTAINERS[@]}"; do
  if [[ "$c" == "it-mdb-118-r" ]]; then
    continue # replicated from primary
  fi
  podman exec -i "$c" mariadb -uroot -prootpass <<'SQL'
CREATE DATABASE IF NOT EXISTS orders;
CREATE TABLE IF NOT EXISTS orders.orders (id INT PRIMARY KEY AUTO_INCREMENT, note VARCHAR(64));
INSERT IGNORE INTO orders.orders (id, note) VALUES (1, 'seed');

CREATE DATABASE IF NOT EXISTS restricted_db;
CREATE TABLE IF NOT EXISTS restricted_db.secrets (id INT PRIMARY KEY, secret VARCHAR(64));

CREATE USER IF NOT EXISTS 'svc_ai_ops_ro'@'%' IDENTIFIED BY 'ro_secret';
GRANT PROCESS, REPLICA MONITOR, BINLOG MONITOR, SHOW DATABASES, SHOW VIEW, REFERENCES ON *.* TO 'svc_ai_ops_ro'@'%';
GRANT SELECT ON performance_schema.* TO 'svc_ai_ops_ro'@'%';
GRANT SELECT ON orders.* TO 'svc_ai_ops_ro'@'%';
SQL
done

# Initialize CMDB on it-mdb-106
podman exec -i it-mdb-106 mariadb -uroot -prootpass < "${ROOT_DIR}/sql/01_cmdb_schema.sql"
podman exec -i it-mdb-106 mariadb -uroot -prootpass < "${ROOT_DIR}/sql/02_audit_table.sql"
podman exec -i it-mdb-106 mariadb -uroot -prootpass <<'SQL'
CREATE USER IF NOT EXISTS 'mcp_ops'@'%' IDENTIFIED BY 'cmdb_secret';
GRANT SELECT ON agent_cmdb.mariadb_deployments TO 'mcp_ops'@'%';
GRANT SELECT ON agent_cmdb.mariadb_servers     TO 'mcp_ops'@'%';
GRANT INSERT ON agent_cmdb.mcp_audit_log       TO 'mcp_ops'@'%';

USE agent_cmdb;
INSERT INTO mariadb_deployments (name, env_tier, mode, ro_endpoint) VALUES
  ('dep-106',  'dev',  'standalone', NULL),
  ('dep-1011', 'dev',  'standalone', NULL),
  ('dep-114',  'staging', 'standalone', NULL),
  ('dep-118',  'prod', 'primary_replica', NULL);

INSERT INTO mariadb_servers (name, fqdn, port, deployment_name) VALUES
  ('mdb-106',   '127.0.0.1', 13306, 'dep-106'),
  ('mdb-1011',  '127.0.0.1', 13311, 'dep-1011'),
  ('mdb-114',   '127.0.0.1', 13314, 'dep-114'),
  ('mdb-118-p', '127.0.0.1', 13318, 'dep-118'),
  ('mdb-118-r', '127.0.0.1', 13319, 'dep-118');
SQL

export CMDB_DSN="mcp_ops:cmdb_secret@tcp(127.0.0.1:13306)/agent_cmdb"
export IT_CMDB_DSN="$CMDB_DSN"
export MARIADB_USERNAME="svc_ai_ops_ro"
export MARIADB_PASSWORD="ro_secret"
export IT_STANDALONE_SERVERS="mdb-106:13306,mdb-1011:13311,mdb-114:13314"
export IT_PRIMARY_NAME="mdb-118-p:13318"
export IT_REPLICA_NAME="mdb-118-r:13319"
export IT_PROD_PRIMARY_NAME="mdb-118-p:13318"

cd "$ROOT_DIR"
go test -tags=integration -v ./test/integration/...
