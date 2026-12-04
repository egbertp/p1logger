package homewizard

import (
	"bytes"
	"encoding/json"
	"fmt"
)

// External is a utility meter (gas, water, heat) connected to the smart meter.
type External struct {
	UniqueID  string  `json:"unique_id"`
	Type      string  `json:"type"`
	Timestamp string  `json:"timestamp"`
	Value     float64 `json:"value"`
	Unit      string  `json:"unit"`
}

// Measurement is one /api/measurement payload. All fields are optional in the
// API, so numeric values are kept in a map: fields added by future firmware
// are picked up without code changes.
type Measurement struct {
	Numbers  map[string]float64 // every numeric top-level field
	Strings  map[string]string  // every string top-level field (unique_id, meter_model, timestamp, ...)
	External []External
}

// ParseMeasurement decodes the data part of a measurement message.
func ParseMeasurement(data []byte) (Measurement, error) {
	m := Measurement{
		Numbers: map[string]float64{},
		Strings: map[string]string{},
	}

	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		return m, fmt.Errorf("decode measurement: %w", err)
	}

	for k, v := range raw {
		if k == "external" {
			if err := json.Unmarshal(v, &m.External); err != nil {
				return m, fmt.Errorf("decode external: %w", err)
			}
			continue
		}

		v = bytes.TrimSpace(v)
		if len(v) == 0 {
			continue
		}

		switch v[0] {
		case '"':
			var s string
			if err := json.Unmarshal(v, &s); err == nil {
				m.Strings[k] = s
			}
		case 'n', 't', 'f', '{', '[':
			// null, booleans and nested objects are not measurements
		default:
			var f float64
			if err := json.Unmarshal(v, &f); err == nil {
				m.Numbers[k] = f
			}
		}
	}

	return m, nil
}
