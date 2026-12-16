package tools

import (
	"bytes"
	"encoding/json"
	"fmt"
	"slices"
)

// PlanStep is a version-normalized table access step across MariaDB 10.6–11.8 (§5.5).
type PlanStep struct {
	SelectID     int      `json:"select_id"`
	TableName    string   `json:"table_name"`
	AccessType   string   `json:"access_type"`
	Key          string   `json:"key,omitempty"`
	PossibleKeys []string `json:"possible_keys,omitempty"`
	RowsEst      *float64 `json:"rows_est,omitempty"`
	FilteredPct  *float64 `json:"filtered_pct,omitempty"`
	RLoops       *float64 `json:"r_loops,omitempty"`
	RRows        *float64 `json:"r_rows,omitempty"`
	RTotalTimeMS *float64 `json:"r_total_time_ms,omitempty"`
	RTableTimeMS *float64 `json:"r_table_time_ms,omitempty"`
	Cost         *float64 `json:"cost,omitempty"`
	Flags        []string `json:"flags,omitempty"`
}

// PlanSummary summarizes key execution characteristics from the normalized plan.
type PlanSummary struct {
	HasFullTableScan bool     `json:"has_full_table_scan"`
	HasFilesort      bool     `json:"has_filesort"`
	HasTempTable     bool     `json:"has_temp_table"`
	TotalTimeMS      *float64 `json:"total_time_ms,omitempty"`
	TotalCost        *float64 `json:"total_cost,omitempty"`
}

// NormalizeExplainJSON flattens MariaDB 10.6, 10.11, 11.4, and 11.8 EXPLAIN/ANALYZE FORMAT=JSON plans (§5.5).
func NormalizeExplainJSON(rawJSON string) ([]PlanStep, PlanSummary, error) {
	dec := json.NewDecoder(bytes.NewBufferString(rawJSON))
	dec.UseNumber()
	var root map[string]any
	if err := dec.Decode(&root); err != nil {
		return nil, PlanSummary{}, fmt.Errorf("decode explain JSON: %w", err)
	}

	w := &planWalker{
		steps: []PlanStep{},
	}
	w.walkNode(root, 1, nil)

	if qb, ok := root["query_block"].(map[string]any); ok {
		if c, ok := asFloat(qb["cost"]); ok {
			w.summary.TotalCost = &c
		}
		if t, ok := asFloat(qb["r_total_time_ms"]); ok {
			w.summary.TotalTimeMS = &t
		}
	}
	if qo, ok := root["query_optimization"].(map[string]any); ok {
		if t, ok := asFloat(qo["r_total_time_ms"]); ok && w.summary.TotalTimeMS == nil {
			w.summary.TotalTimeMS = &t
		}
	}
	if w.summary.TotalTimeMS == nil && w.maxStepTimeMS != nil {
		w.summary.TotalTimeMS = w.maxStepTimeMS
	}

	return w.steps, w.summary, nil
}

type planWalker struct {
	steps         []PlanStep
	summary       PlanSummary
	maxStepTimeMS *float64
}

func (w *planWalker) walkNode(node any, selectID int, inheritedFlags []string) {
	switch v := node.(type) {
	case []any:
		for _, item := range v {
			w.walkNode(item, selectID, inheritedFlags)
		}
	case map[string]any:
		curSelectID := selectID
		if sid, ok := asInt(v["select_id"]); ok {
			curSelectID = sid
		}

		// Handle wrapper nodes recursively while propagating wrapper flags.
		wrapperFlags := map[string]string{
			"filesort":         "filesort",
			"read_sorted_file": "read_sorted_file",
			"temporary_table":  "temporary_table",
			"buffer_result":    "buffer_result",
			"block_nl_join":    "block_nl_join",
		}

		// If this map IS a table descriptor directly (contains access_type or table_name)
		if _, hasTableName := v["table_name"]; hasTableName {
			w.addTableStep(v, curSelectID, inheritedFlags)
		}

		if tbl, ok := v["table"]; ok {
			if tm, ok := tbl.(map[string]any); ok {
				w.addTableStep(tm, curSelectID, inheritedFlags)
			}
		}

		if qb, ok := v["query_block"]; ok {
			w.walkNode(qb, curSelectID, inheritedFlags)
		}
		if nl, ok := v["nested_loop"]; ok {
			w.walkNode(nl, curSelectID, inheritedFlags)
		}
		if ur, ok := v["union_result"]; ok {
			w.summary.HasTempTable = true
			flags := appendFlag(inheritedFlags, "union_result")
			w.walkNode(ur, curSelectID, flags)
		}
		if qs, ok := v["query_specifications"]; ok {
			w.walkNode(qs, curSelectID, inheritedFlags)
		}

		for key, flagName := range wrapperFlags {
			if child, ok := v[key]; ok {
				if key == "filesort" {
					w.summary.HasFilesort = true
				}
				if key == "temporary_table" {
					w.summary.HasTempTable = true
				}
				w.walkNode(child, curSelectID, appendFlag(inheritedFlags, flagName))
			}
		}

		if subs, ok := v["subqueries"]; ok {
			w.walkNode(subs, curSelectID, appendFlag(inheritedFlags, "subquery"))
		}
		if asubs, ok := v["attached_subqueries"]; ok {
			w.walkNode(asubs, curSelectID, appendFlag(inheritedFlags, "attached_subquery"))
		}
	}
}

