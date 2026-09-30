package alert

import (
	"context"
	"encoding/json"
	"fmt"
	"goalert-engine/config"
	"goalert-engine/supabase"
	"math"
	"strconv"
	"strings"
	"sync"
	"time"

	"go.uber.org/zap"
)

// MQTTPayload — actual shape from EMQX:
// Topic: telemetry/{tenant_id}/{device_id}/{category}
// Body:
//
//	{
//	  "tenant_id": "c61336db-...",
//	  "device_id": "c9f77eb6-...",
//	  "energy": { "p_active_kw": 6.037, "v_rms": 220.76, ... }
//	}
//
// The category key matches the last topic segment.
// We flatten all nested values into one map for condition evaluation.
type MQTTPayload struct {
	TenantID string         `json:"tenant_id"`
	DeviceID string         `json:"device_id"`
	Kind     string         `json:"kind"`
	Extra    map[string]any `json:"-"` // all non-standard keys (category objects)
}

func (m *MQTTPayload) UnmarshalJSON(b []byte) error {
	type plain struct {
		TenantID string `json:"tenant_id"`
		DeviceID string `json:"device_id"`
		Kind     string `json:"kind"`
	}
	var p plain
	if err := json.Unmarshal(b, &p); err != nil {
		return err
	}
	m.TenantID = p.TenantID
	m.DeviceID = p.DeviceID
	m.Kind = p.Kind

	var all map[string]any
	if err := json.Unmarshal(b, &all); err != nil {
		return err
	}
	skip := map[string]bool{"tenant_id": true, "device_id": true, "kind": true}
	m.Extra = make(map[string]any)
	for k, v := range all {
		if !skip[k] {
			m.Extra[k] = v
		}
	}
	return nil
}

// FlatData flattens nested category objects into field → value.
// Keys are lowercased so they match evalSingle's case-insensitive lookup.
// { "energy": { "P_Active_kW": 6.037 } } → { "p_active_kw": 6.037 }
func (m *MQTTPayload) FlatData() map[string]any {
	out := make(map[string]any)
	for _, v := range m.Extra {
		if val, ok := v.(map[string]any); ok {
			for fk, fv := range val {
				out[strings.ToLower(fk)] = fv
			}
		}
	}
	return out
}

// ----------------------------------------------------------------------
// Device cache
//
// Devices publish one category per message (energy, readings, ...), so the
// cache MERGES fields instead of replacing the whole map. Each field keeps
// its own timestamp; evaluation only sees fields newer than cacheTTL.
// ----------------------------------------------------------------------

type fieldValue struct {
	value float64
	ts    time.Time
}

type cachedValue struct {
	fields    map[string]fieldValue
	timestamp time.Time // last message received for this device
}

// snapshot returns fields newer than ttl. Caller must hold m.mu (read or write).
func (c cachedValue) snapshot(ttl time.Duration) map[string]float64 {
	now := time.Now()
	out := make(map[string]float64, len(c.fields))
	for k, f := range c.fields {
		if now.Sub(f.ts) <= ttl {
			out[k] = f.value
		}
	}
	return out
}

// cacheKey kept for backwards-compat with existing tests
type cacheKey struct {
	Topic   string
	Address string
}

type AlertInserter interface {
	InsertAlert(cfg config.Config, table, device, message, category, deviceLabel, tenantID string) error
}

type RuleManager struct {
	Rules          []AlertRule
	Cfg            config.Config
	ruleChans      map[string]chan struct{}
	deviceCache    map[string]cachedValue // key = device_id UUID
	mu             sync.RWMutex
	cacheTTL       time.Duration
	lastAlertTimes map[string]time.Time
	alertCounts    map[string]int
	alertMu        sync.Mutex
	alertInserter  AlertInserter
	rootCtx        context.Context // parent (shutdown) context — worker contexts derive from this
	ctx            context.Context // current worker generation
	cancel         context.CancelFunc
	logger         *zap.Logger
}

