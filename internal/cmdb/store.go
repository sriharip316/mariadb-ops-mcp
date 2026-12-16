package cmdb

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/sriharip316/mariadb-ops-mcp/internal/envelope"
	"github.com/sriharip316/mariadb-ops-mcp/internal/metrics"
)

const (
	queryServerDeployment = `/* mariadb-ops-mcp cmdb lookup */
SELECT
    s.name AS server_name, s.fqdn, s.port,
    d.name AS deployment_name, d.env_tier, d.mode AS deployment_mode, d.ro_endpoint
FROM agent_cmdb.mariadb_servers s
JOIN agent_cmdb.mariadb_deployments d ON s.deployment_name = d.name
WHERE (s.name = ? OR s.fqdn = ?)
  AND s.port = ?
  AND s.is_active = TRUE
  AND d.is_active = TRUE
LIMIT 1`

	queryDeploymentMembers = `/* mariadb-ops-mcp cmdb members */
SELECT name, fqdn, port
FROM agent_cmdb.mariadb_servers
WHERE deployment_name = ?
  AND is_active = TRUE
ORDER BY fqdn ASC, port ASC`
)

type cacheEntry struct {
	target    *ResolvedTarget
	sig       string
	fetchedAt time.Time
}

// Store resolves servers against MariaDB CMDB with a 5-minute TTL cache
// and stale-while-revalidate fallback (§2.2, §3).
type Store struct {
	db        *sql.DB
	ttl       time.Duration
	timeoutMS int
	metrics   *metrics.Metrics
	nowFn     func() time.Time
	onChange  func(oldTarget, newTarget *ResolvedTarget)

	mu         sync.RWMutex
	cache      map[string]cacheEntry
	inflightMu sync.Mutex
	inflight   map[string]*inflightCall
}

type inflightCall struct {
	done chan struct{}
	res  *ResolvedTarget
	err  error
}

// NewStore creates a CMDB Store.
func NewStore(db *sql.DB, ttlSeconds, timeoutMS int, m *metrics.Metrics, onChange func(oldTarget, newTarget *ResolvedTarget)) *Store {
	if ttlSeconds <= 0 {
		ttlSeconds = 300
	}
	if timeoutMS <= 0 {
		timeoutMS = 3000
	}
	return &Store{
		db:        db,
		ttl:       time.Duration(ttlSeconds) * time.Second,
		timeoutMS: timeoutMS,
		metrics:   m,
		nowFn:     time.Now,
		onChange:  onChange,
		cache:     make(map[string]cacheEntry),
		inflight:  make(map[string]*inflightCall),
	}
}

// Ping checks CMDB connectivity for /readyz.
func (s *Store) Ping(ctx context.Context) error {
	if s == nil || s.db == nil {
		return errors.New("cmdb database is not configured")
	}
	pctx, cancel := context.WithTimeout(ctx, time.Duration(s.timeoutMS)*time.Millisecond)
	defer cancel()
	var one int
	return s.db.QueryRowContext(pctx, "SELECT 1").Scan(&one)
}

// Resolve looks up host:port in the TTL cache or queries the CMDB.
func (s *Store) Resolve(ctx context.Context, host string, port uint16) (*ResolvedTarget, error) {
	key := fmt.Sprintf("%s:%d", host, port)
	now := s.nowFn()

	s.mu.RLock()
	entry, cached := s.cache[key]
	s.mu.RUnlock()

	if cached && now.Sub(entry.fetchedAt) < s.ttl {
		s.metrics.RecordCMDBHit()
		return entry.target.Clone(), nil
	}

	// Deduplicate concurrent refreshes for the same host:port during alert storms.
	s.inflightMu.Lock()
	if call, ok := s.inflight[key]; ok {
		s.inflightMu.Unlock()
		<-call.done
		if call.err != nil {
			return nil, call.err
		}
		return call.res.Clone(), nil
	}
	call := &inflightCall{done: make(chan struct{})}
	s.inflight[key] = call
	s.inflightMu.Unlock()

	defer func() {
		s.inflightMu.Lock()
		delete(s.inflight, key)
		s.inflightMu.Unlock()
		close(call.done)
	}()

	s.metrics.RecordCMDBMiss()
	fresh, err := s.queryCMDB(ctx, host, port)
	if err != nil {
		var te *envelope.ToolError
		if errors.As(err, &te) && (te.Code == envelope.ErrServerNotFound || te.Code == envelope.ErrCMDBDataError) {
			if cached {
				s.mu.Lock()
				delete(s.cache, key)
				s.mu.Unlock()
				if s.onChange != nil {
					s.onChange(entry.target.Clone(), nil)
				}
			}
			call.err = err
			return nil, err
		}

		// Stale-while-revalidate fallback when CMDB is unreachable.
		if cached {
			s.metrics.RecordCMDBStale()
			stale := entry.target.Clone()
			stale.Warnings = append(stale.Warnings, "MariaDB CMDB unreachable; using stale cached topology record")
			call.res = stale
			return stale.Clone(), nil
		}
		call.err = envelope.NewToolError(envelope.ErrCMDBUnavailable, fmt.Sprintf("MariaDB CMDB lookup failed: %v", err), err)
		return nil, call.err
	}

	if err := fresh.Validate(); err != nil {
		call.err = err
		return nil, err
	}

	newSig := fresh.Signature()
	if cached && entry.sig != newSig && s.onChange != nil {
		s.onChange(entry.target.Clone(), fresh.Clone())
	}

	s.mu.Lock()
	s.cache[key] = cacheEntry{
		target:    fresh.Clone(),
		sig:       newSig,
		fetchedAt: s.nowFn(),
	}
	s.mu.Unlock()

	call.res = fresh
	return fresh.Clone(), nil
}

func (s *Store) queryCMDB(ctx context.Context, host string, port uint16) (*ResolvedTarget, error) {
	if s.db == nil {
		return nil, errors.New("cmdb database handle is nil")
	}
	qctx, cancel := context.WithTimeout(ctx, time.Duration(s.timeoutMS)*time.Millisecond)
	defer cancel()

	var (
		t     ResolvedTarget
		roEnd sql.NullString
	)
	q1 := withTimeoutStmt(queryServerDeployment, s.timeoutMS)
	err := s.db.QueryRowContext(qctx, q1, host, host, port).Scan(
		&t.ServerName,
		&t.FQDN,
		&t.Port,
		&t.DeploymentName,
		&t.EnvTier,
		&t.DeploymentMode,
		&roEnd,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, envelope.NewToolError(envelope.ErrServerNotFound, fmt.Sprintf("server %s:%d not found or inactive in MariaDB CMDB", host, port), err)
	}
	if err != nil {
		return nil, err
	}
	if roEnd.Valid && roEnd.String != "" {
		ro := roEnd.String
		t.ROEndpoint = &ro
	}

	q2 := withTimeoutStmt(queryDeploymentMembers, s.timeoutMS)
	rows, err := s.db.QueryContext(qctx, q2, t.DeploymentName)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	for rows.Next() {
		var m Member
		if err := rows.Scan(&m.Name, &m.FQDN, &m.Port); err != nil {
			return nil, err
		}
		t.Members = append(t.Members, m)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return &t, nil
}

func withTimeoutStmt(query string, ms int) string {
	if ms < 1 {
		ms = 1
	}
	return fmt.Sprintf("SET STATEMENT max_statement_time=%.3f FOR %s", float64(ms)/1000.0, query)
}
