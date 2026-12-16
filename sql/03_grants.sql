-- 03_grants.sql
-- Service account templates for MariaDB CMDB and target MariaDB instances.
-- Replace '10.20.0.%' and '<from-secret-store>' with your environment's subnet and secrets.

-- 1. MariaDB CMDB & Audit Account (run on the CMDB server)
CREATE USER IF NOT EXISTS 'mcp_ops'@'10.20.0.%' IDENTIFIED BY '<from-secret-store>';
GRANT SELECT ON agent_cmdb.mariadb_deployments TO 'mcp_ops'@'10.20.0.%';
GRANT SELECT ON agent_cmdb.mariadb_servers     TO 'mcp_ops'@'10.20.0.%';
GRANT INSERT ON agent_cmdb.mcp_audit_log       TO 'mcp_ops'@'10.20.0.%';

-- 2. Target MariaDB Ops Reader (run on each primary or standalone)
CREATE USER IF NOT EXISTS 'svc_ai_ops_ro'@'10.20.0.%' IDENTIFIED BY '<from-secret-store>';
GRANT PROCESS, REPLICA MONITOR, BINLOG MONITOR, SHOW DATABASES, SHOW VIEW, REFERENCES ON *.* TO 'svc_ai_ops_ro'@'10.20.0.%';
GRANT SELECT ON performance_schema.* TO 'svc_ai_ops_ro'@'10.20.0.%';
-- SELECT is needed only for explain_query on approved non-PII databases:
-- GRANT SELECT ON orders.* TO 'svc_ai_ops_ro'@'10.20.0.%';