func (w *planWalker) addTableStep(tm map[string]any, selectID int, inheritedFlags []string) {
	step := PlanStep{
		SelectID: selectID,
		Flags:    append([]string(nil), inheritedFlags...),
	}
	if s, ok := tm["table_name"].(string); ok {
		step.TableName = s
	}
	if s, ok := tm["access_type"].(string); ok {
		step.AccessType = s
		if s == "ALL" {
			w.summary.HasFullTableScan = true
		}
	}
	if s, ok := tm["key"].(string); ok {
		step.Key = s
	}
	if pk, ok := tm["possible_keys"].([]any); ok {
		for _, item := range pk {
			if s, ok := item.(string); ok {
				step.PossibleKeys = append(step.PossibleKeys, s)
			}
		}
	}
	if f, ok := asFloat(tm["rows"]); ok {
		step.RowsEst = &f
	}
	if f, ok := asFloat(tm["filtered"]); ok {
		step.FilteredPct = &f
	}
	if f, ok := asFloat(tm["r_loops"]); ok {
		step.RLoops = &f
	} else if f, ok := asFloat(tm["loops"]); ok {
		step.RLoops = &f
	}
	if f, ok := asFloat(tm["r_rows"]); ok {
		step.RRows = &f
	}
	if f, ok := asFloat(tm["r_total_time_ms"]); ok {
		step.RTotalTimeMS = &f
		if w.maxStepTimeMS == nil || f > *w.maxStepTimeMS {
			val := f
			w.maxStepTimeMS = &val
		}
	}
	if f, ok := asFloat(tm["r_table_time_ms"]); ok {
		step.RTableTimeMS = &f
	}
	if f, ok := asFloat(tm["cost"]); ok {
		step.Cost = &f
	}

	if b, ok := tm["using_filesort"].(bool); ok && b {
		w.summary.HasFilesort = true
		step.Flags = appendFlag(step.Flags, "using_filesort")
	}
	if b, ok := tm["using_temporary"].(bool); ok && b {
		w.summary.HasTempTable = true
		step.Flags = appendFlag(step.Flags, "using_temporary")
	}
	if b, ok := tm["using_index"].(bool); ok && b {
		step.Flags = appendFlag(step.Flags, "using_index")
	}
	if b, ok := tm["using_index_condition"].(bool); ok && b {
		step.Flags = appendFlag(step.Flags, "using_index_condition")
	}

	w.steps = append(w.steps, step)

	// Recurse into attached_subqueries inside table node if present
	if asubs, ok := tm["attached_subqueries"]; ok {
		w.walkNode(asubs, selectID, appendFlag(inheritedFlags, "attached_subquery"))
	}
}

func appendFlag(flags []string, f string) []string {
	if slices.Contains(flags, f) {
		return flags
	}
	return append(append([]string(nil), flags...), f)
}

func asFloat(v any) (float64, bool) {
	switch n := v.(type) {
	case json.Number:
		f, err := n.Float64()
		return f, err == nil
	case float64:
		return n, true
	case int64:
		return float64(n), true
	case int:
		return float64(n), true
	default:
		return 0, false
	}
}

func asInt(v any) (int, bool) {
	switch n := v.(type) {
	case json.Number:
		i, err := n.Int64()
		return int(i), err == nil
	case float64:
		return int(n), true
	case int64:
		return int(n), true
	case int:
		return n, true
	default:
		return 0, false
	}
}
