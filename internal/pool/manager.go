package pool

import (
	"container/list"
	"context"
	"database/sql"
	"fmt"
	"net"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/go-sql-driver/mysql"
	"github.com/sriharip316/mariadb-ops-mcp/internal/cmdb"
	"github.com/sriharip316/mariadb-ops-mcp/internal/config"
	"github.com/sriharip316/mariadb-ops-mcp/internal/metrics"
)

// PoolKey uniquely identifies a pooled target connection pool (§3).
type PoolKey struct {
	FQDN    string
	Port    uint16
	CredGen uint64
}

type poolEntry struct {
	key PoolKey
	db  *sql.DB
}

// Manager maintains an LRU-bounded cache of *sql.DB pools for target MariaDB nodes (§3, §7.1).
type Manager struct {
	cfg     *config.Config
	tlsName string
	metrics *metrics.Metrics

	mu      sync.Mutex
	maxSize int
	lru     *list.List
	items   map[PoolKey]*list.Element
}

// NewManager creates a Manager and configures TLS.
func NewManager(cfg *config.Config, m *metrics.Metrics) (*Manager, error) {
	tlsName, err := ConfigureTLS(cfg.MariaDBTLSCAFile, cfg.MariaDBTLSMode)
	if err != nil {
		return nil, err
	}
	maxSize := cfg.ClientPoolMax
	if maxSize <= 0 {
		maxSize = 50
	}
	return &Manager{
		cfg:     cfg,
		tlsName: tlsName,
		metrics: m,
		maxSize: maxSize,
		lru:     list.New(),
		items:   make(map[PoolKey]*list.Element),
	}, nil
}

// Get returns or initializes a bounded *sql.DB pool for (fqdn, port, envTier).
func (m *Manager) Get(fqdn string, port uint16, envTier string) (*sql.DB, error) {
	pw, gen := m.cfg.PasswordForTier(envTier)
	key := PoolKey{FQDN: fqdn, Port: port, CredGen: gen}

	m.mu.Lock()
	if elem, ok := m.items[key]; ok {
		m.lru.MoveToFront(elem)
		db := elem.Value.(*poolEntry).db
		m.mu.Unlock()
		return db, nil
	}
	m.mu.Unlock()

	db, err := m.openPool(fqdn, port, pw, "")
	if err != nil {
		return nil, err
	}

	var evicted *sql.DB
	m.mu.Lock()
	if elem, ok := m.items[key]; ok {
		m.lru.MoveToFront(elem)
		existing := elem.Value.(*poolEntry).db
		m.mu.Unlock()
		_ = db.Close()
		return existing, nil
	}
	elem := m.lru.PushFront(&poolEntry{key: key, db: db})
	m.items[key] = elem
	if m.lru.Len() > m.maxSize {
		tail := m.lru.Back()
		if tail != nil {
			m.lru.Remove(tail)
			pe := tail.Value.(*poolEntry)
			delete(m.items, pe.key)
			evicted = pe.db
		}
	}
	m.metrics.SetActivePools(m.lru.Len())
	m.mu.Unlock()

	if evicted != nil {
		_ = evicted.Close()
	}
	return db, nil
}

// OpenIsolated creates a non-pooled *sql.DB bound to dbName for explain_query (§5.5, §7.1).
// Callers must Close() it immediately after use so pooled connections never mutate session schema.
func (m *Manager) OpenIsolated(fqdn string, port uint16, envTier, dbName string) (*sql.DB, error) {
	pw, _ := m.cfg.PasswordForTier(envTier)
	db, err := m.openPool(fqdn, port, pw, dbName)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(0)
	return db, nil
}

func (m *Manager) openPool(fqdn string, port uint16, password, dbName string) (*sql.DB, error) {
	mcfg := m.buildMySQLConfig(fqdn, port, password, dbName)
	connector, err := mysql.NewConnector(mcfg)
	if err != nil {
		return nil, err
	}
	db := sql.OpenDB(connector)
	db.SetMaxOpenConns(2)
	db.SetMaxIdleConns(2)
	db.SetConnMaxIdleTime(60 * time.Second)
	db.SetConnMaxLifetime(30 * time.Minute)
	return db, nil
}

