package alert

import (
	"encoding/json"
	"math"
	"strconv"
	"strings"
)

// FieldFormat is how a machine's address table (設定 > field labels) wants a
// field to be read. It only affects the text and numbers of an alert: rules
// always compare the raw value from the PLC with the raw threshold.
type FieldFormat struct {
	Name     string
	Unit     string
	Decimals *int // shown value = raw / 10^Decimals; nil = not set, use the raw value
}

// machineRow is one row of production.machine_with_devices.
type machineRow struct {
	Devices []struct {
		DeviceID string `json:"device_id"`
	} `json:"devices"`
	FieldLabels json.RawMessage `json:"field_labels"`
}

const maxFieldDecimals = 6 // same limit as the dashboard

// Payload columns in the order the dashboard looks a bare field name up.
var labelSources = []string{"readings", "output", "status", "energy", "limits"}

// splitAddress turns "readings.D800", "readings->>d800" or "d800" into
// ("readings", "d800"), lowercase like the evaluated payload fields.
func splitAddress(address string) (source, field string) {
	a := strings.ToLower(strings.TrimSpace(address))
	a = strings.Replace(a, "->>", ".", 1)
	a = strings.Replace(a, "->", ".", 1)
	for _, s := range labelSources {
		if rest, ok := strings.CutPrefix(a, s+"."); ok {
			return s, strings.TrimSpace(rest)
		}
	}
	return "readings", a
}

func parseDecimals(v any) *int {
	var f float64
	switch d := v.(type) {
	case float64:
		f = d
	case string:
		p, err := strconv.ParseFloat(strings.TrimSpace(d), 64)
		if err != nil {
			return nil
		}
		f = p
	default:
		return nil
	}
	if f < 0 {
		return nil
	}
	n := int(math.Min(maxFieldDecimals, math.Round(f)))
	return &n
}

// fieldFormats maps device_id → field name → format for every linked device.
func fieldFormats(rows []machineRow) map[string]map[string]FieldFormat {
	out := make(map[string]map[string]FieldFormat)
	for _, row := range rows {
		var labels []struct {
			Field    string `json:"field"`
			Name     string `json:"name"`
			Unit     string `json:"unit"`
			Decimals any    `json:"decimals"`
		}
		// A machine without a table (null) or with an unreadable one has no formats.
		if len(row.FieldLabels) == 0 || json.Unmarshal(row.FieldLabels, &labels) != nil {
			continue
		}

		bySource := make(map[string]map[string]FieldFormat)
		for _, l := range labels {
			source, field := splitAddress(l.Field)
			if field == "" {
				continue
			}
			if bySource[source] == nil {
				bySource[source] = make(map[string]FieldFormat)
			}
			bySource[source][field] = FieldFormat{
				Name:     strings.TrimSpace(l.Name),
				Unit:     strings.TrimSpace(l.Unit),
				Decimals: parseDecimals(l.Decimals),
			}
		}

		formats := make(map[string]FieldFormat)
		for _, source := range labelSources {
			for field, f := range bySource[source] {
				if _, taken := formats[field]; !taken {
					formats[field] = f
				}
			}
		}
		for _, d := range row.Devices {
			if _, taken := out[d.DeviceID]; d.DeviceID != "" && !taken {
				out[d.DeviceID] = formats
			}
		}
	}
	return out
}

// text writes a raw value the way the machine reads it. Without decimals it
// keeps the engine's fixed two places. Digits below the machine's decimals
// (a threshold of 90.55 with one decimal) are not rounded away.
func (f FieldFormat) text(raw float64) string {
	if f.Decimals == nil {
		return strconv.FormatFloat(raw, 'f', 2, 64)
	}
	shifted := raw / math.Pow10(*f.Decimals)
	shifted, _ = strconv.ParseFloat(strconv.FormatFloat(shifted, 'g', 15, 64), 64)
	fixed := strconv.FormatFloat(shifted, 'f', *f.Decimals, 64)
	if v, _ := strconv.ParseFloat(fixed, 64); v == shifted {
		return fixed
	}
	return strconv.FormatFloat(shifted, 'f', -1, 64)
}

func (f FieldFormat) number(raw float64) float64 {
	if f.Decimals == nil {
		return raw
	}
	v, _ := strconv.ParseFloat(f.text(raw), 64)
	return v
}
