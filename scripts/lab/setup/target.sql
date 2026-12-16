-- Target MariaDB seed schema, sample rows, and least-privilege grants for the lab.
-- __LAB_PW__ is substituted by scripts/lab/lab.sh.

CREATE DATABASE IF NOT EXISTS orders
  CHARACTER SET utf8mb4
  COLLATE utf8mb4_unicode_ci;

CREATE TABLE IF NOT EXISTS orders.orders (
  id          INT PRIMARY KEY AUTO_INCREMENT,
  customer_id INT NOT NULL,
  status      VARCHAR(32) NOT NULL,
  note        VARCHAR(128) NOT NULL,
  created_at  DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
  KEY idx_orders_customer_created (customer_id, created_at),
  KEY idx_orders_status (status)
) ENGINE=InnoDB;

CREATE TABLE IF NOT EXISTS orders.order_items (
  id        INT PRIMARY KEY AUTO_INCREMENT,
  order_id  INT NOT NULL,
  sku       VARCHAR(64) NOT NULL,
  qty       INT NOT NULL,
  KEY idx_items_order_id (order_id)
) ENGINE=InnoDB;

INSERT IGNORE INTO orders.orders (id, customer_id, status, note)
WITH RECURSIVE seq(n) AS (
  SELECT 1
  UNION ALL
  SELECT n + 1 FROM seq WHERE n < 50
)
SELECT
  n,
  100 + (n % 10),
  CASE n % 3 WHEN 0 THEN 'paid' WHEN 1 THEN 'pending' ELSE 'shipped' END,
  CONCAT('lab seed order #', n)
FROM seq;

INSERT IGNORE INTO orders.order_items (id, order_id, sku, qty)
WITH RECURSIVE seq(n) AS (
  SELECT 1
  UNION ALL
  SELECT n + 1 FROM seq WHERE n < 50
)
SELECT
  n,
  n,
  CONCAT('SKU-', LPAD(n, 4, '0')),
  1 + (n % 5)
FROM seq;

CREATE DATABASE IF NOT EXISTS restricted_db
  CHARACTER SET utf8mb4
  COLLATE utf8mb4_unicode_ci;

CREATE TABLE IF NOT EXISTS restricted_db.secrets (
  id     INT PRIMARY KEY,
  secret VARCHAR(64) NOT NULL
) ENGINE=InnoDB;

INSERT IGNORE INTO restricted_db.secrets (id, secret) VALUES (1, 'top-secret');

CREATE USER IF NOT EXISTS 'svc_ai_ops_ro'@'%' IDENTIFIED BY '__LAB_PW__';
GRANT PROCESS, REPLICA MONITOR, BINLOG MONITOR, SHOW DATABASES, SHOW VIEW, REFERENCES ON *.* TO 'svc_ai_ops_ro'@'%';
GRANT SELECT ON performance_schema.* TO 'svc_ai_ops_ro'@'%';
GRANT SELECT ON orders.* TO 'svc_ai_ops_ro'@'%';
FLUSH PRIVILEGES;