func (m *Manager) buildMySQLConfig(fqdn string, port uint16, password, dbName string) *mysql.Config {
	cfg := mysql.NewConfig()
	cfg.User = m.cfg.MariaDBUsername
	cfg.Passwd = password
	cfg.Net = "tcp"
	cfg.Addr = net.JoinHostPort(fqdn, strconv.Itoa(int(port)))
	cfg.DBName = dbName
	cfg.TLSConfig = m.tlsName
	cfg.Timeout = 3 * time.Second
	cfg.WriteTimeout = 3 * time.Second
	cfg.ReadTimeout = time.Duration(m.cfg.MaxTimeMSCeiling+m.cfg.OPOverheadMS) * time.Millisecond
	cfg.MultiStatements = false
	cfg.InterpolateParams = false
	cfg.ParseTime = true
	cfg.AllowAllFiles = false
	cfg.AllowCleartextPasswords = false
	return cfg
}

// InvalidateForTarget closes any cached pools associated with oldTarget or its members (§3).
func (m *Manager) InvalidateForTarget(oldTarget, _ *cmdb.ResolvedTarget) {
	if m == nil || oldTarget == nil {
		return
	}
	targets := make(map[string]struct{})
	targets[net.JoinHostPort(oldTarget.FQDN, strconv.Itoa(int(oldTarget.Port)))] = struct{}{}
	for _, mem := range oldTarget.Members {
		targets[net.JoinHostPort(mem.FQDN, strconv.Itoa(int(mem.Port)))] = struct{}{}
	}
	if oldTarget.ROEndpoint != nil && *oldTarget.ROEndpoint != "" {
		targets[*oldTarget.ROEndpoint] = struct{}{}
	}

	var toClose []*sql.DB
	m.mu.Lock()
	for elem := m.lru.Front(); elem != nil; {
		next := elem.Next()
		pe := elem.Value.(*poolEntry)
		addr := net.JoinHostPort(pe.key.FQDN, strconv.Itoa(int(pe.key.Port)))
		if _, match := targets[addr]; match {
			m.lru.Remove(elem)
			delete(m.items, pe.key)
			toClose = append(toClose, pe.db)
		}
		elem = next
	}
	m.metrics.SetActivePools(m.lru.Len())
	m.mu.Unlock()

	for _, db := range toClose {
		_ = db.Close()
	}
}

// CloseAll closes every pooled *sql.DB during graceful shutdown.
func (m *Manager) CloseAll() {
	if m == nil {
		return
	}
	var toClose []*sql.DB
	m.mu.Lock()
	for elem := m.lru.Front(); elem != nil; elem = elem.Next() {
		toClose = append(toClose, elem.Value.(*poolEntry).db)
	}
	m.lru.Init()
	m.items = make(map[PoolKey]*list.Element)
	m.metrics.SetActivePools(0)
	m.mu.Unlock()

	for _, db := range toClose {
		_ = db.Close()
	}
}

// WrapStatementTimeout prefixes query with MariaDB SET STATEMENT max_statement_time=... FOR (§4.2).
func WrapStatementTimeout(query string, maxTimeMS int, extraSettings ...string) string {
	if maxTimeMS < 1 {
		maxTimeMS = 1
	}
	sec := fmt.Sprintf("%.3f", float64(maxTimeMS)/1000.0)
	var settings strings.Builder
	fmt.Fprintf(&settings, "max_statement_time=%s", sec)
	for _, extra := range extraSettings {
		if extra != "" {
			settings.WriteString(", " + extra)
		}
	}
	return fmt.Sprintf("SET STATEMENT %s FOR %s", settings.String(), query)
}

// QueryContextWithDeadline executes a read query with both Go context deadline and MariaDB server max_statement_time (§4.2).
func QueryContextWithDeadline(ctx context.Context, db *sql.DB, maxTimeMS, overheadMS int, query string, args ...any) (*sql.Rows, context.CancelFunc, error) {
	if maxTimeMS < 1 {
		maxTimeMS = 1
	}
	qctx, cancel := context.WithTimeout(ctx, time.Duration(maxTimeMS+overheadMS)*time.Millisecond)
	wrapped := WrapStatementTimeout(query, maxTimeMS)
	rows, err := db.QueryContext(qctx, wrapped, args...)
	if err != nil {
		cancel()
		return nil, func() {}, ClassifyError(err, false)
	}
	return rows, cancel, nil
}
