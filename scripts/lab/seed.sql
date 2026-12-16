-- The CMDB rows of the lab, for the topology in scripts/lab/lab.sh. __V__ is
-- the version without its dot (106, 1011, 114, 118). Loaded after the schema,
-- the audit table, and the grants of sql/.
--
-- Deployments exercised by the lab:
--   lab-pr        primary/replica pair on the prod tier
--   lab-solo      standalone with performance_schema=ON on the dev tier
--   lab-nops      standalone with performance_schema=OFF on the staging tier
--   lab-ghost     unreachable endpoints (DNS failure + connection refused)
--   lab-inactive  inactive deployment (must return SERVER_NOT_FOUND)
--   lab-bad-ro    invalid ro_endpoint (must return CMDB_DATA_ERROR)
-- plus an inactive server row (lab-__V__-retired) in lab-pr.

USE agent_cmdb;

INSERT INTO mariadb_deployments (name, env_tier, mode, ro_endpoint, is_active) VALUES
  ('lab-pr',       'prod',    'primary_replica', NULL,                     TRUE),
  ('lab-solo',     'dev',     'standalone',      NULL,                     TRUE),
  ('lab-nops',     'staging', 'standalone',      NULL,                     TRUE),
  ('lab-ghost',    'dev',     'primary_replica', NULL,                     TRUE),
  ('lab-inactive', 'dev',     'standalone',      NULL,                     FALSE),
  ('lab-bad-ro',   'dev',     'primary_replica', 'bad-endpoint-no-port',   TRUE);

INSERT INTO mariadb_servers (name, fqdn, port, deployment_name, is_active) VALUES
  -- Primary / Replica pair (prod).
  ('lab-__V__-primary',      'lab-__V__-primary',      3306,  'lab-pr',       TRUE),
  ('lab-__V__-replica',      'lab-__V__-replica',      3306,  'lab-pr',       TRUE),
  -- Standalone with performance_schema=ON (dev).
  ('lab-__V__-solo',         'lab-__V__-solo',         3306,  'lab-solo',     TRUE),
  -- Standalone with performance_schema=OFF (staging).
  ('lab-__V__-nops',         'lab-__V__-nops',         3306,  'lab-nops',     TRUE),
  -- Unreachable: a name that does not resolve, and a port nobody listens on.
  ('lab-__V__-ghost',        'lab-__V__-ghost',        3306,  'lab-ghost',    TRUE),
  ('lab-__V__-refused',      'lab-__V__-solo',         33999, 'lab-ghost',    TRUE),
  -- Refused by the resolver: inactive deployment, inactive server, invalid ro_endpoint.
  ('lab-__V__-inactive-dep', 'lab-__V__-inactive-dep', 3306,  'lab-inactive', TRUE),
  ('lab-__V__-retired',      'lab-__V__-replica',      3307,  'lab-pr',       FALSE),
  ('lab-__V__-bad-ro',       'lab-__V__-bad-ro',       3306,  'lab-bad-ro',   TRUE);