func NewRuleManager(ctx context.Context, rules []AlertRule, cfg config.Config, inserter AlertInserter, logger *zap.Logger) *RuleManager {
	if inserter == nil {
		inserter = &supabase.SupabaseInserter{}
	}
	workerCtx, cancel := context.WithCancel(ctx)
	rm := &RuleManager{
		Rules:          rules,
		Cfg:            cfg,
		cacheTTL:       5 * time.Minute,
		deviceCache:    make(map[string]cachedValue),
		lastAlertTimes: make(map[string]time.Time),
		alertCounts:    make(map[string]int),
		ruleChans:      make(map[string]chan struct{}),
		alertInserter:  inserter,
		rootCtx:        ctx,
		ctx:            workerCtx,
		cancel:         cancel,
		logger:         logger,
	}

	rm.mu.Lock()
	rm.startWorkersLocked(cfg)
	rm.mu.Unlock()

	return rm
}

// startWorkersLocked spawns one worker per rule bound to the CURRENT m.ctx.
// Caller must hold m.mu (write).
func (m *RuleManager) startWorkersLocked(cfg config.Config) {
	m.ruleChans = make(map[string]chan struct{}, len(m.Rules))
	for i := range m.Rules {
		rule := &m.Rules[i]
		if rule.logger == nil {
			rule.logger = m.logger
		}
		ch := make(chan struct{}, 1)
		m.ruleChans[rule.ID] = ch
		go m.ruleWorker(m.ctx, rule, ch, cfg)
	}
}

// ----------------------------------------------------------------------
// HandleMQTTMessage
// Payload: { "tenant_id": "...", "device_id": "uuid", "<category>": { "field": 1.23 } }
// Filter by device_id in body — not by topic suffix.
// ----------------------------------------------------------------------

func (m *RuleManager) HandleMQTTMessage(topic string, payload []byte, cfg config.Config) {
	var msg MQTTPayload
	if err := json.Unmarshal(payload, &msg); err != nil {
		m.logger.Error("Failed to parse MQTT payload", zap.Error(err))
		return
	}

	// Topic format: telemetry/{tenant_id}/{device_id}/{category}
	// Extract from topic as fallback if not in payload body
	parts := strings.Split(topic, "/")
	if msg.TenantID == "" && len(parts) >= 2 {
		msg.TenantID = parts[1]
	}
	if msg.DeviceID == "" && len(parts) >= 3 {
		msg.DeviceID = parts[2]
	}

	if msg.DeviceID == "" {
		m.logger.Warn("Cannot determine device_id", zap.String("topic", topic))
		return
	}

	if len(msg.Extra) == 0 {
		m.logger.Debug("Empty payload, skipping", zap.String("device_id", msg.DeviceID))
		return
	}

	flatData := msg.FlatData()
	if len(flatData) == 0 {
		m.logger.Debug("No fields after flatten", zap.String("device_id", msg.DeviceID))
		return
	}

	floatData, err := convertToFloat(flatData)
	if err != nil {
		m.logger.Debug("Skipping non-numeric fields",
			zap.String("device_id", msg.DeviceID),
			zap.Error(err))
	}

	m.logger.Debug("MQTT payload parsed",
		zap.String("device_id", msg.DeviceID),
		zap.String("tenant_id", msg.TenantID),
		zap.Any("fields", keysOfFloat(floatData)),
	)

	// Merge into the device cache (do not replace other categories' fields)
	now := time.Now()
	m.mu.Lock()
	entry, ok := m.deviceCache[msg.DeviceID]
	if !ok || entry.fields == nil {
		entry = cachedValue{fields: make(map[string]fieldValue)}
	}
	for k, v := range floatData {
		entry.fields[k] = fieldValue{value: v, ts: now}
	}
	entry.timestamp = now
	m.deviceCache[msg.DeviceID] = entry
	m.mu.Unlock()

	matched := 0
	m.mu.RLock()
	for i := range m.Rules {
		rule := &m.Rules[i]

		if rule.DeviceID == "" {
			m.logger.Warn("Rule has empty device_id — cannot match payload",
				zap.String("rule_id", rule.ID),
				zap.String("rule_device", rule.Device),
			)
			continue
		}

		if rule.DeviceID != msg.DeviceID {
			continue
		}

		if rule.TenantID != "" && rule.TenantID != msg.TenantID {
			m.logger.Debug("Tenant mismatch",
				zap.String("rule_id", rule.ID),
				zap.String("rule_tenant", rule.TenantID),
				zap.String("msg_tenant", msg.TenantID),
			)
			continue
		}

		// Skip messages that carry none of this rule's fields (e.g. an
		// uptime_s heartbeat) — nothing the rule reads has changed.
		if !rule.Touches(floatData) {
			continue
		}

		matched++
		ch, ok := m.ruleChans[rule.ID]
		if !ok {
			continue
		}
		select {
		case ch <- struct{}{}:
		default:
		}
	}
	m.mu.RUnlock()

	m.logger.Debug("Rules signalled",
		zap.String("device_id", msg.DeviceID),
		zap.Int("matched", matched),
		zap.Int("total_rules", len(m.Rules)),
	)
}

