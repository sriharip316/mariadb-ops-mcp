# Technical Specification: Multi-Deployment MariaDB Diagnostic MCP Server

## 1. Overview & Architecture

This specification defines a **single, centralized, read-only Model Context Protocol (MCP) server** (`mariadb-ops-mcp`) for an agentic AI managing MariaDB operations across a fleet of standalone and primary/replica deployments.

- **Core Function:** Accept a `server_name` (and optional `port`) extracted from an alert or error log, resolve its deployment topology and target host via the shared **MariaDB CMDB**, execute curated read-only diagnostic queries, and return structured, context-window-safe JSON to the agent for root-cause analysis and recommendations.
- **Operational Scope:** Strictly **read-only** (Phase 1). Write operations (`INSERT`/`UPDATE`/`DELETE`/`DDL`), `KILL [QUERY|CONNECTION]`, `STOP REPLICA`/`START REPLICA`, `CHANGE MASTER`, `FLUSH`, `ANALYZE TABLE`, `OPTIMIZE TABLE`, and `SET GLOBAL` are excluded.
- **Topology Scope:** **Standalone** and **primary/replica** deployments only. **Galera Cluster (`wsrep_on = ON`) is out of scope** and refused if detected on a live node.
- **Target Versions:** MariaDB **10.6+** (`10.6`, `10.11`, `11.4`, and `11.8` LTS releases). Server behavior described in this document was verified on `10.6.28`, `10.11.18`, `11.4.12`, and `11.8.6`. Servers older than `10.6.0`, or non-MariaDB servers (such as MySQL / Percona Server lacking `-MariaDB` in `VERSION()`), fail fast with `UNSUPPORTED_VERSION` instead of exercising unverified code paths.
- **Transport:** Streamable HTTP (centralized deployment behind an internal gateway) or `stdio` (local sidecar testing).

```text
Alert / Error Log (contains server_name)
       │
       ▼
  Agent Orchestrator
       │
       ├──► 1. Control Plane / Telemetry (Prometheus / PMM / OS Logs)
       │        └─ Check host metrics, error logs & alert history before touching live DB
       │
       └──► 2. mariadb-ops-mcp (Single Centralized Server)
                ├─ Resolves server_name ──► MariaDB CMDB (5-min TTL cache)
                ├─ Reads credentials    ──► Environment Variables
                ├─ Executes SQL         ──► Target MariaDB (LRU Pool Map)
                └─ Writes audit record  ──► MariaDB Audit Table (async)
```

---

## 2. MariaDB CMDB Schema & Server Resolution

`mariadb-ops-mcp` shares the `agent_cmdb` database and `mcp_audit_log` table defined alongside `mongodb-ops-mcp`.

Apply the SQL in this document in this order: §2.1 (schema) → §6.3 (audit table, if not already created) → §4.1 (service account and grants). MariaDB 10.2.1 or later is required for the CMDB (`CHECK` constraints are enforced from 10.2.1); validated on 10.6, 10.11, 11.4, and 11.8.

### 2.1 Database Schema

```sql
CREATE DATABASE IF NOT EXISTS agent_cmdb
  CHARACTER SET utf8mb4
  COLLATE utf8mb4_unicode_ci;

USE agent_cmdb;

-- 1. Top-level deployment metadata (standalone or primary/replica)
CREATE TABLE mariadb_deployments (
    name              VARCHAR(128) PRIMARY KEY,
    env_tier          ENUM('prod', 'staging', 'dev') NOT NULL,
    mode              ENUM('standalone', 'primary_replica') NOT NULL,
    -- Optional read-only proxy/VIP (e.g., MaxScale/HAProxy host:port) for role-routed explain_query reads
    ro_endpoint       VARCHAR(255) NULL,
    is_active         BOOLEAN NOT NULL DEFAULT TRUE,
    updated_at        TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP ON UPDATE CURRENT_TIMESTAMP,
    -- Standalone deployments never carry a separate read-only endpoint
    CONSTRAINT chk_mdb_dep_ro_endpoint CHECK (mode = 'primary_replica' OR ro_endpoint IS NULL)
) ENGINE=InnoDB;

-- 2. Individual MariaDB instances (supports multiple ports per host)
CREATE TABLE mariadb_servers (
    name                VARCHAR(128) NOT NULL, -- Short hostname (e.g., mariadb-prod-orders-01)
    fqdn                VARCHAR(255) NOT NULL, -- Full FQDN (e.g., mariadb-prod-orders-01.corp.local)
    port                SMALLINT UNSIGNED NOT NULL DEFAULT 3306,
    deployment_name     VARCHAR(128) NOT NULL,
    is_active           BOOLEAN NOT NULL DEFAULT TRUE,
    updated_at          TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP ON UPDATE CURRENT_TIMESTAMP,
    PRIMARY KEY (fqdn, port),
    UNIQUE KEY uk_mdb_host_port (name, port),
    INDEX idx_mdb_deployment (deployment_name),
    CONSTRAINT fk_mdb_srv_deployment FOREIGN KEY (deployment_name) REFERENCES mariadb_deployments(name)
) ENGINE=InnoDB;
```

- `uk_mdb_host_port` makes short names unique per port across the whole fleet, in every environment.
- `is_active` and `updated_at` mean the same on both tables. The resolver treats an inactive row as absent: the lookup in §2.2 returns no row unless both the server and its deployment are active. `updated_at` is bumped by **any** change to the row (for example flipping `is_active`); it is not a last-seen-in-topology timestamp.
- Because automated failovers change primary/replica roles dynamically, the CMDB stores no static role column; `mariadb-ops-mcp` determines the **live role** directly from each node (§2.2, §4.2).
- Rules that span tables (member count versus `deployment.mode`) are enforced by the resolver in §2.2, step 3.

### 2.2 Resolution & Routing Logic

1. **Input Normalization:** Trim whitespace and a trailing dot, and normalize to lowercase. If `server_name` is formatted as `host:port`, split it into `host` and `port`; otherwise default `port` to `3306`. A host that does not match `^[a-z0-9._-]{1,253}$`, or a port outside `1–65535`, is rejected with `INVALID_ARGUMENT`. IP addresses resolve only if they are stored as `name` or `fqdn`.
2. **CMDB Lookup:** Resolve the requested server and its deployment, and load all active sibling servers in the same `deployment_name` so `resolve_server_topology` can report peers and role-routed tools (`explain_query`) can locate a replica or primary without a multi-host driver URI. Both placeholders are bound to the same normalized host:

   ```sql
   -- Query 1: Resolve target server + deployment
   SELECT
       s.name AS server_name, s.fqdn, s.port,
       d.name AS deployment_name, d.env_tier, d.mode AS deployment_mode, d.ro_endpoint
   FROM mariadb_servers s
   JOIN mariadb_deployments d ON s.deployment_name = d.name
   WHERE (s.name = ? OR s.fqdn = ?)
     AND s.port = ?
     AND s.is_active = TRUE
     AND d.is_active = TRUE
   LIMIT 1;

   -- Query 2: Load active members of the deployment (for peer listing & role-routed explain_query)
   SELECT name, fqdn, port
   FROM mariadb_servers
   WHERE deployment_name = ?
     AND is_active = TRUE
   ORDER BY fqdn ASC, port ASC;
   ```

   No row from Query 1 → `SERVER_NOT_FOUND` (missing, wrong port, or an inactive server or deployment).
3. **Consistency Checks:** Before any target MariaDB connection is made, the resolver validates the record and raises `CMDB_DATA_ERROR` if:
   - `d.mode = 'standalone'` and the deployment has more than 1 active server, or `d.ro_endpoint IS NOT NULL`.
   - `d.ro_endpoint` is non-null and fails §2.3 validation.
