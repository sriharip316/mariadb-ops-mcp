# mariadb-ops-mcp

A centralized, strictly **read-only** [Model Context Protocol (MCP)](https://modelcontextprotocol.io/) server in Go for diagnosing MariaDB **10.6+** fleets across **standalone** and **primary/replica** deployments.

Given a `server_name` (or `host:port`), `mariadb-ops-mcp` resolves deployment metadata from a shared MariaDB CMDB (`agent_cmdb`), probes the live node role, executes curated read-only diagnostic queries with strict timeouts and SQL guardrails, redacts literals, caps payloads for LLM context windows, and writes an asynchronous audit trail.

See [SPEC.md](SPEC.md) for the complete technical specification.

## Key Features

- **13 Read-Only Diagnostic Tools:** Engine metrics, system variables, InnoDB health, replication status, active processlist, lock waits, top statement digests, database/table/index statistics, and normalized `EXPLAIN` / `ANALYZE FORMAT=JSON` query plans.
- **Version-Aware Across MariaDB 10.6 – 11.8 LTS:** Handles `GLOBAL_STATUS` counter drift, `performance_schema` / `userstat` telemetry availability, and `EXPLAIN FORMAT=JSON` structural differences across 10.6, 10.11, 11.4, and 11.8. Fails fast with `UNSUPPORTED_VERSION` on MariaDB `< 10.6` or non-MariaDB servers, and refuses Galera nodes (`wsrep_on = ON`) with `TOOL_NOT_APPLICABLE`.
- **Live Role Resolution & Routing:** Determines `STANDALONE`, `PRIMARY`, or `REPLICA` live on each node (no stale CMDB role column). Node-scoped tools inspect the exact requested instance; `explain_query` routes to a live-verified `REPLICA` (or `ro_endpoint`) by default and blocks `analyze` on `prod` primaries/standalones unless `confirm_prod_execution: true` is provided.
- **Hard Guardrails Enforced in Code:**
  - **Dual Deadlines:** Pairs Go `context.WithTimeout` with statement-scoped `SET STATEMENT max_statement_time=<sec> FOR ...` so timed-out queries are terminated inside MariaDB rather than left running in `PROCESSLIST`.
  - **SQL AST Allowlist (`explain_query`):** Parses input with `github.com/pingcap/tidb/pkg/parser` before touching MariaDB—permits only a single `SELECT` / `SetOprStmt` (including `WITH` CTEs), blocks DML/DDL, `INTO OUTFILE`, locking clauses, conditional comments, and every function outside an allowlist of pure MariaDB built-ins (stored functions, UDFs, schema-qualified calls, and side-effect functions such as `SLEEP`, `GET_LOCK`, `LOAD_FILE`, `MASTER_GTID_WAIT` are rejected; see SPEC §4.2), and wraps execution in `tx_read_only=1`.
  - **Literal Redaction & Context-Safe Payloads:** Redacts string and numeric literals in `PROCESSLIST`, lock waits, and InnoDB deadlock output, and truncates serialized envelopes at `MAX_PAYLOAD_BYTES` (default `32768` bytes).
  - **Concurrency & Pool Limits:** Caps in-flight queries (`MAX_INFLIGHT_GLOBAL=8`, `MAX_INFLIGHT_PER_DEPLOYMENT=2`) and maintains an LRU `*sql.DB` pool map (`CLIENT_POOL_MAX=50`) with `MultiStatements=false` and `InterpolateParams=false`.
- **Dual Transport:** Streamable HTTP (`/mcp` plus `/healthz` and `/readyz`) for centralized gateway deployments, or `stdio` for local sidecar usage.

## Architecture

```text
MCP Client / Agent Orchestrator
        │  (Streamable HTTP /mcp or stdio)
        ▼
  mariadb-ops-mcp
        ├─ 1. Validate inputs, limits, RE2 patterns & SQL AST
        ├─ 2. Resolve server_name ──► MariaDB CMDB (agent_cmdb, 5m TTL cache)
        ├─ 3. Acquire global & per-deployment concurrency slots
        ├─ 4. Probe live node (VERSION, @@read_only, @@wsrep_on, telemetry)
        ├─ 5. Execute query via LRU *sql.DB pool with dual timeout
        ├─ 6. Redact literals, normalize output & cap envelope (<= 32 KB)
        └─ 7. Enqueue async audit record ──► agent_cmdb.mcp_audit_log
```

## Prerequisites & Database Setup

- **Go:** `1.27+` (see [go.mod](go.mod)) to build from source.
- **CMDB Database:** MariaDB `10.2.1+` (validated on `10.6`–`11.8`).
- **Target Instances:** MariaDB `10.6+` (standalone or primary/replica).

Apply the SQL setup scripts in order against your CMDB server and target instances:

1. [sql/01_cmdb_schema.sql](sql/01_cmdb_schema.sql) — Creates `agent_cmdb.mariadb_deployments` and `agent_cmdb.mariadb_servers`.
2. [sql/02_audit_table.sql](sql/02_audit_table.sql) — Creates `agent_cmdb.mcp_audit_log`.
3. [sql/03_grants.sql](sql/03_grants.sql) — Template grants for:
   - `mcp_ops` on the CMDB server (`SELECT` on CMDB tables, `INSERT` only on `mcp_audit_log`).
   - `svc_ai_ops_ro` on target primaries/standalones (`PROCESS`, `REPLICA MONITOR`, `BINLOG MONITOR`, `SHOW DATABASES`, `SHOW VIEW`, `REFERENCES` on `*.*`, `SELECT` on `performance_schema.*`, and optional `SELECT` only on approved non-PII databases for `explain_query`).

## Build & Run

Build the static binary into `bin/mariadb-ops-mcp`:

```bash
make build
```

### Streamable HTTP (Default)

```bash
export CMDB_DSN="mcp_ops:<password>@tcp(cmdb.corp.local:3306)/agent_cmdb"
export MARIADB_USERNAME="svc_ai_ops_ro"
export MARIADB_PASSWORD="<target-password>"
export LISTEN_ADDR="127.0.0.1:8080"

./bin/mariadb-ops-mcp
```

HTTP endpoints:
- `POST/GET/DELETE /mcp` — MCP Streamable HTTP endpoint (protected by localhost check or `MCP_ALLOWED_HOSTS`).
- `GET /healthz` — Liveness probe (`{"status":"ok"}`).
- `GET /readyz` — Readiness probe (pings CMDB and reports active pools, in-flight ops, audit queue depth, and CMDB cache hits).

### `stdio` Transport

```bash
export MCP_TRANSPORT="stdio"
export CMDB_DSN="mcp_ops:<password>@tcp(cmdb.corp.local:3306)/agent_cmdb"
export MARIADB_USERNAME="svc_ai_ops_ro"
export MARIADB_PASSWORD="<target-password>"

./bin/mariadb-ops-mcp
```

## MCP Tool Catalog

Every tool requires `server_name` (`host` or `host:port`), accepts an optional `alert_id` for audit correlation, enforces strict `additionalProperties: false` schemas, and returns a standard envelope (`status`, `meta`, `data`/`error`, `warnings`).

| Category | Tool | Purpose |
| --- | --- | --- |
| **Server & Engine** | `resolve_server_topology` | Resolve CMDB metadata, live role (`STANDALONE`/`PRIMARY`/`REPLICA`), telemetry flags, peers, and supported tools. |
| | `get_server_status` | Curated `GLOBAL_STATUS`, `INNODB_METRICS`, and `INNODB_BUFFER_POOL_STATS` sections. |
| | `get_server_variables` | Filtered `GLOBAL_VARIABLES` by curated `groups` (`memory`, `innodb`, `connections`, `replication`, `logging`, `timeouts`, `optimizer`) and/or RE2 `name_pattern`. |
| | `get_innodb_status` | History list length, LSN/checkpoint age, semaphore waits, buffer pool stats, and redacted `latest_deadlock_raw`. |
| **Replication** | `get_replication_status` | Replica channels (`SHOW ALL REPLICAS STATUS`) on `REPLICA`, or binlog/GTID state and `Binlog Dump` threads on `PRIMARY` (refused on `STANDALONE`). |
| **Sessions & Locks** | `get_processlist` | Longest-running active threads from `information_schema.PROCESSLIST` with redacted `sql_summary`. |
| | `get_lock_waits` | InnoDB row/table blocking chains (`INNODB_LOCK_WAITS` / `INNODB_TRX` / `INNODB_LOCKS`) and pending `performance_schema.metadata_locks`. |
| | `get_top_statements` | Top normalized SQL digests from `performance_schema.events_statements_summary_by_digest` (reports `telemetry_enabled: false` if `performance_schema=OFF`). |
| **Schema & Storage** | `list_databases` | Databases with table counts and data/index byte sizes (optional RE2 `name_pattern` and `include_system`). |
| | `list_tables` | Tables in `db_name` with engine, row estimates, and data/index/free bytes. |
| | `get_table_stats` | Scaled table storage stats (`scale` defaults to `1048576` / MiB), row format, auto-increment, collation, and optional `SHOW CREATE TABLE` DDL. |
| | `get_index_stats` | Index definitions, cardinality, and usage counters (`performance_schema` or `userstat`, or `"none"` when disabled), sorted least-used first. |
| **Query Plans** | `explain_query` | Validates and runs `EXPLAIN` (non-executing default) or `ANALYZE FORMAT=JSON` with normalized `plan_steps[]` and `summary`. Routes to `REPLICA` by default (`target_primary: true` overrides; `analyze` on `prod` primary/standalone requires `confirm_prod_execution: true`). |

## Configuration

All settings are configured via environment variables (see [internal/config/config.go](internal/config/config.go)):

| Variable | Default | Description |
| --- | --- | --- |
| `CMDB_DSN` | *(required)* | `go-sql-driver/mysql` DSN for `agent_cmdb` |
| `CMDB_CACHE_TTL_SECONDS` | `300` | In-memory CMDB cache TTL (with stale-while-revalidate fallback) |
| `CLIENT_POOL_MAX` | `50` | Maximum cached target `*sql.DB` pools (LRU evicted) |
| `MARIADB_USERNAME` | *(required)* | Target MariaDB service account (`svc_ai_ops_ro`) |
| `MARIADB_PASSWORD` / `MARIADB_PASSWORD_FILE` | *(one password source required)* | Shared target password or file path |
| `MARIADB_PASSWORD_PROD` / `_STAGING` / `_DEV` | unset | Optional per-`env_tier` password overrides |
| `MARIADB_TLS_MODE` | `preferred` | TLS mode (`preferred`, `required`, `skip-verify`, `verify-ca`, `verify-full`, `disable`) |
| `MARIADB_TLS_CA_FILE` | unset | Custom CA bundle for verified TLS across target servers |
| `MCP_TRANSPORT` | `http` | `http` (Streamable HTTP) or `stdio` |
| `LISTEN_ADDR` | `127.0.0.1:8080` | HTTP listen address |
| `MCP_JSON_RESPONSE` | `true` | Return `application/json` responses on Streamable HTTP |
| `MCP_MAX_REQUEST_BYTES` | `65536` | Maximum incoming MCP HTTP request body size |
| `MCP_SESSION_TIMEOUT` | `15m` | Streamable HTTP session idle timeout |
| `MCP_ALLOWED_HOSTS` | unset | Comma-separated `Host` allowlist when behind a reverse proxy |
| `TRUST_PROXY` | `false` | Trust `MCP_CALLER_HEADER` for caller identity logging |
| `MCP_CALLER_HEADER` | `X-Forwarded-User` | Header inspected when `TRUST_PROXY=true` |
| `MAX_TIME_MS_CEILING` | `10000` | Hard upper bound on statement `max_time_ms` |
| `OP_OVERHEAD_MS` | `2000` | Extra client context headroom added to `max_time_ms` |
| `MAX_PAYLOAD_BYTES` | `32768` | Maximum serialized response envelope size |
| `EXPLAIN_MAX_TIME_MS` | `5000` | Max `max_time_ms` for `explain_query` |
| `EXPLAIN_PROD_MAX_TIME_MS` | `2000` | Max `max_time_ms` for `explain_query` on `prod` |
| `MAX_SQL_BYTES` | `16384` | Maximum input SQL size for `explain_query` |
| `MAX_RAW_EXPLAIN_BYTES` | `8192` | Cap on `raw_explain` in `explain_query` |
| `MAX_PROCESSLIST_LIMIT` | `100` | Max `limit` for `get_processlist` |
| `MAX_SQL_SUMMARY_CHARS` | `300` | Truncation length for redacted `sql_summary` |
| `MAX_LOCK_WAITS_LIMIT` | `50` | Max `limit` for `get_lock_waits` |
| `MAX_TOP_STATEMENTS_LIMIT` | `50` | Max `limit` for `get_top_statements` |
| `MAX_INNODB_DEADLOCK_BYTES` | `4096` | Cap on `latest_deadlock_raw` in `get_innodb_status` |
| `MAX_INFLIGHT_GLOBAL` | `8` | Global concurrent target query limit |
| `MAX_INFLIGHT_PER_DEPLOYMENT` | `2` | Per-deployment concurrent target query limit |
| `AUDIT_QUEUE_SIZE` | `1024` | Bounded async audit queue capacity |
| `AUDIT_TIMEOUT_MS` | `2000` | Timeout per `mcp_audit_log` insert |
| `AUDIT_RETENTION_DAYS` | `90` | Documented audit retention period (purged externally) |

## Development & Testing

Run unit tests, race detector, coverage, and linters via the [Makefile](Makefile):

```bash
make test
make race
make cover
make lint   # runs go vet, golangci-lint, staticcheck, and govulncheck
```

### Podman Integration Lab

Two Podman-based integration workflows are included (requires `podman` and container image access):

- **Per-version full lab (`10.6`, `10.11`, `11.4`, `11.8`):** Starts primary/replica + standalone (`performance_schema` ON and OFF) + CMDB + 3 `mariadb-ops-mcp` server instances (`mcp`, `mcp-badauth`, `mcp-smallcap`), optionally with ephemeral TLS (`TLS=1`):

  ```bash
  make lab-run V=11.8
  # or with verified TLS:
  make lab-run V=11.8 TLS=1
  # clean up:
  make lab-down V=11.8
  ```

- **Cross-version integration suite:** Spins up 10.6, 10.11, 11.4, and 11.8 together and runs `go test -tags=integration`:

  ```bash
  ./test/integration/run_podman.sh
  ```