// ----------------------------------------------------------------------

func (m *RuleManager) evaluateRule(rule *AlertRule, cfg config.Config) {
	m.mu.RLock()
	cached, exists := m.deviceCache[rule.DeviceID]
	var data map[string]float64
	if exists {
		data = cached.snapshot(m.cacheTTL)
	}
	m.mu.RUnlock()

	if len(data) == 0 {
		m.logger.Debug("No fresh cached data for device", zap.String("device_id", rule.DeviceID))
		return
	}

	m.logger.Debug("Evaluating rule",
		zap.String("rule_id", rule.ID),
		zap.String("device_id", rule.DeviceID),
		zap.Any("data_fields", keysOfFloat(data)),
	)

	for _, condition := range rule.Conditions {
		triggered, message := rule.Evaluate(data, condition)
		alertKey := fmt.Sprintf("%s_%d", rule.ID, condition.Level)

		m.logger.Debug("Condition result",
			zap.String("rule_id", rule.ID),
			zap.String("operator", condition.Operator),
			zap.Bool("triggered", triggered),
		)

		if !triggered {
			// Condition cleared — reset backoff so the next breach alerts
			// at the base cooldown instead of the escalated one.
			m.clearAlert(alertKey)
			continue
		}

		if !m.shouldTriggerAlert(alertKey, condition.Level) {
			continue
		}

		m.logger.Info("Alert triggered",
			zap.String("rule_id", rule.ID),
			zap.String("device_id", rule.DeviceID),
			zap.String("level", getLevelString(condition.Level)),
			zap.String("message", message),
		)

		// device_id column gets the device UUID (was condition.Device = field name)
		if err := m.alertInserter.InsertAlert(cfg, rule.Table, rule.DeviceID, message, rule.Category, rule.Device, rule.TenantID); err != nil {
			m.logger.Error("Failed to insert alert", zap.String("rule_id", rule.ID), zap.Error(err))
		}
		m.markAlertTriggered(alertKey, condition.Level)
	}
}

// createRuleSnapshot — kept for test compatibility.
// Returns the fresh cached float data for the rule's device, or nil if missing/expired.
func (m *RuleManager) createRuleSnapshot(rule *AlertRule) map[string]any {
	m.mu.RLock()
	cached, exists := m.deviceCache[rule.DeviceID]
	var data map[string]float64
	if exists {
		data = cached.snapshot(m.cacheTTL)
	}
	m.mu.RUnlock()

	if len(data) == 0 {
		return nil
	}

	out := make(map[string]any, len(data))
	for k, v := range data {
		out[k] = v
	}
	return out
}

func (m *RuleManager) UpdateRules(newRules []AlertRule, cfg config.Config) {
	m.logger.Info("Updating rules", zap.Int("count", len(newRules)))

	m.mu.Lock()
	defer m.mu.Unlock()

	// Stop the previous worker generation, then start a new one derived from
	// the root (shutdown) context — not context.Background().
	m.cancel()
	m.ctx, m.cancel = context.WithCancel(m.rootCtx)
	m.Rules = newRules
	m.Cfg = cfg
	m.startWorkersLocked(cfg)
}