4. **Live Role Probe & Galera Rejection:**
   Unlike MongoDB's `hello`, `go-sql-driver/mysql` does not discover cluster roles at connect time. On first contact (or per tool execution), the server runs a lightweight read probe (`SELECT VERSION(), @@read_only, @@wsrep_on, @@performance_schema, @@userstat` plus `SHOW ALL REPLICAS STATUS` when `mode = 'primary_replica'`):
   - Version check: `VERSION()` must contain `-MariaDB` and parse as `>= 10.6.0`; otherwise fail with `UNSUPPORTED_VERSION`.
   - Galera check: `@@wsrep_on` exists on all standard MariaDB 10.6–11.8 builds (`OFF` when disabled). If `@@wsrep_on = 1` (`ON`), refuse with `TOOL_NOT_APPLICABLE` (`"Galera cluster nodes are not supported by mariadb-ops-mcp"`).
   - Live role classification (`meta.resolved_role`):
     - `SHOW ALL REPLICAS STATUS` returns ≥ 1 row with a live replication thread (`Slave_IO_Running` = `Yes`/`Connecting` or `Slave_SQL_Running` = `Yes`) → `REPLICA` (even if `@@read_only = 0`, in which case a warning is emitted that the replica is writable). A channel row survives `STOP REPLICA` with both threads `No`, so a configured-but-stopped channel alone does not make a node a replica.
     - `d.mode = 'standalone'` and `@@read_only = 0` → `STANDALONE` (`@@read_only = 1` emits a read-only standalone warning, still `STANDALONE`).
     - `d.mode = 'primary_replica'` and `@@read_only = 1` with no live replication thread → `REPLICA` (with a warning that no active replication channel was reported by `SHOW ALL REPLICAS STATUS`).
     - `d.mode = 'primary_replica'` and `@@read_only = 0` with no live replication thread → `PRIMARY` (with a warning when stopped replica channels remain configured, e.g. a replica promoted manually with `STOP REPLICA`).
5. **Connection Routing:**
   - **Node-scoped tools (12 of 13 tools)** (`resolve_server_topology`, `get_server_status`, `get_server_variables`, `get_innodb_status`, `get_replication_status`, `get_processlist`, `get_lock_waits`, `get_top_statements`, `list_databases`, `list_tables`, `get_table_stats`, `get_index_stats`) connect directly to `(s.fqdn, s.port)` to inspect the exact requested `server_name`.
   - **Role-routed tool (`explain_query`):**
     - On `standalone`: connects directly to `(s.fqdn, s.port)`.
     - On `primary_replica`:
       - When `target_primary: false` (default): tries `d.ro_endpoint` if configured, then the requested `(s.fqdn, s.port)`, then active sibling members in `deployment_name`, selecting the first node whose live probe verifies it is a `REPLICA` (`@@read_only = 1` or active replica channel). If no `REPLICA` is reachable:
         - With `verbosity: "explain"` (non-executing): falls back to the `PRIMARY` with a warning.
         - With `verbosity: "analyze"` on `prod`: **never** falls back silently to `PRIMARY`; refuses with `GUARDRAIL_BLOCKED` unless `confirm_prod_execution: true` (§4.2).
       - When `target_primary: true`: checks `(s.fqdn, s.port)` and active sibling members in `deployment_name` via the live probe to select the node with live role `PRIMARY` (or fails with `CONNECTION_TIMEOUT`/`TOOL_NOT_APPLICABLE` if none is reachable).
   - Capability matrix (unsupported combinations fail up-front with `TOOL_NOT_APPLICABLE`):

     | Tool                                                                    | `STANDALONE` | `PRIMARY`            | `REPLICA`            |
     | ----------------------------------------------------------------------- | ------------ | -------------------- | -------------------- |
     | `resolve_server_topology`                                               | ✓            | ✓                    | ✓                    |
     | `get_server_status`, `get_server_variables`, `get_innodb_status`        | ✓            | ✓                    | ✓                    |
     | `get_processlist`, `get_lock_waits`, `get_top_statements`               | ✓            | ✓                    | ✓                    |
     | `list_databases`, `list_tables`, `get_table_stats`, `get_index_stats`   | ✓            | ✓                    | ✓                    |
     | `get_replication_status`                                                | —            | ✓ (binlog + clients) | ✓ (replica channels) |
     | `explain_query`                                                         | ✓            | via role route       | via role route       |

### 2.3 Stored Endpoint Contract

Unlike MongoDB, MariaDB driver connections do not store URIs/DSNs in the CMDB:

- `mariadb_servers` stores only validated `fqdn` and `port` (`1–65535`).
- `mariadb_deployments.ro_endpoint` (when non-null) must match `^[a-z0-9._-]{1,253}:[0-9]{1,5}$` with port `1–65535`.
- **Never stored in the CMDB:** full DSN strings, credentials, query parameters (`multiStatements`, `allowAllFiles`, `allowCleartextPasswords`), timeouts, or TLS settings. The server constructs `mysql.Config` strictly in Go code (§3, §7.1). Any row violating these checks returns `CMDB_DATA_ERROR`.

---

## 3. Connection Management & Caching

- **CMDB TTL Cache:** Cache resolved deployment + server-member records in memory for **5 minutes** (`CMDB_CACHE_TTL_SECONDS = 300`) with a stale-while-revalidate fallback. This prevents alert storms from hammering the CMDB and keeps diagnostics working if the CMDB is briefly unreachable.
- **MariaDB LRU Pool Map:** Maintain an in-memory LRU cache of `*sql.DB` pools keyed by `(host, port, credential_generation)` with a cap of **50 active pools** (`CLIENT_POOL_MAX = 50`). A pool is `Close()`d when evicted or when its CMDB record changes.
- **Strict Pool & Driver Limits (`database/sql` + `go-sql-driver/mysql`):**
  - `db.SetMaxOpenConns(2)`, `db.SetMaxIdleConns(2)`
  - `db.SetConnMaxIdleTime(60 * time.Second)`, `db.SetConnMaxLifetime(30 * time.Minute)`
  - `cfg.Timeout = 3 * time.Second` (TCP dial timeout)
  - `cfg.ReadTimeout = time.Duration(MAX_TIME_MS_CEILING + OP_OVERHEAD_MS) * time.Millisecond`
  - `cfg.WriteTimeout = 3 * time.Second`
  - `cfg.MultiStatements = false` (mandatory; blocks stacked queries like `; DROP TABLE ...`)
  - `cfg.InterpolateParams = false` (mandatory; enforces real server-side prepared/parameterized metadata queries)
  - `cfg.ParseTime = true`
  - `cfg.AllowAllFiles = false`, `cfg.AllowCleartextPasswords = false`
- **TLS Configuration:** Constructed in code from `MARIADB_TLS_CA_FILE` and `MARIADB_TLS_MODE` (§7.2). Note an empirical version difference verified across Podman LTS images: MariaDB `10.6` and `10.11` default to `@@have_ssl = DISABLED` unless TLS is configured, whereas `11.4` and `11.8` enable TLS out of the box with an auto-generated certificate (`@@have_ssl = YES`). When `MARIADB_TLS_CA_FILE` is set, verified TLS (`tls=custom` with `RootCAs`) is enforced across all targets; when unset, `MARIADB_TLS_MODE` defaults to `preferred` (encrypts on 11.4+/TLS-enabled servers and connects cleanly to plaintext 10.6/10.11 servers, whereas `skip-verify` fails against servers with `have_ssl=DISABLED` with `TLS requested but server does not support TLS`).
- **CMDB Sync (Out of Scope / Deferred):** Automated CMDB synchronization is handled by a separate external process, not by `mariadb-ops-mcp`; the MCP server only reads from the CMDB tables.

---

## 4. Security, RBAC & Production Guardrails

### 4.1 Database Service Accounts

