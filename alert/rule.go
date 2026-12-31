package alert

import (
	"encoding/json"
	"fmt"
	"math"
	"strconv"
	"strings"
	"sync"
	"time"

	"go.uber.org/zap"
)

const (
	LevelWarning  = 1
	LevelError    = 2
	LevelCritical = 3
)

type AlertRule struct {
	ID         string           `json:"id"`
	TenantID   string           `json:"tenant_id"` // filters messages to correct tenant
	DeviceID   string           `json:"device_id"` // UUID — matches MQTT payload device_id
	Topics     []string         `json:"topics"`
	Table      string           `json:"table"`
	Field      string           `json:"field"`
	Device     string           `json:"device"` // device label/name shown in alerts
	Category   string           `json:"category"`
	Conditions []AlertCondition `json:"conditions"`

	// Kept for compatibility — cooldown is handled by RuleManager only.
	LastAlertTime  map[int]time.Time `json:"-"`
	CooldownPeriod time.Duration     `json:"-"`
	mu             sync.Mutex        `json:"-"`
	logger         *zap.Logger

	// fields = every payload field this rule's expressions read (lowercase).
	// nil → unknown, rule is evaluated on every message for its device.
	fields map[string]struct{}

	// formats = how the linked machine reads each field (lowercase name).
	// nil → the device has no machine; values are written as they arrive.
	formats map[string]FieldFormat
}

type AlertCondition struct {
	ID              int             `json:"id"`
	Device          string          `json:"device"` // legacy: uppercase field name
	FieldName       string          `json:"fieldName"`
	Operator        string          `json:"operator"`
	Threshold       json.RawMessage `json:"threshold"` // string or number in DB
	Unit            []string        `json:"unit"`
	MessageTemplate string          `json:"message_template"`
	Level           int             `json:"level"`
}

// ThresholdFloat parses the threshold regardless of whether it was stored
// as a number (200) or a string ("200") in the jsonb conditions column.
func (c *AlertCondition) ThresholdFloat() float64 {
	if len(c.Threshold) == 0 {
		return 0
	}
	var f float64
	if err := json.Unmarshal(c.Threshold, &f); err == nil {
		return f
	}
	var s string
	if err := json.Unmarshal(c.Threshold, &s); err == nil {
		if v, ok := parseLiteral(s); ok {
			return v
		}
	}
	return 0
}

type AlertMessage struct {
	// The rule that tripped. The database uses it to decide who sees the alert.
	RuleID    string   `json:"rule_id,omitempty"`
	Device    string   `json:"device"`
	Current   float64  `json:"current"`
	Threshold float64  `json:"threshold"`
	Message   string   `json:"message"`
	Unit      []string `json:"unit"`
	Severity  string   `json:"severity"`

	// The field that tripped the rule. With Decimals set, Current and
	// Threshold are already shifted to the machine's decimals.
	Field     string `json:"field,omitempty"`
	FieldName string `json:"field_name,omitempty"`
	Decimals  *int   `json:"decimals,omitempty"`
}

func NewAlertRule(id, tenantID, deviceID string, topics []string, table, field, category, device string, conditions []AlertCondition, logger *zap.Logger) *AlertRule {
	return &AlertRule{
		ID:             id,
		TenantID:       tenantID,
		DeviceID:       deviceID,
		Topics:         topics,
		Table:          table,
		Field:          field,
		Category:       category,
		Device:         device,
		Conditions:     conditions,
		LastAlertTime:  make(map[int]time.Time),
		CooldownPeriod: 30 * time.Second,
		logger:         logger,
		fields:         collectFields(conditions),
	}
}

// Touches reports whether data contains at least one field this rule reads.
// Used to skip evaluation on messages that carry none of the rule's fields
// (heartbeats, other categories), so a rule only re-evaluates when its own
// data changes.
func (r *AlertRule) Touches(data map[string]float64) bool {
	if r.fields == nil {
		return true
	}
	for f := range r.fields {
		if _, ok := data[f]; ok {
			return true
		}
	}
	return false
}

