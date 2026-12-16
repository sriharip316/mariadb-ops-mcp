package metrics

import (
	"sync"
	"sync/atomic"
)

// Metrics tracks operational counters and gauges for structured logging and diagnostics (§7.3).
type Metrics struct {
	mu             sync.RWMutex
	toolCalls      map[ToolCallKey]*atomic.Uint64
	toolDurationMS map[string]*atomic.Uint64
	toolBytes      map[string]*atomic.Uint64

	cmdbCacheHits   atomic.Uint64
	cmdbCacheStale  atomic.Uint64
	cmdbCacheMisses atomic.Uint64

	activePools        atomic.Int64
	inflightOperations atomic.Int64
	auditQueueDepth    atomic.Int64
	auditDropped       atomic.Uint64
}

// ToolCallKey identifies a tool invocation outcome bucket.
type ToolCallKey struct {
	ToolName  string
	ErrorCode string
}

// New creates a Metrics registry.
func New() *Metrics {
	return &Metrics{
		toolCalls:      make(map[ToolCallKey]*atomic.Uint64),
		toolDurationMS: make(map[string]*atomic.Uint64),
		toolBytes:      make(map[string]*atomic.Uint64),
	}
}

func (m *Metrics) RecordToolCall(toolName, errorCode string, durationMS int64, responseBytes int) {
	if m == nil {
		return
	}
	key := ToolCallKey{ToolName: toolName, ErrorCode: errorCode}

	m.mu.RLock()
	callCounter := m.toolCalls[key]
	durCounter := m.toolDurationMS[toolName]
	byteCounter := m.toolBytes[toolName]
	m.mu.RUnlock()

	if callCounter == nil || durCounter == nil || byteCounter == nil {
		m.mu.Lock()
		if m.toolCalls[key] == nil {
			m.toolCalls[key] = &atomic.Uint64{}
		}
		if m.toolDurationMS[toolName] == nil {
			m.toolDurationMS[toolName] = &atomic.Uint64{}
		}
		if m.toolBytes[toolName] == nil {
			m.toolBytes[toolName] = &atomic.Uint64{}
		}
		callCounter = m.toolCalls[key]
		durCounter = m.toolDurationMS[toolName]
		byteCounter = m.toolBytes[toolName]
		m.mu.Unlock()
	}

	callCounter.Add(1)
	if durationMS > 0 {
		durCounter.Add(uint64(durationMS))
	}
	if responseBytes > 0 {
		byteCounter.Add(uint64(responseBytes))
	}
}

func (m *Metrics) RecordCMDBHit() {
	if m != nil {
		m.cmdbCacheHits.Add(1)
	}
}

func (m *Metrics) RecordCMDBStale() {
	if m != nil {
		m.cmdbCacheStale.Add(1)
	}
}

func (m *Metrics) RecordCMDBMiss() {
	if m != nil {
		m.cmdbCacheMisses.Add(1)
	}
}

func (m *Metrics) SetActivePools(n int) {
	if m != nil {
		m.activePools.Store(int64(n))
	}
}

func (m *Metrics) IncInflight() {
	if m != nil {
		m.inflightOperations.Add(1)
	}
}

func (m *Metrics) DecInflight() {
	if m != nil {
		m.inflightOperations.Add(-1)
	}
}

func (m *Metrics) SetAuditQueueDepth(n int) {
	if m != nil {
		m.auditQueueDepth.Store(int64(n))
	}
}

func (m *Metrics) IncAuditDropped() {
	if m != nil {
		m.auditDropped.Add(1)
	}
}

// Snapshot returns a copy of current gauge/counter values.
type Snapshot struct {
	CMDBCacheHits      uint64
	CMDBCacheStale     uint64
	CMDBCacheMisses    uint64
	ActivePools        int64
	InflightOperations int64
	AuditQueueDepth    int64
	AuditDropped       uint64
}

func (m *Metrics) Snapshot() Snapshot {
	if m == nil {
		return Snapshot{}
	}
	return Snapshot{
		CMDBCacheHits:      m.cmdbCacheHits.Load(),
		CMDBCacheStale:     m.cmdbCacheStale.Load(),
		CMDBCacheMisses:    m.cmdbCacheMisses.Load(),
		ActivePools:        m.activePools.Load(),
		InflightOperations: m.inflightOperations.Load(),
		AuditQueueDepth:    m.auditQueueDepth.Load(),
		AuditDropped:       m.auditDropped.Load(),
	}
}