- **MariaDB CMDB Account (`mcp_ops`):** Single least-privilege account for CMDB reads and audit logging, shared with `mongodb-ops-mcp`. Restrict its host to the MCP server's subnet (for example `'mcp_ops'@'10.20.0.%'`) rather than `%`:

  ```sql
  CREATE USER IF NOT EXISTS 'mcp_ops'@'10.20.0.%' IDENTIFIED BY '<from-secret-store>';
  GRANT SELECT ON agent_cmdb.mariadb_deployments TO 'mcp_ops'@'10.20.0.%';
  GRANT SELECT ON agent_cmdb.mariadb_servers     TO 'mcp_ops'@'10.20.0.%';
  GRANT INSERT ON agent_cmdb.mcp_audit_log       TO 'mcp_ops'@'10.20.0.%';
  ```

  The account holds `INSERT` alone on the audit table, so the audit writer must use a plain `INSERT` (`INSERT … ON DUPLICATE KEY UPDATE` is rejected because it needs `UPDATE`).

- **Target MariaDB Ops Reader (`svc_ai_ops_ro`):** Common credentials passed via environment variables, using a shared TLS configuration across all deployments (Vault integration can be introduced later). Create the account on each primary (so it replicates to replicas) or on each standalone:

  ```sql
  CREATE USER IF NOT EXISTS 'svc_ai_ops_ro'@'10.20.0.%' IDENTIFIED BY '<from-secret-store>';
  GRANT PROCESS, REPLICA MONITOR, BINLOG MONITOR, SHOW DATABASES, SHOW VIEW, REFERENCES ON *.* TO 'svc_ai_ops_ro'@'10.20.0.%';
  GRANT SELECT ON performance_schema.* TO 'svc_ai_ops_ro'@'10.20.0.%';
  -- "SELECT" is needed only for explain_query, on the approved non-PII databases it may explain:
  GRANT SELECT ON orders.* TO 'svc_ai_ops_ro'@'10.20.0.%';
  ```

  - **Base privileges (verified on 10.6.28, 10.11.18, 11.4.12, and 11.8.6):**
    - `PROCESS`: covers `information_schema.PROCESSLIST` (including `Binlog Dump` threads on the primary), `SHOW ENGINE INNODB STATUS`, `information_schema.INNODB_TRX`, `INNODB_LOCKS`, and `INNODB_LOCK_WAITS`.
    - `REPLICA MONITOR` (introduced in 10.5.2): covers `SHOW ALL REPLICAS STATUS` and `SHOW REPLICA STATUS` without granting `REPLICATION REPLICA`/`REPLICATION SLAVE` or `REPLICA ADMIN`.
    - `BINLOG MONITOR` (introduced in 10.5.2): covers `SHOW BINLOG STATUS` and `SHOW BINARY LOGS`.
    - `SHOW DATABASES`: allows `information_schema.SCHEMATA` to enumerate databases.
    - `SHOW VIEW` + `REFERENCES` on `*.*`: grants metadata-only visibility into `information_schema.TABLES`, `information_schema.STATISTICS`, `information_schema.VIEWS`, and `SHOW CREATE TABLE` across all databases **without** allowing `SELECT` on table rows or `EXPLAIN`/`ANALYZE`. (Without `CREATE` or `ALTER`, `REFERENCES` cannot modify any schema object.) For strict schema-isolation deployments where even table names in PII databases must be hidden from `svc_ai_ops_ro`, omit global `REFERENCES`/`SHOW VIEW` and grant them only on approved databases — `list_tables`, `get_table_stats`, and `get_index_stats` automatically return only tables the account holds a privilege on.
    - `SELECT ON performance_schema.*`: allows reading `events_statements_summary_by_digest`, `table_io_waits_summary_by_index_usage`, `metadata_locks`, and `threads`.
  - **`explain_query` permission:** Neither `PROCESS` nor `REFERENCES` permits `EXPLAIN` or `ANALYZE` on user tables (`1142 ER_TABLEACCESS_DENIED_ERROR` → `AUTH_FORBIDDEN` on 10.6–11.8). `explain_query` therefore works **only** on databases where `svc_ai_ops_ro` holds `SELECT`. That grant is made per deployment and is the only database-level boundary: `mariadb-ops-mcp` keeps no allowlist of its own, since one database name can carry different data in every deployment. Note that `ANALYZE` (`verbosity: "analyze"`) returns `r_rows` (an exact row-count oracle even though no column values are returned), so restrict `SELECT` grants or `analyze` execution on `prod` according to data governance policy.
  - **Deliberately omitted privileges:**
    - `REPLICATION MASTER ADMIN`: required by `SHOW REPLICA HOSTS` (verified `1227 Access denied` without it on 10.6–11.8), but also permits `PURGE BINARY LOGS`. `mariadb-ops-mcp` never calls `SHOW REPLICA HOSTS` and instead discovers replicas from the CMDB and `Binlog Dump` threads in `information_schema.PROCESSLIST`.
    - `SUPER`, `READ_ONLY ADMIN`, `CONNECTION ADMIN`, `SELECT ON mysql.*`, `FILE`: never granted.
  - **Known exposure:** `PROCESS` exposes literal SQL text of currently running queries in `information_schema.PROCESSLIST.INFO` and `SHOW ENGINE INNODB STATUS`. `mariadb-ops-mcp` redacts string and numeric literals from these fields before returning them (§5.1, §5.3), and never reads `mysql.slow_log` or `mysql.general_log`.

### 4.2 Hard Guardrails (Enforced in Code)

All guardrail defaults below are enforced in code (never overridable by the LLM) and are overridable at startup via environment variables (§7.2). Tool parameters may only move a limit *below* its ceiling.

- **Mandatory Dual Deadline (Server + Client):**
  Every diagnostic query runs with **both**:
  1. A Go `context.WithTimeout` of `max_time_ms + OP_OVERHEAD_MS` (default `3000 + 2000` ms; `MAX_TIME_MS_CEILING` `10000`), and
  2. A statement-level MariaDB server timeout prefix: `SET STATEMENT max_statement_time=<seconds> FOR <query>` (where `<seconds>` is a positive decimal such as `3.000`).
  - **Why both are required:** Empirically verified with `go-sql-driver/mysql v1.11.0` on MariaDB 10.6 and 11.8: cancelling `context.Context` closes the client TCP socket, **leaving a long-running query executing in MariaDB `PROCESSLIST`**. By contrast, `SET STATEMENT max_statement_time=... FOR` is accepted by all diagnostic `SELECT`, `SHOW`, `EXPLAIN`, and `ANALYZE` statements across 10.6–11.8, interrupts execution cleanly on the server, and returns `1969 ER_STATEMENT_TIMEOUT` (`SQLState 70100`).
  - `max_time_ms` must be `>= 1`: MariaDB treats `max_statement_time = 0` as *no limit*.
  - `SET STATEMENT ... FOR` applies strictly to that single statement and never mutates pooled connection session state.

