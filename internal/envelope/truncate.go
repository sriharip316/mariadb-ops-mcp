package envelope

import (
	"bytes"
	"encoding/json"
	"fmt"
	"slices"
	"sort"
)

var optionalDropOrder = []string{
	"raw_explain",
	"create_table_ddl",
	"latest_deadlock_raw",
	"metadata_locks",
}

// Finalize ensures Warnings is non-nil, enforces maxBytes payload truncation (§4.2),
// and returns the serialized JSON bytes.
func Finalize(env *Envelope, maxBytes int) ([]byte, error) {
	if env.Warnings == nil {
		env.Warnings = []string{}
	}
	b, err := json.Marshal(env)
	if err != nil {
		return nil, err
	}
	if maxBytes <= 0 || len(b) <= maxBytes || env.Data == nil {
		return b, nil
	}

	dataMap, err := toJSONMap(env.Data)
	if err != nil {
		// Fall back to eliding data if it cannot be converted to a map.
		env.Data = map[string]any{"elided": true}
		env.Meta.Truncated = true
		env.Meta.Omitted = appendUnique(env.Meta.Omitted, "data")
		env.Warnings = append(env.Warnings, "Response payload exceeded MAX_PAYLOAD_BYTES and data was elided.")
		return json.Marshal(env)
	}

	// Step 1: Drop optional detail blocks in tool-defined order (§4.2).
	for _, key := range optionalDropOrder {
		if _, exists := dataMap[key]; exists {
			delete(dataMap, key)
			env.Meta.Truncated = true
			env.Meta.Omitted = appendUnique(env.Meta.Omitted, key)
			env.Data = dataMap
			if b, err = json.Marshal(env); err == nil && len(b) <= maxBytes {
				env.Warnings = append(env.Warnings, fmt.Sprintf("Response payload exceeded %d bytes; omitted optional detail blocks.", maxBytes))
				return json.Marshal(env)
			}
		}
	}

	// Step 2: Halve array payloads from the end until it fits.
	type arrayStat struct {
		origLen int
		keptLen int
	}
	stats := make(map[string]arrayStat)

	for {
		longestKey := ""
		longestLen := 0
		keys := make([]string, 0, len(dataMap))
		for k := range dataMap {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			if sl, ok := dataMap[k].([]any); ok && len(sl) > longestLen {
				longestLen = len(sl)
				longestKey = k
			}
		}
		if longestKey == "" || longestLen == 0 {
			break
		}

		sl := dataMap[longestKey].([]any)
		if _, seen := stats[longestKey]; !seen {
			stats[longestKey] = arrayStat{origLen: len(sl), keptLen: len(sl)}
		}
		newLen := len(sl) / 2
		dataMap[longestKey] = sl[:newLen]
		st := stats[longestKey]
		st.keptLen = newLen
		stats[longestKey] = st
		env.Meta.Truncated = true
		env.Data = dataMap

		// Record temporary omission markers to measure true serialized size.
		savedOmitted := append([]string(nil), env.Meta.Omitted...)
		savedWarnings := append([]string(nil), env.Warnings...)
		for k, s := range stats {
			if k == "databases" || k == "tables" {
				env.Meta.Omitted = appendUnique(env.Meta.Omitted, fmt.Sprintf("kept %d of %d entries", s.keptLen, s.origLen))
			} else {
				env.Meta.Omitted = appendUnique(env.Meta.Omitted, fmt.Sprintf("%s: kept %d of %d entries", k, s.keptLen, s.origLen))
			}
		}
		env.Warnings = append(env.Warnings, fmt.Sprintf("Response payload truncated to fit %d-byte limit.", maxBytes))

		b, err = json.Marshal(env)
		if err == nil && len(b) <= maxBytes {
			return b, nil
		}
		env.Meta.Omitted = savedOmitted
		env.Warnings = savedWarnings
	}

	// Step 3: Last resort — replace data with {"elided": true}.
	env.Data = map[string]any{"elided": true}
	env.Meta.Truncated = true
	env.Meta.Omitted = appendUnique(env.Meta.Omitted, "data")
	env.Warnings = append(env.Warnings, fmt.Sprintf("Response payload exceeded %d bytes even after array truncation; data was elided.", maxBytes))
	return json.Marshal(env)
}

func toJSONMap(v any) (map[string]any, error) {
	raw, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var m map[string]any
	if err := dec.Decode(&m); err != nil {
		return nil, err
	}
	if m == nil {
		m = map[string]any{}
	}
	return m, nil
}

func appendUnique(slice []string, item string) []string {
	if slices.Contains(slice, item) {
		return slice
	}
	return append(slice, item)
}
