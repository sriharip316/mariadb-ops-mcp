-- 01_cmdb_schema.sql
-- Apply in order: 01_cmdb_schema.sql -> 02_audit_table.sql -> 03_grants.sql
-- Requires MariaDB 10.2.1+ (validated on 10.6, 10.11, 11.4, and 11.8).

CREATE DATABASE IF NOT EXISTS agent_cmdb
  CHARACTER SET utf8mb4
  COLLATE utf8mb4_unicode_ci;

USE agent_cmdb;

-- 1. Top-level deployment metadata (standalone or primary/replica)
CREATE TABLE IF NOT EXISTS mariadb_deployments (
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
CREATE TABLE IF NOT EXISTS mariadb_servers (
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