// collectFields extracts field names from every condition expression,
// e.g. "aqi_usepa > 120 AND pm25 > pm10" → {aqi_usepa, pm25, pm10}.
// Returns nil when nothing could be parsed.
func collectFields(conditions []AlertCondition) map[string]struct{} {
	out := make(map[string]struct{})
	for _, c := range conditions {
		if c.FieldName != "" {
			out[strings.ToLower(c.FieldName)] = struct{}{}
		}
		for _, andPart := range splitOn(c.Operator, "AND") {
			for _, single := range splitOn(andPart, "OR") {
				parts := strings.Fields(strings.TrimSpace(single))
				if len(parts) != 3 {
					continue
				}
				out[strings.ToLower(parts[0])] = struct{}{}
				if _, isLiteral := parseLiteral(parts[2]); !isLiteral {
					out[strings.ToLower(parts[2])] = struct{}{} // field-to-field comparison
				}
			}
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// Evaluate checks cached device data against one condition.
// data keys are lowercase field names from the MQTT payload.
// Cooldown is NOT applied here — RuleManager owns it.
func (r *AlertRule) Evaluate(data map[string]float64, condition AlertCondition) (bool, string) {
	if len(data) == 0 {
		return false, ""
	}

	if !r.evaluateExpression(condition.Operator, data) {
		return false, ""
	}

	field := strings.ToLower(condition.FieldName)
	if field == "" {
		field = strings.ToLower(condition.Device) // legacy rules without fieldName
	}

	return true, r.generateAlertMessage(condition, field, data[field])
}

// evaluateExpression handles simple and AND/OR compound expressions.
// Format: "fieldname operator threshold [AND|OR fieldname operator threshold]"
func (r *AlertRule) evaluateExpression(expr string, data map[string]float64) bool {
	upper := strings.ToUpper(expr)

	if strings.Contains(upper, " AND ") {
		for _, p := range splitOn(expr, "AND") {
			if !r.evalSingle(strings.TrimSpace(p), data) {
				return false
			}
		}
		return true
	}

	if strings.Contains(upper, " OR ") {
		for _, p := range splitOn(expr, "OR") {
			if r.evalSingle(strings.TrimSpace(p), data) {
				return true
			}
		}
		return false
	}

	return r.evalSingle(strings.TrimSpace(expr), data)
}

// evalSingle evaluates "fieldname operator threshold", case-insensitive field lookup.
// threshold may be a number, true/false, or another field name.
func (r *AlertRule) evalSingle(expr string, data map[string]float64) bool {
	parts := strings.Fields(expr)
	if len(parts) != 3 {
		r.logger.Warn("Invalid condition expression", zap.String("expr", expr))
		return false
	}

	fieldName := strings.ToLower(parts[0])
	operator := parts[1]
	threshStr := parts[2]

	val, exists := data[fieldName]
	if !exists {
		// Debug, not Warn: with AND across categories one side can be
		// legitimately missing/stale. Real misconfig shows as no alerts +
		// this line at LOG_LEVEL=debug.
		r.logger.Debug("Field not found in device data",
			zap.String("rule_id", r.ID),
			zap.String("field", fieldName),
			zap.Strings("available", keysOf(data)),
		)
		return false
	}

	threshold, ok := parseLiteral(threshStr)
	if !ok {
		ref, refOk := data[strings.ToLower(threshStr)]
		if !refOk {
			r.logger.Warn("Invalid threshold", zap.String("rule_id", r.ID), zap.String("expr", expr))
			return false
		}
		threshold = ref
	}

	switch operator {
	case ">":
		return val > threshold
	case ">=":
		return val >= threshold
	case "<":
		return val < threshold
	case "<=":
		return val <= threshold
	case "==":
		return val == threshold
	case "!=":
		return val != threshold
	default:
		r.logger.Warn("Unsupported operator", zap.String("rule_id", r.ID), zap.String("op", operator))
		return false
	}
}

// parseLiteral parses a numeric or boolean literal. Booleans map to 1 / 0,
// matching convertToFloat's handling of boolean payload fields.
func parseLiteral(s string) (float64, bool) {
	if f, err := strconv.ParseFloat(s, 64); err == nil {
		return f, true
	}
	switch strings.ToLower(s) {
	case "true":
		return 1, true
	case "false":
		return 0, true
	}
	return 0, false
}

func splitOn(expr, logicalOp string) []string {
	sep := " " + strings.ToUpper(logicalOp) + " "
	var parts []string
	for {
		idx := strings.Index(strings.ToUpper(expr), sep)
		if idx < 0 {
			parts = append(parts, expr)
			break
		}
		parts = append(parts, expr[:idx])
		expr = expr[idx+len(sep):]
	}
	return parts
}

func keysOf(m map[string]float64) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	return keys
}

func (r *AlertRule) generateAlertMessage(condition AlertCondition, field string, currentValue float64) string {
	format := r.formats[field]

	units := condition.Unit
	if (len(units) == 0 || units[0] == "") && format.Unit != "" {
		units = []string{format.Unit}
	}
	unit := ""
	if len(units) > 0 {
		unit = units[0]
	}

	fieldLabel := format.Name
	if fieldLabel == "" {
		fieldLabel = field
	}

	// {{device}} is the device label the rule watches — not the field name.
	deviceLabel := r.Device
	if deviceLabel == "" {
		deviceLabel = condition.Device
	}

	rendered := condition.MessageTemplate
	if rendered == "" {
		rendered = "{{device}} {{field}} exceeded threshold — currently {{value}}{{unit}} (limit: {{threshold}}{{unit}})"
	}
	rendered = strings.ReplaceAll(rendered, "{{device}}", deviceLabel)
	rendered = strings.ReplaceAll(rendered, "{{field}}", fieldLabel)
	rendered = strings.ReplaceAll(rendered, "{{value}}", format.text(currentValue))
	rendered = strings.ReplaceAll(rendered, "{{threshold}}", format.text(condition.ThresholdFloat()))
	rendered = strings.ReplaceAll(rendered, "{{unit}}", unit)
	rendered = strings.ReplaceAll(rendered, "{{timestamp}}", time.Now().Format("2006-01-02 15:04:05"))

	alert := AlertMessage{
		RuleID:    r.ID,
		Device:    deviceLabel,
		Current:   format.number(math.Round(currentValue*100) / 100),
		Threshold: format.number(condition.ThresholdFloat()),
		Message:   rendered,
		Unit:      units,
		Severity:  getLevelString(condition.Level),
		Field:     field,
		FieldName: format.Name,
		Decimals:  format.Decimals,
	}
	b, err := json.Marshal(alert)
	if err != nil {
		r.logger.Warn("Failed to marshal alert", zap.Error(err))
		return fmt.Sprintf(`{"error":"marshal failed","device":"%s"}`, deviceLabel)
	}
	return string(b)
}