// ruleWorker is bound to the ctx it was started with, so a later UpdateRules
// swapping m.ctx cannot keep old workers alive.
func (m *RuleManager) ruleWorker(ctx context.Context, rule *AlertRule, triggerChan chan struct{}, cfg config.Config) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-triggerChan:
			m.evaluateRule(rule, cfg)
		}
	}
}

func (m *RuleManager) Shutdown() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.cancel()
}

// ----------------------------------------------------------------------
// Helpers
// ----------------------------------------------------------------------

func convertToFloat(data map[string]any) (map[string]float64, error) {
	out := make(map[string]float64, len(data))
	var firstErr error
	for k, v := range data {
		switch val := v.(type) {
		case float64:
			out[k] = val
		case float32:
			out[k] = float64(val)
		case int:
			out[k] = float64(val)
		case int32:
			out[k] = float64(val)
		case int64:
			out[k] = float64(val)
		case bool:
			// UI offers "is / is not" on boolean fields; compare as 1 / 0
			if val {
				out[k] = 1
			} else {
				out[k] = 0
			}
		case string:
			if f, err := strconv.ParseFloat(val, 64); err == nil {
				out[k] = f
			} else if firstErr == nil {
				firstErr = fmt.Errorf("field %q: cannot parse %q as float", k, val)
			}
		}
	}
	return out, firstErr
}

func getLevelString(level int) string {
	switch level {
	case LevelCritical:
		return "CRITICAL"
	case LevelError:
		return "ERROR"
	default:
		return "WARNING"
	}
}

func (r *AlertRule) getMaxLevel() int {
	max := 0
	for _, c := range r.Conditions {
		if c.Level > max {
			max = c.Level
		}
	}
	return max
}

func (m *RuleManager) shouldTriggerAlert(alertKey string, level int) bool {
	m.alertMu.Lock()
	defer m.alertMu.Unlock()
	now := time.Now()
	lastTime, exists := m.lastAlertTimes[alertKey]
	if !exists || now.Sub(lastTime) > m.getCooldown(alertKey, level) {
		return true
	}
	return false
}

func (m *RuleManager) markAlertTriggered(alertKey string, level int) {
	m.alertMu.Lock()
	defer m.alertMu.Unlock()
	now := time.Now()
	lastTime, exists := m.lastAlertTimes[alertKey]
	baseCooldown := m.getBaseCooldown(level)
	if exists && now.Sub(lastTime) > baseCooldown*4 {
		m.alertCounts[alertKey] = 0
	}
	m.alertCounts[alertKey]++
	m.lastAlertTimes[alertKey] = now
}

// clearAlert resets escalation when the condition is no longer true.
// lastAlertTimes is kept so a flapping value still respects the base cooldown.
func (m *RuleManager) clearAlert(alertKey string) {
	m.alertMu.Lock()
	defer m.alertMu.Unlock()
	delete(m.alertCounts, alertKey)
}

func (m *RuleManager) getBaseCooldown(level int) time.Duration {
	switch level {
	case LevelCritical:
		return 30 * time.Second
	case LevelError:
		return 1 * time.Minute
	default:
		return 5 * time.Minute
	}
}

func (m *RuleManager) getCooldown(alertKey string, level int) time.Duration {
	count := m.alertCounts[alertKey]
	base := float64(m.getBaseCooldown(level))
	exp := base * math.Pow(2, float64(count))
	clamped := math.Max(base, math.Min(exp, base*8))
	return time.Duration(clamped)
}

// isValidValue — kept for test compatibility.
func isValidValue(value any) bool {
	switch v := value.(type) {
	case float64:
		return v != 0
	case float32:
		return v != 0
	case int:
		return v != 0
	case int32:
		return v != 0
	case int64:
		return v != 0
	case string:
		return v != "" && v != "0" && v != "0.0"
	case nil:
		return false
	default:
		return true
	}
}

func keysOfFloat(m map[string]float64) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	return keys
}

// extractAddressFromTopic — kept for test compatibility.
func extractAddressFromTopic(topic string) string {
	parts := strings.Split(topic, "/")
	if len(parts) == 0 {
		return ""
	}
	return parts[len(parts)-1]
}