- **`explain_query` Verbosity Gate & SQL AST Validation:**
  - `verbosity` values:
    - `explain` (default): Runs `EXPLAIN FORMAT=JSON <sql>`. Safe; optimizes the query without executing it.
    - `analyze`: Runs `ANALYZE FORMAT=JSON <sql>`. **Executes the query on the server** (note: `EXPLAIN ANALYZE` is *not* valid syntax in MariaDB 10.6–11.8 and fails with `1064 ER_PARSE_ERROR`).
  - **Production execution gate:** On `prod`, `analyze` enforces `max_time_ms <= 2000` (`EXPLAIN_PROD_MAX_TIME_MS`), routes to a live-verified `REPLICA` (`@@read_only = 1`), and blocks execution on a `PRIMARY` or `STANDALONE` unless `confirm_prod_execution: true` is passed by the orchestrator (`GUARDRAIL_BLOCKED`). Gateways must not forward `confirm_prod_execution` unless set by the orchestrator.
  - **Read-only transaction lock:** Both `explain` and `analyze` execute wrapped as `SET STATEMENT max_statement_time=<sec>, tx_read_only=1 FOR <EXPLAIN|ANALYZE> FORMAT=JSON <sql>` (verified on 10.6–11.8: MariaDB rejects any write attempt even as `root` with `1792 ER_CANT_EXECUTE_IN_READ_ONLY_TRANSACTION`).
  - **SQL AST Allowlist (no MariaDB call is made on failure):**
    - `sql` must be non-empty and `<= MAX_SQL_BYTES` (`16384` bytes).
    - Parse `sql` using a strict SQL parser (`github.com/pingcap/tidb/pkg/parser` or equivalent AST parser) before sending anything to MariaDB:
      - Must parse as **exactly 1 statement** (reject `;` / multiple statements).
      - Root AST node must be a `SelectStmt` or `SetOprStmt` (`UNION`/`INTERSECT`/`EXCEPT`, including `WITH` CTEs). Any `INSERT`, `UPDATE`, `DELETE`, `REPLACE`, `CREATE`, `ALTER`, `DROP`, `TRUNCATE`, `CALL`, `DO`, `SET`, `SHOW`, `HANDLER`, `PREPARE`, `EXECUTE`, `LOAD`, or `LOCK` is `GUARDRAIL_BLOCKED`.
      - Reject `INTO OUTFILE`, `INTO DUMPFILE`, `INTO` user variables (`@var`), and row-locking clauses (`FOR UPDATE`, `LOCK IN SHARE MODE`, `WAIT`, `NOWAIT`).
      - Reject conditional comments (`/*M!...*/` / `/*!...*/`).
      - **Function allowlist:** only pure MariaDB built-in functions are accepted, by name and per function category (scalar, aggregate, window). Everything else is `GUARDRAIL_BLOCKED`, including stored functions and UDFs (e.g. `sys_exec`), schema-qualified calls (`db.fn(...)`; MariaDB resolves these to the stored routine even when the name is a built-in), the side-effect and wait functions (`SLEEP`, `BENCHMARK`, `GET_LOCK`, `RELEASE_LOCK`, `RELEASE_ALL_LOCKS`, `IS_FREE_LOCK`, `IS_USED_LOCK`, `LOAD_FILE`, `MASTER_GTID_WAIT`, `MASTER_POS_WAIT`, `NEXTVAL` / `NEXT VALUE FOR` / `SETVALUE` / `GETVAL`, `LAST_INSERT_ID(expr)`), and functions that were not built-in at the first stable release of every supported series. Each call must be written strictly as `name(`: MariaDB resolves a backtick-quoted name — and, for functions defined in its grammar rather than its function registry (e.g. `COUNT`, `NOW`, `TRIM`), a name separated from the parenthesis by whitespace or a comment — to a stored routine of that name in the default database. Geometry constructors must have the argument count MariaDB expects (`POINT` exactly 2, the others at least 1). The rule applies to both verbosities: MariaDB evaluates a `DETERMINISTIC` stored function with constant arguments already under plain `EXPLAIN`.
  - **Timeout handling:** If `analyze` hits `1969 ER_STATEMENT_TIMEOUT` or `context.DeadlineExceeded`, return `COMMAND_TIMEOUT` — never return partial or `r_rows: 0` output as a valid plan.

- **Identifier & Input Validation (no MariaDB call is made on failure):**
  - `db_name` and `table_name` match `^[A-Za-z0-9_$-]{1,64}$`. Validated identifiers are backtick-quoted (`` `ident` ``) and never interpolated raw.
  - System schemas (`mysql`, `information_schema`, `performance_schema`, `sys`) are rejected by `explain_query` (`GUARDRAIL_BLOCKED`).
  - Regular expressions (`name_pattern`, `filter_pattern`) are compiled using Go's `regexp` (RE2: linear time, no catastrophic backtracking) before any MariaDB call; invalid regexes fail with `INVALID_ARGUMENT`.

- **Payload Truncation:** Cap all tool responses at **32 KB** (`32768` bytes default via `MAX_PAYLOAD_BYTES`). When the serialized envelope exceeds the cap: drop optional detail blocks in tool-defined order (`raw_explain`, `create_table_ddl`, `latest_deadlock_raw`, `metadata_locks`), then halve array payloads from the end until it fits, and as a last resort replace `data` with `{"elided": true}`. `meta`, `error`, and `warnings` are never truncated. Set `meta.truncated = true`, list what was dropped in `meta.omitted`, and append a warning.

- **Per-Tool Max Limits (ENV-Overridable Defaults):**

  | Limit                                            | Default | Environment variable          |
  | ------------------------------------------------ | ------- | ----------------------------- |
  | `get_processlist` `limit` max                    | `100`   | `MAX_PROCESSLIST_LIMIT`       |
  | `get_processlist` `sql_summary` chars            | `300`   | `MAX_SQL_SUMMARY_CHARS`       |
  | `get_lock_waits` `limit` max                     | `50`    | `MAX_LOCK_WAITS_LIMIT`        |
  | `get_top_statements` `limit` max                 | `50`    | `MAX_TOP_STATEMENTS_LIMIT`    |
  | `get_innodb_status` `latest_deadlock_raw` bytes  | `4096`  | `MAX_INNODB_DEADLOCK_BYTES`   |
  | `explain_query` `max_time_ms` max                | `5000`  | `EXPLAIN_MAX_TIME_MS`         |
  | `explain_query` `max_time_ms` max on `prod`      | `2000`  | `EXPLAIN_PROD_MAX_TIME_MS`    |
  | `explain_query` `raw_explain` bytes              | `8192`  | `MAX_RAW_EXPLAIN_BYTES`       |
  | `explain_query` `sql` bytes                      | `16384` | `MAX_SQL_BYTES`               |

- **Concurrency:** At most `MAX_INFLIGHT_GLOBAL` (default `8`) MariaDB commands in flight per MCP server process and `MAX_INFLIGHT_PER_DEPLOYMENT` (default `2`) per deployment. Above that, a call fails immediately with `SERVER_BUSY` instead of queueing behind a sick node.

---

## 5. MCP Tool Catalog

Every tool accepts `server_name` (string, required; accepts `host` or `host:port`) and `alert_id` (string, optional, for audit correlation). Only `explain_query` (which routes by primary/replica role) also accepts `target_primary` (boolean, default `false`). Input schemas set `additionalProperties: false`; unknown or mistyped fields are rejected before the handler runs. Every tool executes the live role probe (§2.2 step 4), supplying `meta.resolved_role`.

### 5.1 Server & Engine Diagnostics

