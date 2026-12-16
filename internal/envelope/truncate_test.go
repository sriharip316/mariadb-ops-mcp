package envelope

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func TestFinalizeDropsOptionalBlocksFirst(t *testing.T) {
	env := &Envelope{
		Status: StatusOK,
		Meta:   NewMeta("id-1", "explain_query", "db-01", time.Unix(1700000000, 0)),
		Data: map[string]any{
			"plan_steps":  []map[string]any{{"table_name": "orders"}},
			"raw_explain": strings.Repeat("x", 4096),
		},
		Warnings: []string{},
	}

	b, err := Finalize(env, 1024)
	if err != nil {
		t.Fatal(err)
	}
	if len(b) > 1024 {
		t.Fatalf("expected <= 1024 bytes, got %d", len(b))
	}
	if !env.Meta.Truncated {
		t.Fatalf("expected Truncated = true")
	}
	if len(env.Meta.Omitted) == 0 || env.Meta.Omitted[0] != "raw_explain" {
		t.Fatalf("expected raw_explain in omitted, got %v", env.Meta.Omitted)
	}
	if len(env.Warnings) == 0 {
		t.Fatalf("expected warning to be appended")
	}
}

func TestFinalizeHalvesArraysAndReportsKeptCounts(t *testing.T) {
	dbs := make([]map[string]any, 40)
	for i := range dbs {
		dbs[i] = map[string]any{"name": strings.Repeat("db", 10), "total_bytes": 1000}
	}
	env := &Envelope{
		Status: StatusOK,
		Meta:   NewMeta("id-2", "list_databases", "db-01", time.Unix(1700000000, 0)),
		Data: map[string]any{
			"databases": dbs,
		},
	}

	b, err := Finalize(env, 1200)
	if err != nil {
		t.Fatal(err)
	}
	if len(b) > 1200 {
		t.Fatalf("expected <= 1200 bytes, got %d", len(b))
	}
	var parsed Envelope
	if err := json.Unmarshal(b, &parsed); err != nil {
		t.Fatal(err)
	}
	if !parsed.Meta.Truncated {
		t.Fatalf("expected Truncated=true")
	}
	foundKept := false
	for _, om := range parsed.Meta.Omitted {
		if strings.HasPrefix(om, "kept ") && strings.Contains(om, " of 40 entries") {
			foundKept = true
		}
	}
	if !foundKept {
		t.Fatalf("expected 'kept N of 40 entries' in omitted, got %v", parsed.Meta.Omitted)
	}
}

func TestFinalizeLastResortElidesData(t *testing.T) {
	env := &Envelope{
		Status: StatusOK,
		Meta:   NewMeta("id-3", "get_server_status", "db-01", time.Unix(1700000000, 0)),
		Data: map[string]any{
			"huge_blob": strings.Repeat("a", 5000),
		},
	}
	b, err := Finalize(env, 1024)
	if err != nil {
		t.Fatal(err)
	}
	if len(b) > 1024 {
		t.Fatalf("expected <= 1024 bytes, got %d", len(b))
	}
	m, ok := env.Data.(map[string]any)
	if !ok || m["elided"] != true {
		t.Fatalf("expected data to be elided, got %#v", env.Data)
	}
}
