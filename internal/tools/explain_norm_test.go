package tools

import "testing"

func TestNormalizeExplainJSONAcrossVersions(t *testing.T) {
	// MariaDB 10.6 single-table direct under query_block + multi-table with filesort wrapper
	plan106 := `{
  "query_block": {
    "select_id": 1,
    "filesort": {
      "sort_key": "orders.created_at",
      "read_sorted_file": {
        "filesort": {
          "table": {
            "table_name": "orders",
            "access_type": "ALL",
            "rows": 12000,
            "filtered": 100
          }
        }
      }
    }
  }
}`
	steps, summary, err := NormalizeExplainJSON(plan106)
	if err != nil {
		t.Fatal(err)
	}
	if len(steps) != 1 || steps[0].TableName != "orders" || steps[0].AccessType != "ALL" {
		t.Fatalf("unexpected 10.6 steps: %+v", steps)
	}
	if !summary.HasFullTableScan || !summary.HasFilesort {
		t.Fatalf("expected HasFullTableScan and HasFilesort, got %+v", summary)
	}

	// MariaDB 10.11 nested_loop + query_optimization.r_total_time_ms
	plan1011 := `{
  "query_optimization": { "r_total_time_ms": 0.42 },
  "query_block": {
    "select_id": 1,
    "nested_loop": [
      {
        "table": {
          "table_name": "users",
          "access_type": "ref",
          "possible_keys": ["idx_email"],
          "key": "idx_email",
          "rows": 1,
          "filtered": 100,
          "r_loops": 1,
          "r_rows": 1,
          "r_total_time_ms": 0.19
        }
      }
    ]
  }
}`
	steps, summary, err = NormalizeExplainJSON(plan1011)
	if err != nil {
		t.Fatal(err)
	}
	if len(steps) != 1 || steps[0].Key != "idx_email" || steps[0].RRows == nil || *steps[0].RRows != 1 {
		t.Fatalf("unexpected 10.11 steps: %+v", steps)
	}
	if summary.TotalTimeMS == nil || *summary.TotalTimeMS != 0.42 {
		t.Fatalf("expected TotalTimeMS=0.42, got %+v", summary.TotalTimeMS)
	}

	// MariaDB 11.4 / 11.8 cost + loops + temporary_table + union_result
	plan118 := `{
  "query_block": {
    "select_id": 1,
    "cost": 12.45,
    "nested_loop": [
      {
        "table": {
          "table_name": "items",
          "access_type": "range",
          "key": "PRIMARY",
          "loops": 2,
          "rows": 50,
          "cost": 8.2,
          "using_index": true
        }
      }
    ],
    "attached_subqueries": [
      {
        "query_block": {
          "select_id": 2,
          "temporary_table": {
            "table": {
              "table_name": "audit_ref",
              "access_type": "eq_ref",
              "key": "PRIMARY",
              "r_loops": 50,
              "r_rows": 1
            }
          }
        }
      }
    ]
  }
}`
	steps, summary, err = NormalizeExplainJSON(plan118)
	if err != nil {
		t.Fatal(err)
	}
	if len(steps) != 2 {
		t.Fatalf("expected 2 steps, got %d: %+v", len(steps), steps)
	}
	if steps[0].Cost == nil || *steps[0].Cost != 8.2 || steps[0].RLoops == nil || *steps[0].RLoops != 2 {
		t.Fatalf("unexpected 11.8 step[0]: %+v", steps[0])
	}
	if steps[1].SelectID != 2 || !summary.HasTempTable || summary.TotalCost == nil || *summary.TotalCost != 12.45 {
		t.Fatalf("unexpected 11.8 step[1]/summary: %+v / %+v", steps[1], summary)
	}
}