| Tool                      | Underlying Queries                                                                                  | Key Inputs                                                                                                                                                                          | Returns                                                                                                                                                      |
| ------------------------- | --------------------------------------------------------------------------------------------------- | ----------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- | ------------------------------------------------------------------------------------------------------------------------------------------------------------ |
| `resolve_server_topology` | CMDB lookup + `VERSION()`, `@@read_only`, `@@wsrep_on`, `SHOW ALL REPLICAS STATUS`, `PROCESSLIST`   | `server_name`                                                                                                                                                                       | Deployment mode, `env_tier`, MariaDB `version`, `live_role` (`STANDALONE`, `PRIMARY`, `REPLICA`), `telemetry` flags (`performance_schema`, `userstat`), peers, and supported tools. |
| `get_server_status`       | `information_schema.GLOBAL_STATUS`, `INNODB_METRICS`, `INNODB_BUFFER_POOL_STATS`                    | `server_name`, `sections` (default: `["connections", "threads", "queries", "handlers", "innodb_buffer_pool", "innodb_io", "innodb_locks", "tmp_tables", "replication", "network"]`) | Curated status metric groups, `uptime_seconds`, `version`, and warnings for version-specific absent counters.                                                |
| `get_server_variables`    | `information_schema.GLOBAL_VARIABLES`                                                               | `server_name`, `groups` (optional: `memory`, `innodb`, `connections`, `replication`, `logging`, `timeouts`, `optimizer`), `name_pattern` (optional RE2)                             | Selected system variables (never dumps all ~600 variables unfiltered).                                                                                       |
| `get_innodb_status`       | `SHOW ENGINE INNODB STATUS`, `INNODB_METRICS`, `INNODB_BUFFER_POOL_STATS`, `INNODB_TRX`             | `server_name`, `include_deadlock_raw` (default `true`)                                                                                                                              | `history_list_length`, `log_sequence_number`, `checkpoint_age_bytes`, semaphore wait summary, active trx count, buffer pool hit/dirty stats, and redacted `latest_deadlock_raw`. |

- **Version drift in `GLOBAL_STATUS` (verified 10.6 vs 11.4/11.8):** MariaDB 11.4+ removed `Innodb_rows_read`, `Innodb_rows_inserted`, `Innodb_rows_updated`, `Innodb_rows_deleted`, `Innodb_os_log_fsyncs`, `Innodb_os_log_pending_fsyncs`, `Innodb_os_log_pending_writes`, and all `Innodb_ibuf_*` (change buffer) status variables from `GLOBAL_STATUS`. `get_server_status` therefore collects `Handler_read_*`, `Handler_write`, `Handler_update`, `Handler_delete`, and `Com_*` across all versions, reads `Innodb_rows_*` / `Innodb_os_log_fsyncs` opportunistically on 10.6/10.11, and omits absent counters cleanly without erroring.
- **Metric groups in `get_server_status`:**
  - `connections`: `Connections`, `Aborted_connects`, `Aborted_clients`, `Max_used_connections`, `Connection_errors_*`
  - `threads`: `Threads_connected`, `Threads_running`, `Threads_created`, `Threads_cached`, `Threadpool_threads`, `Threadpool_idle_threads`
  - `queries`: `Questions`, `Queries`, `Com_select`, `Com_insert`, `Com_update`, `Com_delete`, `Slow_queries`
  - `handlers`: `Handler_read_first`, `Handler_read_key`, `Handler_read_next`, `Handler_read_rnd_next`, `Handler_write`, `Handler_update`, `Handler_delete`
  - `innodb_buffer_pool`: `INNODB_BUFFER_POOL_STATS` (`POOL_SIZE`, `FREE_BUFFERS`, `DATABASE_PAGES`, `MODIFIED_DATABASE_PAGES`, `PENDING_READS`, `PENDING_FLUSH_LRU`, `PENDING_FLUSH_LIST`, `HIT_RATE`), `Innodb_buffer_pool_wait_free`
  - `innodb_io`: `Innodb_data_reads`, `Innodb_data_writes`, `Innodb_data_fsyncs`, `Innodb_os_log_written`, `Innodb_log_waits` (+ `Innodb_os_log_fsyncs` on 10.6/10.11)
  - `innodb_locks`: `Innodb_row_lock_waits`, `Innodb_row_lock_time`, `Innodb_row_lock_current_waits`, plus `INNODB_METRICS` (`lock_deadlocks`, `lock_timeouts`, `trx_rseg_history_len`)
  - `tmp_tables`: `Created_tmp_tables`, `Created_tmp_disk_tables`, `Sort_merge_passes`, `Sort_scan`
  - `replication`: `Slave_running`, `Slaves_connected`, `Slaves_running`, `Slave_retried_transactions`, `Slave_skipped_errors`, `Binlog_cache_disk_use` (note: MariaDB 10.6–11.8 retains the `Slave_*` status variable names)
  - `network`: `Bytes_received`, `Bytes_sent`
- **InnoDB status sanitization:** `SHOW ENGINE INNODB STATUS` can grow up to 1 MB during heavy contention and embeds literal SQL inside `LATEST DETECTED DEADLOCK` and `LIST OF TRANSACTIONS`. `get_innodb_status` extracts numeric/structural fields (`trx_rseg_history_len` directly from `INNODB_METRICS`, `Log sequence number` and `Last checkpoint at` from `LOG`, semaphore wait lines from `SEMAPHORES`), omits the per-session transaction list (covered safely by `get_processlist` / `get_lock_waits`), redacts string and numeric literals in `LATEST DETECTED DEADLOCK`, and caps it at `MAX_INNODB_DEADLOCK_BYTES`.

### 5.2 Replication Diagnostics

| Tool                     | Underlying Queries                                                              | Key Inputs    | Returns                                                                                                                                                                                                                       |
| ------------------------ | ------------------------------------------------------------------------------- | ------------- | ----------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| `get_replication_status` | `REPLICA`: `SHOW ALL REPLICAS STATUS`; `PRIMARY`: `SHOW BINLOG STATUS` + `PROCESSLIST` | `server_name` | On `REPLICA`: channel array (`connection_name`, `master_host`, `master_port`, `io_running`, `sql_running`, `seconds_behind_master`, `using_gtid`, `gtid_io_pos`, `gtid_slave_pos`, `last_io_error`, `last_sql_error`, `retried_transactions`). On `PRIMARY`: binlog `file`, `position`, `@@gtid_binlog_pos`, `@@gtid_current_pos`, connected `Binlog Dump` threads, and CMDB replica list. |

- **Why `SHOW ALL REPLICAS STATUS`:** Verified across 10.6.28–11.8.6 to support both standard single-source and MariaDB multi-source replication (`Connection_name`), returning `0` rows on non-replicas without error. Column names in the result set remain `Master_Host`, `Slave_IO_Running`, `Slave_SQL_Running`, and `Seconds_Behind_Master` even on 11.8.6.
- **Standalone refusal:** Calling `get_replication_status` against a `STANDALONE` server returns `TOOL_NOT_APPLICABLE`.

### 5.3 Active Sessions, Locks & Statement Digests

| Tool                 | Underlying Queries                                                                               | Key Inputs                                                                                                                                     | Returns                                                                                                                                                                      |
| -------------------- | ------------------------------------------------------------------------------------------------ | ---------------------------------------------------------------------------------------------------------------------------------------------- | ---------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| `get_processlist`    | `information_schema.PROCESSLIST`                                                                 | `server_name`, `min_time_secs` (default `5`), `active_only` (default `true`), `include_replication_threads` (default `false`), `limit` (default `25`, max `100`) | Longest-running threads first: `id`, `user`, `host`, `db`, `command`, `time_secs`, `state`, `stage`, `progress`, and literal-redacted `sql_summary`.                         |
| `get_lock_waits`     | `information_schema.INNODB_LOCK_WAITS` + `INNODB_TRX` + `INNODB_LOCKS` + `PROCESSLIST` + optional `performance_schema.metadata_locks` | `server_name`, `limit` (default `25`, max `50`)                                                                                                | Blocking chains (`waiting_trx_id`, `blocking_trx_id`, `wait_secs`, `lock_mode`, `lock_type`, `lock_table`, `lock_index`, redacted queries) and pending metadata lock waits. |
| `get_top_statements` | `performance_schema.events_statements_summary_by_digest`                                         | `server_name`, `order_by` (`total_time` \| `avg_time` \| `rows_examined` \| `no_index_used`; default `total_time`), `schema_name` (optional), `limit` (default `20`, max `50`) | Normalized `digest`, `digest_text` (literals replaced with `?` by MariaDB), `count_star`, `total_time_ms`, `avg_time_ms`, `rows_examined`, `tmp_disk_tables`, `full_scans`, `no_index_used`. |

