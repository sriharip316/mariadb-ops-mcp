package metrics

import (
	"sync"
	"testing"
)

func TestMetricsLifecycleAndNilSafety(t *testing.T) {
	var nilM *Metrics
	nilM.RecordToolCall("get_server_status", "", 10, 100)
	nilM.RecordCMDBHit()
	nilM.RecordCMDBStale()
	nilM.RecordCMDBMiss()
	nilM.SetActivePools(3)
	nilM.IncInflight()
	nilM.DecInflight()
	nilM.SetAuditQueueDepth(2)
	nilM.IncAuditDropped()
	if snap := nilM.Snapshot(); snap != (Snapshot{}) {
		t.Fatalf("expected zero snapshot for nil Metrics, got %+v", snap)
	}

	m := New()
	m.RecordCMDBHit()
	m.RecordCMDBHit()
	m.RecordCMDBStale()
	m.RecordCMDBMiss()
	m.SetActivePools(4)
	m.IncInflight()
	m.IncInflight()
	m.DecInflight()
	m.SetAuditQueueDepth(7)
	m.IncAuditDropped()

	m.RecordToolCall("get_server_status", "", 15, 512)
	m.RecordToolCall("get_server_status", "SERVER_NOT_FOUND", 0, 0)
	m.RecordToolCall("get_server_status", "", -5, -1)

	snap := m.Snapshot()
	if snap.CMDBCacheHits != 2 || snap.CMDBCacheStale != 1 || snap.CMDBCacheMisses != 1 {
		t.Fatalf("unexpected CMDB counters: %+v", snap)
	}
	if snap.ActivePools != 4 || snap.InflightOperations != 1 || snap.AuditQueueDepth != 7 || snap.AuditDropped != 1 {
		t.Fatalf("unexpected gauges/audit counters: %+v", snap)
	}

	keyOK := ToolCallKey{ToolName: "get_server_status", ErrorCode: ""}
	keyErr := ToolCallKey{ToolName: "get_server_status", ErrorCode: "SERVER_NOT_FOUND"}
	if got := m.toolCalls[keyOK].Load(); got != 2 {
		t.Fatalf("expected 2 OK calls, got %d", got)
	}
	if got := m.toolCalls[keyErr].Load(); got != 1 {
		t.Fatalf("expected 1 error call, got %d", got)
	}
	if got := m.toolDurationMS["get_server_status"].Load(); got != 15 {
		t.Fatalf("expected 15ms total duration, got %d", got)
	}
	if got := m.toolBytes["get_server_status"].Load(); got != 512 {
		t.Fatalf("expected 512 total bytes, got %d", got)
	}
}

func TestMetricsConcurrentRecordToolCall(t *testing.T) {
	m := New()
	var wg sync.WaitGroup
	for i := range 8 {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			code := ""
			if id%2 == 1 {
				code = "INTERNAL_ERROR"
			}
			for range 25 {
				m.RecordToolCall("explain_query", code, 5, 128)
				m.IncInflight()
				m.DecInflight()
			}
		}(i)
	}
	wg.Wait()

	total := m.toolCalls[ToolCallKey{ToolName: "explain_query", ErrorCode: ""}].Load() +
		m.toolCalls[ToolCallKey{ToolName: "explain_query", ErrorCode: "INTERNAL_ERROR"}].Load()
	if total != 200 {
		t.Fatalf("expected 200 total calls, got %d", total)
	}
	if m.Snapshot().InflightOperations != 0 {
		t.Fatalf("expected 0 inflight after balanced inc/dec, got %d", m.Snapshot().InflightOperations)
	}
}