- **SQL literal redaction (`get_processlist`, `get_lock_waits`):** `information_schema.PROCESSLIST.INFO` holds raw query text with literal values. Before serializing, `mariadb-ops-mcp` replaces single/double-quoted string literals and standalone numeric literals with `?` and truncates to `MAX_SQL_SUMMARY_CHARS` (`300`).
- **Default `performance_schema` behavior (verified 10.6–11.8):** All four LTS container defaults ship with `@@performance_schema = 0` (`OFF`). When `OFF`, `performance_schema` tables return **0 rows without error**. `get_top_statements` therefore checks `@@performance_schema` first and returns `data.telemetry_enabled = false` with a warning instead of an empty list that looks like zero load. Similarly, `get_lock_waits` skips `performance_schema.metadata_locks` with a warning when `@@performance_schema = 0` (InnoDB row/table lock waits from `information_schema.INNODB_LOCK_WAITS` remain available regardless of `performance_schema`).
- **`schema_name` caveat in `get_top_statements`:** `events_statements_summary_by_digest.SCHEMA_NAME` records the connection's default schema (`USE <db>`), which is `NULL` for connections that run qualified queries (`SELECT ... FROM testdb.orders`) without `USE`. A warning notes this when `schema_name` is supplied.

### 5.4 Database, Table & Index Listings and Statistics

| Tool              | Underlying Queries                                                                                                                | Key Inputs                                                                                         | Returns                                                                                                                                                              |
| ----------------- | --------------------------------------------------------------------------------------------------------------------------------- | -------------------------------------------------------------------------------------------------- | -------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| `list_databases`  | `information_schema.SCHEMATA` + `information_schema.TABLES`                                                                       | `server_name`, `name_pattern` (optional RE2), `include_system` (default `false`)                 | `databases[]` of `{ name, table_count, data_bytes, index_bytes, total_bytes }` sorted by name, plus `total_bytes`.                                                   |
| `list_tables`     | `information_schema.SCHEMATA` + `information_schema.TABLES`                                                                       | `server_name`, `db_name`, `name_pattern` (optional RE2)                                          | `db`, `exists`, `tables[]` of `{ name, table_type, engine, table_rows_est, data_bytes, index_bytes, data_free_bytes }` sorted by name.                               |
| `get_table_stats` | `information_schema.TABLES` + optional `SHOW CREATE TABLE`                                                                        | `server_name`, `db_name`, `table_name`, `scale` (default `1048576` for MB), `include_ddl` (default `false`) | `exists`, `engine`, `row_format`, `table_rows_est`, `avg_row_length` (bytes), `data_size`, `index_size`, `data_free`, `auto_increment`, `collation`, optional `create_table_ddl`. |
| `get_index_stats` | `information_schema.STATISTICS` + `performance_schema.table_io_waits_summary_by_index_usage` (or `I_S.INDEX_STATISTICS` if `userstat=1`) | `server_name`, `db_name`, `table_name`                                                           | `exists`, `telemetry_source` (`performance_schema` \| `userstat` \| `none`), `full_table_scans`, and `indexes[]` sorted by `reads` ascending (unused indexes first). |

- `scale` must be between `1` and `2^50`; `avg_row_length` is **never** scaled and always stays in bytes.
- Both `list_databases` and `list_tables` sort alphabetically by name before payload truncation is applied (§4.2), so truncation keeps the first entries and reports `kept N of M entries` in `meta.omitted`. Neither takes a `limit`. `total_bytes` in `list_databases` is omitted when `name_pattern` filters the list.
- `get_table_stats` and `get_index_stats` verify database and table existence in `information_schema.SCHEMATA` / `information_schema.TABLES` first. Missing databases or tables return `data.exists = false` with a warning, never as zero-size tables.
- **`get_index_stats` telemetry sources:**
  - When `@@performance_schema = 1`, reads `performance_schema.table_io_waits_summary_by_index_usage` (`COUNT_READ`, `COUNT_WRITE`, `COUNT_FETCH` per `INDEX_NAME`, separating the `INDEX_NAME IS NULL` row into `full_table_scans` so heap scans are not misreported as an unnamed index).
  - When `@@performance_schema = 0` and `@@userstat = 1`, falls back to `information_schema.INDEX_STATISTICS` (`ROWS_READ` per `INDEX_NAME`).
  - When both are `0` (default on vanilla 10.6–11.8), returns index definitions and `CARDINALITY` from `information_schema.STATISTICS` with `telemetry_source: "none"` and a warning that usage counters are unavailable (never reporting `reads: 0` as "unused").
  - Usage counters reset on server restart (and are per-node: a replica only counts its own reads).

### 5.5 Query Execution Plans

| Tool            | Underlying Command                                                                       | Key Inputs                                                                                                                                                              | Returns                                                                                                                                                                          |
| --------------- | ---------------------------------------------------------------------------------------- | ----------------------------------------------------------------------------------------------------------------------------------------------------------------------- | -------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| `explain_query` | `SET STATEMENT max_statement_time=<sec>, tx_read_only=1 FOR <EXPLAIN\|ANALYZE> FORMAT=JSON <sql>` | `server_name`, `sql`, `db_name` (optional), `verbosity` (`explain` \| `analyze`; default `explain`), `max_time_ms` (default `2000`, max `5000`), `confirm_prod_execution` (default `false`), `target_primary` | `plan_steps[]` (normalized table access steps), `summary` (`has_full_table_scan`, `has_filesort`, `has_temp_table`, `total_time_ms`, `total_cost`), and truncated `raw_explain`. |

- **JSON plan normalization across MariaDB 10.6–11.8 (verified live):**
  - **10.6:** Single-table plans place `"table": { ... }` directly under `query_block`, and multi-table joins place wrapper objects (`read_sorted_file`, `filesort`, `temporary_table`, `block_nl_join`) alongside sibling `"table"` keys rather than inside a `nested_loop` array. `"cost"` and `"loops"` are absent.
  - **10.11:** Wraps even single-table plans in `"nested_loop": [ { "table": { ... } } ]` and adds `"query_optimization": { "r_total_time_ms": ... }` under `ANALYZE`.
  - **11.4 and 11.8:** Adds `"cost"` on `query_block` and `"loops"` + `"cost"` on each table node inside `nested_loop`.
  - The recursive plan walker traverses `query_block`, `nested_loop[]`, `table`, `filesort`, `read_sorted_file`, `temporary_table`, `buffer_result`, `block_nl_join`, `subqueries[]`, `attached_subqueries[]`, and `union_result`, flattening every table step into `{ select_id, table_name, access_type, key, possible_keys, rows_est, filtered_pct, r_loops, r_rows, r_total_time_ms, cost, flags }`.
- **Execution metrics (`analyze`):** Includes `r_rows` (actual rows read), `r_loops`, `r_total_time_ms`, `r_table_time_ms`, and `r_engine_stats` (`pages_read`, `pages_read_time_ms`) when available.
- **`db_name` scoping:** When `db_name` is provided, the handler opens an isolated non-pooled connection via `mysql.NewConnector` with `cfg.DBName = db_name` and closes it after the query so `USE <db>` never mutates pooled `*sql.DB` session state.
- **`raw_explain`:** Capped at `MAX_RAW_EXPLAIN_BYTES` (`8192`).

---

## 6. Response Envelope, Error Codes & Audit Trail

### 6.1 Standard JSON Envelope

```json
{
  "status": "ok",
  "meta": {
    "invocation_id": "0192a1b2-c3d4-7e5f-8a9b-0c1d2e3f4a5b",
    "tool_name": "get_server_status",
    "server_name": "mariadb-prod-orders-02",
    "fqdn": "mariadb-prod-orders-02.corp.local",
    "port": 3306,
    "deployment_name": "prod-orders",
    "resolved_role": "REPLICA",
    "env_tier": "prod",
    "executed_at": "2026-12-16T08:15:00Z",
    "duration_ms": 28,
    "truncated": false
  },
  "data": {},
  "warnings": []
}
```

- `status` is `ok`, `error`, or `blocked`. `server_name` echoes the request; `fqdn` and `port` identify the node that executed the query (either the requested CMDB server for node-scoped tools, or the role-routed replica/primary for `explain_query`). `resolved_role` is the live role verified on that node (`STANDALONE`, `PRIMARY`, or `REPLICA`), or `null` if failure occurred before connecting.
- On failure `data` is omitted and `error` carries the details:

  ```json
  {
    "status": "error",
    "meta": {
      "invocation_id": "0192a1b2-c3d4-7e5f-8a9b-0c1d2e3f4a5b",
      "tool_name": "explain_query",
      "server_name": "mariadb-prod-orders-02",
      "fqdn": "mariadb-prod-orders-02.corp.local",
      "port": 3306,
      "deployment_name": "prod-orders",
      "resolved_role": "REPLICA",
      "env_tier": "prod",
      "executed_at": "2026-12-16T08:15:00Z",
      "duration_ms": 2012,
      "truncated": false
    },
    "error": {
      "code": "COMMAND_TIMEOUT",
      "message": "Error 1969 (70100): Query execution was interrupted (max_statement_time exceeded)",
      "retryable": false
    },
    "warnings": []
  }
  ```

- **MCP mapping:** Identical to `mongodb-ops-mcp`: the envelope is the tool's `structuredContent` and its type is the tool's `outputSchema`; `CallToolResult.IsError` is `true` whenever `status` is not `ok`, and `MAX_PAYLOAD_BYTES` applies to the serialized envelope.

### 6.2 Standard Error Codes

| Error Code            | Meaning                                                                                               | Agent Action                                                              |
| --------------------- | ----------------------------------------------------------------------------------------------------- | ------------------------------------------------------------------------- |
| `INVALID_ARGUMENT`    | Input failed schema, limit, identifier, regex, or SQL syntax validation.                              | Fix the arguments; never retry unchanged.                                 |
| `SERVER_NOT_FOUND`    | `server_name` missing or inactive in MariaDB CMDB.                                                    | Verify hostname/port or fall back to control-plane logs.                  |
| `TOOL_NOT_APPLICABLE` | Resolved node role cannot serve the tool (§2.2), or Galera (`wsrep_on = ON`) was detected.            | Pick an allowed node or use control-plane telemetry for Galera.           |
| `CMDB_UNAVAILABLE`    | MariaDB CMDB unreachable and no cached record.                                                        | Retry after a short delay; fall back to control-plane telemetry.          |
| `CMDB_DATA_ERROR`     | Resolved CMDB record is inconsistent or violates §2.3.                                                | Escalate to the CMDB owner.                                               |
| `CONNECTION_TIMEOUT`  | Target MariaDB unreachable within `3000` ms (refused, DNS failure, TLS handshake error, or no route). | Flag node crash, network partition, TLS mismatch, or severe overload.     |
| `AUTH_FAILED`         | `1045 Access denied`: wrong or rotated credentials.                                                   | Stop and escalate; retrying cannot help.                                  |
| `AUTH_FORBIDDEN`      | `1142`/`1227`/`1044`: service account lacks privilege (e.g., `explain_query` without `SELECT`).       | Note permission boundary in RCA; use `get_server_status`/`get_processlist`. |
| `COMMAND_TIMEOUT`     | `1969 max_statement_time exceeded`, client `readTimeout`, or `context.DeadlineExceeded`.              | Report high load/lock contention; do not retry with `analyze`.            |
| `GUARDRAIL_BLOCKED`   | Blocked by policy (`analyze` on `prod` primary/standalone, non-`SELECT` AST, `1792` read-only error). | Re-run with `verbosity: "explain"` or target a replica.                   |
| `SERVER_BUSY`         | In-flight limit reached for the process or deployment.                                                | Back off and retry later.                                                 |
| `UNSUPPORTED_VERSION` | Target server is older than MariaDB `10.6` or is not MariaDB.                                         | Diagnose with control-plane telemetry instead.                            |
| `MARIADB_ERROR`       | Query failed on the server for a reason not listed above.                                             | Read `error.message`; do not retry blindly.                               |
| `INTERNAL_ERROR`      | Unexpected fault inside `mariadb-ops-mcp`.                                                          | Report the `invocation_id`.                                               |

Driver errors are mapped as follows (`github.com/go-sql-driver/mysql v1.11.0`, verified against MariaDB 10.6 and 11.8):

| Driver / Server result                                                               | Error code                                                      |
| ------------------------------------------------------------------------------------ | --------------------------------------------------------------- |
| `*net.OpError` / `context.DeadlineExceeded` during connect (`Dial`/`Ping`)           | `CONNECTION_TIMEOUT`                                            |
| `*mysql.MySQLError` `1045` (`ER_ACCESS_DENIED_ERROR`)                                | `AUTH_FAILED`                                                   |
| `*mysql.MySQLError` `1142` (`ER_TABLEACCESS_DENIED_ERROR`), `1227`, `1044`           | `AUTH_FORBIDDEN`                                                |
| `*mysql.MySQLError` `1969` (`ER_STATEMENT_TIMEOUT`) or `context.DeadlineExceeded` during query | `COMMAND_TIMEOUT`                                       |
| `*mysql.MySQLError` `1792` (`ER_CANT_EXECUTE_IN_READ_ONLY_TRANSACTION`)              | `GUARDRAIL_BLOCKED`                                             |
| `*mysql.MySQLError` `1064` (`ER_PARSE_ERROR`), `1054` (`ER_BAD_FIELD_ERROR`)         | `INVALID_ARGUMENT`                                              |
| `*mysql.MySQLError` `1049` (`ER_BAD_DB_ERROR`), `1146` (`ER_NO_SUCH_TABLE`)          | `data.exists = false` + warning (stats) or `INVALID_ARGUMENT`   |
| Any other `*mysql.MySQLError`                                                        | `MARIADB_ERROR` (number, SQLState, and message preserved)       |

### 6.3 MariaDB Audit Trail Table

Every tool call — including blocked and invalid ones — is logged asynchronously using the `mcp_ops` account to the shared `agent_cmdb.mcp_audit_log` table:

```sql
CREATE TABLE IF NOT EXISTS agent_cmdb.mcp_audit_log (
    invocation_id     CHAR(36) PRIMARY KEY, -- UUIDv7 generated per MCP tool invocation
    executed_at       TIMESTAMP(3) NOT NULL DEFAULT CURRENT_TIMESTAMP(3),
    alert_id          VARCHAR(128) NULL,
    server_name       VARCHAR(255) NOT NULL,
    tool_name         VARCHAR(64) NOT NULL,
    params_json       JSON NOT NULL,
    status            ENUM('ok', 'error', 'blocked') NOT NULL, -- mirrors the envelope
    error_code        VARCHAR(64) NULL,
    duration_ms       INT UNSIGNED NOT NULL,
    INDEX idx_executed_at (executed_at),
    INDEX idx_alert_id (alert_id),
    INDEX idx_server_tool (server_name, tool_name)
) ENGINE=InnoDB;
```

- **Delivery is best-effort:** Bounded queue (`AUDIT_QUEUE_SIZE`, default `1024`), insert timeout (`AUDIT_TIMEOUT_MS`, default `2000`), and oldest-drop on overflow with a metric counter. An audit failure never alters the tool result.
- `params_json` stores the validated tool input (never credentials; `confirm_prod_execution: true` is recorded for attribution).
- Rows older than `AUDIT_RETENTION_DAYS` (default `90`) are purged by an external DBA job (`mcp_ops` holds `INSERT` only).

---

## 7. Implementation & Rollout Plan

### 7.1 Stack

Implement in **Go** using `github.com/go-sql-driver/mysql` (verified `v1.11.0`), `github.com/modelcontextprotocol/go-sdk/mcp` (`v1.9.1`), and a pure-Go SQL AST parser (`github.com/pingcap/tidb/pkg/parser`) for `explain_query` validation, producing a single static binary.

- **Tools:** Registered with `mcp.AddTool` (typed input validation + `outputSchema`), annotated `readOnlyHint: true`, `destructiveHint: false`, `idempotentHint: true`, `openWorldHint: true`.
- **Driver pitfalls to enforce in code:**
  - **Never rely on `context.WithTimeout` alone:** As verified on `go-sql-driver/mysql v1.11.0`, cancelling the Go context closes the TCP socket without killing the statement inside MariaDB. Every query **must** carry `SET STATEMENT max_statement_time=<sec> FOR ...` so MariaDB terminates runaway execution on the server.
  - **Never build DSN strings manually:** Build `*mysql.Config` structs in Go and open pools via `mysql.NewConnector(cfg)` + `sql.OpenDB(connector)` with `MultiStatements: false` and `InterpolateParams: false`.
  - **Never mutate pooled session state:** Never issue `USE <db>` or `SET SESSION ...` on a pooled `*sql.DB` connection. Use statement-scoped `SET STATEMENT ... FOR` everywhere, and use a dedicated non-pooled `mysql.NewConnector` with `cfg.DBName` when `explain_query` specifies `db_name`.
  - **TLS mode awareness:** Use `MARIADB_TLS_CA_FILE` in production (`tls.Config` with `RootCAs`); when unset, default `MARIADB_TLS_MODE` to `preferred` rather than `skip-verify` so mixed fleets of 10.6/10.11 (no TLS by default) and 11.4+ (self-signed TLS by default) both work reliably.
- **Streamable HTTP:** Same `mcp.NewStreamableHTTPHandler` hardening as `mongodb-ops-mcp`: `JSONResponse`, `MaxRequestBodyBytes = MCP_MAX_REQUEST_BYTES`, `PropagateRequestCancellation`, `MCP_ALLOWED_HOSTS` for local-proxy DNS-rebinding allowlisting, and `TRUST_PROXY` + `MCP_CALLER_HEADER` for gateway-asserted caller identity logging.

### 7.2 Configuration (Environment Variables)

| Variable                                                                                                                                                              | Default                                                   | Purpose                                     |
| --------------------------------------------------------------------------------------------------------------------------------------------------------------------- | --------------------------------------------------------- | ------------------------------------------- |
| `LISTEN_ADDR`, `MCP_TRANSPORT`, `MCP_JSON_RESPONSE`, `MCP_MAX_REQUEST_BYTES`, `MCP_SESSION_TIMEOUT`, `TRUST_PROXY`                                                    | `127.0.0.1:8080`, `http`, `true`, `65536`, `15m`, `false` | MCP endpoint                                |
| `CMDB_DSN`, `CMDB_CACHE_TTL_SECONDS`, `CLIENT_POOL_MAX`                                                                                                               | —, `300`, `50`                                            | MariaDB CMDB access and caching             |
| `MARIADB_USERNAME`, `MARIADB_PASSWORD` / `MARIADB_PASSWORD_FILE`, `MARIADB_TLS_CA_FILE`, `MARIADB_TLS_MODE`                                                           | —, —, —, `preferred`                                      | Shared MariaDB credentials and TLS          |
| `MARIADB_PASSWORD_PROD`, `MARIADB_PASSWORD_STAGING`, `MARIADB_PASSWORD_DEV`                                                                                           | unset (use `MARIADB_PASSWORD`)                            | Optional per-`env_tier` credential override |
| `MAX_TIME_MS_CEILING`, `OP_OVERHEAD_MS`, `MAX_PAYLOAD_BYTES`                                                                                                          | `10000`, `2000`, `32768`                                  | Deadline and payload guardrails             |
| `MAX_PROCESSLIST_LIMIT`, `MAX_SQL_SUMMARY_CHARS`, `MAX_LOCK_WAITS_LIMIT`, `MAX_TOP_STATEMENTS_LIMIT`, `MAX_INNODB_DEADLOCK_BYTES`, `MAX_RAW_EXPLAIN_BYTES`, `MAX_SQL_BYTES` | `100`, `300`, `50`, `50`, `4096`, `8192`, `16384`         | Per-tool ceilings (§4.2)                    |
| `EXPLAIN_MAX_TIME_MS`, `EXPLAIN_PROD_MAX_TIME_MS`                                                                                                                     | `5000`, `2000`                                            | `explain_query` ceilings                    |
| `MCP_ALLOWED_HOSTS`                                                                                                                                                   | unset                                                     | `Host` values a gateway may send (§7.1)     |
| `MCP_CALLER_HEADER`                                                                                                                                                   | `X-Forwarded-User`                                        | Gateway header that names the caller (§7.1) |
| `MAX_INFLIGHT_GLOBAL`, `MAX_INFLIGHT_PER_DEPLOYMENT`                                                                                                                  | `8`, `2`                                                  | Concurrency guardrails                      |
| `AUDIT_QUEUE_SIZE`, `AUDIT_TIMEOUT_MS`, `AUDIT_RETENTION_DAYS`                                                                                                        | `1024`, `2000`, `90`                                      | Audit delivery and retention                |

### 7.3 Observability and Testing

- **Endpoints:** `/healthz` (process alive) and `/readyz` (CMDB reachable, at least one target pool initialized or ready).
- **Metrics & Logging:** Tool calls, duration, and response bytes by `tool_name`/`error_code`; CMDB cache hits; active pool count; in-flight operations; audit queue depth and dropped records. Structured logs carry `invocation_id`, `tool_name`, `error_code`, and `duration_ms`, never tool payloads or SQL literals.
- **Testing:**
  - Unit tests with mocked CMDB, SQL parser AST guardrail tests (DML/DDL, `INTO OUTFILE`, `FOR UPDATE`, multi-statement rejection, and the function allowlist: stored functions, schema-qualified and non-strictly-written calls, `SLEEP`), literal redaction tests, and JSON plan normalizer fixtures for 10.6, 10.11, 11.4, and 11.8.
  - Integration tests using Podman across **MariaDB 10.6, 10.11, 11.4, and 11.8** (standalones + GTID primary/replica pairs, with `performance_schema=ON` and `OFF`), verifying: live role detection, role-routed `explain_query` failover behavior, Galera `wsrep_on` rejection, `SET STATEMENT max_statement_time` timeout (`1969`) without query leakage in `PROCESSLIST`, `tx_read_only=1` enforcement (`1792`), `EXPLAIN` vs `ANALYZE` routing, `svc_ai_ops_ro` privilege boundaries (`1142`), and 32 KB payload truncation.

### 7.4 Phases

1. **Phase 1 (Shadow Mode):** Populate `mariadb_deployments` and `mariadb_servers` in `agent_cmdb` for staging and read-only production replicas. Replay historical MariaDB alerts (replication lag, lock waits, connection spikes, slow queries) to validate tool outputs, redaction, and truncation.
2. **Phase 2 (Production Recommendations):** Wire live alerts (Prometheus/Alertmanager/PMM webhooks) to the agent orchestrator. Post structured RCA summaries and recommended DBA actions to Slack/Jira for human approval.
3. **Phase 3 (Fleet Hardening):** Integrate Vault dynamic/rotated credentials (`credential_generation` cache invalidation) and expand coverage across remaining MariaDB 10.6+ primary/replica tiers.
